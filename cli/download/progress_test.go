package download

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/52funny/pikpakcli/internal/api"
	"github.com/mattn/go-runewidth"
	"github.com/stretchr/testify/require"
)

func TestTrimDisplayWidth(t *testing.T) {
	require.Empty(t, trimDisplayWidth("abcdef", 0))
	require.Equal(t, "abcdef", trimDisplayWidth("abcdef", 6))
	require.Equal(t, "你好世...", trimDisplayWidth("你好世界欢迎你", 9))

	got := trimDisplayWidth("🔥Hot Collab🔥", 8)
	require.LessOrEqual(t, runewidth.StringWidth(got), 8)
}

func TestShouldDisplayProgressOnlyForInteractiveTerminal(t *testing.T) {
	originalProgress := progress
	originalStdoutIsTerminal := stdoutIsTerminal
	t.Cleanup(func() {
		progress = originalProgress
		stdoutIsTerminal = originalStdoutIsTerminal
	})

	progress = true
	stdoutIsTerminal = func() bool { return false }
	require.False(t, shouldDisplayProgress())

	stdoutIsTerminal = func() bool { return true }
	require.True(t, shouldDisplayProgress())

	progress = false
	require.False(t, shouldDisplayProgress())
}

func TestProgressDisplayNameIncludesParentDir(t *testing.T) {
	warp := warpFile{
		f:      &api.File{FileStat: api.FileStat{Name: "Peppa.mp4"}},
		output: filepath.Join("Film", "Kids"),
	}

	require.Equal(t, "Kids/Peppa.mp4", progressDisplayName(warp))
}

func TestProgressResultLineFitsTerminalWidth(t *testing.T) {
	warp := warpFile{
		f:      &api.File{FileStat: api.FileStat{Name: "一个很长的中文文件名.mp4"}},
		output: filepath.Join("Film", "Kids"),
	}

	line := progressResultLine(warp, "✓", "已完成", 24)
	require.Equal(t, "\n", line[len(line)-1:])
	require.LessOrEqual(t, runewidth.StringWidth(line[:len(line)-1]), 23)
}

func TestClassifyLocalFile(t *testing.T) {
	dir := t.TempDir()

	missingPath := filepath.Join(dir, "missing.mp4")
	require.Equal(t, localMissing, classifyLocalFile(missingPath))

	completePath := filepath.Join(dir, "done.mp4")
	require.NoError(t, os.WriteFile(completePath, []byte("x"), 0o644))
	require.Equal(t, localComplete, classifyLocalFile(completePath))

	inProgressPath := filepath.Join(dir, "partial.mp4")
	require.NoError(t, os.WriteFile(inProgressPath, []byte("x"), 0o644))
	require.NoError(t, os.WriteFile(inProgressPath+inProgressFlagSuffix, nil, 0o644))
	require.Equal(t, localInProgress, classifyLocalFile(inProgressPath))
}

func TestPartitionStatsDropsCompleteAndKeepsPending(t *testing.T) {
	dir := t.TempDir()
	// complete: file present, no flag
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.mp4"), []byte("x"), 0o644))
	// in-progress: file present + flag
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.mp4"), []byte("x"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.mp4"+inProgressFlagSuffix), nil, 0o644))
	// missing: nothing on disk

	stats := []warpStat{
		{s: api.FileStat{Name: "a.mp4"}, output: dir},
		{s: api.FileStat{Name: "b.mp4"}, output: dir},
		{s: api.FileStat{Name: "c.mp4"}, output: dir},
	}

	completed, inProgress, missing, pending := partitionStats(stats)
	require.Equal(t, 1, completed)
	require.Equal(t, 1, inProgress)
	require.Equal(t, 1, missing)
	require.Len(t, pending, 2) // b (in-progress) + c (missing); a is dropped

	for _, p := range pending {
		require.NotEqual(t, "a.mp4", p.s.Name)
	}
}

func TestProgressSessionMethodsAreNilSafe(t *testing.T) {
	var session *progressSession
	require.NotPanics(t, func() { session.tickTotal() })
	require.NotPanics(t, func() { session.addTotalBar(5, 2) })
}
