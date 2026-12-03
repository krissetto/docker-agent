package dialog

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/service/tuistate"
)

func TestWorkingDirPickerRootHasNoParentDirEntry(t *testing.T) {
	t.Parallel()

	// Get the root of the current working directory
	cwd, err := os.Getwd()
	require.NoError(t, err)
	root := filepath.VolumeName(cwd) + string(filepath.Separator)

	d := NewWorkingDirPickerDialog(t.Context(), nil, nil, nil, root).(*workingDirPickerDialog)

	// Ensure there's no ".." entry in the browse entries
	for _, e := range d.browseEntries {
		if e.name == ".." {
			t.Errorf("root directory should not have a parent dir entry, but got '..'")
		}
	}
}

func TestWorkingDirPickerEmptyInitialDirUsesGetwd(t *testing.T) {
	t.Parallel()

	// Pass an empty string for the initial directory.
	// NewWorkingDirPickerDialog must not call os.Getwd() synchronously;
	// it resolves the fallback asynchronously in Init().
	d := NewWorkingDirPickerDialog(t.Context(), nil, nil, nil, "").(*workingDirPickerDialog)
	require.Empty(t, d.currentDir, "constructor must not call os.Getwd() synchronously")

	runBatchCmds(t, d, d.Init())

	cwd, err := os.Getwd()
	require.NoError(t, err)

	require.Equal(t, cwd, d.currentDir, "empty initial directory should fall back to current working directory asynchronously")
}

func TestWorkingDirectorySelectedSectionUsesColorOnly(t *testing.T) {
	d := &workingDirPickerDialog{}
	for _, section := range dirPickerSectionOrder {
		d.section = section
		view := d.renderTabs(100)
		assertToolActionsNotUnderlined(t, view)
		require.Contains(t, view, "Browse")
		require.Contains(t, view, "Recent")
		require.Contains(t, view, "Pinned")
		require.Equal(t, section, d.section, "render preserves the selected section")
	}
}

func TestWorkingDirectorySharedHeaderSpacingAndTabHitGeometry(t *testing.T) {
	root := t.TempDir()
	d := NewWorkingDirPickerDialog(t.Context(), []string{root + "/recent"}, []string{root + "/pinned"}, nil, root).(*workingDirPickerDialog)
	for _, size := range [][2]int{{120, 40}, {40, 12}, {24, 6}, {8, 3}, {1, 1}, {120, 40}} {
		for _, section := range dirPickerSectionOrder {
			d.setSection(section)
			d.SetSize(size[0], size[1])
			view := d.View()
			row, col := d.Position()
			require.LessOrEqual(t, lipgloss.Width(view), size[0])
			require.LessOrEqual(t, lipgloss.Height(view), size[1])
			tabY, visible := d.headerRow(2)
			if !visible {
				for y := row; y < row+lipgloss.Height(view); y++ {
					require.Equal(t, -1, d.tabClickTarget(d.bodyX, y))
				}
				continue
			}
			lines := strings.Split(ansi.Strip(view), "\n")
			require.Contains(t, lines[tabY-row], "Browse")
			if size[1] >= 12 {
				titleY, titleVisible := d.headerRow(0)
				require.True(t, titleVisible)
				require.Equal(t, titleY+3, tabY, "title gap and divider precede tabs")
				require.Empty(t, strings.Trim(strings.TrimSpace(lines[titleY-row+1]), "│ "))
			}
			for _, region := range d.tabRegions {
				x := d.bodyX + region.xStart
				if x >= d.bodyX+d.bodyWidth-d.bodyScroll.ReservedCols() {
					continue
				}
				require.Equal(t, int(region.section), d.tabClickTarget(x, tabY))
				require.Equal(t, -1, d.tabClickTarget(x, tabY-1))
				require.Equal(t, -1, d.tabClickTarget(x, tabY+1))
			}
			require.Equal(t, -1, d.tabClickTarget(col, tabY), "border is not a tab")
			require.Equal(t, -1, d.tabClickTarget(col+lipgloss.Width(view), tabY))
		}
	}
}

func runBatchCmds(t *testing.T, d *workingDirPickerDialog, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		return
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, sub := range batch {
			runBatchCmds(t, d, sub)
		}
		return
	}
	if msg != nil {
		d.Update(msg)
	}
}

func TestWorkingDirPickerAsyncOpenAndLoad(t *testing.T) {
	t.Parallel()

	repo := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("ignored_dir/\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "visible_dir"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "ignored_dir"), 0o755))

	d := NewWorkingDirPickerDialog(t.Context(), nil, nil, nil, repo).(*workingDirPickerDialog)
	// Constructor must not synchronously load subdirectories.
	require.True(t, d.browseLoading)
	for _, e := range d.browseEntries {
		require.NotEqual(t, entryDir, e.kind, "constructor must not synchronously read subdirectories")
	}

	initCmd := d.Init()
	require.NotNil(t, initCmd)
	runBatchCmds(t, d, initCmd)

	require.False(t, d.browseLoading)
	var names []string
	for _, e := range d.browseEntries {
		if e.kind == entryDir {
			names = append(names, e.name)
		}
	}
	require.Equal(t, []string{"visible_dir/"}, names)
}

func TestWorkingDirPickerAsyncNavigationStaleLoadGuard(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	dirA := filepath.Join(root, "dirA")
	dirB := filepath.Join(root, "dirB")
	require.NoError(t, os.MkdirAll(dirA, 0o755))
	require.NoError(t, os.MkdirAll(dirB, 0o755))

	d := NewWorkingDirPickerDialog(t.Context(), nil, nil, nil, root).(*workingDirPickerDialog)

	var ctxA context.Context
	d.loadBrowseDir = func(ctx context.Context, dir string) ([]dirEntry, error) {
		if dir == dirA {
			ctxA = ctx
			return []dirEntry{{name: "fromA/", path: filepath.Join(dirA, "fromA"), kind: entryDir}}, nil
		}
		return []dirEntry{{name: "fromB/", path: filepath.Join(dirB, "fromB"), kind: entryDir}}, nil
	}

	// Navigate to dirA and capture its command without delivering the result yet.
	d.currentDir = dirA
	d.resetBrowseEntriesForDir(dirA)
	cmdA := d.startBrowseLoadCmd(dirA)
	staleMsgA := cmdA()
	require.NotNil(t, ctxA)
	require.NoError(t, ctxA.Err())

	// Navigate to dirB: dirA context must be canceled.
	d.currentDir = dirB
	d.resetBrowseEntriesForDir(dirB)
	cmdB := d.startBrowseLoadCmd(dirB)
	require.ErrorIs(t, ctxA.Err(), context.Canceled)

	// Deliver dirB result first, then stale dirA result.
	d.Update(cmdB())
	d.Update(staleMsgA)

	require.Equal(t, dirB, d.currentDir)
	var names []string
	for _, e := range d.browseEntries {
		if e.kind == entryDir {
			names = append(names, e.name)
		}
	}
	require.Equal(t, []string{"fromB/"}, names)
}

func TestWorkingDirPickerAsyncStoreLoadAndToggleFavorite(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	store, err := tuistate.New(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	root := t.TempDir()
	recentDir := filepath.Join(t.TempDir(), "recent")
	favDir := filepath.Join(t.TempDir(), "fav")
	require.NoError(t, store.AddTab(t.Context(), "sess-1", recentDir))
	_, err = store.ToggleFavoriteDir(t.Context(), favDir)
	require.NoError(t, err)

	d := NewWorkingDirPickerDialog(t.Context(), nil, nil, store, root).(*workingDirPickerDialog)
	// Constructor must not synchronously query SQLite.
	require.Empty(t, d.pinnedEntries)
	require.Empty(t, d.recentEntries)

	runBatchCmds(t, d, d.Init())
	require.Len(t, d.pinnedEntries, 1)
	require.Equal(t, favDir, d.pinnedEntries[0].path)
	require.Len(t, d.recentEntries, 1)
	require.Equal(t, recentDir, d.recentEntries[0].path)

	// Toggle favorite on current dir via ctrl+p: must return async cmd and not mutate synchronously.
	d.browseSelected = 0
	_, cmd := d.Update(tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl})
	require.NotNil(t, cmd)
	require.False(t, d.favoriteSet[root], "favoriteSet must not be mutated before async store toggle completes")

	msg := cmd()
	d.Update(msg)
	require.True(t, d.favoriteSet[root])

	favs, err := store.GetFavoriteDirs(t.Context())
	require.NoError(t, err)
	require.Contains(t, favs, root)
}

func TestWorkingDirPickerCleanupCancelsInFlightBrowse(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	d := NewWorkingDirPickerDialog(t.Context(), nil, nil, nil, root).(*workingDirPickerDialog)

	var loadCtx context.Context
	d.loadBrowseDir = func(ctx context.Context, _ string) ([]dirEntry, error) {
		loadCtx = ctx
		return nil, nil
	}

	cmd := d.startBrowseLoadCmd(root)
	_ = cmd()
	require.NotNil(t, loadCtx)
	require.NoError(t, loadCtx.Err())

	d.Cleanup()
	require.ErrorIs(t, loadCtx.Err(), context.Canceled)
}
