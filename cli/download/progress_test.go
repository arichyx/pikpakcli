package download

import (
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
