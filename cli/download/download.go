package download

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/52funny/pikpakcli/conf"
	"github.com/52funny/pikpakcli/internal/api"
	"github.com/52funny/pikpakcli/internal/logx"
	"github.com/52funny/pikpakcli/internal/utils"
	"github.com/mattn/go-isatty"
	"github.com/mattn/go-runewidth"
	"github.com/spf13/cobra"
	"github.com/vbauerster/mpb/v8"
	"github.com/vbauerster/mpb/v8/cwriter"
	"github.com/vbauerster/mpb/v8/decor"
)

var DownloadCmd = &cobra.Command{
	Use:     "download",
	Aliases: []string{"d"},
	Short:   `Download file from pikpak server`,
	Run: func(cmd *cobra.Command, args []string) {
		if len(args) == 0 {
			cmd.Help()
			return
		}
		p := api.NewPikPakWithContext(cmd.Context(), conf.Config.Username, conf.Config.Password)
		err := p.Login()
		if err != nil {
			fmt.Println("Login failed")
			logx.Error(err)
			return
		}
		args, err = api.ExpandRemotePatterns(&p, folder, args, false)
		if err != nil {
			fmt.Println("Expand download target failed")
			logx.Error(err)
			return
		}
		handleDownload(cmd, &p, args)
	},
}

// Number of simultaneous downloads
//
// default 1
var count int

// Specifies the folder of the pikpak server
//
// default server root directory (.)
var folder string

// parent path id
var parentId string

// Output directory
//
// default current directory (.)
var output string

// Progress bar
//
// default false
var progress bool

// Time range
//
// default empty, download the whole file
var timeRangeSpec string

var clipper timeClipper = ffmpegClipper{}

// Cumulative tally for the final summary. Incremented from every download
// worker, read once after all targets finish.
var (
	downloadedOkCount   int64
	downloadedFailCount int64
	downloadedSkipCount int64
)

type warpFile struct {
	f      *api.File
	output string
}

type warpStat struct {
	s      api.FileStat
	output string
}

const progressNameMaxWidth = 36

var stdoutIsTerminal = func() bool {
	return isatty.IsTerminal(os.Stdout.Fd())
}

var stdoutTerminalWidth = func() int {
	width, _, err := cwriter.GetSize(int(os.Stdout.Fd()))
	if err != nil || width < 2 {
		return 80
	}
	return width
}

func init() {
	DownloadCmd.Flags().IntVarP(&count, "count", "c", 1, "number of simultaneous downloads")
	DownloadCmd.Flags().StringVarP(&output, "output", "o", ".", "output directory")
	DownloadCmd.Flags().StringVarP(&folder, "path", "p", "/", "specific the base path on the pikpak server")
	DownloadCmd.Flags().StringVarP(&parentId, "parent-id", "P", "", "the parent path id")
	DownloadCmd.Flags().BoolVarP(&progress, "progress", "g", false, "show download progress")
	DownloadCmd.Flags().StringVar(&timeRangeSpec, "time-range", "", "download a time range from a single video file, for example 10-20 or 01:02-01:30")
}

type downloadTargetResolver interface {
	GetFileByPath(path string) (api.FileStat, error)
	GetFileStat(parentId string, name string) (api.FileStat, error)
	GetPathFolderId(dirPath string) (string, error)
}

func handleDownload(cmd *cobra.Command, p *api.PikPak, args []string) {
	if err := utils.CreateDirIfNotExist(output); err != nil {
		fmt.Println("Create output directory failed")
		logx.Error(err)
		return
	}

	if strings.TrimSpace(timeRangeSpec) != "" {
		downloadTimeRangeTarget(p, args)
		return
	}

	if requiresExplicitOutputFlag(cmd, args) {
		fmt.Println("Use -o to specify the output directory when downloading specific files")
		return
	}

	for _, arg := range args {
		downloadTarget(p, arg)
	}

	ok := atomic.LoadInt64(&downloadedOkCount)
	fail := atomic.LoadInt64(&downloadedFailCount)
	skip := atomic.LoadInt64(&downloadedSkipCount)
	if ok+fail+skip > 0 {
		fmt.Printf("下载完成：成功 %d，失败 %d，跳过 %d\n", ok, fail, skip)
	}
}

func requiresExplicitOutputFlag(cmd *cobra.Command, args []string) bool {
	if cmd.Flags().Changed("output") || len(args) <= 1 {
		return false
	}
	for _, arg := range args {
		trimmed := strings.TrimSpace(arg)
		if trimmed == "." || trimmed == ".." {
			return true
		}
	}
	return false
}

func downloadTimeRangeTarget(p *api.PikPak, args []string) {
	if len(args) != 1 {
		fmt.Println("Time range download requires exactly one file target")
		return
	}

	timeRange, err := parseTimeRangeSpec(timeRangeSpec)
	if err != nil {
		fmt.Println("Parse time range failed:", err)
		return
	}

	stat, err := resolveDownloadTarget(p, args[0])
	if err != nil {
		target := remoteTargetPath(args[0])
		fmt.Println("Resolve download target failed:", target)
		logx.Error(err)
		return
	}
	if stat.Kind == api.FileKindFolder {
		fmt.Println("Time range download only supports file targets")
		return
	}

	file := mustGetFile(p, stat)
	sourceURL := mediaClipSourceURL(file)
	if sourceURL == "" {
		fmt.Println("Time range download failed: file has no playable media URL")
		return
	}

	path := filepath.Join(output, timeRangeOutputName(file.Name, timeRange))
	if err := clipper.Clip(sourceURL, timeRange, path); err != nil {
		fmt.Println("Time range download failed:", file.Name)
		logx.Error(err)
		return
	}
	fmt.Println("Download", file.Name, "Success")
}

type TimeRange struct {
	Start string
	End   string
}

type timeClipper interface {
	Clip(sourceURL string, timeRange TimeRange, outputPath string) error
}

type ffmpegClipper struct{}

func (ffmpegClipper) Clip(sourceURL string, timeRange TimeRange, outputPath string) error {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		return fmt.Errorf("ffmpeg is required for --time-range; install ffmpeg and make sure it is in PATH")
	}

	args := []string{
		"-y",
		"-ss", timeRange.Start,
	}
	if timeRange.End != "" {
		args = append(args, "-to", timeRange.End)
	}
	args = append(args, "-i", sourceURL, "-c", "copy", outputPath)

	cmd := exec.Command(ffmpegPath, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("ffmpeg failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func parseTimeRangeSpec(spec string) (TimeRange, error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return TimeRange{}, fmt.Errorf("time range must not be empty")
	}

	parts := strings.Split(trimmed, "-")
	if len(parts) != 2 {
		return TimeRange{}, fmt.Errorf("time range must be START-END or START-")
	}
	if strings.TrimSpace(parts[0]) == "" {
		return TimeRange{}, fmt.Errorf("time range start must not be empty")
	}

	start := strings.TrimSpace(parts[0])
	end := strings.TrimSpace(parts[1])
	if err := validateTimePoint(start); err != nil {
		return TimeRange{}, fmt.Errorf("invalid time range start: %w", err)
	}
	if end != "" {
		if err := validateTimePoint(end); err != nil {
			return TimeRange{}, fmt.Errorf("invalid time range end: %w", err)
		}
	}
	return TimeRange{Start: start, End: end}, nil
}

func validateTimePoint(value string) error {
	if value == "" {
		return fmt.Errorf("time point must not be empty")
	}
	for _, part := range strings.Split(value, ":") {
		if part == "" {
			return fmt.Errorf("time point contains an empty component")
		}
		n, err := strconv.ParseInt(part, 10, 64)
		if err != nil || n < 0 {
			return fmt.Errorf("time point components must be non-negative integers")
		}
	}
	return nil
}

func mediaClipSourceURL(file *api.File) string {
	for _, media := range file.Medias {
		if media.IsDefault && media.IsVisible && strings.TrimSpace(media.Link.URL) != "" {
			return media.Link.URL
		}
	}
	for _, media := range file.Medias {
		if media.IsVisible && strings.TrimSpace(media.Link.URL) != "" {
			return media.Link.URL
		}
	}
	for _, media := range file.Medias {
		if strings.TrimSpace(media.Link.URL) != "" {
			return media.Link.URL
		}
	}
	return strings.TrimSpace(file.Links.ApplicationOctetStream.URL)
}

func timeRangeOutputName(name string, timeRange TimeRange) string {
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	suffix := strings.ReplaceAll(timeRange.Start, ":", "-") + "-"
	if timeRange.End != "" {
		suffix += strings.ReplaceAll(timeRange.End, ":", "-")
	} else {
		suffix += "end"
	}
	return base + "." + suffix + ext
}

func downloadTarget(p *api.PikPak, arg string) {
	stat, err := resolveDownloadTarget(p, arg)
	if err != nil {
		target := remoteTargetPath(arg)
		fmt.Println("Resolve download target failed:", target)
		logx.Error(err)
		return
	}

	if stat.Kind == api.FileKindFolder {
		downloadFolder(p, stat.ID, localOutputRoot(stat.Name))
		return
	}

	downloadFiles(p, []warpFile{
		{
			f:      mustGetFile(p, stat),
			output: output,
		},
	})
}

func downloadFolder(p *api.PikPak, folderID string, rootOutput string) {
	collectStat := make([]warpStat, 0)
	recursive(p, &collectStat, folderID, rootOutput)
	downloadStats(p, collectStat)
}

// inProgressFlagSuffix is the marker file written before a download starts and
// removed only on success. Its presence means the file was mid-transfer.
const inProgressFlagSuffix = ".pikpakclidownload"

// localFileState classifies a planned download target by what is already on
// disk locally. It mirrors the worker's own skip/resume decision so that
// pre-filtering matches runtime behavior exactly.
type localFileState int

const (
	localMissing    localFileState = iota // file absent -> fresh download
	localInProgress                       // file present + in-progress flag -> resume
	localComplete                         // file present, no flag -> skip
)

// classifyLocalFile inspects the local path (and its in-progress flag) and
// reports the download state. On any stat error it leans toward "needs work",
// since re-downloading with an HTTP Range request is safe and idempotent.
func classifyLocalFile(path string) localFileState {
	exists, err := utils.Exists(path)
	if err != nil || !exists {
		return localMissing
	}
	flagExists, err := utils.Exists(path + inProgressFlagSuffix)
	if err != nil || flagExists {
		return localInProgress
	}
	return localComplete
}

// partitionStats splits folder-collected targets into a tally by state and the
// slice of targets that still need work (missing or in-progress). Already
// complete targets are dropped from the pending slice so the download workers
// and GetFile API calls skip them entirely on resume.
func partitionStats(stats []warpStat) (completed, inProgress, missing int, pending []warpStat) {
	pending = make([]warpStat, 0, len(stats))
	for _, st := range stats {
		switch classifyLocalFile(filepath.Join(st.output, st.s.Name)) {
		case localComplete:
			completed++
		case localInProgress:
			inProgress++
			pending = append(pending, st)
		default:
			missing++
			pending = append(pending, st)
		}
	}
	return completed, inProgress, missing, pending
}

// printBatchPlan summarizes what a batch will do: how many targets are already
// complete, how many will resume, and how many are fresh downloads. Categories
// with a zero count are omitted; nothing is printed when the batch is empty.
func printBatchPlan(completed, inProgress, missing int) {
	var parts []string
	if completed > 0 {
		parts = append(parts, fmt.Sprintf("已完成 %d 个", completed))
	}
	if inProgress > 0 {
		parts = append(parts, fmt.Sprintf("续传 %d 个", inProgress))
	}
	if missing > 0 {
		parts = append(parts, fmt.Sprintf("新下载 %d 个", missing))
	}
	if len(parts) == 0 {
		return
	}
	fmt.Printf("下载任务：%s\n", strings.Join(parts, "，"))
}

func downloadStats(p *api.PikPak, collectStat []warpStat) {
	if len(collectStat) == 0 {
		return
	}

	completed, inProgress, missing, pending := partitionStats(collectStat)
	atomic.AddInt64(&downloadedSkipCount, int64(completed))
	printBatchPlan(completed, inProgress, missing)

	if len(pending) == 0 {
		fmt.Printf("全部 %d 个文件已下载完成\n", len(collectStat))
		return
	}

	statCh := make(chan warpStat, len(pending))
	statDone := make(chan struct{})

	fileCh := make(chan warpFile, len(pending))
	fileDone := make(chan struct{})

	for i := 0; i < 4; i += 1 {
		go func(fileCh chan<- warpFile, statCh <-chan warpStat, statDone chan<- struct{}) {
			for {
				stat, ok := <-statCh
				if !ok {
					break
				}
				file, err := p.GetFile(stat.s.ID)
				if err != nil {
					fmt.Println("Get file failed")
					logx.Error(err)
				}
				fileCh <- warpFile{
					f:      &file,
					output: stat.output,
				}
				statDone <- struct{}{}
			}
		}(fileCh, statCh, statDone)
	}

	pb, session := startDownloadWorkers(fileCh, fileDone, len(collectStat), completed)

	for i := 0; i < len(pending); i += 1 {
		err := utils.CreateDirIfNotExist(pending[i].output)
		if err != nil {
			fmt.Println("Create output directory failed")
			logx.Error(err)
			return
		}
		statCh <- pending[i]
	}
	close(statCh)

	for i := 0; i < len(pending); i += 1 {
		<-statDone
	}
	close(statDone)

	for i := 0; i < len(pending); i += 1 {
		<-fileDone
		session.tickTotal()
	}
	if pb != nil {
		pb.Wait()
	}
}

func recursive(p *api.PikPak, collectWarpFile *[]warpStat, parentId string, parentPath string) {
	statList, err := p.GetFolderFileStatList(parentId)
	if err != nil {
		fmt.Println("Get folder file stat list failed")
		logx.Error(err)
		return
	}
	for _, r := range statList {
		if r.Kind == api.FileKindFolder {
			recursive(p, collectWarpFile, r.ID, filepath.Join(parentPath, r.Name))
		} else {
			// file, _ := p.GetFile(r.ID)
			*collectWarpFile = append(*collectWarpFile, warpStat{
				s:      r,
				output: parentPath,
			})
			// fmt.Println(r.Name, r.Size, r.Kind, parentPath)
		}
	}
}

func downloadFiles(p *api.PikPak, files []warpFile) {
	sendCh := make(chan warpFile, len(files))
	receiveCh := make(chan struct{}, len(files))
	pb, _ := startDownloadWorkers(sendCh, receiveCh, len(files), 0)
	for _, file := range files {
		sendCh <- file
	}
	close(sendCh)
	for i := 0; i < len(files); i++ {
		<-receiveCh
	}
	close(receiveCh)
	if pb != nil {
		pb.Wait()
	}
}

func startDownloadWorkers(sendCh <-chan warpFile, receiveCh chan<- struct{}, totalFiles int, alreadyComplete int) (*mpb.Progress, *progressSession) {
	var session *progressSession
	if shouldDisplayProgress() {
		session = &progressSession{pb: mpb.New(mpb.WithWidth(30))}
		if totalFiles > 1 {
			session.addTotalBar(totalFiles, alreadyComplete)
		}
	}

	for i := 0; i < count; i++ {
		go download(sendCh, receiveCh, session)
	}

	if session != nil {
		return session.pb, session
	}
	return nil, nil
}

func shouldDisplayProgress() bool {
	return progress && stdoutIsTerminal()
}

// progressSession owns the mpb.Progress for one download batch. Completed
// files are written once above the live progress area instead of remaining as
// bars, keeping the redrawn area bounded by the worker count.
type progressSession struct {
	pb       *mpb.Progress
	totalBar *mpb.Bar // pinned aggregate bar for multi-file batches
}

func progressResultLine(warp warpFile, marker string, status string, terminalWidth int) string {
	line := fmt.Sprintf("%s %s %s", marker, progressDisplayName(warp), status)
	maxWidth := terminalWidth - 1
	if maxWidth < 1 {
		maxWidth = 1
	}
	return trimDisplayWidth(line, maxWidth) + "\n"
}

// printResult writes an immutable result line above the live bars. mpb only
// moves the cursor over live rows, so these lines stay in scrollback without
// being redrawn on every refresh.
func (s *progressSession) printResult(warp warpFile, marker string, status string) {
	if s == nil || s.pb == nil {
		return
	}
	_, _ = s.pb.Write([]byte(progressResultLine(warp, marker, status, stdoutTerminalWidth())))
}

// addTotalBar creates the aggregate progress bar pinned above every live
// per-file bar. alreadyComplete seeds the bar so a resumed batch opens at the
// right count instead of zero.
func (s *progressSession) addTotalBar(totalFiles int, alreadyComplete int) {
	if s == nil {
		return
	}
	s.totalBar = s.pb.AddBar(int64(totalFiles),
		mpb.BarPriority(math.MinInt32),
		mpb.PrependDecorators(
			decor.Name("📦 总进度 ", decor.WCSyncSpace),
			decor.Any(func(st decor.Statistics) string {
				return fmt.Sprintf("%d / %d 个", st.Current, st.Total)
			}, decor.WCSyncSpace),
			decor.Percentage(decor.WCSyncSpace),
		),
		mpb.AppendDecorators(
			decor.Name("ETA ", decor.WCSyncSpace),
			decor.EwmaETA(decor.ET_STYLE_GO, 30, decor.WCSyncSpace),
		),
	)
	if alreadyComplete > 0 {
		s.totalBar.SetCurrent(int64(alreadyComplete))
	}
}

// tickTotal advances the aggregate bar by one finished file. Nil-safe so the
// no-progress path needs no guarding at the call sites.
func (s *progressSession) tickTotal() {
	if s != nil && s.totalBar != nil {
		s.totalBar.IncrInt64(1)
	}
}

func resolveDownloadTarget(p downloadTargetResolver, arg string) (api.FileStat, error) {
	if target := strings.TrimSpace(arg); target == "" {
		if parentId != "" {
			return api.FileStat{
				Kind: api.FileKindFolder,
				ID:   parentId,
				Name: filepath.Base(filepath.Clean(folder)),
			}, nil
		}
		remotePath := remoteTargetPath("")
		if remotePath == string(filepath.Separator) {
			id, err := p.GetPathFolderId(folder)
			if err != nil {
				return api.FileStat{}, err
			}
			return api.FileStat{
				Kind: api.FileKindFolder,
				ID:   id,
				Name: "",
			}, nil
		}
		return p.GetFileByPath(remotePath)
	}

	if parentId != "" && !filepath.IsAbs(arg) && !strings.Contains(arg, string(filepath.Separator)) {
		return p.GetFileStat(parentId, arg)
	}

	return p.GetFileByPath(remoteTargetPath(arg))
}

func remoteTargetPath(arg string) string {
	base := strings.TrimSpace(folder)
	target := strings.TrimSpace(arg)
	if target == "" {
		target = "."
	}
	if filepath.IsAbs(target) {
		return filepath.Clean(target)
	}
	return filepath.Clean(filepath.Join(string(filepath.Separator), base, target))
}

func localOutputRoot(name string) string {
	if strings.TrimSpace(name) == "" || name == string(filepath.Separator) || name == "." {
		return output
	}
	return filepath.Join(output, name)
}

func mustGetFile(p *api.PikPak, stat api.FileStat) *api.File {
	file, err := p.GetFile(stat.ID)
	if err != nil {
		fmt.Println("Get file failed")
		logx.Error(err)
		return &api.File{FileStat: stat}
	}
	return &file
}

func progressDisplayName(warp warpFile) string {
	name := warp.f.Name
	if base := filepath.Base(filepath.Clean(warp.output)); base != "." && base != string(filepath.Separator) && base != "" {
		name = filepath.Join(base, name)
	}
	return trimDisplayWidth(name, progressNameMaxWidth)
}

func trimDisplayWidth(value string, max int) string {
	if max <= 0 {
		return ""
	}
	if runewidth.StringWidth(value) <= max {
		return value
	}
	return runewidth.Truncate(value, max, "...")
}

func download(inCh <-chan warpFile, out chan<- struct{}, session *progressSession) {
	for {
		warp, ok := <-inCh
		if !ok {
			break
		}

		path := filepath.Join(warp.output, warp.f.Name)
		exist, err := utils.Exists(path)
		if err != nil {
			// logrus.Errorln("Access", path, "Failed:", err)
			out <- struct{}{}
			continue
		}
		flag := path + inProgressFlagSuffix
		hasFlag, err := utils.Exists(flag)
		if err != nil {
			// logrus.Errorln("Access", flag, "Failed:", err)
			out <- struct{}{}
			continue
		}
		if exist && !hasFlag {
			// logrus.Infoln("Skip downloaded file", warp.f.Name)
			out <- struct{}{}
			continue
		}
		err = utils.TouchFile(flag)
		if err != nil {
			// logrus.Errorln("Create flag file", flag, "Failed:", err)
			out <- struct{}{}
			continue
		}

		siz, err := strconv.ParseInt(warp.f.Size, 10, 64)
		if err != nil {
			// logrus.Errorln("Parse File size", warp.f.Size, "Failed:", err)
			out <- struct{}{}
			continue
		}

		var bar *mpb.Bar

		if session != nil {
			bar = session.pb.AddBar(siz,
				// Result lines are printed once through progressSession, so the
				// completed bar must leave the dynamically redrawn area.
				mpb.BarRemoveOnComplete(),
				mpb.PrependDecorators(
					decor.Name("↓ "),
					decor.Name(progressDisplayName(warp), decor.WC{W: progressNameMaxWidth + 2, C: decor.DSyncWidth}),
					decor.CountersKibiByte("% .1f / % .1f", decor.WCSyncSpace),
					decor.Percentage(decor.WCSyncSpace),
				),
				mpb.AppendDecorators(
					decor.Name(" | ", decor.WCSyncSpace),
					decor.Name("ETA ", decor.WCSyncSpace),
					decor.EwmaETA(decor.ET_STYLE_GO, 30),
					decor.Name(" | ", decor.WCSyncSpace),
					decor.Name("SPD ", decor.WCSyncSpace),
					decor.EwmaSpeed(decor.SizeB1024(0), "% .2f", 60),
				),
			)
		}

		// start downloading
		err = warp.f.Download(path, bar)
		// if hasn't error then remove flag file
		if err == nil {
			if session == nil {
				fmt.Println("Download", warp.f.Name, "Success")
			}
			os.Remove(flag)
			if bar != nil {
				session.printResult(warp, "✓", "已完成")
				bar.SetTotal(siz, true)
			}
			atomic.AddInt64(&downloadedOkCount, 1)
		} else {
			if session == nil {
				fmt.Println("Download failed:", warp.f.Name)
				logx.Error(err)
			} else {
				session.printResult(warp, "✗", "下载失败")
			}
			if bar != nil {
				bar.Abort(true)
			}
			atomic.AddInt64(&downloadedFailCount, 1)
		}
		out <- struct{}{}
	}
}
