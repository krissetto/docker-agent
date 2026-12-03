package dialog

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/fsx"
	"github.com/docker/docker-agent/pkg/tui/components/scrollview"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service/tuistate"
	"github.com/docker/docker-agent/pkg/tui/styles"
	"github.com/docker/docker-agent/pkg/tui/widgets/cursor"
	"github.com/docker/docker-agent/pkg/tui/widgets/key"
	"github.com/docker/docker-agent/pkg/tui/widgets/textinput"
)

// dirSection identifies which section of the picker is active.
type dirSection int

const (
	sectionBrowse dirSection = iota
	sectionRecent
	sectionPinned
)

// dirEntryKind distinguishes the different types of entries in the picker.
type dirEntryKind int

const (
	entryPinnedDir dirEntryKind = iota
	entryRecentDir
	entryUseThisDir
	entryParentDir
	entryDir
)

type dirEntry struct {
	name string
	path string
	kind dirEntryKind
}

type workingDirBrowseLoadedMsg struct {
	gen     uint64
	dir     string
	entries []dirEntry
	err     error
}

type workingDirStoreLoadedMsg struct {
	gen          uint64
	recentDirs   []string
	favoriteDirs []string
}

type workingDirFavoriteToggledMsg struct {
	path  string
	isFav bool
	err   error
}

// truncatePath shortens a path to fit within maxLen, prefixing with "…" when truncated.
func truncatePath(path string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	if lipgloss.Width(path) <= maxLen {
		return path
	}
	if maxLen == 1 {
		return "…"
	}
	runes := []rune(path)
	for len(runes) > 0 && lipgloss.Width(string(runes)) > maxLen-1 {
		runes = runes[1:]
	}
	return "…" + string(runes)
}

const (
	// Dialog sizing
	dirPickerWidthPercent  = 80
	dirPickerMinWidth      = 50
	dirPickerMaxWidth      = 120
	dirPickerHeightPercent = 70
	dirPickerMaxHeight     = 150

	// Dialog chrome dimensions (from styles.DialogStyle: Border + Padding(1,2))
	dirPickerBorderWidth    = 1 // lipgloss.RoundedBorder() is 1 cell per side
	dirPickerHorizPadding   = 2 // DialogStyle Padding(1, 2) horizontal
	dirPickerVertPadding    = 1 // DialogStyle Padding(1, 2) vertical
	dirPickerHorizChrome    = (dirPickerBorderWidth + dirPickerHorizPadding) * 2
	dirPickerContentOffsetY = dirPickerBorderWidth + dirPickerVertPadding

	// Content rows above the list (pinned/recent sections):
	// title(1) + titleGap(1) + tabs(1) + space(1) = 4
	dirPickerHeaderRows = 4

	// Additional content row for browse section: filter input.
	dirPickerBrowseFilterRows = 1

	// Content rows below the list: space(1) + helpKeys(1) = 2
	dirPickerFooterRows = 2

	// Total vertical overhead = chrome + header + footer + section-specific rows
	dirPickerOverheadSimple = dirPickerContentOffsetY*2 + dirPickerHeaderRows + dirPickerFooterRows
	dirPickerOverheadBrowse = dirPickerOverheadSimple + dirPickerBrowseFilterRows

	// Y offset from dialog top to the list area
	dirPickerListStartSimple = dirPickerContentOffsetY + dirPickerHeaderRows
	dirPickerListStartBrowse = dirPickerListStartSimple + dirPickerBrowseFilterRows

	dirPickerMaxRecentDirs = 5

	// Entry rendering
	dirPickerStarPrefixWidth   = 2 // "★ " or "☆ " — star + space
	dirPickerIndentPrefixWidth = 2 // "  " — two-space indent for non-starred entries
	dirPickerFolderIconWidth   = 3 // "📁 " — emoji + space (occupies 2 cells + 1 space, but measured as 3)
	dirPickerTabGap            = 4 // spaces between tab labels

	dirPickerFilterCharLimit = 256
)

// tabRegion stores the X range of a rendered tab for mouse hit-testing.
type tabRegion struct {
	xStart, xEnd int
	section      dirSection
}

type workingDirPickerDialog struct {
	BaseDialog

	ctx func() context.Context

	textInput textinput.Model
	section   dirSection

	// Pinned section state
	pinnedEntries  []dirEntry
	pinnedSelected int
	pinnedScroll   *scrollview.Model

	// Recent section state
	recentEntries  []dirEntry
	recentSelected int
	recentScroll   *scrollview.Model

	// Browse section state
	currentDir     string
	browseEntries  []dirEntry
	browseFiltered []dirEntry
	browseSelected int
	browseScroll   *scrollview.Model
	browseErr      error
	browseGen      uint64
	browseCancel   context.CancelFunc
	browseLoading  bool
	loadBrowseDir  func(ctx context.Context, dir string) ([]dirEntry, error)

	// Shared state
	recentDirs   []string
	favoriteDirs []string
	favoriteSet  map[string]bool
	tuiStore     *tuistate.Store
	storeGen     uint64
	keyMap       pickerKeyMap

	// Tab click regions (recomputed each render)
	tabRegions []tabRegion

	// Double-click detection
	lastClickTime  time.Time
	lastClickIndex int
}

// NewWorkingDirPickerDialog creates a new working directory picker dialog.
// recentDirs provides a list of recently used directories to show.
// favoriteDirs provides a list of pinned directories to show.
// store is used for persisting favorite directory changes (may be nil).
// sessionWorkingDir is the working directory of the active session; when non-empty
// it is used as the initial browse directory instead of the process working directory.
func NewWorkingDirPickerDialog(ctx context.Context, recentDirs, favoriteDirs []string, store *tuistate.Store, sessionWorkingDir string) Dialog {
	ti := textinput.New()
	ti.Placeholder = "Type to filter directories…"
	ti.Focus()
	ti.CharLimit = dirPickerFilterCharLimit
	ti.SetWidth(dirPickerMinWidth)

	cwd := sessionWorkingDir

	favSet := make(map[string]bool, len(favoriteDirs))
	for _, d := range favoriteDirs {
		favSet[d] = true
	}

	// Remove favorites, current dir, and empty paths from recent dirs
	var filteredRecent []string
	for _, d := range recentDirs {
		if d != "" && !favSet[d] && d != cwd {
			filteredRecent = append(filteredRecent, d)
		}
	}

	base := BaseDialog{}
	pinnedScrollView := base.newScrollview(scrollview.WithReserveScrollbarSpace(true))
	recentScrollView := base.newScrollview(scrollview.WithReserveScrollbarSpace(true))
	browseScrollView := base.newScrollview(scrollview.WithReserveScrollbarSpace(true))
	d := &workingDirPickerDialog{
		BaseDialog:    base,
		ctx:           func() context.Context { return context.WithoutCancel(ctx) },
		textInput:     ti,
		section:       sectionBrowse,
		currentDir:    cwd,
		loadBrowseDir: readBrowseSubdirs,
		recentDirs:    filteredRecent,
		favoriteDirs:  favoriteDirs,
		favoriteSet:   favSet,
		tuiStore:      store,
		keyMap:        defaultPickerKeyMap(),
		pinnedScroll:  pinnedScrollView,
		recentScroll:  recentScrollView,
		browseScroll:  browseScrollView,
	}

	d.bodyScroll = d.activeScrollview()
	d.rebuildPinnedEntries()
	d.rebuildRecentEntries()
	d.resetBrowseEntriesForDir(cwd)

	return d
}

func (d *workingDirPickerDialog) rebuildPinnedEntries() {
	d.pinnedEntries = nil

	for _, dir := range d.favoriteDirs {
		if dir == "" {
			continue
		}
		d.pinnedEntries = append(d.pinnedEntries, dirEntry{name: dir, path: dir, kind: entryPinnedDir})
	}

	if d.pinnedSelected >= len(d.pinnedEntries) {
		d.pinnedSelected = max(0, len(d.pinnedEntries)-1)
	}
}

func (d *workingDirPickerDialog) rebuildRecentEntries() {
	d.recentEntries = nil

	for i, dir := range d.recentDirs {
		if i >= dirPickerMaxRecentDirs {
			break
		}
		if dir == "" || dir == d.currentDir {
			continue
		}
		d.recentEntries = append(d.recentEntries, dirEntry{name: dir, path: dir, kind: entryRecentDir})
	}

	slices.SortFunc(d.recentEntries, func(a, b dirEntry) int {
		return strings.Compare(a.path, b.path)
	})

	if d.recentSelected >= len(d.recentEntries) {
		d.recentSelected = max(0, len(d.recentEntries)-1)
	}
}

func (d *workingDirPickerDialog) baseBrowseEntries(dir string) []dirEntry {
	if dir == "" {
		return nil
	}
	entries := []dirEntry{{
		name: dir,
		path: dir,
		kind: entryUseThisDir,
	}}
	if filepath.Dir(dir) != dir {
		entries = append(entries, dirEntry{
			name: "..",
			path: filepath.Dir(dir),
			kind: entryParentDir,
		})
	}
	return entries
}

func (d *workingDirPickerDialog) resetBrowseEntriesForDir(dir string) {
	d.browseEntries = d.baseBrowseEntries(dir)
	d.browseFiltered = d.browseEntries
	d.browseSelected = 0
	d.browseErr = nil
	d.browseLoading = true
	d.browseScroll.SetScrollOffset(0)
}

func (d *workingDirPickerDialog) startBrowseLoadCmd(dir string) tea.Cmd {
	if d.browseCancel != nil {
		d.browseCancel()
		d.browseCancel = nil
	}
	d.browseGen++
	gen := d.browseGen
	loadCtx, cancel := context.WithCancel(d.ctx())
	d.browseCancel = cancel
	loader := d.loadBrowseDir
	if loader == nil {
		loader = readBrowseSubdirs
	}

	return func() tea.Msg {
		if err := loadCtx.Err(); err != nil {
			return workingDirBrowseLoadedMsg{gen: gen, dir: dir, err: err}
		}
		resolvedDir := dir
		if resolvedDir == "" {
			var err error
			resolvedDir, err = os.Getwd()
			if err != nil {
				resolvedDir = "."
			}
		}
		entries, err := loader(loadCtx, resolvedDir)
		return workingDirBrowseLoadedMsg{gen: gen, dir: resolvedDir, entries: entries, err: err}
	}
}

func readBrowseSubdirs(ctx context.Context, dir string) ([]dirEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var shouldIgnore func(string, bool) bool
	if vcsMatcher, err := fsx.NewShallowVCSMatcher(dir); err == nil && vcsMatcher != nil {
		shouldIgnore = vcsMatcher.ShouldIgnoreEntry
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	entries := make([]dirEntry, 0, len(dirEntries))
	for _, entry := range dirEntries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if !entry.IsDir() {
			continue
		}
		fullPath := filepath.Join(dir, entry.Name())
		if shouldIgnore != nil && shouldIgnore(fullPath, true) {
			continue
		}
		entries = append(entries, dirEntry{
			name: entry.Name() + "/",
			path: fullPath,
			kind: entryDir,
		})
	}
	return entries, nil
}

func (d *workingDirPickerDialog) loadStoreDirsCmd() tea.Cmd {
	if d.tuiStore == nil {
		return nil
	}
	store := d.tuiStore
	ctx := d.ctx()
	gen := d.storeGen
	return func() tea.Msg {
		recentDirs, _ := store.GetRecentDirs(ctx, 10)
		favoriteDirs, _ := store.GetFavoriteDirs(ctx)
		return workingDirStoreLoadedMsg{
			gen:          gen,
			recentDirs:   recentDirs,
			favoriteDirs: favoriteDirs,
		}
	}
}

func (d *workingDirPickerDialog) Init() tea.Cmd {
	cmds := []tea.Cmd{d.startBrowseLoadCmd(d.currentDir)}
	if cmd := d.loadStoreDirsCmd(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	return tea.Batch(cmds...)
}

func (d *workingDirPickerDialog) Cleanup() {
	if d.browseCancel != nil {
		d.browseCancel()
		d.browseCancel = nil
	}
}

func (d *workingDirPickerDialog) Update(msg tea.Msg) (layout.Model, tea.Cmd) {
	if click, ok := msg.(tea.MouseClickMsg); ok && click.Button == tea.MouseLeft {
		d.BlurActions()
	}
	if preparesDialogBody(msg) {
		defer d.renderBody(true)
	}
	activeScroll := d.activeScrollview()
	if k, ok := msg.(tea.KeyPressMsg); ok {
		boundary := k.Code == tea.KeyTab && ((k.Mod&tea.ModShift == 0 && d.section == sectionPinned) || (k.Mod&tea.ModShift != 0 && d.section == sectionBrowse))
		if d.ActionsFocused() || boundary {
			if action, handled := d.HandleActionKey(k); handled {
				if action.Code == 0 {
					return d, nil
				}
				msg = action
			}
		}
	}

	if handled, cmd := activeScroll.Update(msg); handled {
		return d, cmd
	}

	switch msg := msg.(type) {
	case workingDirBrowseLoadedMsg:
		if msg.gen != d.browseGen || (d.currentDir != "" && msg.dir != d.currentDir) {
			return d, nil
		}
		if d.currentDir == "" {
			d.currentDir = msg.dir
			d.recentDirs = removeFromSlice(d.recentDirs, d.currentDir)
			d.rebuildRecentEntries()
		}
		d.browseLoading = false
		if msg.err != nil {
			if !errors.Is(msg.err, context.Canceled) {
				d.browseErr = msg.err
			}
			d.renderBody(true)
			return d, nil
		}
		d.browseErr = nil
		d.browseEntries = append(d.baseBrowseEntries(d.currentDir), msg.entries...)
		d.filterBrowseEntries()
		d.renderBody(true)
		return d, nil

	case workingDirStoreLoadedMsg:
		if msg.gen != d.storeGen {
			return d, nil
		}
		d.applyStoreDirs(msg.recentDirs, msg.favoriteDirs)
		d.renderBody(true)
		return d, nil

	case workingDirFavoriteToggledMsg:
		if msg.err != nil {
			return d, nil
		}
		d.applyFavoriteToggle(msg.path, msg.isFav)
		d.renderBody(true)
		return d, nil

	case tea.WindowSizeMsg:
		cmd := d.SetSize(msg.Width, msg.Height)
		return d, cmd

	case tea.PasteMsg:
		if d.section == sectionBrowse {
			var cmd tea.Cmd
			d.textInput, cmd = d.textInput.Update(msg)
			d.filterBrowseEntries()
			return d, cmd
		}
		return d, nil

	case tea.MouseClickMsg:
		return d.handleMouseClick(msg)

	case tea.KeyPressMsg:
		if cmd := HandleQuit(msg); cmd != nil {
			return d, cmd
		}

		switch {
		case key.Matches(msg, d.keyMap.Escape):
			return d, core.CmdHandler(CloseDialogMsg{})

		case key.Matches(msg, key.NewBinding(key.WithKeys("tab"))):
			d.cycleSectionForward()
			return d, nil

		case key.Matches(msg, key.NewBinding(key.WithKeys("shift+tab"))):
			d.cycleSectionBackward()
			return d, nil

		case key.Matches(msg, d.keyMap.Up):
			d.moveUp()
			return d, nil

		case key.Matches(msg, d.keyMap.Down):
			d.moveDown()
			return d, nil

		case key.Matches(msg, key.NewBinding(key.WithKeys("pgup"))):
			for range d.pageSize() {
				d.moveUp()
			}
			return d, nil

		case key.Matches(msg, key.NewBinding(key.WithKeys("pgdown"))):
			for range d.pageSize() {
				d.moveDown()
			}
			return d, nil

		case key.Matches(msg, d.keyMap.Enter):
			cmd := d.handleSelection()
			return d, cmd

		case key.Matches(msg, key.NewBinding(key.WithKeys("ctrl+p"))):
			if d.pinHelpLabel() != "" {
				return d, d.toggleFavorite()
			}
			return d, nil

		default:
			if d.section == sectionBrowse {
				var cmd tea.Cmd
				d.textInput, cmd = d.textInput.Update(msg)
				d.filterBrowseEntries()
				return d, cmd
			}
			return d, nil
		}
	}

	return d, nil
}

func (d *workingDirPickerDialog) activeScrollview() *scrollview.Model {
	return d.activeSection().scroll
}

// dirSectionState bundles the entries, selection, and scrollview of one
// section of the working-directory picker. activeSection returns a snapshot
// referencing the active section's state so navigation helpers don't have
// to repeat a switch on d.section.
type dirSectionState struct {
	entries  []dirEntry
	selected *int
	scroll   *scrollview.Model
}

func (d *workingDirPickerDialog) activeSection() dirSectionState {
	switch d.section {
	case sectionPinned:
		return dirSectionState{d.pinnedEntries, &d.pinnedSelected, d.pinnedScroll}
	case sectionRecent:
		return dirSectionState{d.recentEntries, &d.recentSelected, d.recentScroll}
	default:
		return dirSectionState{d.browseFiltered, &d.browseSelected, d.browseScroll}
	}
}

// dirPickerSectionOrder is the cycle order used by tab and shift-tab.
var dirPickerSectionOrder = []dirSection{sectionBrowse, sectionRecent, sectionPinned}

func (d *workingDirPickerDialog) cycleSectionForward()  { d.cycleSection(+1) }
func (d *workingDirPickerDialog) cycleSectionBackward() { d.cycleSection(-1) }

func (d *workingDirPickerDialog) cycleSection(delta int) {
	n := len(dirPickerSectionOrder)
	if i := slices.Index(dirPickerSectionOrder, d.section); i >= 0 {
		d.section = dirPickerSectionOrder[(i+delta+n)%n]
	}
	d.updateSectionFocus()
}

func (d *workingDirPickerDialog) updateSectionFocus() {
	if d.section == sectionBrowse {
		d.textInput.Focus()
	} else {
		d.textInput.Blur()
	}
}

func (d *workingDirPickerDialog) moveUp() {
	s := d.activeSection()
	if *s.selected > 0 {
		*s.selected--
		s.scroll.EnsureLineVisible(*s.selected)
	}
}

func (d *workingDirPickerDialog) moveDown() {
	s := d.activeSection()
	if *s.selected < len(s.entries)-1 {
		*s.selected++
		s.scroll.EnsureLineVisible(*s.selected)
	}
}

func (d *workingDirPickerDialog) handleSelection() tea.Cmd {
	s := d.activeSection()
	if *s.selected < 0 || *s.selected >= len(s.entries) {
		return nil
	}
	entry := s.entries[*s.selected]

	// Browsing into directories doesn't close the dialog.
	if d.section == sectionBrowse {
		switch entry.kind {
		case entryParentDir, entryDir:
			d.currentDir = entry.path
			d.textInput.SetValue("")
			d.resetBrowseEntriesForDir(entry.path)
			return d.startBrowseLoadCmd(entry.path)
		}
	}

	return tea.Sequence(
		core.CmdHandler(CloseDialogMsg{}),
		core.CmdHandler(messages.SpawnSessionMsg{WorkingDir: entry.path}),
	)
}

func (d *workingDirPickerDialog) applyStoreDirs(recentDirs, favoriteDirs []string) {
	favSet := make(map[string]bool, len(favoriteDirs))
	for _, dir := range favoriteDirs {
		favSet[dir] = true
	}

	var filteredRecent []string
	for _, dir := range recentDirs {
		if dir != "" && !favSet[dir] && dir != d.currentDir {
			filteredRecent = append(filteredRecent, dir)
		}
	}

	d.favoriteDirs = favoriteDirs
	d.favoriteSet = favSet
	d.recentDirs = filteredRecent
	d.rebuildPinnedEntries()
	d.rebuildRecentEntries()
}

func (d *workingDirPickerDialog) toggleFavorite() tea.Cmd {
	if d.tuiStore == nil {
		return nil
	}
	togglePath, ok := d.selectedTogglePath()
	if !ok {
		return nil
	}

	d.storeGen++
	store := d.tuiStore
	ctx := d.ctx()
	return func() tea.Msg {
		isFav, err := store.ToggleFavoriteDir(ctx, togglePath)
		return workingDirFavoriteToggledMsg{
			path:  togglePath,
			isFav: isFav,
			err:   err,
		}
	}
}

func (d *workingDirPickerDialog) applyFavoriteToggle(togglePath string, isFav bool) {
	if isFav {
		if !d.favoriteSet[togglePath] {
			d.favoriteSet[togglePath] = true
			d.favoriteDirs = append(d.favoriteDirs, togglePath)
		}
		d.recentDirs = removeFromSlice(d.recentDirs, togglePath)
	} else {
		delete(d.favoriteSet, togglePath)
		d.favoriteDirs = removeFromSlice(d.favoriteDirs, togglePath)
	}

	savedPinnedPath := ""
	if d.pinnedSelected >= 0 && d.pinnedSelected < len(d.pinnedEntries) {
		savedPinnedPath = d.pinnedEntries[d.pinnedSelected].path
	}

	d.rebuildPinnedEntries()
	d.rebuildRecentEntries()

	// Restore pinned selection to same path if possible.
	if savedPinnedPath != "" {
		for i, e := range d.pinnedEntries {
			if e.path == savedPinnedPath {
				d.pinnedSelected = i
				break
			}
		}
	}
}

// selectedTogglePath returns the currently selected entry's path if it can
// be pinned/unpinned (false otherwise).
func (d *workingDirPickerDialog) selectedTogglePath() (string, bool) {
	s := d.activeSection()
	if *s.selected < 0 || *s.selected >= len(s.entries) {
		return "", false
	}
	entry := s.entries[*s.selected]
	if d.section == sectionBrowse && entry.kind == entryParentDir {
		return "", false
	}
	return entry.path, true
}

// removeFromSlice removes all occurrences of val from s.
func removeFromSlice(s []string, val string) []string {
	var result []string
	for _, v := range s {
		if v != val {
			result = append(result, v)
		}
	}
	return result
}

func (d *workingDirPickerDialog) handleMouseClick(msg tea.MouseClickMsg) (layout.Model, tea.Cmd) {
	if msg.Button != tea.MouseLeft {
		return d, nil
	}

	// Check tab clicks
	if clicked := d.tabClickTarget(msg.X, msg.Y); clicked >= 0 {
		d.setSection(dirSection(clicked))
		return d, nil
	}

	entryIdx := d.mouseYToEntryIndex(msg.Y)
	if entryIdx < 0 {
		return d, nil
	}

	// Check if the click lands on the star/pin column
	if d.isStarClick(msg.X, entryIdx) {
		d.setSelected(entryIdx)
		if d.pinHelpLabel() != "" {
			return d, d.toggleFavorite()
		}
		return d, nil
	}

	now := time.Now()
	if entryIdx == d.lastClickIndex && now.Sub(d.lastClickTime) < styles.DoubleClickThreshold {
		d.setSelected(entryIdx)
		d.lastClickTime = time.Time{}
		cmd := d.handleSelection()
		return d, cmd
	}

	d.setSelected(entryIdx)
	d.lastClickTime = now
	d.lastClickIndex = entryIdx

	return d, nil
}

// isStarClick returns true if the click X coordinate falls within the star prefix
// column for the given entry index, and the entry supports pinning.
func (d *workingDirPickerDialog) isStarClick(x, entryIdx int) bool {
	starStartX := d.bodyX
	starEndX := min(starStartX+dirPickerStarPrefixWidth, d.bodyX+max(0, d.bodyWidth-d.bodyScroll.ReservedCols()))

	if x < starStartX || x >= starEndX {
		return false
	}

	switch d.section {
	case sectionPinned:
		return true
	case sectionBrowse:
		if entryIdx >= 0 && entryIdx < len(d.browseFiltered) {
			kind := d.browseFiltered[entryIdx].kind
			return kind == entryUseThisDir || kind == entryDir
		}
	}
	return false
}

func (d *workingDirPickerDialog) setSection(s dirSection) {
	d.section = s
	d.bodyScroll = d.activeScrollview()
	d.updateSectionFocus()
}

// tabClickTarget returns the section index if the click is on a tab, or -1.
func (d *workingDirPickerDialog) tabClickTarget(x, y int) int {
	tabY, visible := d.headerRow(2)
	if !visible || y != tabY {
		return -1
	}

	contentX := x - d.bodyX
	_, _, contentWidth := d.dialogSize()
	if contentX < 0 || contentX >= min(contentWidth, d.bodyWidth-d.bodyScroll.ReservedCols()) {
		return -1
	}

	for _, r := range d.tabRegions {
		if contentX >= r.xStart && contentX < r.xEnd {
			return int(r.section)
		}
	}
	return -1
}

func (d *workingDirPickerDialog) setSelected(idx int) {
	*d.activeSection().selected = idx
}

func (d *workingDirPickerDialog) mouseYToEntryIndex(y int) int {
	dialogRow, _ := d.Position()
	_, maxHeight, _ := d.dialogSize()

	listStartY := dialogRow + d.listStartOffset()
	listEndY := listStartY + maxHeight - d.sectionOverhead()
	if d.bodyScroll != nil {
		listStartY = d.bodyY
		listEndY = listStartY + d.bodyHeight
	}

	if y < listStartY || y >= listEndY {
		return -1
	}

	s := d.activeSection()
	entryIdx := s.scroll.ScrollOffset() + (y - listStartY)
	if entryIdx < 0 || entryIdx >= len(s.entries) {
		return -1
	}
	return entryIdx
}

// listStartOffset is the Y offset (relative to the dialog's top) at which
// the active section's list begins.
func (d *workingDirPickerDialog) listStartOffset() int {
	if d.section == sectionBrowse {
		return dirPickerListStartBrowse
	}
	return dirPickerListStartSimple
}

// sectionOverhead is the total non-list chrome (header + footer + filter row
// for browse) of the active section.
func (d *workingDirPickerDialog) sectionOverhead() int {
	if d.section == sectionBrowse {
		return dirPickerOverheadBrowse
	}
	return dirPickerOverheadSimple
}

func (d *workingDirPickerDialog) filterBrowseEntries() {
	query := strings.ToLower(strings.TrimSpace(d.textInput.Value()))
	if query == "" {
		d.browseFiltered = d.browseEntries
		d.browseSelected = 0
		d.browseScroll.SetScrollOffset(0)
		return
	}

	d.browseFiltered = nil
	for _, entry := range d.browseEntries {
		// Always include current dir and parent
		if entry.kind == entryUseThisDir || entry.kind == entryParentDir {
			d.browseFiltered = append(d.browseFiltered, entry)
			continue
		}
		if strings.Contains(strings.ToLower(entry.name), query) ||
			strings.Contains(strings.ToLower(entry.path), query) {
			d.browseFiltered = append(d.browseFiltered, entry)
		}
	}

	if d.browseSelected >= len(d.browseFiltered) {
		d.browseSelected = 0
	}
	d.browseScroll.SetScrollOffset(0)
}

func (d *workingDirPickerDialog) dialogSize() (dialogWidth, maxHeight, contentWidth int) {
	dialogWidth = d.ComputeDialogWidth(dirPickerWidthPercent, dirPickerMinWidth, dirPickerMaxWidth)
	maxHeight = min(d.Height()*dirPickerHeightPercent/100, dirPickerMaxHeight)
	contentWidth = max(1, dialogWidth-dirPickerHorizChrome-d.pinnedScroll.ReservedCols())
	return dialogWidth, maxHeight, contentWidth
}

func (d *workingDirPickerDialog) View() string { return d.renderBody(false) }

func (d *workingDirPickerDialog) renderBody(prepare bool) string {
	d.SetScrollviewActive(d.pinnedScroll, d.section == sectionPinned)
	d.SetScrollviewActive(d.recentScroll, d.section == sectionRecent)
	d.SetScrollviewActive(d.browseScroll, d.section == sectionBrowse)
	input := d.textInput
	input.SetStyles(styles.DialogInputStyle)
	width, _, inner := d.dialogSize()
	input.SetWidth(inner)
	if prepare {
		d.textInput = input
	}
	header := RenderDialogHeader("Select Working Directory", inner, styles.DialogTitleStyle) + "\n" + d.renderTabs(inner)
	if d.section == sectionBrowse {
		header += "\n" + input.View()
	}
	state := d.activeSection()
	lines := make([]string, 0, len(state.entries))
	for i, entry := range state.entries {
		var line string
		switch d.section {
		case sectionPinned:
			line = d.renderPinnedEntry(entry, i == *state.selected, inner)
		case sectionRecent:
			line = d.renderRecentEntry(entry, i == *state.selected, inner)
		default:
			line = d.renderBrowseEntry(entry, i == *state.selected, inner)
		}
		lines = append(lines, line)
	}
	for i := range lines {
		lines[i] = ansi.Truncate(lines[i], inner, "")
	}
	if len(lines) == 0 {
		lines = []string{"No directories found"}
	}
	actions := actionsForKeys(d.helpKeys()...)
	for i := range actions {
		if actions[i].Key.Code == tea.KeyEnter {
			actions[i].Disabled = *state.selected < 0 || *state.selected >= len(state.entries)
			actions[i].Label = "Use directory"
			if !actions[i].Disabled && d.section == sectionBrowse && state.entries[*state.selected].kind != entryUseThisDir {
				actions[i].Label = "Open directory"
			}
		}
	}
	footer := d.RenderPickerFooter(inner+d.bodyScroll.ReservedCols(), actions...)
	if prepare {
		d.PrepareScrollableBody(styles.DialogStyle, width, header, strings.Join(lines, "\n"), footer)
		return ""
	}
	return d.RenderScrollableBody(styles.DialogStyle, width, header, strings.Join(lines, "\n"), footer)
}

// helpKeys returns the key/label pairs displayed at the bottom of the dialog.
func (d *workingDirPickerDialog) helpKeys() []string {
	keys := []string{"enter", "select"}
	if label := d.pinHelpLabel(); label != "" {
		keys = append(keys, "ctrl+p", label)
	}
	return keys
}

func (d *workingDirPickerDialog) renderTabs(width int) string {
	activeStyle := styles.HighlightWhiteStyle
	inactiveStyle := styles.MutedStyle
	countStyle := styles.MutedStyle
	activeCountStyle := styles.SecondaryStyle

	type tabInfo struct {
		visualWidth int
		rendered    string
		section     dirSection
	}

	renderTab := func(label string, count int, active bool, section dirSection) tabInfo {
		style := inactiveStyle
		cStyle := countStyle
		if active {
			style = activeStyle
			cStyle = activeCountStyle
		}
		s := style.Render(label)
		vw := lipgloss.Width(s)
		if count > 0 {
			countStr := " " + cStyle.Render("("+strconv.Itoa(count)+")")
			s += countStr
			vw += lipgloss.Width(countStr)
		}
		return tabInfo{visualWidth: vw, rendered: s, section: section}
	}

	tabs := []tabInfo{
		renderTab("Browse", 0, d.section == sectionBrowse, sectionBrowse),
		renderTab("Recent", len(d.recentEntries), d.section == sectionRecent, sectionRecent),
		renderTab("Pinned", len(d.pinnedEntries), d.section == sectionPinned, sectionPinned),
	}

	totalWidth := 0
	for i, t := range tabs {
		totalWidth += t.visualWidth
		if i < len(tabs)-1 {
			totalWidth += dirPickerTabGap
		}
	}

	padLeft := max(0, (width-totalWidth)/2)

	d.tabRegions = d.tabRegions[:0]
	xPos := padLeft
	for i, t := range tabs {
		d.tabRegions = append(d.tabRegions, tabRegion{
			xStart:  xPos,
			xEnd:    xPos + t.visualWidth,
			section: t.section,
		})
		xPos += t.visualWidth
		if i < len(tabs)-1 {
			xPos += dirPickerTabGap
		}
	}

	var parts []string
	for i, t := range tabs {
		parts = append(parts, t.rendered)
		if i < len(tabs)-1 {
			parts = append(parts, strings.Repeat(" ", dirPickerTabGap))
		}
	}

	line := ansi.Truncate(strings.Join(parts, ""), max(1, width), "")
	return styles.BaseStyle.Width(width).Align(lipgloss.Center).Render(line)
}

func (d *workingDirPickerDialog) renderPinnedEntry(entry dirEntry, selected bool, maxWidth int) string {
	nameStyle := styles.PaletteUnselectedActionStyle
	if selected {
		nameStyle = styles.PaletteSelectedActionStyle
	}

	prefix := styles.StarredStyle.Render("★") + " "
	availableWidth := maxWidth - dirPickerStarPrefixWidth
	displayPath := truncatePath(entry.path, availableWidth)

	return prefix + nameStyle.Render(displayPath)
}

func (d *workingDirPickerDialog) renderBrowseEntry(entry dirEntry, selected bool, maxWidth int) string {
	nameStyle := styles.PaletteUnselectedActionStyle
	if selected {
		nameStyle = styles.PaletteSelectedActionStyle
	}

	availableWidth := maxWidth - dirPickerStarPrefixWidth

	switch entry.kind {
	case entryUseThisDir:
		prefix := styles.StarIndicator(d.favoriteSet[entry.path])
		suffixText := "  (use this dir)"
		suffix := styles.MutedStyle.Render(suffixText)
		name := truncatePath(entry.path, availableWidth-len(suffixText))
		return prefix + nameStyle.Render(name) + suffix

	case entryParentDir:
		indent := strings.Repeat(" ", dirPickerIndentPrefixWidth)
		return indent + nameStyle.Render("..")

	case entryDir:
		prefix := styles.StarIndicator(d.favoriteSet[entry.path])
		icon := "📁 "
		name := entry.name
		nameLimit := max(1, availableWidth-dirPickerFolderIconWidth)
		if r := []rune(name); len(r) > nameLimit {
			name = string(r[:nameLimit-1]) + "…"
		}
		return prefix + nameStyle.Render(icon+name)
	}

	return ""
}

func (d *workingDirPickerDialog) renderRecentEntry(entry dirEntry, selected bool, maxWidth int) string {
	nameStyle := styles.PaletteUnselectedActionStyle
	if selected {
		nameStyle = styles.PaletteSelectedActionStyle
	}

	availableWidth := maxWidth - dirPickerIndentPrefixWidth
	displayPath := truncatePath(entry.path, availableWidth)
	indent := strings.Repeat(" ", dirPickerIndentPrefixWidth)

	return indent + nameStyle.Render(displayPath)
}

func (d *workingDirPickerDialog) pinHelpLabel() string {
	switch d.section {
	case sectionPinned:
		return "unpin"
	case sectionBrowse:
		if d.browseSelected >= 0 && d.browseSelected < len(d.browseFiltered) {
			entry := d.browseFiltered[d.browseSelected]
			if entry.kind == entryParentDir {
				return ""
			}
			if d.favoriteSet[entry.path] {
				return "unpin"
			}
		}
	}
	return "pin"
}

func (d *workingDirPickerDialog) pageSize() int {
	_, maxHeight, _ := d.dialogSize()
	return max(1, maxHeight-d.sectionOverhead())
}

// SetSize sets the dialog dimensions and configures both scrollview regions.
func (d *workingDirPickerDialog) SetSize(width, height int) tea.Cmd {
	defer d.renderBody(true)
	cmd := d.BaseDialog.SetSize(width, height)
	_, maxHeight, contentWidth := d.dialogSize()
	regionWidth := contentWidth + d.pinnedScroll.ReservedCols()

	pinnedVis := max(1, maxHeight-dirPickerOverheadSimple)
	d.pinnedScroll.SetSize(regionWidth, pinnedVis)
	d.recentScroll.SetSize(regionWidth, pinnedVis)

	browseVis := max(1, maxHeight-dirPickerOverheadBrowse)
	d.browseScroll.SetSize(regionWidth, browseVis)
	d.SetScrollviewActive(d.pinnedScroll, d.section == sectionPinned)
	d.SetScrollviewActive(d.recentScroll, d.section == sectionRecent)
	d.SetScrollviewActive(d.browseScroll, d.section == sectionBrowse)

	return cmd
}

func (d *workingDirPickerDialog) Position() (row, col int) {
	if d.cardWidth > 0 {
		return CenterPosition(d.Width(), d.Height(), d.cardWidth, d.cardHeight)
	}
	dialogWidth, maxHeight, _ := d.dialogSize()
	return CenterPosition(d.Width(), d.Height(), dialogWidth, maxHeight)
}

// CursorInput exposes the focused text field's cursor to the root blink driver.
// It returns nil when no text field in this dialog has focus.
func (d *workingDirPickerDialog) CursorInput() cursor.Input {
	if d.textInput.Focused() {
		return &d.textInput
	}
	return nil
}
