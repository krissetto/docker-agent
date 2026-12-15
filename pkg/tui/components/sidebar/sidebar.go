package sidebar

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/gitbranch"
	"github.com/docker/docker-agent/pkg/plans"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/subagent"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/review"
	"github.com/docker/docker-agent/pkg/tui/components/scrollbar"
	"github.com/docker/docker-agent/pkg/tui/components/scrollview"
	"github.com/docker/docker-agent/pkg/tui/components/spinner"
	"github.com/docker/docker-agent/pkg/tui/components/tab"
	"github.com/docker/docker-agent/pkg/tui/components/tool/todotool"
	"github.com/docker/docker-agent/pkg/tui/components/toolcommon"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/styles"
	"github.com/docker/docker-agent/pkg/tui/subagentview"
	"github.com/docker/docker-agent/pkg/tui/widgets/cursor"
	"github.com/docker/docker-agent/pkg/tui/widgets/textinput"
)

type Mode int

const (
	ModeVertical Mode = iota
	ModeCollapsed
)

// AgentInfoMode selects how the vertical sidebar's Agents section renders
// each agent. The zero value is the compact roster.
type AgentInfoMode int

const (
	// AgentInfoCompact renders each agent as a two-line entry: name with
	// thinking badge, then provider/model with the context
	// percentage. This is the default.
	AgentInfoCompact AgentInfoMode = iota
	// AgentInfoDetailed renders each agent as a mini-card with labeled
	// Effort / Context / Cost metric lines.
	AgentInfoDetailed
)

// SectionVisibility controls which optional sidebar sections are rendered.
// The zero value shows everything.
type SectionVisibility struct {
	// ShowPlans is opt-in: the shared plans section and its collapsed link stay
	// hidden unless the user enables them.
	ShowPlans       bool
	HideSessionPath bool
	HideUsage       bool
	HideAgents      bool
	HideTools       bool
	HideTodos       bool
}

// QueuedMessage is a sidebar preview with its canonical queued turn identity.
type QueuedMessage struct{ ID, Text string }

// Model represents a sidebar component.
type Model interface {
	layout.Model
	layout.Sizeable
	layout.Positionable

	SubtreeCost() float64
	SetTokenUsage(event *runtime.TokenUsageEvent)
	SetTodos(result *tools.ToolCallResult) error
	SetMode(mode Mode)
	// SetMirroredPadding gives both docks terminal-edge padding and places the
	// chat-side gap on the inside edge of a left-docked sidebar.
	SetMirroredPadding(mirrored bool)
	// SetScrollbarDecorator changes only scrollbar paint, without rebuilding
	// sidebar content or placement.
	SetScrollbarDecorator(scrollview.ScrollbarDecorator)
	SetAgentInfo(agentName, model, description string, contextLimit int64, compactionModel string, primaryContextLimit int64) tea.Cmd
	SetTeamInfo(availableAgents []runtime.AgentDetails)
	SetTeamSaveRevision(revision string)
	// SetAgentSwitching records the start (switching=true) or end of a
	// transfer_task hop between fromAgent and toAgent. Stops carry the
	// inverse pair of their start (start A→B is closed by stop B→A) and are
	// only accepted when that exact hop is live. A start presents the
	// outbound transfer box for a bounded window (≥ ~1.5s, until the
	// destination's first useful activity, ≤ ~3s); an accepted stop replaces
	// it with a transient child→parent Return box shown for up to ~1.5s —
	// it may disappear earlier when the enclosing turn/stream ends, since
	// the outermost StreamStopped intentionally clears any leftover
	// presentation. Callers must dispatch the result's Cmd and schedule its
	// Timers (see AgentSwitchResult).
	SetAgentSwitching(switching bool, fromAgent, toAgent string) AgentSwitchResult
	// SetAgentActivity records the first useful activity (reasoning, content
	// or a tool call) attributed to agentName, acknowledging the outbound
	// transfer box of the innermost hop targeting that agent.
	SetAgentActivity(agentName string) tea.Cmd
	SetToolsetInfo(availableTools int, loading bool)
	SetSkillsInfo(availableSkills int)
	SetSessionStarred(starred bool)
	SetQueuedMessages(messages []QueuedMessage) tea.Cmd
	ResetTodoClick()
	ReconcileLayout() tea.Cmd
	SetPresentationActive(active bool) tea.Cmd
	// SetSectionVisibility controls which optional sidebar sections are rendered.
	SetSectionVisibility(v SectionVisibility)
	// SetSectionGap sets the number of blank lines between sidebar sections.
	SetSectionGap(lines int)
	// SetAgentInfoMode selects how the vertical Agents section renders each
	// agent: the compact two-line roster (default) or detailed mini-cards.
	SetAgentInfoMode(mode AgentInfoMode)
	// SetActiveAgentsOnly filters the Agents roster (vertical panel and
	// collapsed band) to agents active in the current session instead of the
	// whole configured team.
	SetActiveAgentsOnly(enabled bool)
	// SetAgentContextReadings shows each agent's context fill (its session's own
	// usage) in the sidebar. Off by default.
	SetAgentContextReadings(enabled bool)
	GetSize() (width, height int)
	LoadFromSession(sess *session.Session)
	// ResetStreamTracking clears the active-stream stack so a new top-level run
	// starts from a clean slate, even if a previous run's stream events were
	// left unbalanced (e.g. cancelled without a StreamCancelledMsg).
	ResetStreamTracking()
	// HandleClick checks if click is on the star or title and returns true if handled
	HandleClick(x, y int) bool
	// HandleClickType returns the type of click (see ClickResult).
	// For ClickAgent, the second return value is the agent name.
	HandleClickType(x, y int) (ClickResult, string)
	// IsCollapsed returns whether the sidebar is collapsed
	IsCollapsed() bool
	// ToggleCollapsed toggles the collapsed state
	ToggleCollapsed()
	// SetCollapsed sets the collapsed state directly
	SetCollapsed(collapsed bool)
	// CollapsedHeight returns the number of lines needed for collapsed mode
	CollapsedHeight(contentWidth int) int
	// GetPreferredWidth returns the user's preferred width (for resize persistence)
	GetPreferredWidth() int
	// SetPreferredWidth sets the user's preferred width
	SetPreferredWidth(width int)
	// ClampWidth ensures width is within valid bounds for the given window width
	ClampWidth(width, windowInnerWidth int) int
	// HandleTitleClick handles a click on the title area and returns true if
	// edit mode should start (on double-click)
	HandleTitleClick() bool
	// BeginTitleEdit starts inline editing of the session title
	BeginTitleEdit()
	// IsEditingTitle returns true if the title is being edited
	IsEditingTitle() bool
	// CommitTitleEdit commits the current title edit and returns the new title
	CommitTitleEdit() string
	// CancelTitleEdit cancels the current title edit
	CancelTitleEdit()
	// UpdateTitleInput passes a key message to the title input
	UpdateTitleInput(msg tea.Msg) tea.Cmd
	// SetTitleRegenerating sets the title regeneration state and returns a command to start/stop spinner
	SetTitleRegenerating(regenerating bool) tea.Cmd
	// IsScrollbarDragging returns true when the scrollbar thumb is being dragged.
	IsScrollbarDragging() bool
	// VisualGeneration increments whenever an update changes rendered sidebar state.
	VisualGeneration() uint64
	// ClearSubagentHover resets the hovered subagent row (mouse left the sidebar).
	ClearSubagentHover() tea.Cmd
	// SetBackgroundProcesses replaces the adopted background-process snapshot for a session.
	SetBackgroundProcesses(sessionID string, processes []tools.BackgroundProcess) tea.Cmd
	// SetSubagentContext marks this sidebar as belonging to a tab attached to
	// a subagent's sub-session: the Subagents section roots at that subagent's
	// node and a clickable "parent: <agent>" line links back to the parent tab.
	SetSubagentContext(root subagent.NodeID, parentAgent, parentSessionID string)
	// WorkingDirectory returns the working directory path displayed in the sidebar.
	WorkingDirectory() string
	// EditPlan starts a guarded edit of a recent plan row shown in the sidebar.
	EditPlan(name, tabID string) tea.Cmd
}

type gitBranchChangedMsg string

// Seams for the process state the sidebar reads at construction. Unit tests
// run inside the repository checkout, so without them the checkout's branch
// name (60 characters in a merge queue) leaks into every rendered layout.
var (
	getwd         = os.Getwd
	currentBranch = gitbranch.Current
	watchBranch   = gitbranch.Watch
)

var errBranchWatcherDisabled = errors.New("sidebar: git branch watcher disabled for testing")

// SetWorkingDirectoryForTesting makes every sidebar created afterwards report
// dir and branch instead of the process's working directory and its git
// branch, with no branch watcher, and returns a function restoring the
// defaults. Call it from TestMain: it is not safe alongside running tests.
func SetWorkingDirectoryForTesting(dir, branch string) (restore func()) {
	prevGetwd, prevCurrent, prevWatch := getwd, currentBranch, watchBranch
	getwd = func() (string, error) { return dir, nil }
	currentBranch = func(string) string { return branch }
	watchBranch = func(context.Context, string) (*gitbranch.Watcher, error) {
		return nil, errBranchWatcherDisabled
	}
	return func() { getwd, currentBranch, watchBranch = prevGetwd, prevCurrent, prevWatch }
}

// SetBranchWatcherForTesting replaces the git branch watcher factory for
// sidebars created afterwards and returns a function restoring the previous
// one. Like SetWorkingDirectoryForTesting, it must not run alongside sidebars
// created by other tests, so call it from a serial test only.
func SetBranchWatcherForTesting(watch func(context.Context, string) (*gitbranch.Watcher, error)) (restore func()) {
	prev := watchBranch
	watchBranch = watch
	return func() { watchBranch = prev }
}

func waitForGitBranch(watcher *gitbranch.Watcher) tea.Cmd {
	if watcher == nil {
		return nil
	}
	return func() tea.Msg {
		branch, ok := <-watcher.Changes()
		if !ok {
			return nil
		}
		return gitBranchChangedMsg(branch)
	}
}

// ragIndexingState tracks per-strategy indexing progress
type ragIndexingState struct {
	current int
	total   int
	spinner spinner.Spinner
}

// agentTransfer is one logical transfer_task hop. The sidebar keeps a stack
// of them for the lifetime of the delegations (so nested starts/stops and the
// return transition stay correct), while the compact box below the agent
// roster (see renderTransferPanel) is only presented for a bounded window:
// at least transferMinVisible, until the destination agent shows its first
// useful activity, and never past the transferMaxVisible cutoff.
type agentTransfer struct {
	from, to string
	// gen tokens this hop's presentation timers: a timer message carrying a
	// generation that no longer matches any live hop is stale and ignored.
	gen int64
	// minElapsed is set when the minimum-visibility window has passed.
	minElapsed bool
	// activity is set on the destination agent's first useful event
	// (reasoning, content, or a tool call).
	activity bool
	// acked hides the hop's box: the child proved it took over (activity
	// after the minimum window) or the maximum window elapsed.
	acked bool
}

// agentReturnState is the transient child→parent "Return" presentation shown
// briefly (transferReturnVisible) when a transfer_task hop completes.
type agentReturnState struct {
	from, to string
	gen      int64
}

// transferPresentation is what the transfer panel currently displays: a
// from→to relation and the box title distinguishing an outbound Transfer
// from a Return. gen makes distinct presentations of the same relation
// comparable, so a phase reset can be detected reliably.
type transferPresentation struct {
	from, to string
	title    string
	gen      int64
}

// transferTimerKind selects which presentation window elapsed.
type transferTimerKind int

const (
	transferTimerMin transferTimerKind = iota
	transferTimerMax
	transferTimerReturn
)

// transferTimerMsg is the tokenized tea.Tick payload driving the transfer
// presentation windows. gen identifies the hop (or Return) the timer was
// armed for, so timers of dismissed or replaced presentations are ignored.
type transferTimerMsg struct {
	gen  int64
	kind transferTimerKind
}

// transferGenCounter issues process-unique generations for the presentation
// timers. Uniqueness across sidebar instances matters: a misrouted timer
// message must never accidentally identify another sidebar's hop.
var transferGenCounter atomic.Int64

// TransferTimer is a one-shot presentation-window timer the sidebar asks its
// owner to schedule: after Duration, Msg must be delivered back to this
// sidebar's Update. Descriptors are returned instead of pre-built tick
// commands so the owning page can address the expiry to itself (wrapping Msg
// in a routed envelope); a deadline armed on one tab is then neither lost
// nor applied to whichever tab happens to be active when it fires.
type TransferTimer struct {
	Duration time.Duration
	Msg      tea.Msg
}

// Cmd schedules the timer as a plain tick delivered to the active page —
// sufficient for single-page setups; multi-tab owners wrap Msg in their own
// routed envelope instead.
func (t TransferTimer) Cmd() tea.Cmd {
	return tea.Tick(t.Duration, func(time.Time) tea.Msg { return t.Msg })
}

// AgentSwitchResult is the outcome of SetAgentSwitching. Cmd carries the
// animation-subscription command and must be dispatched; Timers are the
// presentation-window timers armed by the boundary and must be scheduled by
// the owner (see TransferTimer). Accepted reports whether the boundary
// matched the sidebar's delegation state — a recorded start, or a stop that
// closed its exact inverse hop; only an accepted stop presents a Return, so
// callers gate their own return feedback on it.
type AgentSwitchResult struct {
	Cmd      tea.Cmd
	Timers   []TransferTimer
	Accepted bool
}

// Transfer presentation windows.
const (
	// transferMinVisible is the floor under the outbound box: even when the
	// destination agent acts immediately, the box stays perceptible this long.
	transferMinVisible = 1500 * time.Millisecond
	// transferMaxVisible is the cutoff for silent or slow destinations: the
	// box clears at this point even without any child activity.
	transferMaxVisible = 3 * time.Second
	// transferReturnVisible is how long the child→parent Return box shows.
	transferReturnVisible = 1500 * time.Millisecond
)

// transferTimer builds the tokenized descriptor of one presentation-window
// timer.
func transferTimer(d time.Duration, gen int64, kind transferTimerKind) TransferTimer {
	return TransferTimer{Duration: d, Msg: transferTimerMsg{gen: gen, kind: kind}}
}

// model implements Model
type model struct {
	ar             *animation.Runtime
	width          int
	height         int
	xPos           int          // absolute x position on screen
	yPos           int          // absolute y position on screen
	layoutCfg      LayoutConfig // layout configuration for spacing
	usageOwners    map[string]string
	sessionUsage   map[string]*runtime.Usage // sessionID -> latest usage snapshot
	usageReady     bool
	sessionOwnCost map[string]float64
	costParents    map[string]string
	embeddedCosts  map[string]float64
	// budgetUsage is the newest run-budget snapshot, or nil on an
	// unbudgeted run. It is a single value rather than a per-session map
	// because one budget covers the whole run, sub-sessions included.
	budgetUsage       *runtime.BudgetUsageEvent
	todoComp          *todotool.SidebarComponent
	todoScope         messages.TodoScope
	lastTodoClick     todoBodyClick
	ragIndexing       map[string]*ragIndexingState // strategy name -> indexing state
	spinner           spinner.Spinner
	spinnerActive     bool // true when spinner is registered with animation coordinator
	gitLoading        bool
	mode              Mode
	sessionTitle      string
	sessionStarred    bool
	sessionHasContent bool // true when session has been used (has messages)
	currentAgent      string
	agentModel        string
	agentDescription  string
	// agentCompactionModel is the dedicated compaction model imposing the
	// current agent's context-limit cap, set only when it actually caps
	// (mirrors AgentInfoEvent's capped-only attribution); it is a predicate
	// here ("is capped?") rather than rendered text — the token-usage line
	// shows only a bare ⚠ marker, not the model name. agentPrimaryLimit is
	// the primary model's own window in that case and stays unrendered.
	agentCompactionModel string
	agentPrimaryLimit    int64
	availableAgents      []runtime.AgentDetails
	agentTransfers       []agentTransfer   // logical transfer_task hops (stack; top = innermost)
	agentReturn          *agentReturnState // transient child→parent Return presentation, nil when none
	availableTools       int
	availableSkills      int
	toolsLoading         bool // true when more tools may still be loading
	sessionState         *service.SessionState
	workingAgent         string   // Name of the agent currently working (empty if none)
	sessionStack         []string // Active stream session IDs; the top is the active (deepest) session
	rootSessionID        string   // Main (top-level) session, shown when no stream is active
	scrollview           *scrollview.Model
	workingDirectory     string
	gitBranchName        string // current git branch, empty if not in a repo
	gitBranchWatcher     *gitbranch.Watcher
	queuedMessages       []QueuedMessage // Truncated preview of queued messages
	delegationRoot       *subagent.Node
	subagentNodes        []subagent.NodeSnapshot // Live async subagent swarm (children of the session root)
	subagentSpinner      spinner.Spinner         // Shared spinner frame for running subagent rows
	subagentSpinnerOn    bool                    // true when subagentSpinner is registered with the animation coordinator
	hoveredSubagent      subagent.NodeID         // node under the mouse cursor, "" when none
	streamCancelled      bool                    // true after ESC cancel until next StreamStartedEvent
	compacting           bool                    // true while a session compaction runs (started → completed)
	collapsed            bool                    // true when sidebar is collapsed
	titleRegenerating    bool                    // true when title is being regenerated by AI
	titleGenerated       bool                    // true once a title has been generated or set (hides pencil until then)
	preferredWidth       int                     // user's preferred width (persisted across collapse/expand)
	editingTitle         bool                    // true when inline title editing is active
	titleInput           textinput.Model
	lastTitleClickTime   time.Time         // for double-click detection on title
	sectionVisibility    SectionVisibility // which optional sections are rendered
	sectionGap           int               // blank lines between sections in vertical mode
	agentInfoMode        AgentInfoMode     // how the vertical Agents section renders each agent
	activeAgentsOnly     bool              // filter the Agents roster to session-active agents
	agentContextReadings bool              // show per-agent context fill beside each agent (off by default)

	// Transfer-box animation: a single animation.Subscription drives the rail
	// dot while any transfer_task hop is in flight, using accepted elapsed time.
	transferAnimation        animation.Subscription
	transferAnimationElapsed time.Duration

	ctx func() context.Context

	// Render cache to avoid re-rendering sections on every frame during scroll
	cachedLines          []string // Cached rendered lines
	cachedWidth          int      // Width used for cached render
	cachedNeedsScrollbar bool     // Whether scrollbar is needed for cached render
	hoverOnlyDirty       bool
	cacheDirty           bool // True when cache needs rebuild
	// sectionCache reuses unchanged sections across animation-only frames.
	sectionCache        map[string]string
	sectionCacheWidth   int
	layoutDirty         bool // True when a change may alter line count/scrollbar visibility.
	visualGeneration    uint64
	cacheInvalidations  uint64
	sectionRenders      uint64
	sectionRenderCounts map[string]uint64
	themeGeneration     uint64
	renderedActiveAgent string

	// Agent click zones: maps content line index to agent name for click detection
	agentClickZones map[int]string // content line -> agent name

	// Plans section: planData is the app-shared snapshot, recentPlans the
	// five newest rows. planZones are relative to the section's first line;
	// planClickZones is keyed by content line once breathing rows are placed.
	planData       messages.PlanSidebarDataMsg
	plansCollapsed bool
	recentPlans    []plans.Plan
	planZones      []planClickZone
	planClickZones map[int]planClickZone
	planStart      int
	planEnd        int
	// Token Usage click zone: the content-line index of the reading line
	// (glyph/tokens/context/cost/sub-sessions), and the half-open range of any
	// budget lines below it, recorded while rendering. usageReadingLine is -1
	// when the section is hidden. The section's "Token Usage" title line is
	// deliberately excluded — it is not a click target.
	usageReadingLine int
	usageSectionEnd  int
	// usageContextSegWidth is the lipgloss.Width of the reading line's context
	// segment (glyph + token count + context %/compacting marker + ⚠ capped
	// marker), recorded by tokenUsageLine while rendering. HandleClickType uses
	// it to split a click on the reading line between the context dialog and
	// the cost dialog.
	usageContextSegWidth int
	// agentLineOwners records, per rendered agent-section body line, which agent
	// emitted it (empty for blank separators). It is produced during agentInfo
	// rendering so click zones can be registered explicitly rather than inferred
	// from blank-line heuristics.
	agentLineOwners []string

	// Subagent hover zones mirror the agent click zone mechanism: per rendered
	// subagent-section body line, the node it belongs to, and the resulting
	// content-line → node map used for mouse-motion hover detection.
	subagentLineNodes []subagent.NodeID
	subagentHoverZone map[int]subagent.NodeID

	// Attached-subagent context: when this sidebar belongs to a tab attached
	// to a subagent's sub-session, the Subagents section roots at that
	// subagent's node and a clickable "parent: <agent>" line links back to the
	// parent tab.
	subagentRootNode            subagent.NodeID
	parentAgent                 string
	parentSessionID             string
	parentLineZone              int  // content line of the parent line, -1 when absent
	hoveredParent               bool // mouse over the parent line
	backgroundSessionID         string
	backgroundProcesses         []tools.BackgroundProcess
	backgroundProcessesByID     map[string]tools.BackgroundProcess
	backgroundCollapsed         bool
	backgroundManual            bool
	backgroundShowAll           bool
	backgroundMoreOffset        int
	backgroundExpiry            map[string]time.Time
	backgroundNextExpiry        time.Time
	backgroundRunningCount      int
	backgroundDisclosureAlpha   float64
	backgroundDisclosureTarget  float64
	backgroundDisclosureRunning bool
	backgroundDisclosureFrom    int
	backgroundAnimation         animation.Subscription
	backgroundFrame             string
	backgroundRowCache          map[string]backgroundRowCacheEntry
	backgroundRows              []string
	backgroundLines             []string
	backgroundRowIDs            []string
	backgroundRowTools          []string
	backgroundStart             int
	backgroundEnd               int
	backgroundMoreLine          int
	backgroundHeader            int
	backgroundRowRenders        uint64
	backgroundOnlyDirty         bool
	backgroundNowFunc           func() time.Time
	// subagentRowOffset is the number of section body lines before the first
	// child row (the parent line + spacer on attached tabs).
	subagentRowOffset    int
	delegationRootLine   int
	transferAgentLines   map[int]string
	collapsedBranches    map[subagent.NodeID]bool
	manualBranches       map[subagent.NodeID]bool
	knownBranches        map[subagent.NodeID]bool
	autoOpenedBranches   map[subagent.NodeID]bool
	branchSpans          map[subagent.NodeID]branchSpans
	branchCapture        branchCapture
	treeCollapsed        bool
	todosCollapsed       bool
	todoSummaryLine      int
	todoEnd              int
	treeCountCache       [3]int
	treeCountsValid      bool
	treeCounters         [2]counterPresentation
	preparedTrees        map[int]preparedTree
	preparingRows        map[int]preparedTreeRow
	treeControls         map[int][]treeControl
	treeSectionStart     int
	git                  gitSection
	gitHoverLines        []int
	gitStart, gitEnd     int
	summaryLine          int
	hoveredTreeRow       int
	hoveredRegion        ClickResult
	hoverValues          map[string]hoverValue
	hoverTarget          string
	hoverNameTarget      string
	hoverAnimation       animation.Subscription
	workingDirRow        int
	workingDirBodyRow    int
	teamHeader           int
	teamSaveRow          int
	teamSaveRevision     string
	teamExpanded         bool
	teamRows             map[int]teamRosterRow
	agentIdentityRow     int
	modelStart           int
	modelEnd             int
	queueStart, queueEnd int
	queueRows            []queueRow
	placement            *placementState
	presentationSub      animation.Subscription
	reconcileDirty       bool
	presentationActive   bool
	scrollbarVisible     bool
}

// New creates a new sidebar bound to the given session state.
func New(ar *animation.Runtime, ctx context.Context, sessionState *service.SessionState) Model {
	ti := textinput.New()
	ti.SetStyles(styles.DialogInputStyle)
	ti.Placeholder = "Session title"
	ti.CharLimit = 50
	ti.Prompt = "" // No prompt to maximize usable width in collapsed sidebar

	rawDir, _ := getwd()
	wd, branch := formatWorkingDirectory(rawDir)
	branchWatcher, _ := watchBranch(ctx, rawDir)

	m := &model{
		parentLineZone:      -1,
		backgroundHeader:    -1,
		backgroundMoreLine:  -1,
		backgroundStart:     -1,
		backgroundEnd:       -1,
		treeCollapsed:       true,
		todosCollapsed:      true,
		plansCollapsed:      true,
		presentationActive:  true,
		scrollbarVisible:    true,
		hoveredTreeRow:      -1,
		ctx:                 func() context.Context { return context.WithoutCancel(ctx) },
		ar:                  ar,
		width:               20,
		layoutCfg:           DefaultLayoutConfig(),
		height:              24,
		sessionUsage:        make(map[string]*runtime.Usage),
		sessionOwnCost:      make(map[string]float64),
		costParents:         make(map[string]string),
		embeddedCosts:       make(map[string]float64),
		todoComp:            todotool.NewSidebarComponent(),
		transferAnimation:   ar.Subscribe(),
		backgroundAnimation: ar.Subscribe(),
		hoverAnimation:      ar.Subscribe(),
		presentationSub:     ar.Subscribe(),
		spinner:             spinner.New(ar, spinner.ModeSpinnerOnly, styles.SpinnerDotsHighlightStyle),
		subagentSpinner:     spinner.New(ar, spinner.ModeSpinnerOnly, styles.SpinnerDotsHighlightStyle),
		sessionTitle:        "New session",
		ragIndexing:         make(map[string]*ragIndexingState),
		sessionState:        sessionState,
		scrollview: scrollview.New(
			scrollview.WithAnimationRuntime(ar),
			scrollview.WithWheelStep(1),
			scrollview.WithKeyMap(nil), // Sidebar has no keyboard scroll — only mouse
		),
		workingDirectory: wd,
		gitBranchName:    branch,
		gitBranchWatcher: branchWatcher,
		preferredWidth:   DefaultWidth,
		sectionGap:       defaultSectionGap,
		titleInput:       ti,
		cacheDirty:       true, // Initial render needed
		git:              gitSection{hovered: -1},
		layoutDirty:      true, // First render must probe scrollbar visibility
		usageReadingLine: -1,   // No usage zone recorded until the first render
	}
	return m
}

func (m *model) Init() tea.Cmd {
	return waitForGitBranch(m.gitBranchWatcher)
}

// needsSpinner returns true if any spinner-driving state is active.
func (m *model) needsSpinner() bool {
	return m.workingAgent != "" || m.toolsLoading || m.titleRegenerating || m.compacting || m.gitLoading
}

// startSpinner registers the spinner with the animation coordinator if not already active.
// Safe to call multiple times - only the first call registers.
func (m *model) startSpinner() tea.Cmd {
	if !m.presentationActive || m.spinnerActive {
		return nil // Hidden or already registered
	}
	m.spinnerActive = true
	return m.spinner.Init()
}

// stopSpinner unregisters the spinner from the animation coordinator if no state needs it.
// Only actually stops if currently active AND no spinner-driving state remains.
func (m *model) stopSpinner() {
	if !m.spinnerActive {
		return // Not registered
	}
	if m.needsSpinner() {
		return // Still needed by another state
	}
	m.spinnerActive = false
	m.spinner.Stop()
}

// invalidateCache marks the sidebar render cache as dirty so it will be rebuilt
// on the next View(). Use this for changes that may alter the rendered content
// AND its line layout (todos, sizing, agents, theme, …): the next View()
// re-probes scrollbar visibility via the two-pass render.
func (m *model) invalidateCache() {
	m.hoverOnlyDirty = false
	m.cacheInvalidations++
	m.cacheDirty = true
	m.layoutDirty = true
	m.visualGeneration++
	m.sectionCache = nil
	m.preparedTrees = nil
	m.treeCountsValid = false
	m.reconcileDirty = true
}

// invalidateAnimation marks the cache dirty for an animation-only change, i.e. a
// spinner or the transfer-box rail advancing one frame. Those glyph swaps keep
// every line's width and the line count constant, so scrollbar visibility cannot
// change; the next View() can therefore skip the scrollbar-probe pass and render
// the sections only once.
func (m *model) invalidateAnimation() {
	m.hoverOnlyDirty = false
	m.cacheInvalidations++
	m.cacheDirty = true
	m.visualGeneration++
}

// invalidateTokenUsage marks the render cache dirty for token/cost updates
// without discarding preparedTrees or treeCountsValid, which do not depend on
// token usage.
func (m *model) invalidateTokenUsage() {
	m.hoverOnlyDirty = false
	m.cacheInvalidations++
	m.cacheDirty = true
	m.layoutDirty = true
	m.visualGeneration++
	m.sectionCache = nil
	m.reconcileDirty = true
}

func (m *model) SetTokenUsage(event *runtime.TokenUsageEvent) {
	if event == nil || event.Usage == nil || event.SessionID == "" || event.AgentName == "" {
		return
	}

	wasUsageReady := m.usageReady
	wasSessionHasContent := m.sessionHasContent
	_, sessionKnown := m.sessionUsage[event.SessionID]

	// Store/replace by session ID (each event has cumulative totals for that session)
	usage := *event.Usage
	m.sessionUsage[event.SessionID] = &usage
	m.usageReady = true
	for i, id := range m.sessionStack {
		if id == event.SessionID && i > 0 {
			m.costParents[id] = m.sessionStack[i-1]
		}
	}
	if usage.OwnCost != nil {
		m.sessionOwnCost[event.SessionID] = max(m.sessionOwnCost[event.SessionID], *usage.OwnCost)
	} else if embedded, restored := m.embeddedCosts[event.SessionID]; restored {
		// This baseline covers the exact embedded history in legacy Usage.Cost.
		m.sessionOwnCost[event.SessionID] = max(m.sessionOwnCost[event.SessionID], usage.Cost-embedded)
	}
	if m.usageOwners == nil {
		m.usageOwners = make(map[string]string)
	}
	m.usageOwners[event.SessionID] = event.AgentName

	// Record the per-agent snapshot and the session→agent cost attribution
	// in the shared session state so the agent roster and the agent-details
	// dialog can show per-agent context usage and cumulative cost.
	// Background agent tasks reach this path too: their usage events are
	// forwarded out-of-band by the runtime.
	m.sessionState.SetAgentUsage(event.SessionID, event.AgentName, usage)

	// Mark session as having content once we receive token usage
	m.sessionHasContent = true
	if !wasUsageReady || !wasSessionHasContent || !sessionKnown {
		m.invalidateCache()
	} else {
		m.invalidateTokenUsage()
	}
}

func (m *model) SetTodos(result *tools.ToolCallResult) error {
	m.ResetTodoClick()
	m.invalidateCache()
	return m.todoComp.SetTodos(result)
}

// SetAgentInfo sets the current agent information and updates the model in availableAgents.
// It no-ops when the values are unchanged to avoid unnecessary cache invalidation and re-renders.
// compactionModel and primaryContextLimit attribute a capped contextLimit to the
// dedicated compaction model imposing it; both are ""/0 when the limit isn't capped.
func (m *model) SetAgentInfo(agentName, modelID, description string, contextLimit int64, compactionModel string, primaryContextLimit int64) tea.Cmd {
	if m.currentAgent == agentName && m.agentModel == modelID && m.agentDescription == description &&
		m.agentCompactionModel == compactionModel && m.agentPrimaryLimit == primaryContextLimit {
		return nil
	}

	m.currentAgent = agentName
	m.agentModel = modelID
	m.agentDescription = description
	m.agentCompactionModel = compactionModel
	m.agentPrimaryLimit = primaryContextLimit

	// Update the provider and model in availableAgents for the current agent.
	// This is important when fallback models from different providers are used.
	// Parse "provider/model" format using first slash to handle model names containing slashes
	// (e.g., "dmr/ai/llama3.2" → Provider="dmr", Model="ai/llama3.2").
	for i := range m.availableAgents {
		if m.availableAgents[i].Name != agentName || modelID == "" {
			continue
		}
		details := &m.availableAgents[i]
		canonical := details.ModelID
		if details.Provider != "" {
			canonical = details.Provider + "/" + canonical
		}
		if details.ModelID != "" && modelID != canonical && modelID != details.Model && modelID != details.Provider+"/"+details.Model {
			// A legacy model-change event precedes its rich projection.
			// Drop stale labels/capabilities rather than advertising a cycle
			// for the old model while awaiting authoritative team metadata.
			details.ModelID, details.ModelName = "", ""
			details.ThinkingMode, details.ThinkingLevel, details.Thinking = "", "", ""
			details.ThinkingLevels = nil
			details.CanCycleThinking = false
			details.PrimaryThinking = nil
		}
		if provider, modelName, found := strings.Cut(modelID, "/"); found {
			m.availableAgents[i].Provider = provider
			m.availableAgents[i].Model = modelName
		} else {
			// An unqualified model has no provider attribution.
			m.availableAgents[i].Provider = ""
			m.availableAgents[i].Model = modelID
		}
		break
	}
	m.invalidateCache()
	return nil
}

// SetTeamInfo sets the available agents in the team
func (m *model) SetTeamInfo(availableAgents []runtime.AgentDetails) {
	m.availableAgents = availableAgents
	m.invalidateCache()
}

// SetAgentSwitching tracks the transfer_task hops. A start (switching=true)
// pushes the fromAgent→toAgent hop and presents its box. A stop is matched
// strictly: stops carry the inverse pair of their start (start A→B is closed
// by stop B→A), so only the exact inverse hop is removed — and a transient
// child→parent Return box presented — even when nested stops arrive out of
// order. A named stop matching no live hop is stale (its start was already
// cleared, or it belongs to another run) and is a complete no-op, so it can
// neither steal a live hop nor present a bogus Return. A legacy nameless
// stop still drops the innermost hop so old emitters cannot leak the stack,
// but never presents a Return. Boundaries arriving after an ESC cancel are
// dropped until the next stream start resets the flag.
//
// Presentation windows are driven by tokenized timers (see transferTimerMsg):
// the outbound box hides at min(first useful child activity, max cutoff) but
// never before the minimum window; the Return box hides after its own window
// without restoring an already-acknowledged outer hop. The shared animation
// subscription runs exactly while a box is visible.
func (m *model) SetAgentSwitching(switching bool, fromAgent, toAgent string) AgentSwitchResult {
	if m.streamCancelled {
		// The cancel already tore the presentation down; hops of the dying
		// stream must not repaint it. StreamStartedEvent clears the flag.
		return AgentSwitchResult{}
	}
	prev, prevOK := m.visibleTransfer()
	if switching {
		gen := transferGenCounter.Add(1)
		m.agentTransfers = append(m.agentTransfers, agentTransfer{from: fromAgent, to: toAgent, gen: gen})
		// A new outbound hop supersedes any transient Return.
		m.agentReturn = nil
		return AgentSwitchResult{
			Cmd: m.resyncTransferPresentation(prev, prevOK),
			Timers: []TransferTimer{
				transferTimer(transferMinVisible, gen, transferTimerMin),
				transferTimer(transferMaxVisible, gen, transferTimerMax),
			},
			Accepted: true,
		}
	}
	n := len(m.agentTransfers)
	if n == 0 {
		// Nothing in flight (e.g. cancel/reset already cleared the stack):
		// a late stop must not present a Return.
		return AgentSwitchResult{}
	}
	if fromAgent == "" && toAgent == "" {
		// Legacy nameless stop: pop the innermost hop, present nothing.
		m.agentTransfers = slices.Delete(m.agentTransfers, n-1, n)
		return AgentSwitchResult{Cmd: m.resyncTransferPresentation(prev, prevOK)}
	}
	idx := -1
	for i := n - 1; i >= 0; i-- {
		if m.agentTransfers[i].from == toAgent && m.agentTransfers[i].to == fromAgent {
			idx = i
			break
		}
	}
	if idx < 0 {
		// Stale named stop: no live hop to close — full no-op.
		return AgentSwitchResult{}
	}
	m.agentTransfers = slices.Delete(m.agentTransfers, idx, idx+1)
	gen := transferGenCounter.Add(1)
	m.agentReturn = &agentReturnState{from: fromAgent, to: toAgent, gen: gen}
	return AgentSwitchResult{
		Cmd:      m.resyncTransferPresentation(prev, prevOK),
		Timers:   []TransferTimer{transferTimer(transferReturnVisible, gen, transferTimerReturn)},
		Accepted: true,
	}
}

// SetAgentActivity records the first useful activity attributed to agentName
// and acknowledges the innermost hop targeting that agent: immediately when
// the minimum-visibility window has already elapsed, otherwise the pending
// minimum timer performs the hide so the box stays perceptible.
func (m *model) SetAgentActivity(agentName string) tea.Cmd {
	if agentName == "" {
		return nil
	}
	for i := range slices.Backward(m.agentTransfers) {
		hop := &m.agentTransfers[i]
		if hop.to != agentName || hop.acked {
			continue
		}
		hop.activity = true
		if !hop.minElapsed {
			return nil
		}
		prev, prevOK := m.visibleTransfer()
		hop.acked = true
		return m.resyncTransferPresentation(prev, prevOK)
	}
	return nil
}

// handleTransferTimer applies an elapsed presentation window. Timers are
// tokenized by generation: a message whose generation matches no live hop
// (nor the live Return) is stale — its presentation was already dismissed,
// replaced, or cleared by cancel/reset/load — and is dropped.
func (m *model) handleTransferTimer(msg transferTimerMsg) tea.Cmd {
	if msg.kind == transferTimerReturn {
		if m.agentReturn == nil || m.agentReturn.gen != msg.gen {
			return nil
		}
		prev, prevOK := m.visibleTransfer()
		m.agentReturn = nil
		return m.resyncTransferPresentation(prev, prevOK)
	}
	for i := range m.agentTransfers {
		hop := &m.agentTransfers[i]
		if hop.gen != msg.gen {
			continue
		}
		if msg.kind == transferTimerMin {
			hop.minElapsed = true
			if !hop.activity {
				// No useful child activity yet: keep the box up until the
				// activity arrives or the max cutoff fires.
				return nil
			}
		}
		if hop.acked {
			return nil
		}
		prev, prevOK := m.visibleTransfer()
		hop.acked = true
		return m.resyncTransferPresentation(prev, prevOK)
	}
	return nil
}

// visibleTransfer returns the relation the transfer panel should currently
// present, if any: the transient Return takes precedence (it is always the
// most recent event), then the innermost not-yet-acknowledged hop — so an
// acknowledged outer hop is never restored, while one still inside its
// presentation window resumes after the Return.
func (m *model) visibleTransfer() (transferPresentation, bool) {
	if r := m.agentReturn; r != nil {
		return transferPresentation{from: r.from, to: r.to, title: transferReturnBoxTitle, gen: r.gen}, true
	}
	for _, hop := range slices.Backward(m.agentTransfers) {
		if !hop.acked {
			return transferPresentation{from: hop.from, to: hop.to, title: transferBoxTitle, gen: hop.gen}, true
		}
	}
	return transferPresentation{}, false
}

// resyncTransferPresentation reconciles the rail phase and the animation
// subscription after a transfer-state mutation. prev is the presentation that
// was visible before the mutation: when the visible relation changed, the dot
// restarts on the left; the shared subscription runs exactly while a box is
// visible so an idle panel never keeps the coordinator ticking.
func (m *model) resyncTransferPresentation(prev transferPresentation, prevOK bool) tea.Cmd {
	m.invalidateCache()
	cur, ok := m.visibleTransfer()
	if !ok || !m.presentationActive {
		m.transferAnimationElapsed = 0
		m.transferAnimation.Stop()
		return nil
	}
	if !prevOK || cur != prev {
		m.transferAnimationElapsed = 0
	}
	return m.transferAnimation.Start()
}

// delegationInFlight reports whether any transfer_task hop is still running
// or a Return is being presented; it drives the Agents header's ↔ marker so
// the relation stays hinted even after the box acknowledged.
func (m *model) delegationInFlight() bool {
	return len(m.agentTransfers) > 0 || m.agentReturn != nil
}

// clearTransferPresentation drops all transfer state — the logical hops, the
// transient Return and the rail phase — and stops the animation subscription.
// Pending presentation timers become stale and are ignored when they fire.
func (m *model) clearTransferPresentation() {
	m.agentTransfers = nil
	m.agentReturn = nil
	m.transferAnimation.Stop()
	m.transferAnimationElapsed = 0
}

// SetToolsetInfo sets the number of available tools and loading state
func (m *model) SetToolsetInfo(availableTools int, loading bool) {
	m.availableTools = availableTools
	m.toolsLoading = loading
	m.invalidateCache()
}

// SetSkillsInfo sets the number of available skills
func (m *model) SetSkillsInfo(availableSkills int) {
	m.availableSkills = availableSkills
	m.invalidateCache()
}

// SetSessionStarred sets the starred status of the current session
func (m *model) SetSessionStarred(starred bool) {
	m.sessionStarred = starred
	m.invalidateCache()
}

// SetQueuedMessages sets the list of queued message previews to display
func (m *model) SetQueuedMessages(queuedMessages []QueuedMessage) tea.Cmd {
	if slices.Equal(m.queuedMessages, queuedMessages) {
		return nil
	}
	m.queuedMessages = slices.Clone(queuedMessages)
	m.invalidateCache()
	return m.ReconcileLayout()
}

// SetSectionVisibility controls which optional sidebar sections are rendered.
func (m *model) SetSectionVisibility(v SectionVisibility) {
	if m.sectionVisibility == v {
		return
	}
	m.ResetTodoClick()
	m.sectionVisibility = v
	m.invalidateCache()
}

// SetSectionGap sets the number of blank lines between sidebar sections.
func (m *model) SetSectionGap(lines int) {
	if lines < 0 {
		lines = 0
	}
	if m.sectionGap == lines {
		return
	}
	m.ResetTodoClick()
	m.sectionGap = lines
	m.invalidateCache()
}

// SetAgentInfoMode selects how the vertical Agents section renders each agent.
func (m *model) SetAgentInfoMode(mode AgentInfoMode) {
	if m.agentInfoMode == mode {
		return
	}
	m.agentInfoMode = mode
	m.invalidateCache()
}

// SetActiveAgentsOnly filters the Agents roster to agents active in the
// current session (see rosterAgents).
func (m *model) SetActiveAgentsOnly(enabled bool) {
	if m.activeAgentsOnly == enabled {
		return
	}
	m.activeAgentsOnly = enabled
	m.invalidateCache()
}

// SetAgentContextReadings toggles the per-agent context readings.
func (m *model) SetAgentContextReadings(enabled bool) {
	if m.agentContextReadings == enabled {
		return
	}
	m.agentContextReadings = enabled
	m.invalidateCache()
}

// SetSubagentContext marks this sidebar as attached to a subagent's session.
func (m *model) SetSubagentContext(root subagent.NodeID, parentAgent, parentSessionID string) {
	if m.subagentRootNode != root || m.parentSessionID != parentSessionID {
		m.CancelPresentation()
		m.placement = nil
		m.delegationRoot = nil
		m.usageOwners = nil
		m.subagentNodes = nil
		m.hoveredSubagent = ""
	}
	m.subagentRootNode = root
	m.parentAgent = parentAgent
	m.parentSessionID = parentSessionID
	m.invalidateCache()
}

// SetSubagentTree replaces the rendered subagent swarm. Each level is ordered
// most-recently-spawned first (subtree structure preserved). Returns a command
// to start the shared row spinner when any subagent is running.
func subagentTreeHasCost(root subagent.NodeSnapshot) bool {
	if root.Node.Cost > 0 {
		return true
	}
	for _, child := range root.Children {
		if subagentTreeHasCost(child) {
			return true
		}
	}
	return false
}

func (m *model) SetSubagentTree(snapshot subagent.Snapshot) tea.Cmd {
	if m.subagentRootNode == "" && (m.parentAgent != "" || m.parentSessionID != "") {
		return m.syncSubagentSpinner()
	}
	root, found := subagentview.Root(snapshot, m.rootSessionID, m.subagentRootNode)
	if found && !m.usageReady && subagentTreeHasCost(root) {
		m.usageReady = true
		m.invalidateCache()
	}
	// Missing roots are not authoritative over restored session topology.
	if !found && (len(m.subagentNodes) > 0 || m.delegationRoot != nil) {
		return m.syncSubagentSpinner()
	}
	if found && root.Node.Agent != "" {
		if m.delegationRoot == nil || *m.delegationRoot != root.Node {
			node := root.Node
			m.delegationRoot = &node
			m.invalidateCache()
		}
	}
	var children []subagent.NodeSnapshot
	if found {
		children = root.Children
	} else {
		children = m.rootedChildren(snapshot)
	}
	nodes := sortSubagentNodes(children)
	if !sameSubagentNodes(m.subagentNodes, nodes) {
		m.subagentNodes = nodes
		m.invalidateCache()
		m.pruneCollapsedBranches()
		m.syncDefaultBranchExpansion()
	}
	return m.syncSubagentSpinner()
}

// treeRootID returns the tree node this sidebar's swarm view roots at: the
// attached subagent's node, or the session's synthetic root.
func (m *model) treeRootID() subagent.NodeID {
	if m.subagentRootNode != "" {
		return m.subagentRootNode
	}
	if m.rootSessionID != "" {
		return subagent.SessionRootID(m.rootSessionID)
	}
	return ""
}

// hasTreeRoot reports whether the snapshot contains the given node.
func hasTreeRoot(snapshot subagent.Snapshot, rootID subagent.NodeID) bool {
	if rootID == "" {
		return false
	}
	_, ok := subagentview.Find(snapshot.Nodes, rootID)
	return ok
}

// rootedChildren returns the subtree this sidebar renders: the children of
// the attached subagent's node, or the session root's children.
func (m *model) rootedChildren(snapshot subagent.Snapshot) []subagent.NodeSnapshot {
	if m.subagentRootNode == "" && (m.parentAgent != "" || m.parentSessionID != "") {
		return nil
	}
	if root, ok := subagentview.Root(snapshot, m.rootSessionID, m.subagentRootNode); ok {
		return root.Children
	}
	return nil
}

// syncSubagentSpinner starts/stops the shared subagent spinner based on
// whether any node is currently running.
func (m *model) syncSubagentSpinner() tea.Cmd {
	running := m.presentationActive && hasRunningSubagent(m.subagentNodes)
	switch {
	case running && !m.subagentSpinnerOn:
		m.subagentSpinnerOn = true
		return m.subagentSpinner.Init()
	case !running && m.subagentSpinnerOn:
		m.subagentSpinnerOn = false
		m.subagentSpinner.Stop()
	}
	return nil
}

func hasRunningSubagent(nodes []subagent.NodeSnapshot) bool {
	for i := range nodes {
		if isActiveSubagentState(nodes[i].Node.State) || hasSubagentBackgroundActivity(nodes[i].Node) || hasRunningSubagent(nodes[i].Children) {
			return true
		}
	}
	return false
}

// isActiveSubagentState reports whether the node should show an animated
// spinner. Starting is deliberately static pending; animation begins only
// once the runtime reports actual work.
func isActiveSubagentState(s subagent.NodeState) bool {
	return subagentview.Active(s)
}

func hasSubagentBackgroundActivity(n subagent.Node) bool {
	return n.State != subagent.NodeStopped && n.BackgroundProcesses > 0
}

// flattenRootChildren lifts the subagents out from under their synthetic
// session-root nodes. When sessionID is set, only that session's subtree is
// kept: the runtime's live tree can carry roots for other sessions run in the
// same process.
func flattenRootChildren(snapshot subagent.Snapshot, sessionID string) []subagent.NodeSnapshot {
	var nodes []subagent.NodeSnapshot
	for _, root := range snapshot.Nodes {
		if sessionID != "" && root.Node.Parent == "" && root.Node.ID != subagent.SessionRootID(sessionID) {
			continue
		}
		if len(root.Children) > 0 {
			nodes = append(nodes, root.Children...)
		} else if root.Node.Parent != "" {
			nodes = append(nodes, root)
		}
	}
	return nodes
}

// sortSubagentNodes orders siblings most-recently-spawned first, recursively,
// without mutating the shared snapshot slices.
func sortSubagentNodes(nodes []subagent.NodeSnapshot) []subagent.NodeSnapshot {
	return subagentview.Sorted(nodes)
}

func sameSubagentNodes(a, b []subagent.NodeSnapshot) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Node != b[i].Node || !sameSubagentNodes(a[i].Children, b[i].Children) {
			return false
		}
	}
	return true
}

// SetTitleRegenerating sets the title regeneration state and manages spinner lifecycle.
// Returns a command to start the spinner if regenerating, nil otherwise.
func (m *model) SetTitleRegenerating(regenerating bool) tea.Cmd {
	m.titleRegenerating = regenerating
	m.invalidateCache()
	if regenerating {
		return m.startSpinner()
	}
	m.stopSpinner()
	return nil
}

func (m *model) IsScrollbarDragging() bool {
	return m.scrollview.IsDragging()
}

// WorkingDirectory returns the working directory path displayed in the sidebar.
func (m *model) WorkingDirectory() string {
	return m.workingDirectory
}

// ClickResult indicates what was clicked in the sidebar
type ClickResult int

const (
	ClickNone ClickResult = iota
	ClickStar
	ClickTitle          // Click on the title area (use double-click to edit)
	ClickOpenWorkingDir // Dedicated folder icon; payload raw full directory
	ClickWorkingDir     // Click on the working directory line
	ClickTeamMember
	ClickSaveTeam
	ClickAgent               // Click on an agent name in the sidebar
	ClickUsageContext        // Click on the token/context part of the usage reading (glyph, tokens, context %/compacting, ⚠ capped)
	ClickUsage               // Click on the cost part of the usage reading, or a budget line
	ClickSubagent            // Click on a subagent row in the swarm section (payload: node id)
	ClickEditQueuedMessage   // Click on the queue edit cell; payload canonical turn ID
	ClickQueuedMessage       // Click on queued body; payload canonical turn ID
	ClickRemoveQueuedMessage // Click on remove cell; payload canonical turn ID
	ClickThinkingLevel       // Click on supported active reasoning level
	ClickModel               // Click on the active model/provider region
	ClickSubagentParent      // Click on the "parent: <agent>" line of an attached tab (payload: parent session id)
	ClickGit                 // Click in the Git changes section (payload: section line)
	ClickBackgroundProcess   // Click on an adopted process row (payload: ToolCallID)
	ClickPlan                // Click on a recent plan row (payload: canonical plan name)
	ClickPlanBrowser         // Click on the Plans browser link or the collapsed Plans entry
	ClickPlanRefresh         // Click on the Plans refresh row
)

// HandleClick checks if click is on the star or title and returns true if it was
// x and y are coordinates relative to the sidebar's top-left corner
// This does NOT toggle the state - caller should handle that
func (m *model) HandleClick(x, y int) bool {
	result, _ := m.HandleClickType(x, y)
	return result != ClickNone
}

// HandleClickType returns what was clicked (see ClickResult).
// For ClickAgent, the second return value is the agent name.
func (m *model) HandleClickType(x, y int) (ClickResult, string) {
	// Account for left padding
	adjustedX := x - m.layoutCfg.PaddingLeft
	if adjustedX < 0 || x >= m.width-m.layoutCfg.PaddingRight || y < 0 || (m.mode == ModeVertical && y >= m.height) {
		return ClickNone, ""
	}

	if m.mode == ModeVertical && y >= m.viewportHeight() {
		return ClickNone, ""
	}

	if _, ok := m.backgroundControlAt(x, y); ok {
		return ClickNone, ""
	}
	if m.placement != nil && m.mode == ModeVertical {
		return m.placementClick(x, y)
	}
	if _, ok := m.treeControlAt(x, y); ok {
		return ClickNone, ""
	}

	// segmentClickResult splits a click at flat offset into the usage reading
	// line between the context segment (glyph, tokens, context %/compacting,
	// ⚠ capped — offset < usageContextSegWidth) and the cost segment (cost,
	// sub-sessions — everything from there on).
	segmentClickResult := func(offset int) ClickResult {
		if offset < m.usageContextSegWidth {
			return ClickUsageContext
		}
		return ClickUsage
	}

	if m.mode == ModeCollapsed {
		vm := m.computeCollapsedViewModel(m.contentWidth(false))
		for _, span := range vm.spans() {
			if y != span.y || adjustedX < span.x || adjustedX >= span.x+ansi.StringWidth(span.text) {
				continue
			}
			switch span.action {
			case ClickTitle:
				if m.sessionHasContent && adjustedX <= starClickWidth {
					return ClickStar, ""
				}
				if m.titleGenerated && !m.editingTitle {
					return ClickTitle, ""
				}
			case ClickUsage:
				return segmentClickResult(adjustedX - span.x), ""
			default:
				return span.action, ""
			}
		}
		return ClickNone, ""
	}

	// In vertical mode, the title starts at verticalStarY
	scrollOffset := m.scrollview.ScrollOffset()
	contentY := y + scrollOffset // Convert viewport Y to content Y
	titleLines := m.titleLineCount()

	// The scrollbar and its gap are not content: clicks there must reach the
	// scrollview, not the content click zones.
	if m.cachedNeedsScrollbar && adjustedX >= m.contentWidth(true) {
		return ClickNone, ""
	}

	// Check if click is within the title area
	if contentY >= verticalStarY && contentY < verticalStarY+titleLines {
		// Check if click is on the star (first line only, first few chars)
		if contentY == verticalStarY && m.sessionHasContent && adjustedX <= starClickWidth {
			return ClickStar, ""
		}
		// Click is on title area (for double-click to edit)
		if m.titleGenerated && !m.editingTitle {
			return ClickTitle, ""
		}
	}

	// The workspace immediately follows the rendered title.
	// A hidden session path renders no line and must not keep a hit target.
	if m.workingDirectory != "" && !m.sectionVisibility.HideSessionPath && contentY == m.workingDirRow {
		return ClickWorkingDir, ""
	}

	if contentY == m.teamSaveRow && m.teamSaveRevision != "" {
		return m.teamSaveClick(adjustedX, m.contentWidth(m.cachedNeedsScrollbar))
	}
	if member := m.teamRows[contentY]; member.name != "" {
		return ClickTeamMember, member.name
	}
	if contentY >= m.modelStart && contentY < m.modelEnd {
		return m.modelClick(adjustedX, contentY-m.modelStart, m.contentWidth(m.cachedNeedsScrollbar)), ""
	}

	// Check if click is on the Token Usage reading line or a budget line
	// below it. The section title line is not a click target.
	if contentY == m.usageReadingLine {
		return segmentClickResult(adjustedX), ""
	}
	if m.usageReadingLine >= 0 && contentY > m.usageReadingLine && contentY < m.usageSectionEnd {
		return ClickUsage, ""
	}

	// Check if click is on an agent name
	if agentName, ok := m.agentClickZones[contentY]; ok {
		return ClickAgent, agentName
	}
	if m.sectionVisibility.ShowPlans {
		if zone, ok := m.planClickZones[contentY]; ok {
			return zone.kind, zone.name
		}
	}

	// The "parent: <agent>" line of an attached subagent tab links back to
	// the parent's tab.
	if m.parentLineZone >= 0 && contentY == m.parentLineZone && m.parentSessionID != "" {
		return ClickSubagentParent, m.parentSessionID
	}

	// The caller separates a swarm row's name attachment from branch disclosure.
	if id, ok := m.subagentHoverZone[contentY]; ok && id != "" {
		return ClickSubagent, string(id)
	}
	if contentY >= m.backgroundStart && contentY < m.backgroundEnd && m.backgroundStart >= 0 {
		index := contentY - m.backgroundStart - 1
		if index >= 0 && index < len(m.backgroundRowTools) && m.backgroundRowTools[index] != "" {
			return ClickBackgroundProcess, m.backgroundRowTools[index]
		}
	}

	if m.gitStart >= 0 && contentY >= m.gitStart && contentY < m.gitEnd {
		line := contentY - m.gitStart
		if line == 0 {
			mode, ok := m.git.modeAtX(adjustedX)
			if ok {
				if mode == review.ModeFiles {
					return ClickGit, "mode:browse"
				}
				return ClickGit, "mode:changes"
			}
			return ClickGit, "0"
		}
		if m.git.interactive(line) {
			return ClickGit, strconv.Itoa(line)
		}
		return ClickNone, ""
	}

	return ClickNone, ""
}

// titleLineCount returns the number of lines the title occupies when rendered.
func (m *model) titleLineCount() int {
	if m.sessionTitle == "" {
		return 1
	}
	contentWidth := m.contentWidth(m.mode == ModeVertical && m.cachedNeedsScrollbar)
	if contentWidth <= 0 {
		return 1
	}

	// Calculate width: star + title
	starWidth := lipgloss.Width(m.starIndicator())
	titleWidth := lipgloss.Width(m.sessionTitle)
	totalWidth := starWidth + titleWidth
	return max(1, (totalWidth+contentWidth-1)/contentWidth)
}

// LoadFromSession loads sidebar state from a restored session
func (m *model) LoadFromSession(sess *session.Session) {
	if sess == nil {
		return
	}

	// A loaded session replaces whatever was displayed: drop the usage
	// entries of any previously shown session so repeated loads and session
	// switches cannot leave stale or doubled totals behind.
	clear(m.sessionUsage)
	clear(m.usageOwners)
	clear(m.sessionOwnCost)
	clear(m.costParents)
	clear(m.embeddedCosts)
	m.usageReady = false
	m.seedSessionCosts(sess, "")
	m.queuedMessages = nil
	m.CancelPresentation()
	m.placement = nil

	// Reseed the per-agent cost state from the restored tree so each agent's
	// historical spend shows on its card immediately (see SeedRestoredCosts).
	// Per-agent context stays unknown until the agent runs again.
	m.sessionState.SeedRestoredCosts(sess)

	// Use TotalCost to include sub-session costs (handles older sessions
	// where the parent's Cost field did not include sub-session costs).
	totalCost := sess.TotalCost()
	inputTokens, outputTokens, legacyCost := sess.TokensAndCost()
	m.usageReady = inputTokens > 0 || outputTokens > 0 || legacyCost > 0 || totalCost > 0

	// Load token usage from session
	if sess.InputTokens > 0 || sess.OutputTokens > 0 || totalCost > 0 {
		m.sessionUsage[sess.ID] = &runtime.Usage{
			InputTokens:   sess.InputTokens,
			OutputTokens:  sess.OutputTokens,
			ContextLength: sess.InputTokens + sess.OutputTokens,
			Cost:          totalCost,
		}
	}

	// The restored session is the main session until a stream starts. A freshly
	// loaded session has no in-flight streams or transfers, so clear any stale
	// stack entries.
	m.rootSessionID = sess.ID
	m.sessionStack = nil
	m.resetBackgroundProcesses(sess.ID)
	m.clearTransferPresentation()

	// Restore the subagent swarm view. rootSessionID scopes live snapshots
	// to this session's subtree (the runtime tree may hold other sessions').
	// States are authoritative: the App reloads the tree through the runtime,
	// which adopts resumable subagents as idle and marks unresumable ones
	// stopped.
	m.hoveredSubagent = ""
	m.subagentNodes = nil
	m.delegationRoot = nil
	if snap := sess.GetSubagentTree(); snap != nil {
		m.SetSubagentTree(*snap)
	}
	m.pruneCollapsedBranches()
	m.invalidateCache()

	// Load session title
	if sess.Title != "" {
		m.sessionTitle = sess.Title
		m.titleGenerated = true // Mark as generated since session already has a title
	}

	// Load starred status
	m.sessionStarred = sess.Starred

	// Load working directory from session
	if sess.WorkingDir != "" {
		m.workingDirectory = sess.WorkingDir
		if m.gitBranchWatcher != nil {
			m.gitBranchName = m.gitBranchWatcher.SetDir(sess.WorkingDir)
		} else {
			m.gitBranchName = currentBranch(sess.WorkingDir)
		}
	}

	// Session has content if it has messages or token usage
	m.sessionHasContent = len(sess.Messages) > 0 || sess.InputTokens > 0 || sess.OutputTokens > 0

	m.invalidateCache()
}

// ResetStreamTracking clears the active-stream stack. It is called when a new
// top-level run begins so leaked entries from a previous run that ended without
// a balanced StreamStoppedEvent (e.g. a context cancel without a
// StreamCancelledMsg) cannot pile up and pin the panel to a stale sub-session.
// The in-flight transfer stack is dropped for the same reason, so a ghost
// transfer box cannot survive into the new run. rootSessionID is
// preserved so the idle display stays valid until the next stream starts.
func (m *model) ResetStreamTracking() {
	if len(m.sessionStack) == 0 && len(m.agentTransfers) == 0 && m.agentReturn == nil {
		return
	}
	m.sessionStack = nil
	m.clearTransferPresentation()
	m.invalidateCache()
}

// activeSessionID returns the session whose usage the sidebar should display:
// the deepest currently-running stream, or the main session when idle. It is
// derived from the stream stack rather than the (rapidly toggling) current
// agent, so the displayed totals stay stable while a sub-agent runs instead of
// flickering between the parent and sub-session.
func (m *model) activeSessionID() string {
	if n := len(m.sessionStack); n > 0 {
		return m.sessionStack[n-1]
	}
	return m.rootSessionID
}

// activeSessionUsage returns the usage snapshot for the active session.
func (m *model) activeSessionUsage() (*runtime.Usage, bool) {
	if id := m.activeSessionID(); id != "" {
		if usage, ok := m.sessionUsage[id]; ok {
			return usage, true
		}
	}

	// Fallback: if there's exactly one session, use it (e.g. restored from
	// persistence before any stream has started).
	if len(m.sessionUsage) == 1 {
		for _, usage := range m.sessionUsage {
			return usage, true
		}
	}
	return nil, false
}

// activeSessionTokens returns the token count for the active session.
func (m *model) activeSessionTokens() (tokens int64, found bool) {
	if usage, ok := m.activeSessionUsage(); ok {
		return usage.InputTokens + usage.OutputTokens, true
	}
	return 0, false
}

// contextPercent returns a context usage percentage string for the active session.
func (m *model) contextPercent() string {
	if usage, ok := m.activeSessionUsage(); ok {
		return usageContextPercent(usage)
	}
	return ""
}

// usageContextPercent formats a usage snapshot's context fill as "N%", or ""
// when the snapshot is missing or its context limit is unknown.
func usageContextPercent(usage *runtime.Usage) string {
	if usage == nil || usage.ContextLimit <= 0 {
		return ""
	}
	percent := (float64(usage.ContextLength) / float64(usage.ContextLimit)) * 100
	return fmt.Sprintf("%.0f%%", percent)
}

// SessionUsage returns the latest token-usage snapshot for one session, so an
// inspector can show that exact session rather than a same-named agent's usage.
func (m *model) SessionUsage(sessionID string) (runtime.Usage, bool) {
	usage, ok := m.sessionUsage[sessionID]
	if !ok || usage == nil {
		return runtime.Usage{}, false
	}
	return *usage, true
}

// contextReading returns the context-fill label ("N%") and warning level for a
// row, or "" when readings are off or the usage is unknown. A row that names a
// session reads only that session's snapshot, so same-named agents never share
// a value. Rows without a session (roster and participant names) read the
// agent's latest snapshot.
func (m *model) contextReading(sessionID, agentName string) (string, styles.ContextGaugeLevel) {
	if !m.agentContextReadings {
		return "", styles.ContextGaugeNormal
	}
	var usage *runtime.Usage
	switch {
	case sessionID != "":
		usage = m.sessionUsage[sessionID]
	case m.sessionState != nil:
		if u, ok := m.sessionState.AgentUsage(agentName); ok {
			usage = &u
		}
	}
	if usage == nil {
		return "", styles.ContextGaugeNormal
	}
	return usageContextPercent(usage), usageGaugeLevel(usage)
}

// agentContextPercent returns the named agent's latest context reading, or ""
// when readings are off, the agent has not run, or its context limit is unknown.
func (m *model) agentContextPercent(agentName string) string {
	label, _ := m.contextReading("", agentName)
	return label
}

// agentContextGaugeLevel returns the warning level of the named agent's
// context gauge, [styles.ContextGaugeNormal] when the agent has not run yet.
func (m *model) agentContextGaugeLevel(agentName string) styles.ContextGaugeLevel {
	_, level := m.contextReading("", agentName)
	return level
}

// usageGaugeLevel classifies a usage snapshot's context fill against the
// compaction threshold it carries (0 falls back to the package default).
func usageGaugeLevel(usage *runtime.Usage) styles.ContextGaugeLevel {
	if usage == nil || usage.ContextLimit <= 0 {
		return styles.ContextGaugeNormal
	}
	fill := float64(usage.ContextLength) / float64(usage.ContextLimit)
	return styles.ContextGaugeLevelFor(fill, usage.CompactionThreshold)
}

// contextGaugeStyle picks the style for a context gauge reading: the
// section's normal style until usage approaches the compaction threshold,
// then the shared warning/critical colors.
func contextGaugeStyle(level styles.ContextGaugeLevel, normal lipgloss.Style) lipgloss.Style {
	switch level {
	case styles.ContextGaugeCritical:
		return styles.ErrorStyle
	case styles.ContextGaugeWarning:
		return styles.WarningStyle
	default:
		return normal
	}
}

// formatWorkingDirectory formats a raw directory path for display,
// retaining the full actionable path and current git branch.
func formatWorkingDirectory(rawDir string) (display, branch string) {
	if rawDir == "" {
		return "", ""
	}
	return rawDir, currentBranch(rawDir)
}

// workingDirWithBranch returns only the final workspace directory for display.
// The branch has its own row; WorkingDirectory retains the actionable full path.
func (m *model) workingDirWithBranch() string {
	if m.workingDirectory == "" {
		return ""
	}
	return filepath.Base(filepath.Clean(m.workingDirectory))
}

// workingDirLine renders the working directory with the sidebar's accent
// block, shared by the vertical Session tab and the collapsed band. Empty
// when the session path is hidden via section visibility.
func (m *model) branchLine(contentWidth int) string {
	if m.workingDirectory == "" || m.sectionVisibility.HideSessionPath || m.gitBranchName == "" {
		return ""
	}
	return styles.MutedStyle.Render(toolcommon.TruncateText(m.gitBranchName, contentWidth))
}

func (m *model) workingDirLine() string {
	if m.workingDirectory == "" || m.sectionVisibility.HideSessionPath {
		return ""
	}
	return styles.TabPrimaryStyle.Render(m.workingDirWithBranch())
}

func (m *model) updateScrollviewMouse(msg tea.Msg) tea.Cmd {
	if m.viewportHeight() == 0 {
		return nil
	}
	switch mouse := msg.(type) {
	case tea.MouseClickMsg:
		if mouse.Y-m.yPos >= m.viewportHeight() {
			return nil
		}
	case tea.MouseMotionMsg:
		if mouse.Y-m.yPos >= m.viewportHeight() && !m.scrollview.IsDragging() {
			return nil
		}
	}
	beforeOffset, beforeDragging := m.scrollview.ScrollOffset(), m.scrollview.IsDragging()
	_, cmd := m.scrollview.Update(msg)
	if m.scrollview.ScrollOffset() != beforeOffset || m.scrollview.IsDragging() != beforeDragging {
		m.CancelHover()
		m.visualGeneration++
	}
	return tea.Batch(cmd, m.syncBackgroundAnimation())
}

// Update handles messages and updates the component state.
func (m *model) Update(msg tea.Msg) (layout.Model, tea.Cmd) {
	defer func() {
		if !m.presentationActive {
			m.StopAnimation()
		}
	}()
	_, cmd := m.update(msg)
	return m, tea.Batch(cmd, m.ReconcileLayout())
}

func (m *model) update(msg tea.Msg) (layout.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case messages.TodosSnapshotMsg:
		if msg.Err == nil {
			m.todoScope = msg.Scope
			_ = m.SetTodos(&tools.ToolCallResult{Meta: msg.Todos})
		}
		return m, nil
	case messages.PlanSidebarDataMsg:
		m.setPlans(msg)
		return m, nil
	case gitBranchChangedMsg:
		m.gitBranchName = string(msg)
		m.invalidateCache()
		return m, waitForGitBranch(m.gitBranchWatcher)
	case tea.WindowSizeMsg:
		cmd := m.SetSize(msg.Width, msg.Height)
		return m, cmd
	case tea.MouseMotionMsg:
		if msg.Button != tea.MouseNone || msg.X-m.xPos != m.lastTodoClick.x || msg.Y-m.yPos != m.lastTodoClick.y {
			m.ResetTodoClick()
		}
		if msg.X-m.xPos != m.branchCapture.x || msg.Y-m.yPos != m.branchCapture.y {
			m.branchCapture = branchCapture{}
		}
		if m.mode != ModeVertical || (m.footerHeight() > 0 && msg.Y-m.yPos == m.height-1) {
			hoverCmd := m.updateRegionHover(msg.X-m.xPos, msg.Y-m.yPos)
			return m, hoverCmd
		}
		cmd := m.updateScrollviewMouse(msg)
		if msg.X-m.xPos < m.layoutCfg.PaddingLeft || msg.X-m.xPos >= m.layoutCfg.PaddingLeft+m.contentWidth(m.cachedNeedsScrollbar) || msg.Y-m.yPos < 0 || msg.Y-m.yPos >= m.viewportHeight() {
			cmd = tea.Batch(cmd, m.ClearSubagentHover())
		} else {
			m.updateSubagentHover(msg.Y - m.yPos)
			cmd = tea.Batch(cmd, m.updateRegionHover(msg.X-m.xPos, msg.Y-m.yPos))
		}
		return m, cmd
	case tea.MouseClickMsg:
		if msg.Button != tea.MouseLeft {
			m.ResetTodoClick()
		}
		if msg.X-m.xPos != m.branchCapture.x || msg.Y-m.yPos != m.branchCapture.y {
			m.branchCapture = branchCapture{}
		}
		if msg.Button == tea.MouseLeft {
			if cmd, handled := m.todoClick(msg.X-m.xPos, msg.Y-m.yPos); handled {
				return m, cmd
			}
			if control, ok := m.backgroundControlAt(msg.X-m.xPos, msg.Y-m.yPos); ok {
				cmd := m.toggleBackgroundControl(control)
				return m, cmd
			}
			control, explicit := m.treeControlAt(msg.X-m.xPos, msg.Y-m.yPos)
			if !explicit {
				control, _ = m.subagentDisclosureAt(msg.X-m.xPos, msg.Y-m.yPos)
			}
			if explicit || control.id != "" {
				if explicit && !control.whole {
					m.branchCapture = branchCapture{id: control.id, x: msg.X - m.xPos, y: msg.Y - m.yPos}
					if node, found := subagentview.Find(m.subagentNodes, control.id); found {
						m.branchCapture.parent = node.Node.Parent
						m.branchCapture.sessionID = node.Node.SessionID
					}
				}
				cmd := m.toggleTreeControl(control)
				return m, cmd
			}
		}
		if m.mode == ModeVertical {
			cmd := m.updateScrollviewMouse(msg)
			return m, cmd
		}
		return m, nil
	case tea.MouseReleaseMsg, messages.WheelCoalescedMsg:
		if release, ok := msg.(tea.MouseReleaseMsg); !ok || release.X-m.xPos != m.lastTodoClick.x || release.Y-m.yPos != m.lastTodoClick.y {
			m.ResetTodoClick()
		}
		if release, ok := msg.(tea.MouseReleaseMsg); ok && (release.X-m.xPos != m.branchCapture.x || release.Y-m.yPos != m.branchCapture.y) {
			m.branchCapture = branchCapture{}
		}
		if m.mode == ModeVertical {
			cmd := m.updateScrollviewMouse(msg)
			return m, cmd
		}
		return m, nil
	case *runtime.TokenUsageEvent:
		m.SetTokenUsage(msg)
		return m, nil
	case *runtime.BudgetUsageEvent:
		// The budget is per-run and shared by every sub-session, so the
		// latest event always describes the whole run regardless of which
		// session emitted it. Keep one snapshot rather than a per-session
		// map — summing across sessions would double-count the wallet.
		m.budgetUsage = msg
		return m, nil
	case *runtime.SessionCompactionEvent:
		// The "compacting…" gauge describes the displayed session only: a
		// targeted compaction of a session that is not currently shown
		// (e.g. an idle background agent session) must not flip it. Events
		// without a session ID, or arriving before any session is known,
		// keep the legacy behavior.
		if active := m.activeSessionID(); active != "" && msg.SessionID != "" && msg.SessionID != active {
			return m, nil
		}
		m.compacting = msg.Status == "started"
		m.invalidateCache()
		if m.compacting {
			cmd := m.startSpinner()
			return m, cmd
		}
		m.stopSpinner()
		return m, nil
	case *runtime.RAGIndexingStartedEvent:
		// Ignore if stream was cancelled (stale event from before cancellation)
		if m.streamCancelled {
			return m, nil
		}
		// Use composite key: "ragName/strategyName" to differentiate strategies within same RAG manager
		key := msg.RAGName + "/" + msg.StrategyName
		slog.Debug("Sidebar received RAG indexing started event", "rag", msg.RAGName, "strategy", msg.StrategyName, "key", key)
		state := &ragIndexingState{
			spinner: m.spinner.Reset(),
		}
		m.ragIndexing[key] = state
		m.invalidateCache()
		return m, state.spinner.Init()
	case *runtime.RAGIndexingProgressEvent:
		key := msg.RAGName + "/" + msg.StrategyName
		slog.Debug("Sidebar received RAG indexing progress event", "rag", msg.RAGName, "strategy", msg.StrategyName, "current", msg.Current, "total", msg.Total)
		if state, exists := m.ragIndexing[key]; exists {
			state.current = msg.Current
			state.total = msg.Total
			m.invalidateCache()
		}
		return m, nil
	case *runtime.RAGIndexingCompletedEvent:
		key := msg.RAGName + "/" + msg.StrategyName
		slog.Debug("Sidebar received RAG indexing completed event", "rag", msg.RAGName, "strategy", msg.StrategyName)
		if state, exists := m.ragIndexing[key]; exists {
			state.spinner.Stop()
			delete(m.ragIndexing, key)
			m.invalidateCache()
		}
		return m, nil
	case *runtime.ToolCallEvent:
		// Tool call started - ensure working agent is set
		if msg.AgentName != "" {
			m.workingAgent = msg.AgentName
			m.invalidateCache()
		}
		// A tool call is useful activity: it acknowledges the outbound
		// transfer box of the hop targeting this agent (models may call a
		// tool without emitting any text first).
		activityCmd := m.SetAgentActivity(msg.AgentName)
		cmd := m.startSpinner()
		return m, tea.Batch(cmd, activityCmd)
	case *runtime.ToolCallResponseEvent:
		// Tool response received - ensure working agent is set (in case stream events were missed)
		if msg.AgentName != "" {
			m.workingAgent = msg.AgentName
			m.invalidateCache()
		}
		cmd := m.startSpinner()
		return m, cmd
	case *runtime.SessionTitleEvent:
		if msg.Status == "started" {
			cmd := m.SetTitleRegenerating(true)
			return m, cmd
		}
		// Clear regenerating state now that title generation is done
		if m.titleRegenerating {
			m.titleRegenerating = false
			m.stopSpinner()
		}
		// Only update title and mark as generated if a non-empty title was provided
		if msg.Title != "" {
			m.sessionTitle = msg.Title
			m.titleGenerated = true
		}
		m.invalidateCache()
		return m, nil
	case *runtime.StreamStartedEvent:
		// New stream starting - reset cancelled flag and enable spinner
		m.streamCancelled = false
		m.workingAgent = msg.AgentName
		// Track the active session via a stack: the outermost stream owns the
		// main session; nested sub-agent streams are pushed on top so their
		// usage is shown while they run, then popped when they stop.
		if len(m.sessionStack) == 0 {
			m.rootSessionID = msg.SessionID
		} else {
			m.costParents[msg.SessionID] = m.sessionStack[len(m.sessionStack)-1]
		}
		m.sessionStack = append(m.sessionStack, msg.SessionID)
		m.syncBackgroundDefaultOpen()
		m.invalidateCache()
		cmd := m.startSpinner()
		return m, cmd
	case *runtime.StreamStoppedEvent:
		m.workingAgent = ""
		if n := len(m.sessionStack); n > 0 {
			m.sessionStack = m.sessionStack[:n-1]
		}
		if len(m.sessionStack) == 0 {
			m.syncBackgroundDefaultOpen()
			// The outermost stream ended: no delegation can outlive it. Drop
			// any presentation that outlasted its timers — e.g. on a
			// background tab whose tick commands were discarded.
			m.clearTransferPresentation()
		}
		m.invalidateCache()
		m.stopSpinner() // Will only stop if no other state needs it
		return m, nil
	case *runtime.AgentInfoEvent:
		cmd := m.SetAgentInfo(msg.AgentName, msg.Model, msg.Description, msg.ContextLimit, msg.CompactionModel, msg.PrimaryContextLimit)
		return m, cmd
	case *runtime.TeamInfoEvent:
		m.SetTeamInfo(msg.AvailableAgents)
		return m, nil
	case *runtime.SubagentTreeEvent:
		cmd := m.SetSubagentTree(msg.Snapshot)
		return m, cmd
	case *runtime.BackgroundProcessesEvent:
		cmd := m.SetBackgroundProcesses(msg.SessionID, msg.Processes)
		return m, cmd
	case *runtime.AgentSwitchingEvent:
		// Standalone dispatch: no routing identity exists at this level, so
		// the presentation timers fire as plain ticks — correct for a
		// single-page setup. The multi-tab chat page intercepts this event
		// and routes the timers to its own tab instead.
		res := m.SetAgentSwitching(msg.Switching, msg.FromAgent, msg.ToAgent)
		cmds := []tea.Cmd{res.Cmd}
		for _, timer := range res.Timers {
			cmds = append(cmds, timer.Cmd())
		}
		return m, tea.Batch(cmds...)
	case transferTimerMsg:
		cmd := m.handleTransferTimer(msg)
		return m, cmd
	case *runtime.ToolsetInfoEvent:
		// Ignore loading state if stream was cancelled (stale event from before cancellation)
		if m.streamCancelled && msg.Loading {
			return m, nil
		}
		m.SetToolsetInfo(msg.AvailableTools, msg.Loading)
		if msg.Loading {
			cmd := m.startSpinner()
			return m, cmd
		}
		m.stopSpinner() // Will only stop if no other state needs it
		return m, nil
	case messages.StreamCancelledMsg:
		// Clear all spinner-driving state when stream is cancelled via ESC
		m.streamCancelled = true
		m.workingAgent = ""
		m.sessionStack = nil
		m.syncBackgroundDefaultOpen()
		m.clearTransferPresentation()
		m.toolsLoading = false
		m.titleRegenerating = false
		m.compacting = false
		// Force-stop main spinner if it was active (state is now cleared)
		if m.spinnerActive && !m.needsSpinner() {
			m.spinnerActive = false
			m.spinner.Stop()
		}
		// Stop and clear any in-flight RAG indexing spinners
		for k, state := range m.ragIndexing {
			state.spinner.Stop()
			delete(m.ragIndexing, k)
		}
		m.invalidateCache()
		return m, nil
	case messages.SessionToggleChangedMsg:
		m.invalidateCache()
		return m, nil
	case messages.ThemeChangedMsg:
		// Theme changed - recreate spinners with new colors
		// The spinner pre-renders frames with colors, so we need to recreate it
		var cmds []tea.Cmd

		// Recreate main spinner
		wasActive := m.spinnerActive
		if wasActive {
			m.spinner.Stop()
		}
		m.spinner = spinner.New(m.ar, spinner.ModeSpinnerOnly, styles.SpinnerDotsHighlightStyle)
		if wasActive {
			cmd := m.spinner.Init()
			m.spinnerActive = true
			cmds = append(cmds, cmd)
		}

		// Recreate all RAG indexing spinners
		for _, state := range m.ragIndexing {
			state.spinner.Stop()
			state.spinner = spinner.New(m.ar, spinner.ModeSpinnerOnly, styles.SpinnerDotsHighlightStyle)
			cmds = append(cmds, state.spinner.Init())
		}

		// Recreate the subagent row spinner (its frames embed theme styling).
		if m.subagentSpinnerOn {
			m.subagentSpinner.Stop()
			m.subagentSpinner = spinner.New(m.ar, spinner.ModeSpinnerOnly, styles.SpinnerDotsHighlightStyle)
			cmds = append(cmds, m.subagentSpinner.Init())
		} else {
			m.subagentSpinner = spinner.New(m.ar, spinner.ModeSpinnerOnly, styles.SpinnerDotsHighlightStyle)
		}

		m.todoComp.InvalidateCache() // Cached todo lines embed theme styling
		m.backgroundRowCache = nil
		m.invalidateCache() // Theme affects all styling
		return m, tea.Batch(cmds...)
	default:
		if tick, ok := msg.(animation.TickMsg); ok {
			if m.scrollview.UpdateAnimation(tick) {
				m.invalidateAnimation()
			}
			m.tickHover(tick)
			m.tickPlacement(tick)
		}
		var cmds []tea.Cmd
		needsInvalidate := false
		spinnerFrameChanged := false
		if tick, ok := msg.(animation.TickMsg); ok {
			m.tickBackgroundProcesses(tick)
			// All sidebar spinners (including RAG Reset copies) use Chat in
			// ModeSpinnerOnly. RawFrame already reads the accepted runtime clock,
			// so comparing it around Update would miss changes. Compare the local
			// glyph at the tick bounds instead of the shared Dirty marker, which
			// may have been set by another component or our hover/placement paths.
			before, after := tick.ElapsedBounds()
			spinnerFrameChanged = animation.Chat.FrameAt(before) != animation.Chat.FrameAt(after)
		}

		// Keep the rail cadence independent of the shared tick frequency.
		if tick, isTick := msg.(animation.TickMsg); isTick && m.transferAnimation.IsActive() {
			before := m.transferPhase()
			beforeTime, afterTime := tick.ElapsedBounds()
			m.transferAnimationElapsed += afterTime - beforeTime
			if before != m.transferPhase() {
				needsInvalidate = true
				tick.MarkDirty()
			}
		}

		// Update main spinner when tools are loading, agent is working, or title is regenerating
		if m.toolsLoading || m.workingAgent != "" || m.titleRegenerating || m.gitLoading {
			model, cmd := m.spinner.Update(msg)
			m.spinner = model.(spinner.Spinner)
			cmds = append(cmds, cmd)
			if spinnerFrameChanged {
				m.git.spinnerFrame = m.spinner.RawFrame()
			}
			needsInvalidate = needsInvalidate || spinnerFrameChanged
		}

		// Update each RAG indexing spinner
		for _, state := range m.ragIndexing {
			model, cmd := state.spinner.Update(msg)
			state.spinner = model.(spinner.Spinner)
			cmds = append(cmds, cmd)
			needsInvalidate = needsInvalidate || spinnerFrameChanged
		}

		// Update the shared subagent row spinner while any subagent runs.
		if m.subagentSpinnerOn {
			model, cmd := m.subagentSpinner.Update(msg)
			m.subagentSpinner = model.(spinner.Spinner)
			cmds = append(cmds, cmd)
			needsInvalidate = needsInvalidate || spinnerFrameChanged
		}

		if needsInvalidate {
			m.invalidateAnimation()
		}

		return m, tea.Batch(cmds...)
	}
}

func (m *model) syncViewState() {
	generation := styles.ThemeGeneration()
	if generation != m.themeGeneration {
		m.themeGeneration = generation
		m.titleInput.SetStyles(styles.DialogInputStyle)
		m.todoComp.InvalidateCache()
		m.invalidateCache()
	}
	if agent := m.activeAgentName(); agent != m.renderedActiveAgent {
		m.renderedActiveAgent = agent
		m.invalidateCache()
	}
}

// CacheStats reports invalidation calls and content render passes, not cached
// viewport composition. Cold scrollbar probes count as separate render passes.
func (m *model) CacheStats() (invalidations, renders uint64) {
	return m.cacheInvalidations, m.sectionRenders
}

func (m *model) VisualGeneration() uint64 {
	return m.visualGeneration + styles.ThemeGeneration()
}

// View renders the component
func (m *model) View() string {
	if m.mode == ModeVertical && (m.height <= 0 || m.width <= 0) {
		return ""
	}
	if m.placement == nil {
		m.syncViewState()
	}
	var content string
	if m.mode == ModeVertical {
		if m.placement != nil {
			content = m.placementView()
		} else {
			content = m.verticalView()
		}
	} else {
		content = m.collapsedView()
	}

	// Apply horizontal padding
	if m.layoutCfg.PaddingLeft > 0 || m.layoutCfg.PaddingRight > 0 {
		leftPad := strings.Repeat(" ", m.layoutCfg.PaddingLeft)
		rightPad := strings.Repeat(" ", m.layoutCfg.PaddingRight)
		lines := strings.Split(content, "\n")
		for i, line := range lines {
			lines[i] = leftPad + line + rightPad
		}
		content = strings.Join(lines, "\n")
	}

	if m.mode != ModeVertical {
		return content
	}
	lines := strings.Split(content, "\n")
	for i := range lines {
		lines[i] = ansi.Truncate(lines[i], max(0, m.width), "")
	}
	return strings.Join(lines, "\n")
}

// starIndicator returns the star indicator string based on starred status.
// Returns empty string if session has no content yet.
func (m *model) starIndicator() string {
	if !m.sessionHasContent {
		return ""
	}
	return styles.StarIndicator(m.sessionStarred)
}

// computeCollapsedViewModel builds the view model for collapsed mode.
// This extracts data from the model and computes layout decisions,
// keeping the model's state separate from rendering concerns.
func (m *model) computeCollapsedViewModel(contentWidth int) CollapsedViewModel {
	star := m.starIndicator()

	var titleWithStar string
	switch {
	case m.editingTitle:
		titleWithStar = star + m.titleInput.View()
	case m.titleRegenerating:
		titleWithStar = star + styles.SpinnerDotsHighlightStyle.Render(m.spinner.RawFrame()) + styles.MutedStyle.Render(" Generating title…")
	default:
		titleWithStar = star + m.sessionTitle
	}
	vm := CollapsedViewModel{
		TitleWithStar:     titleWithStar,
		WorkingIndicator:  m.workingIndicatorCollapsed(),
		WorkingDir:        m.workingDirLine(),
		Branch:            m.branchLine(contentWidth),
		Yolo:              m.yoloIndicator(contentWidth),
		AgentIdentity:     styles.AgentIdentityStyle(m.activeAgentName(), false).Render(m.activeAgentName()),
		ModelInfo:         m.activeModelInfo(contentWidth),
		Thinking:          m.activeThinkingLabel(),
		CanCycleThinking:  m.activeModelDetails().ThinkingControl().CanCycle,
		InfoLine:          m.collapsedInfoLine(contentWidth),
		BackgroundSummary: m.backgroundSummaryCollapsed(),
		PlansSummary:      toolcommon.TruncateText(m.plansSummary(), contentWidth),
		ContentWidth:      contentWidth,
	}
	if !m.sectionVisibility.HideUsage && m.usageReady {
		vm.UsageSummary = m.tokenUsageSummary()
	}

	titleWidth := lipgloss.Width(vm.TitleWithStar)
	wiWidth := lipgloss.Width(vm.WorkingIndicator)
	wdWidth := lipgloss.Width(vm.WorkingDir)
	usageWidth := lipgloss.Width(vm.UsageSummary)

	// Title and indicator fit on one line if:
	// - editing mode (input is constrained to fit in collapsed mode), OR
	// - no working indicator AND title fits, OR
	// - both fit together with gap
	vm.TitleAndIndicatorOnOneLine = m.editingTitle ||
		(vm.WorkingIndicator == "" && titleWidth <= contentWidth) ||
		(vm.WorkingIndicator != "" && titleWidth+minGap+wiWidth <= contentWidth)
	vm.WdAndUsageOnOneLine = vm.Branch == "" && wdWidth+minGap+usageWidth <= contentWidth

	return vm
}

// CollapsedHeight returns the number of lines needed for collapsed mode.
func (m *model) CollapsedHeight(outerWidth int) int {
	contentWidth := max(outerWidth-m.layoutCfg.PaddingLeft-m.layoutCfg.PaddingRight, 1)
	return m.computeCollapsedViewModel(contentWidth).LineCount()
}

// collapsedInfoLine returns a one-line summary of the agents, tools, and
// todos sections for the collapsed band, honoring section visibility.
func (m *model) collapsedInfoLine(contentWidth int) string {
	var parts []string
	appendPart := func(part string) {
		if part != "" {
			parts = append(parts, part)
		}
	}

	if !m.sectionVisibility.HideAgents {
		appendPart(m.agentSummaryCollapsed())
		appendPart(m.transferSummaryCollapsed(contentWidth))
	}

	if len(m.backgroundProcesses) > 0 {
		appendPart(m.backgroundSummaryCollapsed())
	}

	if !m.sectionVisibility.HideTodos {
		appendPart(m.todosSummaryCollapsed())
	}

	return strings.Join(parts, styles.MutedStyle.Render(" · "))
}

// agentSummaryCollapsed renders the active identity; model metadata has its own rows.
func (m *model) agentSummaryCollapsed() string {
	name := m.sessionState.CurrentAgentName()
	if name == "" {
		return ""
	}

	return styles.AgentIdentityStyle(name, false).Render("▶ " + name)
}

// transferSummaryCollapsed renders the visible transfer presentation for the
// collapsed band: the box title (Transfer/Return) in muted style followed by
// the same animated from ─●─► to relation as the vertical box. The whole
// summary is budgeted to contentWidth — overflowing names are truncated by
// the shared relation renderer — so the band's height estimate stays honest
// even with long or wide (CJK) agent names.
func (m *model) transferSummaryCollapsed(contentWidth int) string {
	pres, ok := m.visibleTransfer()
	if !ok {
		return ""
	}
	title := pres.title + " "
	avail := contentWidth - lipgloss.Width(title)
	if avail < transferRailCells+1 {
		// No room for even the bare rail after the title: drop the title.
		return m.transferRelationLine(pres, max(0, contentWidth))
	}
	return styles.MutedStyle.Render(title) + m.transferRelationLine(pres, avail)
}

// todosSummaryCollapsed renders the completed/total todo counts with the
// same status icons as the vertical TO-DO tab.
func (m *model) todosSummaryCollapsed() string {
	completed, total := m.todoComp.Counts()
	if total == 0 {
		return ""
	}

	var icon string
	switch completed {
	case total:
		icon = styles.CompletedStyle.Render("✓")
	case 0:
		icon = styles.ToBeDoneStyle.Render("◯")
	default:
		icon = styles.InProgressStyle.Render("◔")
	}
	// The collapsed band has no pointer region for this summary, so it stays a static muted line.
	return icon + styles.MutedStyle.Render(fmt.Sprintf(" %d/%d todos", completed, total))
}

func (m *model) collapsedView() string {
	m.sectionRenders++
	vm := m.computeCollapsedViewModel(m.contentWidth(false))
	vm.WorkingDir = m.hoverText(vm.WorkingDir, "directory")
	if vm.CanCycleThinking {
		vm.Thinking = m.hoverText(vm.Thinking, "thinking-level")
	}
	if vm.ModelInfo != "" {
		lines := strings.Split(vm.ModelInfo, "\n")
		for i := range lines {
			lines[i] = m.hoverText(lines[i], "model")
		}
		vm.ModelInfo = strings.Join(lines, "\n")
	}
	cut := min(m.usageContextSegWidth, lipgloss.Width(vm.UsageSummary))
	vm.UsageSummary = m.hoverText(ansi.Cut(vm.UsageSummary, 0, cut), "context") + m.hoverText(ansi.Cut(vm.UsageSummary, cut, lipgloss.Width(vm.UsageSummary)), "cost")
	return RenderCollapsedView(vm)
}

func (m *model) verticalView() string {
	contentWidthNoScroll := m.contentWidth(false)

	// Use cached render if available and width hasn't changed
	if !m.cacheDirty && len(m.cachedLines) > 0 && m.cachedWidth == contentWidthNoScroll {
		return m.renderFromCache()
	}

	// Animation-only fast path: when only a spinner frame changed, the line count
	// and scrollbar visibility are unchanged, so reuse the cached scrollbar
	// decision and render the sections a single time instead of the two-pass probe.
	if !m.layoutDirty && len(m.cachedLines) > 0 && m.cachedWidth == contentWidthNoScroll {
		width := contentWidthNoScroll
		if m.cachedNeedsScrollbar {
			width = m.contentWidth(true)
		}
		m.cachedLines = m.renderSections(width)
		m.cacheDirty = false
		return m.renderFromCache()
	}

	// Two-pass rendering: first check if scrollbar is needed
	// Pass 1: render without scrollbar to count lines
	lines := m.renderSections(contentWidthNoScroll)
	totalLines := len(lines)
	needsScrollbar := totalLines > m.viewportHeight()

	// Pass 2: if scrollbar needed, re-render with narrower content width
	if needsScrollbar {
		contentWidthWithScroll := m.contentWidth(true)
		lines = m.renderSections(contentWidthWithScroll)
	}

	// Cache the rendered lines
	m.cachedLines = lines
	m.cachedWidth = contentWidthNoScroll
	m.cachedNeedsScrollbar = needsScrollbar
	m.cacheDirty = false
	m.layoutDirty = false

	return m.renderFromCache()
}

// renderFromCache renders the sidebar from cached lines using the scrollview
// component which guarantees fixed-width output and a pinned scrollbar.
func (m *model) renderFromCache() string {
	// Compute the scrollview region width: content + gap + scrollbar (if needed)
	regionWidth := m.contentWidth(m.cachedNeedsScrollbar)
	if m.cachedNeedsScrollbar {
		regionWidth += m.layoutCfg.ScrollbarGap + scrollbar.Width
	}

	m.scrollview.SetSize(regionWidth, m.viewportHeight())
	lines := slices.Clone(m.cachedLines)
	for y, member := range m.teamRows {
		lines[y] = m.hoverText(lines[y], "teammate:"+member.name)
	}
	if m.git.loading() && m.mode == ModeVertical && m.gitStart >= 0 {
		lines[m.gitStart] = m.git.summaryFrame(m.contentWidth(m.cachedNeedsScrollbar), m.spinner.RawFrame(), m.hoverValues)
	}
	for i, meta := range m.queueRows {
		if y := m.queueStart + i; meta.turnID != "" && y < len(lines) {
			lines[y] = m.actionRowText(lines[y], "queue:"+meta.turnID+":", meta.first, false)
		}
	}
	for y := m.todoSummaryLine + 2; m.todoSummaryLine >= 0 && y < m.todoEnd; y++ {
		line := y - m.todoSummaryLine - 2
		if item, ok := m.todoComp.TodoAtLine(line); ok {
			lines[y] = m.actionRowText(lines[y], "todo:"+item.ID+":", m.todoComp.ControlsAtLine(line), true)
		}
	}
	m.scrollview.SetContent(lines, len(lines))

	content := ""
	if m.viewportHeight() > 0 {
		content = m.scrollview.View()
		if content == "" {
			content = strings.Repeat("\n", m.viewportHeight()-1)
		}
	}
	if m.footerHeight() > 0 {
		if m.viewportHeight() > 0 {
			content += "\n"
		}
		content += strings.Repeat("\n", m.footerGapHeight()) + m.footerView(m.contentWidth(false))
	}
	return content
}

// renderSections renders all sidebar sections and returns them as lines.
// Rows are continuous; each appendSection call records its actual start so
// click zones share the render geometry.
// On animation-only frames (layout clean, sectionCache warm) it re-renders
// just the sections whose content can change frame-to-frame — the ticking
// spinners and the hoverable subagent rows — and serves the rest from
// sectionCache, so an idle parent watching a working subagent costs one small
// section per frame instead of the whole sidebar.
func (m *model) renderSections(contentWidth int) []string {
	m.sectionRenders++
	m.syncViewState()
	if m.sectionCache == nil || m.sectionCacheWidth != contentWidth {
		m.sectionCache = map[string]string{}
		m.sectionCacheWidth = contentWidth
	}

	var lines []string
	var breathingBefore []int
	markBlock := func() {
		if len(lines) > 0 {
			breathingBefore = append(breathingBefore, len(lines))
		}
	}

	appendSection := func(section string) int {
		if section == "" {
			return len(lines)
		}

		start := len(lines)
		lines = append(lines, strings.Split(section, "\n")...)
		return start
	}

	// cached returns the section's previous render unless it is animated or not cached yet.
	cached := func(name string, animated bool, render func(int) string) string {
		if !animated {
			if cachedSection, ok := m.sectionCache[name]; ok {
				return cachedSection
			}
		}
		if m.sectionRenderCounts == nil {
			m.sectionRenderCounts = make(map[string]uint64)
		}
		m.sectionRenderCounts[name]++
		section := render(contentWidth)
		m.sectionCache[name] = section
		return section
	}

	appendSection(cached("session", m.titleRegenerating, m.sessionInfo))
	m.workingDirRow = m.workingDirBodyRow
	if m.workingDirRow > 0 {
		breathingBefore = append(breathingBefore, m.workingDirRow)
	}

	// Track the Token Usage reading line and budget lines while excluding the title.
	m.usageReadingLine, m.usageSectionEnd = -1, -1
	if !m.sectionVisibility.HideUsage {
		usageSection := cached("usage", false, m.tokenUsage)
		if usageSection != "" {
			markBlock()
			sectionStart := appendSection(usageSection)
			m.usageReadingLine = sectionStart
			m.usageSectionEnd = len(lines)
		}
	}
	// Keep canonical identity directly above the model and provider/reasoning,
	// below the complete context/cost block. It is not an agent-switch target.
	m.agentIdentityRow = -1
	if m.activeAgentName() != "" || m.activeModelInfo(contentWidth) != "" {
		markBlock()
	}
	if m.activeAgentName() != "" {
		m.agentIdentityRow = appendSection(m.agentIdentityView(contentWidth))
	}
	m.modelStart = appendSection(m.modelView(contentWidth))
	m.modelEnd = len(lines)
	m.teamHeader, m.teamSaveRow, m.teamRows = -1, -1, nil
	if !m.sectionVisibility.HideAgents && (len(m.availableAgents) > 1 || m.teamSaveRevision != "") {
		markBlock()
		m.teamHeader = appendSection(m.teamSummary(contentWidth))
		if m.teamExpanded {
			m.teamRows = make(map[int]teamRosterRow)
			for _, member := range m.availableAgents {
				if member.Name == "" || member.Name == m.activeAgentName() {
					continue
				}
				lines = append(lines, "")
				for part, line := range m.teammateLines(member, contentWidth) {
					m.teamRows[len(lines)] = teamRosterRow{member.Name, part}
					lines = append(lines, line)
				}
			}
			if m.teamSaveRevision != "" {
				m.teamSaveRow = appendSection(m.teamSaveButton(contentWidth))
			}
		}
	}
	if len(m.queuedMessages) > 0 {
		markBlock()
	}
	m.queueStart = appendSection(cached("queue", false, m.queueSection))
	m.queueEnd = len(lines)
	if len(m.queuedMessages) > 0 {
		markBlock()
	}

	// The canonical root stays fixed while the active model may follow a transfer.
	treeSection := cached("subagents", true, m.subagentsInfo)
	if treeSection != "" {
		markBlock()
	}
	subagentSectionStart := appendSection(treeSection)
	m.treeSectionStart = subagentSectionStart
	m.summaryLine = subagentSectionStart
	if m.parentAgent != "" {
		m.summaryLine += 2
	}
	m.buildSubagentHoverZones(subagentSectionStart)
	m.agentClickZones = make(map[int]string)
	if m.delegationRootLine >= 0 {
		m.agentClickZones[subagentSectionStart+m.delegationRootLine] = m.delegationRootName()
	}
	for row, agent := range m.transferAgentLines {
		m.agentClickZones[subagentSectionStart+row] = agent
	}

	m.backgroundHeader, m.backgroundMoreLine = -1, -1
	m.backgroundStart, m.backgroundEnd = -1, -1
	backgroundSection := cached("background", false, m.backgroundInfo)
	if backgroundSection != "" {
		markBlock()
		sectionStart := appendSection(backgroundSection)
		m.registerBackgroundGeometry(sectionStart)
	}

	m.gitStart, m.gitEnd = -1, -1
	gitSection := cached("git", false, func(w int) string { return strings.Join(m.git.lines(w, m.hoverValues), "\n") })
	if gitSection != "" {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		m.gitStart = appendSection(gitSection)
		m.gitEnd = len(lines)
	}

	m.todoSummaryLine, m.todoEnd = -1, -1
	if _, total := m.todoComp.Counts(); !m.sectionVisibility.HideTodos && total > 0 {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		m.todoSummaryLine = appendSection(m.todoSummary(contentWidth))
		if !m.todosCollapsed {
			lines = append(lines, "")
			appendSection(cached("todos", false, func(w int) string {
				indent := min(2, max(0, w-1))
				m.todoComp.SetSize(max(1, w-indent))
				body := strings.Split(m.todoComp.RenderBody(), "\n")
				for i := range body {
					body[i] = strings.Repeat(" ", indent) + ansi.Truncate(body[i], w-indent, "")
				}
				return strings.Join(body, "\n")
			}))
		}
		m.todoEnd = len(lines)
	}

	m.planStart, m.planEnd, m.planZones = 0, 0, nil
	if m.hasPlansSection() {
		section, zones := m.plansSection(contentWidth)
		if len(lines) > 0 {
			markBlock()
		}
		m.planStart = len(lines)
		appendSection(section)
		m.planEnd = len(lines)
		m.planZones = zones
	}

	lines = m.addBreathingRows(lines, breathingBefore)
	m.rebuildPlanClickZones()
	m.decoratePane(lines, contentWidth)
	return lines
}

// ragStrategyInfo holds a parsed RAG strategy entry
type ragStrategyInfo struct {
	strategyName string
	state        *ragIndexingState
}

// groupedRAGIndexing returns RAG indexing states grouped and sorted by RAG name and strategy
func (m *model) groupedRAGIndexing() (ragNames []string, ragGroups map[string][]ragStrategyInfo) {
	ragGroups = make(map[string][]ragStrategyInfo)

	for key, state := range m.ragIndexing {
		parts := strings.Split(key, "/")
		if len(parts) == 2 {
			ragName := parts[0]
			ragGroups[ragName] = append(ragGroups[ragName], ragStrategyInfo{parts[1], state})
		}
	}

	// Sort RAG names and strategies for stable display
	ragNames = slices.Sorted(maps.Keys(ragGroups))
	for _, name := range ragNames {
		slices.SortFunc(ragGroups[name], func(a, b ragStrategyInfo) int {
			return strings.Compare(a.strategyName, b.strategyName)
		})
	}

	return ragNames, ragGroups
}

// workingIndicatorCollapsed returns a single-line version of the working indicator for collapsed mode
func (m *model) workingIndicatorCollapsed() string {
	var labels []string

	ragNames, ragGroups := m.groupedRAGIndexing()
	for _, ragName := range ragNames {
		strategies := ragGroups[ragName]
		displayRagName := strings.ReplaceAll(ragName, "_", " ")

		labels = append(labels, "Indexing "+styles.BoldStyle.Render(displayRagName))

		for _, strategy := range strategies {
			displayStratName := strings.ReplaceAll(strategy.strategyName, "-", " ")
			progress := m.formatProgress(strategy.state)
			labels = append(labels, fmt.Sprintf("  • %s%s", styles.BoldStyle.Render(displayStratName), progress))
		}
	}

	if len(labels) == 0 {
		return ""
	}

	return styles.ActiveStyle.Render(styles.SpinnerDotsHighlightStyle.Render(m.spinner.RawFrame()) + " " + strings.Join(labels, " | "))
}

func (m *model) formatProgress(state *ragIndexingState) string {
	if state.total > 0 {
		return fmt.Sprintf(" [%d/%d]", state.current, state.total)
	}
	return ""
}

// usageStats holds aggregated usage statistics across all sessions, computed
// once so both tokenUsage (vertical) and tokenUsageSummary (collapsed) can
// reuse the values without duplicating the computation logic.
type usageStats struct {
	tokens       int64
	contextPct   string
	contextLevel styles.ContextGaugeLevel
	totalCost    float64
	sessionCount int
}

func (m *model) computeUsageStats() usageStats {
	var s usageStats
	s.totalCost = m.SubtreeCost()
	s.sessionCount = len(m.sessionUsage)
	s.tokens, _ = m.activeSessionTokens()
	s.contextPct = m.contextPercent()
	if usage, ok := m.activeSessionUsage(); ok {
		s.contextLevel = usageGaugeLevel(usage)
	}
	return s
}

func (m *model) tokenUsage(contentWidth int) string {
	if !m.usageReady {
		return ""
	}
	body := m.tokenUsageLine()
	if b := m.budgetLine(contentWidth); b != "" {
		body += "\n" + b
	}
	return styles.RenderComposite(styles.TabPrimaryStyle.Width(contentWidth), body)
}

// tokenUsageLine renders the usage line shared by the vertical Token Usage
// tab and the collapsed band: token glyph, count, context %, cost, and the
// sub-session count, all with the same styling. The context reading warns as
// it nears the compaction threshold and reads "compacting…" while a
// compaction runs. It also records usageContextSegWidth, the rendered width
// of the context segment (glyph through the %/compacting marker and the ⚠
// capped marker), so HandleClickType can split a click on the reading line
// between the context and cost dialogs.
func (m *model) tokenUsageLine() string {
	s := m.computeUsageStats()

	line := styles.MutedStyle.Render(styles.TokenGlyph+" ") + styles.MutedStyle.Render(toolcommon.FormatTokenCount(s.tokens))
	switch {
	case m.compacting:
		line += " " + styles.WarningStyle.Render("(compacting…)")
	case s.contextPct != "":
		line += " " + contextGaugeStyle(s.contextLevel, styles.MutedStyle).Render("("+s.contextPct+")")
	}

	if m.agentCompactionModel != "" {
		line += " " + styles.WarningStyle.Render("⚠ capped")
	}
	m.usageContextSegWidth = lipgloss.Width(line)

	line += " " + styles.TabAccentStyle.Render(toolcommon.FormatCostUSD(s.totalCost))
	if s.sessionCount > 1 {
		line += " " + styles.MutedStyle.Render(fmt.Sprintf("(%d sub-sessions)", s.sessionCount-1))
	}

	return line
}

// tokenUsageSummary returns the usage line for the collapsed band after a
// session has reported or restored usage.
func (m *model) tokenUsageSummary() string {
	if !m.usageReady {
		return ""
	}
	return m.tokenUsageLine()
}

// budgetLine renders each active budget by name against the ceilings it
// declares, e.g.
//
//	run        $0.12/$0.50 · 12.3K/100.0K · 2m14s/10m
//	shell-work $0.09/$0.10 · 4.3K/20.0K
//
// Only the ceilings the operator configured appear, and an unbudgeted run
// renders nothing. Each reading is colored by the shared gauge bands, so a
// budget nearing its ceiling reads the same way a context gauge nearing
// compaction does.
//
// Per-agent attribution is deliberately not repeated here: the Agents
// section already reports each agent's cost in AgentInfoDetailed mode, so a
// second per-agent breakdown under every budget would be duplicate reading
// in the sidebar's tightest column. The structured per-agent split is still
// carried on the budget_usage event for programmatic consumers.
func (m *model) budgetLine(contentWidth int) string {
	b := m.budgetUsage
	if b == nil || len(b.Budgets) == 0 {
		return ""
	}

	nameWidth := 0
	for _, s := range b.Budgets {
		nameWidth = max(nameWidth, lipgloss.Width(s.Name))
	}
	if limit := contentWidth / 3; limit > 0 && nameWidth > limit {
		nameWidth = limit
	}

	var lines []string
	for _, s := range b.Budgets {
		if line := m.oneBudgetLine(s, nameWidth); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// oneBudgetLine renders a single named budget's totals against its ceilings.
// Returns "" when the budget declares no ceilings at all.
func (m *model) oneBudgetLine(s runtime.BudgetStatus, nameWidth int) string {
	var parts []string
	if s.MaxCost > 0 {
		parts = append(parts, budgetPartStyle(s.Cost, s.MaxCost).Render(
			toolcommon.FormatCostPrecise(s.Cost)+"/"+toolcommon.FormatCostPrecise(s.MaxCost),
		))
	}
	if s.MaxTokens > 0 {
		parts = append(parts, budgetPartStyle(float64(s.Tokens), float64(s.MaxTokens)).Render(
			toolcommon.FormatTokenCount(s.Tokens)+"/"+toolcommon.FormatTokenCount(s.MaxTokens),
		))
	}
	if s.MaxTimeSeconds > 0 {
		parts = append(parts, budgetPartStyle(s.ElapsedSeconds, s.MaxTimeSeconds).Render(
			formatBudgetDuration(s.ElapsedSeconds)+"/"+formatBudgetDuration(s.MaxTimeSeconds),
		))
	}
	if len(parts) == 0 {
		return ""
	}

	name := toolcommon.TruncateText(s.Name, nameWidth)
	line := styles.MutedStyle.Render(padRight(name, nameWidth)) + " " +
		strings.Join(parts, metricSeparator())
	if s.Unpriced {
		// A cost ceiling that cannot see some of the spend is a silent
		// failure otherwise: the reading would look reassuringly low
		// precisely because it is incomplete.
		line += " " + styles.WarningStyle.Render("(unpriced spend)")
	}
	return line
}

func budgetPartStyle(used, limit float64) lipgloss.Style {
	if limit <= 0 {
		return styles.TabAccentStyle
	}
	level := styles.ContextGaugeLevelFor(used/limit, 1)
	return contextGaugeStyle(level, styles.TabAccentStyle)
}

// formatBudgetDuration renders a whole-second reading compactly, dropping
// zero components so a round ceiling reads "10m" and "1h" rather than
// Duration.String's "10m0s" and "1h0m0s" — the budget column is the
// narrowest place in the sidebar to spend characters on trailing zeros.
func formatBudgetDuration(seconds float64) string {
	d := time.Duration(seconds) * time.Second
	if d <= 0 {
		return "0s"
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		if s := int(d.Seconds()) % 60; s != 0 {
			return fmt.Sprintf("%dm%ds", int(d.Minutes()), s)
		}
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		if mn := int(d.Minutes()) % 60; mn != 0 {
			return fmt.Sprintf("%dh%dm", int(d.Hours()), mn)
		}
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
}

func (m *model) delegationRootName() string {
	if m.delegationRoot != nil && m.delegationRoot.Agent != "" {
		return m.delegationRoot.Agent
	}
	if m.subagentRootNode != "" || m.parentAgent != "" || m.parentSessionID != "" {
		return ""
	}
	if len(m.availableAgents) > 0 {
		return m.availableAgents[0].Name
	}
	return m.activeAgentName()
}

func (m *model) activeAgentName() string {
	if name := m.sessionState.CurrentAgentName(); name != "" {
		return name
	}
	return m.currentAgent
}

func (m *model) activeModelIdentity() (modelName, provider string) {
	if details := m.activeModelDetails(); details.ModelID != "" {
		return details.ModelID, details.Provider
	}
	name := m.activeAgentName()
	for _, agent := range m.availableAgents {
		if agent.Name == name {
			modelName, provider = agent.Model, agent.Provider
			break
		}
	}
	if m.agentModel != "" && name == m.currentAgent {
		modelName, provider = m.agentModel, ""
		if p, model, ok := strings.Cut(modelName, "/"); ok {
			provider, modelName = p, model
		}
	}
	return modelName, provider
}

func (m *model) activeModelInfo(contentWidth int) string {
	modelName, provider := m.activeModelIdentity()
	return agentModelInfo(modelName, provider, m.activeModelDetails().ModelName, contentWidth)
}

func agentModelInfo(modelName, provider, display string, contentWidth int) string {
	if modelName == "" {
		return ""
	}
	if display == "" {
		display = modelName
	}
	lines := []string{styles.MutedStyle.Render(toolcommon.TruncateText(display, contentWidth))}
	if provider != "" {
		lines = append(lines, styles.MutedStyle.Render(toolcommon.TruncateText(provider, contentWidth)))
	}
	return strings.Join(lines, "\n")
}

func (m *model) yoloIndicator(contentWidth int) string {
	if !m.sessionState.YoloMode() {
		return ""
	}
	padding := 1
	if contentWidth < 3 {
		padding = 0
	}
	return styles.YoloIndicatorStyle.Reverse(true).Padding(0, padding).Render(toolcommon.TruncateText("YOLO", max(1, contentWidth-2*padding)))
}

func (m *model) sessionInfo(contentWidth int) string {
	star := m.starIndicator()

	var titleLine string
	switch {
	case m.editingTitle:
		// Width was pre-calculated in SetSize, just render
		titleLine = star + m.titleInput.View()
	case m.titleRegenerating:
		// Show spinner while regenerating title
		titleLine = star + styles.SpinnerDotsHighlightStyle.Render(m.spinner.RawFrame()) + styles.MutedStyle.Render(" Generating title…")
	default:
		titleLine = star + m.sessionTitle
	}

	titleWidth := contentWidth

	titleLine = styles.RenderComposite(styles.TabPrimaryStyle.Width(titleWidth), titleLine)
	lines := strings.Split(titleLine, "\n")
	m.workingDirRow = -1
	m.workingDirBodyRow = -1

	// A hidden path contributes no rows.
	if wd := m.workingDirLine(); wd != "" {
		m.workingDirRow = len(lines)
		m.workingDirBodyRow = m.workingDirRow
		lines = append(lines, ansi.Truncate(wd, contentWidth, "…"))
		if m.gitBranchName != "" {
			lines = append(lines, styles.MutedStyle.Render(toolcommon.TruncateText(m.gitBranchName, contentWidth)))
		}
	}

	return strings.Join(lines, "\n")
}

// queueSection renders the queued messages section

// parentLine renders the attached tab's clickable "parent: <agent>" line,
// with the agent name accent-colored (brightened while hovered). Rendered as
// the first row of the Subagents section.
func (m *model) parentLine() string {
	nameStyle := styles.AgentIdentityStyle(m.parentAgent, false)
	return styles.TabPrimaryStyle.Render("parent: ") + m.hoverText(nameStyle.Render(m.parentAgent), "parent:"+m.parentSessionID)
}

// subagentsInfo renders the live subagent swarm: an animated spinner (or
// terminal-state glyph), the agent-colored name, and a right-aligned status
// column showing the node state — or, for the hovered row, the node id beside
// the name and when it was spawned. On an attached tab the section opens with a
// clickable "parent: <agent>" line, separated from the children tree by a blank
// line. It records per-row node ownership (and the parent-line offset) so
// renderSections can register hover/click zones.
func (m *model) prepareTreeInfo(contentWidth int) string {
	m.preparingRows = nil
	m.subagentLineNodes = nil
	m.subagentRowOffset = 0
	m.delegationRootLine = -1
	m.transferAgentLines = make(map[int]string)
	m.treeControls = make(map[int][]treeControl)
	m.agentLineOwners = nil
	if !m.hasTreeContent() {
		if m.parentAgent != "" {
			return ansi.Truncate(m.parentLine(), contentWidth, "…")
		}
		return ""
	}
	lines := []string{}
	if m.parentAgent != "" {
		lines = append(lines, ansi.Truncate(m.parentLine(), contentWidth, "…"), "")
	}
	lines = append(lines, m.hoverText(m.treeSummary(contentWidth), "tree-summary"), "")
	m.subagentRowOffset = len(lines)
	indent := min(2, max(0, contentWidth-1))
	bodyWidth := max(1, contentWidth-indent)
	m.preparingRows = make(map[int]preparedTreeRow)
	renderNode := func(node subagent.NodeSnapshot, guides string, row int) string {
		m.preparingRows[row] = preparedTreeRow{node: node.Node, guides: guides, branch: len(node.Children) > 0}
		return strings.Repeat(" ", indent) + m.subagentRow(node.Node, guides, bodyWidth, row, len(node.Children) > 0)
	}
	var walk func(nodes []subagent.NodeSnapshot, prefix string)
	walk = func(nodes []subagent.NodeSnapshot, prefix string) {
		for i := range nodes {
			last := i == len(nodes)-1
			connector, childPrefix := prefix+"├ ", prefix+"│ "
			if last {
				connector, childPrefix = prefix+"└ ", prefix+"  "
			}
			row := len(lines)
			line := renderNode(nodes[i], connector, row)
			lines = append(lines, line)
			m.subagentLineNodes = append(m.subagentLineNodes, nodes[i].Node.ID)
			if !m.collapsedBranches[nodes[i].Node.ID] {
				walk(nodes[i].Children, childPrefix)
			}
		}
	}
	for _, node := range m.subagentNodes {
		row := len(lines)
		lines = append(lines, renderNode(node, "", row))
		m.subagentLineNodes = append(m.subagentLineNodes, node.Node.ID)
		if !m.collapsedBranches[node.Node.ID] {
			walk(node.Children, "")
		}
	}
	for _, name := range m.participantNames() {
		m.transferAgentLines[len(lines)] = name
		lines = append(lines, strings.Repeat(" ", indent)+m.participantLine(name, bodyWidth))
	}
	if pres, ok := m.visibleTransfer(); ok {
		lines = append(lines, m.renderTransferRelation(pres, contentWidth))
	}
	return strings.Join(lines, "\n")
}

// subagentLine renders a swarm row, preserving branch guides before truncating
// the name and keeping status text right-aligned.
func (m *model) subagentLine(n subagent.Node, guides string, contentWidth int) string {
	return m.subagentRow(n, guides, contentWidth, -1, false)
}

func (m *model) subagentRow(n subagent.Node, guides string, contentWidth, row int, branch bool) string {
	text, _ := m.subagentRowIdentity(n, guides, contentWidth, row, branch)
	return text
}

func (m *model) subagentRowIdentity(n subagent.Node, guides string, contentWidth, row int, branch bool) (string, identityColumns) {
	restingGuides := guides
	hovered := m.hoveredSubagent == n.ID
	span := m.branchSpans[n.ID]
	revealID := hovered || span.idValue > 0 || span.idTarget > 0
	nodeHover := m.hoverValues["node:"+string(n.ID)].value

	nameStyle := styles.AgentIdentityStyle(n.Agent, false)
	restRight := restingStatus(n)
	right := restRight
	if hovered {
		right = styles.MutedStyle.Render(timeAgo(n.CreatedAt))
	}
	rightWidth := lipgloss.Width(right)
	rightReserve := rightWidth
	if branch {
		rightReserve = max(rightReserve, lipgloss.Width(string(n.State)), lipgloss.Width(timeAgo(n.CreatedAt)), lipgloss.Width(restRight))
		if n.State == subagent.NodeIdle && n.BackgroundProcesses > 0 {
			rightReserve = max(rightReserve, lipgloss.Width(commandCountLabel(n.BackgroundProcesses)))
		}
	}
	leftBudget := contentWidth - rightReserve - 1
	if leftBudget < 1 || (branch && leftBudget < 3 && contentWidth >= 3) {
		right, rightWidth, leftBudget = "", 0, contentWidth
	}

	glyph := m.subagentGlyph(n)
	glyphWidth := lipgloss.Width(glyph)
	controlReserve := 0
	if branch && leftBudget >= 3 {
		controlReserve = 2
	}
	if revealID && branch && leftBudget-controlReserve < 5 {
		right, rightWidth, leftBudget = "", 0, contentWidth
		controlReserve = 0
		if leftBudget >= 3 {
			controlReserve = 2
		}
	}
	// The reading is decided on the hover-free budget (see subagentReading) so it
	// never moves with hover; the layout only has to honor that decision here.
	reading, readingWidth := m.subagentReading(n, restingGuides, contentWidth, branch)
	leftBudget -= readingWidth
	badge := ""
	badgeWidth, badgeProgress := 0, span.value
	if branch && m.collapsedBranches[n.ID] && span.count > 0 {
		badge = " " + strconv.Itoa(span.count)
		badgeWidth = lipgloss.Width(badge)
	}
	suffix := ""
	if revealID {
		suffix = fmt.Sprintf(" (%s)", n.ID)
	}

	leftContent := max(0, leftBudget-controlReserve)
	fullGuideWidth := lipgloss.Width(guides)
	minGuideWidth := min(2, fullGuideWidth)
	idWidth := 0
	if suffix != "" {
		idWidth = min(lipgloss.Width(suffix), max(0, leftContent-minGuideWidth))
		if leftContent >= lipgloss.Width(suffix)+minGuideWidth {
			idWidth = lipgloss.Width(suffix)
		}
	}
	if badgeWidth > 0 {
		if suffix != "" && (idWidth < lipgloss.Width(suffix) || leftContent < idWidth+badgeWidth+minGuideWidth) {
			badge, badgeWidth = "", 0
		} else if suffix == "" && leftContent < badgeWidth+minGuideWidth {
			badge, badgeWidth = "", 0
		}
	}
	guideWidth := min(fullGuideWidth, max(0, leftContent-idWidth-badgeWidth))
	if suffix != "" && guideWidth < minGuideWidth && leftContent > idWidth {
		guideWidth = min(minGuideWidth, leftContent-idWidth)
	}
	guides = subagentGuideTail(guides, guideWidth)
	if suffix != "" {
		suffix = fitSubagentIdentitySuffix(suffix, idWidth)
	}
	nameBudget := max(0, leftContent-guideWidth-lipgloss.Width(suffix)-badgeWidth)
	if glyphWidth > 0 && nameBudget > glyphWidth+1 {
		nameBudget -= glyphWidth + 1
	} else if glyphWidth > 0 {
		glyphWidth = 0
	}
	name := toolcommon.TruncateText(n.DisplayName(), nameBudget)
	identity := identityColumns{nameStart: lipgloss.Width(guides), nameEnd: lipgloss.Width(guides) + lipgloss.Width(name)}
	if revealID {
		// Hover may replace the name with its ID and age; the click target must
		// stay the resting name so the same coordinates keep addressing the node.
		identity = m.restingSubagentIdentity(n, restingGuides, contentWidth, branch)
	}
	left := styles.MutedStyle.Render(guides) + m.hoverText(nameStyle.Render(name), "node-name:"+string(n.ID))
	left += reading
	if glyphWidth > 0 {
		left += " " + glyph
	}
	if controlReserve > 0 {
		x := lipgloss.Width(left) + 1
		chevron := " "
		if m.hoveredSubagent == n.ID && m.hoverTarget == "node:"+string(n.ID) {
			chevron = "⌄"
			if m.collapsedBranches[n.ID] {
				chevron = "›"
			}
		}
		left += " " + styles.MutedStyle.Render(chevron)
		if m.treeControls == nil {
			m.treeControls = make(map[int][]treeControl)
		}
		m.treeControls[row] = append(m.treeControls[row], treeControl{id: n.ID, x: x})
	}
	if badgeWidth > 0 {
		visible := styles.HoverText(neutralSpan(badge, badgeProgress, spanWidth(badge, badgeProgress)), nodeHover, styles.TextPrimary)
		left += visible + strings.Repeat(" ", max(0, badgeWidth-lipgloss.Width(visible)))
	}
	if suffix != "" {
		left += idReservation(suffix, span.idValue, nodeHover)
	}

	if right == "" {
		return left, identity
	}
	gap := max(1, contentWidth-lipgloss.Width(left)-rightWidth)
	return left + strings.Repeat(" ", gap) + right, identity
}

// restingStatus is the right-aligned status cell when the row is not hovered:
// the node state, or its background-process count. The context reading sits
// beside the name instead (see subagentReading).
func restingStatus(n subagent.Node) string {
	return styles.MutedStyle.Render(subagentStateText(n))
}

// subagentStateText is the node's status word: its state, or the background
// process count for an idle node that still runs background work.
func subagentStateText(n subagent.Node) string {
	if n.State == subagent.NodeIdle && n.BackgroundProcesses > 0 {
		return commandCountLabel(n.BackgroundProcesses)
	}
	return string(n.State)
}

// subagentReading returns the row's gauge-styled context reading, led by the
// separator that follows the name, with its width. It is "" when readings are
// off, unknown, or the row cannot hold the reading beside the full name, glyph,
// branch control, badge, and hover ID. The budget reserves the widest right-hand
// cell either hover state can show, so the decision is identical at rest and on
// hover, and the reading drops before any name or ID truncation.
func (m *model) subagentReading(n subagent.Node, guides string, contentWidth int, branch bool) (string, int) {
	label, level := m.contextReading(n.SessionID, n.Agent)
	if label == "" {
		return "", 0
	}
	need := lipgloss.Width(guides) + lipgloss.Width(n.DisplayName()) + 1 + lipgloss.Width(label) + lipgloss.Width(fmt.Sprintf(" (%s)", n.ID))
	if glyph := lipgloss.Width(m.subagentGlyph(n)); glyph > 0 {
		need += glyph + 1
	}
	if branch {
		need += 2
		if m.collapsedBranches[n.ID] && m.branchSpans[n.ID].count > 0 {
			need += lipgloss.Width(" " + strconv.Itoa(m.branchSpans[n.ID].count))
		}
	}
	reserve := max(lipgloss.Width(subagentStateText(n)), lipgloss.Width(string(n.State)), lipgloss.Width(timeAgo(n.CreatedAt)))
	if need > contentWidth-reserve-1 {
		return "", 0
	}
	return " " + contextGaugeStyle(level, styles.MutedStyle).Render(label), 1 + lipgloss.Width(label)
}

// restingSubagentIdentity is the name's hit span in the unrevealed row layout.
// It mirrors subagentRowIdentity without the hover ID or age, so hover never
// moves or removes the name target.
func (m *model) restingSubagentIdentity(n subagent.Node, guides string, contentWidth int, branch bool) identityColumns {
	restRight := restingStatus(n)
	rightReserve := lipgloss.Width(restRight)
	if branch {
		rightReserve = max(rightReserve, lipgloss.Width(string(n.State)), lipgloss.Width(timeAgo(n.CreatedAt)), lipgloss.Width(restRight))
		if n.State == subagent.NodeIdle && n.BackgroundProcesses > 0 {
			rightReserve = max(rightReserve, lipgloss.Width(commandCountLabel(n.BackgroundProcesses)))
		}
	}
	leftBudget := contentWidth - rightReserve - 1
	if leftBudget < 1 || (branch && leftBudget < 3 && contentWidth >= 3) {
		leftBudget = contentWidth
	}
	controlReserve := 0
	if branch && leftBudget >= 3 {
		controlReserve = 2
	}
	_, readingWidth := m.subagentReading(n, guides, contentWidth, branch)
	leftContent := max(0, leftBudget-controlReserve-readingWidth)
	fullGuideWidth := lipgloss.Width(guides)
	badgeWidth := 0
	if branch && m.collapsedBranches[n.ID] && m.branchSpans[n.ID].count > 0 {
		badgeWidth = lipgloss.Width(" " + strconv.Itoa(m.branchSpans[n.ID].count))
		if leftContent < badgeWidth+min(2, fullGuideWidth) {
			badgeWidth = 0
		}
	}
	guideWidth := min(fullGuideWidth, max(0, leftContent-badgeWidth))
	nameBudget := max(0, leftContent-guideWidth-badgeWidth)
	if glyphWidth := lipgloss.Width(m.subagentGlyph(n)); glyphWidth > 0 && nameBudget > glyphWidth+1 {
		nameBudget -= glyphWidth + 1
	}
	name := toolcommon.TruncateText(n.DisplayName(), nameBudget)
	nameStart := lipgloss.Width(subagentGuideTail(guides, guideWidth))
	return identityColumns{nameStart: nameStart, nameEnd: nameStart + lipgloss.Width(name)}
}

func idReservation(suffix string, progress, hover float64) string {
	visible := styles.HoverText(neutralSpan(suffix, progress, spanWidth(suffix, progress)), hover, styles.TextPrimary)
	return visible + strings.Repeat(" ", max(0, lipgloss.Width(suffix)-lipgloss.Width(visible)))
}

func subagentLineParts(name, suffix string, leftBudget, glyphWidth int) (string, string, int, bool) {
	if leftBudget <= 0 {
		return "", "", 0, false
	}
	if suffix != "" {
		// A hovered ID outranks the display name. If the full ID cannot fit,
		// retain its leading identity cells rather than spending them on name.
		suffixBudget := min(leftBudget, lipgloss.Width(suffix))
		suffix = fitSubagentIdentitySuffix(suffix, suffixBudget)
		suffixWidth := lipgloss.Width(suffix)
		nameBudget := leftBudget - suffixWidth
		showGlyph := glyphWidth > 0 && nameBudget > glyphWidth+1
		if showGlyph {
			nameBudget -= glyphWidth + 1
		}
		return ansi.Truncate(name, nameBudget, "…"), suffix, 0, showGlyph
	}
	glyphReserve := glyphWidth + 1
	if glyphWidth > 0 && leftBudget > glyphReserve {
		nameBudget := leftBudget - glyphReserve
		return ansi.Truncate(name, nameBudget, "…"), "", 0, true
	}
	return toolcommon.TruncateText(name, leftBudget), "", 0, false
}

func fitSubagentIdentitySuffix(suffix string, width int) string {
	if width <= 0 {
		return ""
	}
	if lipgloss.Width(suffix) <= width {
		return suffix
	}
	id := strings.TrimSuffix(strings.TrimPrefix(suffix, " ("), ")")
	if width >= 3 {
		return "(" + ansi.Truncate(id, width-2, "") + ")"
	}
	return ansi.Truncate(id, width, "")
}

func subagentGuideTail(guides string, width int) string {
	if width <= 0 {
		return ""
	}
	if lipgloss.Width(guides) <= width {
		return guides
	}
	connectorAt := strings.LastIndexAny(guides, "├└")
	if connectorAt >= 0 {
		connectorRune, _ := utf8.DecodeRuneInString(guides[connectorAt:])
		connector := string(connectorRune)
		if width == 1 {
			return connector
		}
		if width == 2 {
			return connector + " "
		}
		prefix := strings.TrimRight(guides[:connectorAt], " ")
		return subagentGuideTail(prefix, width-3) + " " + connector + " "
	}
	runes := []rune(guides)
	start := len(runes)
	used := 0
	for start > 0 {
		cellWidth := lipgloss.Width(string(runes[start-1]))
		if used+cellWidth > width {
			break
		}
		start--
		used += cellWidth
	}
	return string(runes[start:])
}

// subagentGlyph picks the state glyph for a swarm row: an animated spinner
// while the subagent works, ✓/✗ for terminal states, and no glyph while idle.
// Visible glyphs are a single text cell so state transitions never shift the
// row's text more than necessary.
func (m *model) subagentGlyph(n subagent.Node) string {
	switch {
	case isActiveSubagentState(n.State):
		frame := m.subagentSpinner.RawFrame()
		if m.delegationRoot != nil && n.ID == m.delegationRoot.ID && m.workingAgent == n.Agent {
			frame = m.spinner.RawFrame()
		}
		return styles.AgentAccentStyleFor(n.Agent).Render(frame)
	case n.State == subagent.NodeStarting:
		return styles.AgentAccentStyleFor(n.Agent).Render("·")
	case n.State == subagent.NodeFailed:
		return styles.ErrorStyle.Render("✗")
	case n.State == subagent.NodeIdle && n.BackgroundProcesses > 0:
		return styles.AgentAccentStyleFor(n.Agent).Render(m.subagentSpinner.RawFrame())
	case n.State == subagent.NodeIdle:
		return ""
	default:
		return styles.SuccessStyle.Render("✓")
	}
}

// timeAgo formats how long ago t happened, compactly ("just now", "5m ago").
func timeAgo(t time.Time) string {
	elapsed := time.Since(t)
	switch {
	case elapsed < time.Minute:
		return "just now"
	case elapsed < time.Hour:
		return fmt.Sprintf("%dm ago", int(elapsed.Minutes()))
	case elapsed < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(elapsed.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(elapsed.Hours()/24))
	}
}

// buildSubagentHoverZones maps unheaded tree rows to content lines. The
// attached tab's "parent: <agent>" line (row 0 of the section, when present)
// gets its own zone; children rows follow after subagentRowOffset.
func (m *model) buildSubagentHoverZones(sectionStart int) {
	m.subagentHoverZone = make(map[int]subagent.NodeID, len(m.subagentLineNodes)+1)
	const tabHeaderLines = 0 // the delegation tree has no section heading
	m.parentLineZone = -1
	if m.parentAgent != "" {
		m.parentLineZone = sectionStart
	}

	for j, id := range m.subagentLineNodes {
		m.subagentHoverZone[sectionStart+tabHeaderLines+m.subagentRowOffset+j] = id
	}
}

// updateSubagentHover resolves the subagent row under the cursor (sidebar-
// relative y) and re-renders when the hovered row changes.
func (m *model) updateSubagentHover(y int) {
	if m.placement != nil {
		row, ok := m.placementRowAt(m.layoutCfg.PaddingLeft, y)
		id := subagent.NodeID("")
		if ok && row.action == ClickSubagent {
			id = subagent.NodeID(row.payload)
		}
		if id != m.hoveredSubagent {
			m.hoveredSubagent = id
			m.invalidateHover()
		}
		if !ok || id == "" {
			m.hoveredTreeRow = -1
		}
		if ok && id != "" {
			if prepared, found := m.preparedTrees[m.contentWidth(m.cachedNeedsScrollbar)]; found {
				if row, exists := prepared.rowByID[id]; exists {
					m.hoveredTreeRow = row
				}
			}
		}
		parent := ok && row.action == ClickSubagentParent
		if parent != m.hoveredParent {
			m.hoveredParent = parent
			m.invalidateHover()
		}
		return
	}
	m.updateTreeRowHover(y)
	contentY := y + m.scrollview.ScrollOffset()
	id := m.subagentHoverZone[contentY]
	if id != m.hoveredSubagent {
		m.hoveredSubagent = id
		m.invalidateHover()
	}
	hoveredParent := m.parentLineZone >= 0 && contentY == m.parentLineZone
	if hoveredParent != m.hoveredParent {
		m.hoveredParent = hoveredParent
		m.invalidateHover()
	}
}

// ClearSubagentHover resets subagent hover state, e.g. when the mouse leaves
// the sidebar.
func (m *model) ClearSubagentHover() tea.Cmd {
	m.ResetTodoClick()
	if m.git.setHovered(-1) {
		if m.git.previousHovered >= 0 {
			m.gitHoverLines = append(m.gitHoverLines, m.git.previousHovered)
		}
		m.invalidateHover()
	}
	changed := m.hoveredTreeRow != -1 || m.hoveredRegion != ClickNone || m.hoveredSubagent != "" || m.hoveredParent
	m.hoveredTreeRow = -1
	m.hoveredRegion = ClickNone
	m.hoveredSubagent = ""
	m.hoveredParent = false
	if changed {
		m.invalidateHover()
	}
	return m.setHoverTarget("")
}

// agentInfo renders the Agents panel: every agent as a two-line entry, with a
// blank separator line between entries. Line 1 shows the agent's name (in its
// accent color) and the thinking badge right-aligned; line 2 shows the indented provider/model with
// the agent's latest context usage percentage right-aligned once known. The
// current agent is marked with ▶ (or the spinner while it works); the other
// agents pad that marker column so their names stay aligned. Descriptions are
// deliberately omitted. While a transfer_task runs, the innermost hop renders
// as a compact box below the whole roster — after a blank breathing line — so
// the roster itself stays uninterrupted (see renderTransferPanel). Each
// content line is owned by its agent (agentLineOwners) so click zones can be
// registered explicitly (see buildAgentClickZones) and a click on either line
// opens the team picker; separators and the transfer box carry an empty owner
// so they stay unclickable.
func (m *model) agentInfo(contentWidth int) string {
	// Read current agent from session state so sidebar updates when agent is switched
	currentAgent := m.sessionState.CurrentAgentName()
	if currentAgent == "" {
		return ""
	}
	roster := m.rosterAgents()

	agentTitle := "Agent"
	if len(roster) > 1 {
		agentTitle = "Agents"
	}
	if m.delegationInFlight() {
		agentTitle += " ↔"
	}

	renderAgent := m.compactAgentRenderer(roster, contentWidth)
	if m.agentInfoMode == AgentInfoDetailed {
		renderAgent = m.detailedAgentRenderer(roster, contentWidth)
	}

	var bodyLines, owners []string
	add := func(line, owner string) {
		bodyLines = append(bodyLines, line)
		owners = append(owners, owner)
	}
	for _, entry := range roster {
		// Separate entries with a blank, unowned line so they stay visually
		// distinct without being attributed to (or made clickable for) any agent.
		if len(bodyLines) > 0 {
			add("", "")
		}
		current := entry.agent.Name == currentAgent
		for _, line := range renderAgent(entry.agent, current) {
			add(line, entry.agent.Name)
		}
	}
	// The visible transfer presentation renders as a compact box below the
	// whole roster, after a blank breathing line; every one of its lines is
	// unowned so the box stays unclickable.
	if pres, ok := m.visibleTransfer(); ok {
		add("", "")
		for _, line := range m.renderTransferPanel(pres, contentWidth) {
			add(line, "")
		}
	}
	m.agentLineOwners = owners

	return m.renderTab(agentTitle, strings.Join(bodyLines, "\n"), contentWidth)
}

// agentRenderer renders one roster agent's content lines at a layout
// precomputed for the whole panel.
type agentRenderer func(agent runtime.AgentDetails, current bool) []string

// rosterAgent is one Agents-roster entry: the agent's details.
type rosterAgent struct {
	agent runtime.AgentDetails
}

// rosterAgents returns the agents the Agents section presents.
// With the active-agents-only filter off this is the
// whole team; with it on, only agents active in the current session (see
// agentActiveInSession). Filtering is presentation-only: agent cycling and
// switching still operate on the full team.
func (m *model) rosterAgents() []rosterAgent {
	roster := make([]rosterAgent, 0, len(m.availableAgents))
	for _, agent := range m.availableAgents {
		if m.activeAgentsOnly && !m.agentActiveInSession(agent.Name) {
			continue
		}
		roster = append(roster, rosterAgent{agent: agent})
	}
	return roster
}

// agentActiveInSession reports whether the named agent counts as active for
// the active-agents-only filter: the selected or working agent (so the
// roster can never be empty), a participant of the in-flight transfer/return
// presentation, or an agent with recorded participation in this session — a
// usage snapshot or an attributed cost, live or restored.
func (m *model) agentActiveInSession(name string) bool {
	if name == m.sessionState.CurrentAgentName() || name == m.workingAgent {
		return true
	}
	for _, hop := range m.agentTransfers {
		if hop.from == name || hop.to == name {
			return true
		}
	}
	if r := m.agentReturn; r != nil && (r.from == name || r.to == name) {
		return true
	}
	if _, ok := m.sessionState.AgentUsage(name); ok {
		return true
	}
	_, ok := m.sessionState.AgentCost(name)
	return ok
}

// compactAgentRenderer precomputes the compact roster's shared column widths
// once — so every entry aligns and the badge width is not recomputed per
// agent — and returns the per-agent two-line renderer (see renderAgentLine).
func (m *model) compactAgentRenderer(roster []rosterAgent, contentWidth int) agentRenderer {
	glyphOnly := contentWidth < rowGlyphOnlyMinWidth
	badgeWidth := badgeColumnWidth(roster, glyphOnly)
	nameWidth := max(1, contentWidth-agentMarkerWidth-minGap-badgeWidth)
	return func(agent runtime.AgentDetails, current bool) []string {
		return m.renderAgentLine(agent, contentWidth, nameWidth, badgeWidth, glyphOnly, current)
	}
}

// detailedAgentRenderer precomputes the detailed card layout's shared widths
// and returns the per-agent mini-card renderer (see renderAgentCard). The
// metric vocabulary adapts to the roster: cards render the wide forms — full
// "Effort"/"Context" labels with the decorative six-cell gauge — only when
// every agent's preferred joined metric line fits the width the metric lines
// actually get (the content width minus the card's agentMarkerWidth indent),
// i.e. exactly the widths where every wide card keeps a single metric line.
// If any agent's joined line would overflow, all cards use the compact
// vocabulary (Eff/Ctx, no gauge) so the panel speaks one language and each
// card stays as short as the width allows.
func (m *model) detailedAgentRenderer(roster []rosterAgent, contentWidth int) agentRenderer {
	metricWidth := contentWidth - agentMarkerWidth
	narrow := false
	for _, entry := range roster {
		if lipgloss.Width(joinSegments(m.metricSegments(entry.agent, false))) > metricWidth {
			narrow = true
			break
		}
	}
	nameWidth := max(1, contentWidth-agentMarkerWidth)
	return func(agent runtime.AgentDetails, current bool) []string {
		return m.renderAgentCard(agent, contentWidth, nameWidth, narrow, current)
	}
}

// thinkingKind classifies an agent's raw thinking wire label into the badge
// vocabulary used by the agent lines.
type thinkingKind int

const (
	thinkingNone     thinkingKind = iota // empty label: no badge
	thinkingOff                          // "off": disabled on a capable model
	thinkingAdaptive                     // "adaptive": adaptive budget
	thinkingTokens                       // decimal token count
	thinkingLevel                        // effort level word (e.g. "high")
)

// classifyThinking maps a raw wire label to its kind. For token budgets it also
// returns the parsed token count.
func classifyThinking(label string) (thinkingKind, int64) {
	switch label {
	case "":
		return thinkingNone, 0
	case "off":
		return thinkingOff, 0
	case "adaptive":
		return thinkingAdaptive, 0
	}
	if isAllDigits(label) {
		n, _ := strconv.ParseInt(label, 10, 64)
		return thinkingTokens, n
	}
	return thinkingLevel, 0
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// thinkingBadge returns the styled right-aligned badge for an agent's thinking
// label and the compact single-cell form used in the compact roster's
// glyph-only degradation step. Both are empty when the agent has no thinking
// configuration. The vocabulary carries no ✻ glyph: the effort gauge is the
// only visual language for thinking.
func thinkingBadge(label string) (badge, compact string) {
	kind, tokens := classifyThinking(label)
	switch kind {
	case thinkingNone:
		return "", ""
	case thinkingOff:
		// Capable but disabled: a dim empty gauge, distinct from a non-capable
		// model (which renders nothing). The compact form is a single empty cell.
		cell := lipgloss.NewStyle().Foreground(styles.TextMuted).Faint(true).Render(styles.GaugeEmpty)
		return toolcommon.EffortGaugeEmpty(), cell
	case thinkingAdaptive:
		auto := styles.ThinkingBadgeStyle.Render("auto")
		return auto, auto
	case thinkingTokens:
		return styles.ThinkingBadgeStyle.Render(styles.TokenGlyph + " " + toolcommon.FormatTokenCount(tokens)),
			styles.ThinkingBadgeStyle.Render(styles.TokenGlyph)
	default: // thinkingLevel
		level, ok := effort.Parse(label)
		if !ok {
			// Unknown/future level word: a plain text badge so it still renders.
			b := styles.ThinkingBadgeStyle.Render(label)
			return b, b
		}
		return toolcommon.EffortGauge(level), toolcommon.EffortFillStyle(level).Render(styles.GaugeFilled)
	}
}

// badgeColumnWidth returns the widest thinking badge across the roster so every
// compact agent line reserves the same badge column and the badges stay
// aligned. glyphOnly selects the single-cell compact form used near MinWidth.
func badgeColumnWidth(roster []rosterAgent, glyphOnly bool) int {
	w := 0
	for _, entry := range roster {
		full, compact := thinkingBadge(entry.agent.Thinking)
		b := full
		if glyphOnly {
			b = compact
		}
		w = max(w, lipgloss.Width(b))
	}
	return w
}

// effortSegment builds the labeled effort metric for an agent's thinking
// label; both forms are empty when the agent has no thinking configuration.
// The compact form ("Eff <value>") drops the decorative six-cell gauge but
// always keeps the semantic value. Narrow cards use it outright, with no
// minimal degradation; wide cards prefer the full form ("Effort <gauge>
// <value>") and degrade to the compact form when even alone it overflows the
// line — the decoration gives way, never the value. At every width adaptive
// reads "auto" and a token budget keeps the token glyph with its count.
func effortSegment(label string, narrow bool) metricSegment {
	kind, tokens := classifyThinking(label)
	var value, gauge string
	switch kind {
	case thinkingNone:
		return metricSegment{}
	case thinkingOff:
		// Capable but disabled: dim, with an empty gauge on wide cards —
		// distinct from a non-capable model (which renders no effort segment
		// at all).
		value = styles.MutedStyle.Render("off")
		gauge = toolcommon.EffortGaugeEmpty()
	case thinkingAdaptive:
		value = styles.ThinkingBadgeStyle.Render("auto")
	case thinkingTokens:
		value = styles.ThinkingBadgeStyle.Render(styles.TokenGlyph + " " + toolcommon.FormatTokenCount(tokens))
	default: // thinkingLevel
		if level, ok := effort.Parse(label); ok {
			value = styles.MutedStyle.Render(label)
			gauge = toolcommon.EffortGauge(level)
		} else {
			// Unknown/future level word: plain text so it still renders.
			value = styles.ThinkingBadgeStyle.Render(label)
		}
	}

	compact := styles.MutedStyle.Render("Eff ") + value
	if narrow {
		return metricSegment{full: compact, minimal: compact}
	}
	wide := value
	if gauge != "" {
		wide = gauge + " " + value
	}
	return metricSegment{full: styles.MutedStyle.Render("Effort ") + wide, minimal: compact}
}

// contextSegment builds the labeled context metric for an agent: the latest
// known context-fill percentage in the shared warning/critical coloring, or a
// muted "—" when the agent has not run or its context limit is unknown. The
// label compacts to "Ctx" at the narrowest breakpoint.
func (m *model) contextSegment(agentName string, narrow bool) metricSegment {
	label := "Context"
	if narrow {
		label = "Ctx"
	}
	value, level := m.contextReading("", agentName)
	if value == "" {
		s := styles.MutedStyle.Render(label + " " + metricUnknown)
		return metricSegment{full: s, minimal: s}
	}
	style := contextGaugeStyle(level, styles.MutedStyle)
	s := styles.MutedStyle.Render(label+" ") + style.Render(value)
	return metricSegment{full: s, minimal: s}
}

// costSegment builds the labeled cost metric for an agent: the cumulative
// cost across every session attributed to it (see service.SessionState
// AgentCost), or a muted "—" when no cost is attributable. An agent that ran
// at zero cost reads "$0.00", distinct from the never-ran "—".
func (m *model) costSegment(agentName string) metricSegment {
	value := metricUnknown
	if cost, ok := m.sessionState.AgentCost(agentName); ok {
		value = toolcommon.FormatCostPrecise(cost)
	}
	s := styles.MutedStyle.Render("Cost " + value)
	return metricSegment{full: s, minimal: s}
}

// padRight pads a (possibly styled) string with trailing spaces to width.
func padRight(s string, width int) string {
	return s + strings.Repeat(" ", max(0, width-lipgloss.Width(s)))
}

// padLeft pads a (possibly styled) string with leading spaces to width, i.e.
// right-aligns it within the column.
func padLeft(s string, width int) string {
	return strings.Repeat(" ", max(0, width-lipgloss.Width(s))) + s
}

// renderAgentLine renders a single agent in the compact roster as two lines:
//
//	▶ name 30%        <thinking>
//	  provider/model
//
// Line 1: the name is left-aligned in its accent color, followed by the agent's
// latest known context reading when the whole name fits beside it (dropped
// before the name is truncated). The thinking badge is right-aligned in a
// shared column. The current agent is marked with ▶ (or the spinner while it — or any
// agent — is working); other agents pad the marker column so the names stay
// aligned. Line 2: the indented provider/model, left-truncated so its
// informative tail survives. The description is omitted.
func (m *model) renderAgentLine(agent runtime.AgentDetails, contentWidth, nameWidth, badgeWidth int, glyphOnly, current bool) []string {
	agentStyle := styles.AgentAccentStyleFor(agent.Name)

	var marker string
	switch {
	case m.workingAgent == agent.Name:
		marker = agentStyle.Render(m.spinner.RawFrame())
	case current:
		marker = agentStyle.Render("▶")
	}
	left := padRight(marker, agentMarkerWidth) + agentStyle.Render(toolcommon.TruncateText(agent.Name, nameWidth))
	if ctxPercent, ctxLevel := m.contextReading("", agent.Name); ctxPercent != "" && lipgloss.Width(agent.Name)+1+lipgloss.Width(ctxPercent) <= nameWidth {
		left += " " + contextGaugeStyle(ctxLevel, styles.MutedStyle).Render(ctxPercent)
	}

	badge, compact := thinkingBadge(agent.Thinking)
	if glyphOnly {
		badge = compact
	}

	right := padLeft(badge, badgeWidth)
	gap := max(1, contentWidth-lipgloss.Width(left)-lipgloss.Width(right))
	line1 := left + strings.Repeat(" ", gap) + right

	modelText := agent.Model
	if agent.Provider != "" {
		modelText = agent.Provider + "/" + agent.Model
	}
	model := toolcommon.TruncateTextLeft(modelText, max(1, contentWidth-agentMarkerWidth))
	line2 := strings.Repeat(" ", agentMarkerWidth) + styles.MutedStyle.Render(model)

	return []string{line1, line2}
}

// renderAgentCard renders a single agent in the detailed roster as a
// borderless mini-card:
//
//	▶ name
//	  provider/model
//	  Effort ▰▰▰▰▱▱ high · Context 30% · Cost $0.13
//
// Line 1: the name is left-aligned in its accent color. The current agent is
// marked with ▶ (or the spinner while it — or any agent — is working); other
// agents pad the marker column so the names stay aligned. Line 2: the indented
// provider/model, left-truncated so its informative tail survives. The
// remaining line(s) carry the labeled metrics, flowed to the width (see
// flowMetricLines): wide cards label effort with the full six-cell gauge
// while narrow cards compact the labels (Eff/Ctx) and keep the semantic
// effort value in place of the gauge — a roster-wide adaptive choice (see
// detailedAgentRenderer) — context keeps the warning/critical coloring, and
// cost is the agent's cumulative attributed cost. The description is
// omitted.
func (m *model) renderAgentCard(agent runtime.AgentDetails, contentWidth, nameWidth int, narrow, current bool) []string {
	agentStyle := styles.AgentAccentStyleFor(agent.Name)

	var marker string
	switch {
	case m.workingAgent == agent.Name:
		marker = agentStyle.Render(m.spinner.RawFrame())
	case current:
		marker = agentStyle.Render("▶")
	}
	left := padRight(marker, agentMarkerWidth) + agentStyle.Render(toolcommon.TruncateText(agent.Name, nameWidth))

	line1 := left

	modelText := agent.Model
	if agent.Provider != "" {
		modelText = agent.Provider + "/" + agent.Model
	}
	model := toolcommon.TruncateTextLeft(modelText, max(1, contentWidth-agentMarkerWidth))
	line2 := strings.Repeat(" ", agentMarkerWidth) + styles.MutedStyle.Render(model)

	lines := []string{line1, line2}
	indent := strings.Repeat(" ", agentMarkerWidth)
	for _, metricLine := range m.metricLines(agent, contentWidth-agentMarkerWidth, narrow) {
		lines = append(lines, indent+metricLine)
	}
	return lines
}

// metricUnknown marks a metric whose value cannot be known yet (an agent that
// never ran, or a context limit the backend does not report) — explicit
// rather than an unexplained blank, and distinct from a real zero.
const metricUnknown = "—"

// metricSeparator joins metric segments that share a line. A function so it
// picks up theme changes dynamically.
func metricSeparator() string {
	return styles.MutedStyle.Render(" · ")
}

// metricSegment is one labeled metric of an agent card. full is the preferred
// rendering; minimal is the degraded form used when full alone overflows the
// line (only the wide effort segment degrades — to its compact "Eff <value>"
// form, which drops the decorative gauge but never the semantic value; narrow
// segments never degrade). Both empty means the segment is omitted entirely.
type metricSegment struct {
	full    string
	minimal string
}

// metricSegments builds the labeled metric segments of an agent's card in
// display order: effort (omitted when the agent has no thinking
// configuration), then context and cost.
func (m *model) metricSegments(agent runtime.AgentDetails, narrow bool) []metricSegment {
	segments := make([]metricSegment, 0, 3)
	if s := effortSegment(agent.Thinking, narrow); s.full != "" {
		segments = append(segments, s)
	}
	if m.agentContextReadings {
		segments = append(segments, m.contextSegment(agent.Name, narrow))
	}
	return append(segments, m.costSegment(agent.Name))
}

// metricLines builds the flowed metric lines of an agent card, fitted to
// width columns.
func (m *model) metricLines(agent runtime.AgentDetails, width int, narrow bool) []string {
	return flowMetricLines(m.metricSegments(agent, narrow), width, narrow)
}

// flowMetricLines lays the metric segments out into lines of at most width
// columns. Narrow cards flow every segment greedily in order, sharing lines
// wherever they fit, so the metrics take as few lines as possible. Wide
// cards join all segments on one line — the adaptive vocabulary choice (see
// detailedAgentRenderer) picks wide only when that line fits — with a
// defensive degradation should it not: the first segment (effort, when
// present) takes a dedicated line and the rest flow greedily, unless even
// alone it overflows, in which case it degrades to its compact minimal form
// and flows with the rest. Segments are never truncated: at the sidebar's
// minimum width every minimal form fits, and narrower widths auto-collapse
// the sidebar before this matters.
func flowMetricLines(segments []metricSegment, width int, narrow bool) []string {
	if len(segments) == 0 {
		return nil
	}
	rest := segments
	var lines []string
	current := ""
	if !narrow {
		if all := joinSegments(segments); lipgloss.Width(all) <= width {
			return []string{all}
		}
		first := segments[0]
		rest = segments[1:]
		if lipgloss.Width(first.full) <= width || first.minimal == "" {
			lines = append(lines, first.full)
		} else {
			current = first.minimal
		}
	}

	for _, seg := range rest {
		switch {
		case current == "":
			current = seg.full
		case lipgloss.Width(current+metricSeparator()+seg.full) <= width:
			current += metricSeparator() + seg.full
		default:
			lines = append(lines, current)
			current = seg.full
		}
	}
	if current != "" {
		lines = append(lines, current)
	}
	return lines
}

func joinSegments(segments []metricSegment) string {
	parts := make([]string, len(segments))
	for i, seg := range segments {
		parts[i] = seg.full
	}
	return strings.Join(parts, metricSeparator())
}

// Transfer-box vocabulary: the arrow head matches the handoff tool's
// "Sender ─► Agent" glyph so the roster and the transcript share one visual
// language. The rail is the fixed three-cell track the bright dot travels
// before the arrow head (●──►, ─●─►, ──●►).
const (
	transferBoxTitle       = "Transfer"
	transferReturnBoxTitle = "Return"
	transferTrack          = "─"
	transferDot            = "●"
	transferArrowHead      = "►"
	transferRailCells      = 3

	transferStepDuration = time.Second / 7
)

// transferPhase returns the rail cell currently occupied by the dot.
func (m *model) transferPhase() int {
	return int(m.transferAnimationElapsed / transferStepDuration % transferRailCells)
}

// transferRailView renders the animated rail: three track cells with the
// bright dot at the current phase, then the arrow head. The track and dot swap
// cell by cell, so the rail's width is constant across frames — ticks can take
// the animation-only render path. The arrow head is left unstyled so the tab
// body's primary style keeps it clearly visible.
func (m *model) transferRailView() string {
	phase := m.transferPhase()
	var rail strings.Builder
	for i := range transferRailCells {
		if i == phase {
			rail.WriteString(styles.SpinnerDotsHighlightStyle.Render(transferDot))
		} else {
			rail.WriteString(styles.MutedStyle.Render(transferTrack))
		}
	}
	rail.WriteString(transferArrowHead)
	return rail.String()
}

// renderTransferRelation renders the box's content — "Scout ─●─► Coder" —
// fitted to exactly width cells (space-padded on the right by way of
// transferRelationLine, which does the fitting).
func (m *model) renderTransferRelation(t transferPresentation, width int) string {
	return padRight(m.transferRelationLine(t, width), width)
}

// transferRelationLine renders the relation fitted to at most width cells,
// without trailing padding. The agent names use their accent styles and
// share the room left by the fixed rail: when they overflow, a short name
// donates its surplus to the long one and both are truncated with ellipses.
// Widths too small for names degrade to the animated rail alone, then to a
// bare muted track; the result never exceeds width.
func (m *model) transferRelationLine(t transferPresentation, width int) string {
	const railWidth = transferRailCells + 1 // track cells + arrow head
	if width < railWidth {
		return styles.MutedStyle.Render(strings.Repeat(transferTrack, max(0, width)))
	}

	nameAvail := width - railWidth - 2 // one space on each side of the rail
	if nameAvail < 2 {
		return m.transferRailView()
	}

	fromWidth, toWidth := lipgloss.Width(t.from), lipgloss.Width(t.to)
	fromBudget, toBudget := fromWidth, toWidth
	if fromWidth+toWidth > nameAvail {
		half := nameAvail / 2
		switch {
		case fromWidth <= half:
			toBudget = nameAvail - fromWidth
		case toWidth <= nameAvail-half:
			fromBudget = nameAvail - toWidth
		default:
			fromBudget, toBudget = half, nameAvail-half
		}
	}

	line := styles.AgentAccentStyleFor(t.from).Render(truncateAgentName(t.from, fromBudget)) +
		" " + m.transferRailView() + " " +
		styles.AgentAccentStyleFor(t.to).Render(truncateAgentName(t.to, toBudget))
	return line
}

// truncateAgentName truncates an agent name to budget cells for the transfer
// relation. TruncateText can overflow the budget by one cell when it
// force-takes a wide (CJK) rune at tiny budgets; degrade to a bare ellipsis
// in that case so the relation never exceeds its width.
func truncateAgentName(name string, budget int) string {
	s := toolcommon.TruncateText(name, budget)
	if lipgloss.Width(s) > budget {
		return "…"
	}
	return s
}

// renderTransferPanel renders the visible transfer presentation as a compact
// three-line box spanning the full content width:
//
//	╭─ Transfer ────────╮
//	│ Scout ─●─► Coder  │
//	╰───────────────────╯
//
// The embedded title distinguishes the outbound Transfer from the transient
// Return. The border and title are muted; the content line is built by
// renderTransferRelation. As the sidebar narrows the title is dropped first,
// then the inner margins; pathologically small widths fall back to the bare
// relation so no line ever exceeds contentWidth.
func (m *model) renderTransferPanel(t transferPresentation, contentWidth int) []string {
	border := lipgloss.RoundedBorder()
	inner := contentWidth - 2 // room between the border columns
	if inner < transferRailCells+1 {
		return []string{m.renderTransferRelation(t, contentWidth)}
	}

	top := border.TopLeft + strings.Repeat(border.Top, inner) + border.TopRight
	head := border.TopLeft + border.Top + " " + t.title + " "
	if headWidth := lipgloss.Width(head); headWidth+1 <= contentWidth {
		top = head + strings.Repeat(border.Top, contentWidth-headWidth-1) + border.TopRight
	}

	relWidth, margin := inner, ""
	if inner >= transferRailCells+1+2 {
		relWidth, margin = inner-2, " "
	}
	middle := styles.MutedStyle.Render(border.Left) + margin +
		m.renderTransferRelation(t, relWidth) + margin +
		styles.MutedStyle.Render(border.Right)

	bottom := border.BottomLeft + strings.Repeat(border.Bottom, inner) + border.BottomRight

	return []string{
		styles.MutedStyle.Render(top),
		middle,
		styles.MutedStyle.Render(bottom),
	}
}

// buildAgentClickZones populates agentClickZones from the explicit per-line
// ownership recorded by agentInfo while rendering. agentSectionStart is the
// index of the agent section's first rendered line; the renderTab wrapper adds
// a fixed 2-line header (tab title + TabStyle top padding) before the body, so
// body line j maps to content line agentSectionStart+tabHeaderLines+j. Lines
// with no owner (blank separators) are not registered.
func (m *model) buildAgentClickZones(agentSectionStart int) {
	m.agentClickZones = make(map[int]string)

	const tabHeaderLines = 2 // tab title + TabStyle top padding
	for j, owner := range m.agentLineOwners {
		if owner == "" {
			continue
		}
		m.agentClickZones[agentSectionStart+tabHeaderLines+j] = owner
	}
}

// SetSize sets the dimensions of the component
func (m *model) SetSize(width, height int) tea.Cmd {
	if m.width == width && m.height == height {
		return nil // Dimensions unchanged — skip cache invalidation
	}
	m.CancelHover()
	m.width = width
	m.height = height
	m.hoveredTreeRow = -1
	m.updateScrollviewPosition()
	m.updateTitleInputWidth()
	m.invalidateCache() // Width/height change affects layout
	return tea.Batch(m.ReconcileLayout(), m.syncBackgroundAnimation())
}

// updateTitleInputWidth sets the title input viewport width.
// In vertical mode the input is wide enough to show the full text — the tab
// body's lipgloss Width wraps it visually. In collapsed mode the input is
// constrained to the single available line so it scrolls horizontally instead.
func (m *model) updateTitleInputWidth() {
	if m.mode == ModeCollapsed {
		starWidth := lipgloss.Width(m.starIndicator())
		inputWidth := m.contentWidth(false) - starWidth
		m.titleInput.SetWidth(max(1, inputWidth))
	} else {
		m.titleInput.SetWidth(m.titleInput.CharLimit)
	}
}

// SetPosition sets the absolute position of the component on screen
func (m *model) SetPosition(x, y int) tea.Cmd {
	if m.xPos != x || m.yPos != y {
		m.ResetTodoClick()
	}
	m.xPos = x
	m.yPos = y
	m.updateScrollviewPosition()
	return nil
}

// updateScrollviewPosition updates the scrollview's position based on sidebar position and layout.
func (m *model) updateScrollviewPosition() {
	// The scrollview region starts after left padding.
	m.scrollview.SetPosition(m.xPos+m.layoutCfg.PaddingLeft, m.yPos)
}

// GetSize returns the current dimensions
func (m *model) GetSize() (width, height int) {
	return m.width, m.height
}

func (m *model) SetMode(mode Mode) {
	if m.mode == mode {
		return
	}
	m.ResetTodoClick()
	m.mode = mode
	m.scrollview.SetScrollbarActive(m.scrollbarVisible && mode == ModeVertical && m.presentationActive)
	m.invalidateCache()
}

// SetScrollbarDecorator changes only the rendered scrollbar treatment. It
// deliberately avoids content invalidation so resize-grip presentation does
// not rebuild sidebar rows or disturb prepared hit geometry.
// SetScrollbarPointer observes the terminal pointer without routing a drag.
func (m *model) SetScrollbarPointer(x, y int) bool {
	if m.scrollview.SetScrollbarPointer(x, y) {
		m.invalidateAnimation()
		return true
	}
	return false
}

// SetScrollbarActive suspends or resumes scrollbar visibility while the
// sidebar is occluded by another surface.
func (m *model) SetScrollbarActive(active bool) bool {
	m.scrollbarVisible = active
	changed := m.scrollview.SetScrollbarActive(active && m.presentationActive && m.mode == ModeVertical)
	if changed {
		m.invalidateAnimation()
	}
	return changed
}

func (m *model) SetScrollbarDecorator(decorator scrollview.ScrollbarDecorator) {
	m.scrollview.SetScrollbarDecorator(decorator)
	m.visualGeneration++
}

// SetMirroredPadding keeps one terminal-edge pad and moves the chat-side gap
// inside the left dock; the right dock retains its default outer geometry.
func (m *model) SetMirroredPadding(mirrored bool) {
	cfg := DefaultLayoutConfig()
	if mirrored {
		// Keep terminal-edge breathing room on either dock while moving the
		// content-to-chat gap with the panel.
		cfg.PaddingRight = cfg.PaddingLeft
	}
	if m.layoutCfg == cfg {
		return
	}
	m.ResetTodoClick()
	m.layoutCfg = cfg
	m.updateScrollviewPosition()
	m.updateTitleInputWidth()
	m.invalidateCache()
}

func (m *model) renderTab(title, content string, contentWidth int) string {
	return tab.Render(title, content, contentWidth)
}

// metrics computes the layout metrics for the current render.
// scrollbarVisible should be true if the scrollbar will be shown.
func (m *model) metrics(scrollbarVisible bool) Metrics {
	return m.layoutCfg.Compute(m.width, scrollbarVisible)
}

// contentWidth returns the width available for content in the current mode.
// For horizontal mode, scrollbar is never shown.
// For vertical mode, this is a preliminary estimate; actual scrollbar visibility
// is determined during render.
func (m *model) contentWidth(scrollbarVisible bool) int {
	return m.metrics(scrollbarVisible).ContentWidth
}

// IsCollapsed returns whether the sidebar is collapsed
func (m *model) IsCollapsed() bool {
	return m.collapsed
}

// ToggleCollapsed toggles the collapsed state of the sidebar.
// When expanding, if the preferred width is below minimum (e.g., after drag-to-collapse),
// it resets to the default width.
func (m *model) ToggleCollapsed() {
	m.collapsed = !m.collapsed
	if !m.collapsed && m.preferredWidth < MinWidth {
		m.preferredWidth = DefaultWidth
	}
}

// SetCollapsed sets the collapsed state directly.
// When expanding, if the preferred width is below minimum (e.g., after drag-to-collapse),
// it resets to the default width.
func (m *model) SetCollapsed(collapsed bool) {
	m.collapsed = collapsed
	if !collapsed && m.preferredWidth < MinWidth {
		m.preferredWidth = DefaultWidth
	}
}

// GetPreferredWidth returns the user's preferred width
func (m *model) GetPreferredWidth() int {
	return m.preferredWidth
}

// SetPreferredWidth sets the user's preferred width
func (m *model) SetPreferredWidth(width int) {
	m.preferredWidth = width
}

// ClampWidth ensures width is within valid bounds for the given window inner width
func (m *model) ClampWidth(width, windowInnerWidth int) int {
	maxWidth := min(int(float64(windowInnerWidth)*MaxWidthPercent), windowInnerWidth-20)
	return max(MinWidth, min(width, maxWidth))
}

// HandleTitleClick handles a click on the title area and returns true if
// edit mode should start (on double-click).
func (m *model) HandleTitleClick() bool {
	now := time.Now()
	if now.Sub(m.lastTitleClickTime) < styles.DoubleClickThreshold {
		m.lastTitleClickTime = time.Time{} // Reset to prevent triple-click
		return true
	}
	m.lastTitleClickTime = now
	return false
}

// BeginTitleEdit starts inline editing of the session title
func (m *model) BeginTitleEdit() {
	m.editingTitle = true
	m.titleInput.SetValue(m.sessionTitle)
	m.updateTitleInputWidth()
	m.titleInput.Focus()
	m.titleInput.CursorEnd()
	m.invalidateCache()
}

func (m *model) CursorInput() cursor.Input {
	if m.editingTitle {
		return &m.titleInput
	}
	return nil
}

func (m *model) InvalidateCursorView() { m.invalidateCache() }

// IsEditingTitle returns true if the title is being edited
func (m *model) IsEditingTitle() bool {
	return m.editingTitle
}

// CommitTitleEdit commits the current title edit and returns the new title
func (m *model) CommitTitleEdit() string {
	newTitle := strings.TrimSpace(m.titleInput.Value())
	if newTitle != "" {
		m.sessionTitle = newTitle
	}
	m.editingTitle = false
	m.titleInput.Blur()
	m.invalidateCache()
	return m.sessionTitle
}

// CancelTitleEdit cancels the current title edit
func (m *model) CancelTitleEdit() {
	m.editingTitle = false
	m.titleInput.Blur()
	m.invalidateCache()
}

// UpdateTitleInput passes a key message to the title input
func (m *model) UpdateTitleInput(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	m.titleInput, cmd = m.titleInput.Update(msg)
	m.invalidateCache() // Input changes affect rendering
	return cmd
}
