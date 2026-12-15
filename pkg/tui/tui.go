// Package tui provides the top-level TUI model with tab and session management.
package tui

import (
	"context"
	"fmt"
	"image"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/audio/transcribe"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/history"
	"github.com/docker/docker-agent/pkg/path"
	"github.com/docker/docker-agent/pkg/plans"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	subagentpkg "github.com/docker/docker-agent/pkg/subagent"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/commands"
	"github.com/docker/docker-agent/pkg/tui/components/completion"
	"github.com/docker/docker-agent/pkg/tui/components/contextbar"
	"github.com/docker/docker-agent/pkg/tui/components/editor"
	"github.com/docker/docker-agent/pkg/tui/components/editor/completions"
	"github.com/docker/docker-agent/pkg/tui/components/grip"
	"github.com/docker/docker-agent/pkg/tui/components/messagebar"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	reviewcomponent "github.com/docker/docker-agent/pkg/tui/components/review"
	"github.com/docker/docker-agent/pkg/tui/components/sidebar"
	"github.com/docker/docker-agent/pkg/tui/components/spinner"
	"github.com/docker/docker-agent/pkg/tui/components/tabbar"
	"github.com/docker/docker-agent/pkg/tui/components/tool"
	"github.com/docker/docker-agent/pkg/tui/components/tour"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	tuiimage "github.com/docker/docker-agent/pkg/tui/image"
	"github.com/docker/docker-agent/pkg/tui/internal/editorname"
	"github.com/docker/docker-agent/pkg/tui/internal/termfeatures"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/page/chat"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/service/supervisor"
	"github.com/docker/docker-agent/pkg/tui/service/tuistate"
	"github.com/docker/docker-agent/pkg/tui/styles"
	"github.com/docker/docker-agent/pkg/tui/widgets/cursor"
	"github.com/docker/docker-agent/pkg/tui/widgets/help"
	"github.com/docker/docker-agent/pkg/tui/widgets/key"
	"github.com/docker/docker-agent/pkg/userconfig"
	"github.com/docker/docker-agent/pkg/version"
)

// SessionSpawner creates new sessions with their own runtime.
// This is an alias to the supervisor package's SessionSpawner type.
type (
	SessionSpawner = supervisor.SessionSpawner
	SpawnedSession = supervisor.SpawnedSession
)

const (
	RuntimeBorrowed = supervisor.RuntimeBorrowed
	RuntimeOwned    = supervisor.RuntimeOwned
)

// FocusedPanel represents which panel is currently focused
type FocusedPanel string

const (
	PanelContent    FocusedPanel = "content"
	PanelEditor     FocusedPanel = "editor"
	PanelMessageBar FocusedPanel = "messagebar"
	PanelStatus     FocusedPanel = "status"
	PanelSidebarGit FocusedPanel = "sidebar-git"

	// appPaddingHorizontal is total horizontal padding from AppStyle (left + right)
	appPaddingHorizontal = 2 * styles.AppPadding
)

// Model is the top-level TUI model that wraps the chat page.
type appModel struct {
	// toolRenderers is this application's own registry; embedders register into it.
	toolRenderers      *tool.Registry
	treeAttention      map[string][]app.TreeAttention // per routed owner; union drives notices and /attention
	treeAttentionSeen  map[string]struct{}            // real occurrences already observed during this UI lifetime
	metadataGeneration uint64
	metadataApp        *app.App
	metadataSessionID  string
	sessionRestorer    SessionRestorer
	savedTabEntries    SavedTabEntries
	firstFrameStart    time.Time
	remoteWorkspace    bool

	pendingEditorGeneration  uint64
	pendingRemovalGeneration uint64
	initialTabCmd            tea.Cmd
	modelPickerGeneration    uint64
	modelPickerApp           *app.App

	responsePrompt            responseCancelPrompt
	responseCancelPendingApp  *app.App
	responseCancelPendingTurn string
	responseRunGeneration     uint64
	contextClosed             bool
	contextBar                *contextbar.Model
	skipContextBarAnimation   bool
	contextUsage              map[string]map[string]runtime.Usage
	contextUsageReady         map[string]map[string]bool
	contextSessionID          string
	contextAgentName          string
	ar                        *animation.Runtime
	shutdownDone              <-chan struct{}
	cleanupOnce               sync.Once
	// runCleanup releases the resources the whole run owns — the shared local
	// runtime and its toolsets, which every borrowed tab depends on. It runs
	// once when the TUI shuts down, never when an individual tab closes.
	runCleanup func()

	// cleanupAllOnce guards the full cleanupAll shutdown sequence so repeat
	// invocations (ExitSessionMsg followed by ExitConfirmedMsg, …) are no-ops:
	// they must not stack goroutines behind a wedged cleanup or arm parallel
	// safety nets that would each call exit.
	cleanupAllOnce sync.Once

	// exitFunc and shutdownTimeout override the shutdown safety net's
	// behaviour. Both are zero by default and resolved through
	// exitFn()/shutdownTimeoutOrDefault(), which fall back to the package
	// defaults (os.Exit / 5s). Tests set them per-model so they can run in
	// parallel without mutating package globals.
	exitFunc        func(int)
	shutdownTimeout time.Duration

	supervisor              *supervisor.Supervisor
	tabBar                  *tabbar.TabBar
	rootTabBar              *tabbar.TabBar
	paneGroupTabBars        map[*paneGroup]*tabbar.TabBar
	paneManualEditorHeights map[string]int
	tabInfos                []messages.TabInfo
	tuiStore                *tuistate.Store

	// plansSvc is the host-facing plan service behind /plans. Built lazily
	// by plansService() so plan.SharedStorage() only resolves its directory
	// after path configuration; tests inject one via WithPlansService.
	plansSvc plans.Service

	// planMutationTimeout and planReadTimeout override the bounded timeouts
	// of plan persistence and plan read commands. Zero means the package
	// defaults (defaultPlanMutationTimeout / defaultPlanReadTimeout); tests
	// set them per-model so timeout scenarios stay fast and parallel-safe.
	planMutationTimeout time.Duration
	planReadTimeout     time.Duration

	// planRefreshInFlight coalesces plan-dialog refreshes: at most one read
	// command runs at a time, and requests arriving meanwhile only mark
	// planRefreshQueued (plus planRefreshQueuedWarnings when the request
	// wanted listing warnings notified) so a single follow-up reload is
	// launched when the in-flight result lands. All three fields are touched
	// exclusively from Update.
	planRefreshInFlight bool
	// planSidebarData is the app-owned plan snapshot shared by every session page
	// for the opt-in Plans section. sidebarPlanEdit* guard one sidebar edit.
	planSidebarData           messages.PlanSidebarDataMsg
	sidebarPlanEditGeneration uint64
	sidebarPlanEditInFlight   bool
	planRefreshQueued         bool
	planRefreshQueuedWarnings bool

	// planBrowserLoadInFlight guards the /plans browser-opening read: a
	// repeated request while its List is in flight is dropped, so duplicate
	// browsers can never stack and no redundant read starts. Touched
	// exclusively from Update.
	planBrowserLoadInFlight bool

	// planDetailLoadsInFlight tracks the refs of running detail-opening
	// reads, so repeated open requests for the same plan cannot pile up
	// redundant Gets or stack duplicate detail dialogs. Refs are registered
	// in handleOpenPlanDetail and always cleared in handlePlanDetailLoaded;
	// the map is touched exclusively from Update.
	planDetailLoadsInFlight map[plans.Ref]struct{}

	// planExportsInFlight tracks the destination paths of running plan
	// export commands, so a duplicate export cannot race the no-overwrite
	// pre-check against the write. Keys are registered in handleExportPlan
	// and always cleared in handlePlanExportResult; the map is touched
	// exclusively from Update.
	planExportsInFlight map[string]struct{}

	// Per-session chat pages (kept alive for streaming continuity)
	chatPages     map[string]chat.Page
	sessionStates map[string]*service.SessionState

	// Per-session editors (preserved across tab switches for draft text)
	editors map[string]editor.Editor

	// Active session (convenience pointers to the currently visible session)
	openWorkingDirectory func(context.Context, string) error
	application          *app.App
	sessionState         *service.SessionState
	chatPage             chat.Page
	editor               editor.Editor

	// ctx preserves values from the root TUI context (trace context,
	// baggage, log attrs) without inheriting cancellation. Bubble Tea
	// handlers have no ctx parameter and many calls are persistence/cleanup
	// work that must survive shutdown cancellation.
	ctx func() context.Context

	// Shared history for command history across all editors
	history *history.History

	// UI components
	notification         notification.Manager
	notificationOccupied []image.Rectangle
	dialogMgr            dialog.Manager
	completions          completion.Manager
	completionEpoch      uint64
	messageBar           *messagebar.Model

	// Speech-to-text
	transcriber  Transcriber
	transcriptCh chan string // bridges transcriber goroutine → Bubble Tea event loop

	// Working state indicator (resize handle spinner)
	workingSpinner spinner.Spinner

	// Exact root view cache. Unchanged accepted ticks return this complete value,
	// preserving metadata and function fields as well as content.
	viewCache                tea.View
	viewCacheValid           bool
	viewCacheInitialized     bool
	viewThemeGeneration      uint64
	viewPaneStatuses         map[string]runtime.SessionStatus
	composingPaneStatuses    map[string]runtime.SessionStatus
	viewAgentColorGeneration uint64
	viewTabGeneration        uint64
	viewChatGeneration       uint64
	viewSidebarGeneration    uint64
	viewPaneGenerations      map[string]paneGenerations
	panes                    splitLayout
	paneWorkspaces           paneWorkspaces
	paneGeometry             splitGeometry
	paneBounds               splitRect
	paneShell                chat.SplitShellGeometry
	paneGesture              *panePointerTransaction
	messagesScrollbar        *messagesScrollbarCapture
	paneHydration            *paneHydrationTransaction
	paneCatalogRequest       *paneCatalogRequest
	paneCatalog              []runtime.SessionSummaryEntry
	paneCatalogOwner         *app.App
	paneCatalogError         error
	paneSource               *paneSourceTransaction
	panePicker               *panePickerRequest
	hostedLoad               *hostedLoadRequest
	opening                  *sessionOpening
	openingSeq               uint64
	openingNotices           []tea.Cmd
	retainedOpeningInput     map[string]string
	legacyPresentationOnly   bool
	compatScope              *supervisor.ViewOwnerScope
	compatResolve            func(context.Context, string) (supervisor.ViewOwnerIdentity, error)

	// Window state
	wWidth, wHeight int
	width, height   int

	// Content area height (height minus editor, tab bar, resize handle and context strip)
	contentHeight                              int
	separatorHeight, tabsHeight, contextHeight int

	// Editor resize state
	editorLines                       int
	manualEditorHeight                int
	editorHeight                      int
	editorHeightFrom                  int
	editorHeightTarget                int
	editorHeightMotion                animation.Transition
	editorShrinkDelayed               bool
	editorHeightReviewFocusTransition bool
	editorHistoryValue                string
	isDragging                        bool
	isHoveringHandle                  bool
	composerGrip                      grip.Reveal

	// Focus state
	focusedPanel FocusedPanel

	// keyboardEnhancements stores the last keyboard enhancements message
	keyboardEnhancements *tea.KeyboardEnhancementsMsg

	// keyboardEnhancementsSupported tracks whether the terminal supports keyboard enhancements
	keyboardEnhancementsSupported bool
	keyReleaseSupported           bool
	reviewHoldC                   bool
	reviewCommentInput            *reviewCommentInput

	// program holds a reference to the tea.Program so that we can
	// perform a full terminal release/restore cycle on focus events.
	program *tea.Program

	// Theme hot-reload watches the current theme's backing file and reports
	// edits as ThemeFileChangedMsg. The watcher is created in SetProgram and
	// re-targeted after every theme change via watchCurrentTheme. themeMu
	// guards run replacement and joining; themeCtx is immutable.
	themeMu        sync.Mutex
	themeCtx       context.Context //nolint:containedctx // Owns theme watching across UI and external shutdown.
	cancelThemes   context.CancelFunc
	themeWatcher   themeFileWatcher
	themeChanges   chan messages.ThemeFileChangedMsg
	cancelThemeRun context.CancelFunc
	themeRunDone   <-chan struct{}

	// dockerDesktop is true when running inside Docker Desktop's terminal
	// (TERM_PROGRAM=docker_desktop). Focus reporting and the terminal
	// release/restore cycle on tab switch are only enabled in this
	// environment.
	dockerDesktop bool

	// focused tracks whether the terminal currently has focus. Used to
	// filter spurious FocusMsg events (RestoreTerminal re-enables focus
	// reporting and delivers one even though we never blurred). Starts
	// at the zero value (false) so the first FocusMsg is treated as a
	// real focus event — in Docker Desktop that runs the release/restore
	// cycle which re-emits terminal mode escape sequences.
	focused bool

	// paneHidden is true while tmux reports this pane hidden. It pauses the
	// animation clock and defers composition; blur alone never pauses work.
	paneHidden           bool
	tmuxVisibilityProbe  func(context.Context) bool
	visibilityGeneration uint64

	// blurred is true between BlurMsg and the next FocusMsg. It occludes
	// scrollbar hover and capture, but never pauses animation.
	blurred bool

	exposedInput cursor.Input
	repaintInput func()

	scrollbarPointer scrollbarPointerState

	// lightDarkModeSet is true while DEC mode 2031 (terminal color-scheme
	// reports) is enabled. Set when the auto theme turns the mode on, so the
	// quit path knows to reset it and leave no stray reports in the shell.
	lightDarkModeSet bool

	// pendingRestores maps runtime tab IDs (supervisor routing keys) to
	// persisted session-store IDs. When a tab with a pending restore is first
	// switched to, the persisted session is loaded via hosted session adoption —
	// the same code path as the /sessions command.
	//
	// This map also serves as the authoritative source for "which persisted
	// session ID does this tab represent?" until the restore completes, at
	// which point the app's live session ID takes over.
	pendingRestores map[string]string

	// A live managed tab can receive its observation baseline before it has a page.
	missedHistoryBaseline map[string]uint64

	// Startup navigation must not replace an inaccessible saved selection.
	restoringTabs bool
	fallbackTab   string

	// Restored sidebar preferences are consumed when their page is first materialized.
	pendingSidebars map[string]chat.SidebarSettings

	// stashedDialogs holds background dialog instances that were on screen
	// when the user navigated away from a tab. The dialog instance preserves
	// in-progress input (e.g. text typed into a user_prompt elicitation) so
	// that returning to the tab restores the same dialog rather than
	// rebuilding a fresh one from the originating runtime event.
	//
	// The stored event is matched against the supervisor's pending event on
	// return: if they no longer match (because the agent superseded the
	// prompt) the stashed dialog is discarded and a fresh one is built.
	stashedDialogs map[string]stashedDialog

	// pendingActiveTab is the tab ID to switch to on Init(). Set when the
	// previously focused tab differs from the initial tab.
	pendingActiveTab string

	ready bool
	err   error

	// leanMode enables a simplified TUI with minimal chrome.
	leanMode bool

	// tour is the interactive getting-started overlay. Always non-nil;
	// inactive until started via an option, /getting-started, or the
	// first-run offer.
	tour *tour.Model

	// tourMode selects what happens at startup: nothing, offer the tour,
	// or start it immediately.
	tourMode tourMode

	// tourShowTelemetryNotice folds the telemetry notice into the tour
	// offer dialog when telemetry is enabled.
	tourShowTelemetryNotice bool

	// hideSidebar hides the sidebar and disables the ctrl+b toggle.
	hideSidebar bool

	// defaultNewSessionDir, when non-empty, is the directory generic
	// new-session actions (/new, Ctrl+T, the tab-bar and status-bar "+")
	// spawn in instead of opening the working-directory picker. Set only
	// when --working-dir was explicitly supplied on the CLI outside a sandbox;
	// a directory carried by the spawn request still wins.
	defaultNewSessionDir string
	asyncSessionSpawn    bool
	spawnContext         func() context.Context
	cancelSpawns         context.CancelFunc

	// The independent panel shares canonical session data, not sidebar presentation.
	panelSettings            messages.PanelSettings
	panelPreviewOriginal     *messages.PanelSettings
	settingsTransaction      *settingsTransaction
	panelData                map[string]*panelSessionData
	panelWorkingDir          string
	panelFocused             messages.PanelElement
	panelAnimation           animation.Subscription
	panelRevision            uint64
	panelSelectionOwner      string
	panelSelectionGeneration uint64

	gitReviews           map[string]*gitReviewWorkspace
	gitReviewScopes      gitReviewRegistry
	reviewAnimations     map[*reviewcomponent.Model]struct{}
	gitReviewOwner       string
	gitReviewGeneration  uint64
	gitReviewToken       uint64
	gitReviewPending     map[string]gitReviewRequest
	gitReviewFactory     gitReviewProviderFactory
	gitDiffSplit         bool
	gitRefreshToken      uint64
	gitRefreshScheduled  bool
	gitRefreshScope      string
	gitRefreshOwner      string
	gitRefreshTimer      func(time.Duration, func(time.Time) tea.Msg) tea.Cmd
	gitReviewSubmit      gitReviewSubmitFunc
	gitReviewCapture     func(*app.App) app.ReviewSubmitTarget
	gitReviewResolve     gitReviewResolveFunc
	gitReviewCatalog     gitReviewCatalogPager
	gitReviewPicker      *gitReviewTargetChoice
	gitSidebarMarked     map[string]bool
	reviewSessionFactory ReviewSessionFactory
	// layoutSettings is shared by every tab and managed via /settings.
	layoutSettings            messages.LayoutSettings
	dimInactivePanes          bool
	inactivePaneDim           float64
	transparentBackground     bool
	paneDimCache              map[string]paneDimEntry
	paneRenderCache           paneRenderCache
	paneTitleCache            map[string]paneTitleEntry
	tabFrameCache             shellFrameCache
	contextFrameCache         shellFrameCache
	paneDocks                 map[string]composerDock
	paneShells                map[string]chat.SplitShellGeometry
	paneTabFrameCaches        map[string]*shellFrameCache
	interactionHintGeneration uint64
	interactionHintVisible    bool
	previousSessions          []string
	majorEventWater           map[string]majorEventFence
	paneOutcomes              map[string]runtime.TurnOutcome

	// interruptMode is how Esc interrupts a running stream (confirmation
	// dialog, double-tap, or immediate). Shared by every tab and managed
	// via /settings.
	interruptMode messages.InterruptMode
	// sendMode is what a plain send does while the agent is working.
	sendMode       messages.SendMode
	closeTabChoice messages.CloseTabChoice

	// showBanner displays the ASCII-art startup banner on an empty
	// conversation. Shared by every tab and managed via /settings.
	showBanner     bool
	compactWorkLog bool
	scrollOnSend   bool
	// agentContextReadings shows each sidebar agent's context fill. Managed via /settings.
	agentContextReadings bool
	visibleReplies       messages.VisibleReplies

	// buildCommandCategories is a function that returns the list of command categories.
	buildCommandCategories func(context.Context, tea.Model) []commands.Category

	appName    string
	appVersion string

	// disabledCommands holds slash commands to hide and disable.
	// Normalized to start with "/".
	disabledCommands map[string]bool

	imageWriter   *tuiimage.Writer
	imageCellSize tuiimage.CellSize
}

// themeFileWatcher is the subset of *styles.ThemeWatcher the model drives.
// It is an interface so tests can fake Run.
type themeFileWatcher interface {
	Run(ctx context.Context, themeRef string, ready func()) error
}

// Transcriber is the speech-to-text interface used by the TUI. It is an
// interface (rather than the concrete *transcribe.Transcriber) so that tests
// can inject a fake implementation via WithTranscriber and so that the TUI
// does not depend on a concrete audio backend.
type Transcriber interface {
	Start(ctx context.Context, handler transcribe.TranscriptHandler) error
	Stop()
	IsRunning() bool
	IsSupported() bool
}

// Option configures the TUI.
type Option func(*appModel)

// SessionRestorer attaches an existing server-owned session without creating a blank one.
type SessionRestorer func(ctx context.Context, sessionID, workingDir string) (SpawnedSession, error)

func WithSessionRestorer(restorer SessionRestorer) Option {
	return func(m *appModel) { m.sessionRestorer = restorer }
}

// SavedTabEntries lists accessible tab metadata without opening session views.
type SavedTabEntries func(context.Context) ([]runtime.SessionSummaryEntry, error)

func WithSavedTabEntries(entries SavedTabEntries) Option {
	return func(m *appModel) { m.savedTabEntries = entries }
}

// WithRemoteWorkspace keeps new-session paths opaque to the client, including
// an explicitly workspace-less server. Client filesystem checks never apply.
func WithRemoteWorkspace(dir string) Option {
	return func(m *appModel) { m.remoteWorkspace = true; m.defaultNewSessionDir = dir }
}

// WithLeanMode enables a simplified TUI with minimal chrome:
// no sidebar, no tab bar, no overlays, no resize handle.
func WithLeanMode() Option {
	return func(m *appModel) {
		m.leanMode = true
	}
}

// WithHideSidebar hides the chat sidebar. Unlike lean mode, the rest of
// the chrome (tab bar, context strip, dialogs) remains visible. The user
// cannot bring the sidebar back via the TUI.
func WithHideSidebar() Option {
	return func(m *appModel) {
		m.hideSidebar = true
	}
}

// WithImageWriter enables image overlays for Bubble Tea's cell-based renderer.
func WithImageWriter(writer *tuiimage.Writer) Option {
	return func(m *appModel) {
		m.imageWriter = writer
	}
}

// WithDefaultWorkingDir makes generic new-session actions (/new, Ctrl+T,
// the tab-bar and status-bar "+") spawn in dir instead of opening the
// working-directory picker. A directory carried by the spawn request still
// wins. Used when --working-dir was explicitly supplied on the CLI. Sandboxes
// retain the picker: launchers supply this flag for the initial workspace,
// not to disable choosing other directories visible inside the sandbox.
func WithDefaultWorkingDir(dir string) Option {
	return func(m *appModel) {
		if !environment.InSandbox() {
			m.defaultNewSessionDir = dir
		}
	}
}

// tourMode selects the getting-started tour behavior at startup.
type tourMode int

const (
	tourModeNone tourMode = iota
	tourModeOffer
	tourModeStart
)

// WithTourStart starts the interactive getting-started tour as soon as the
// TUI launches. Ignored in lean mode, which has no overlay support.
func WithTourStart() Option {
	return func(m *appModel) {
		m.tourMode = tourModeStart
	}
}

// WithTourOffer shows the first-run dialog offering the getting-started
// tour when the TUI launches. showTelemetryNotice folds the telemetry
// notice into the offer so it never stacks with the stderr banner. Ignored
// in lean mode, which has no overlay support.
func WithTourOffer(showTelemetryNotice bool) Option {
	return func(m *appModel) {
		m.tourMode = tourModeOffer
		m.tourShowTelemetryNotice = showTelemetryNotice
	}
}

// WithAppName sets the application name.
//
// If not provided, defaults to "docker agent".
func WithAppName(name string) Option {
	return func(m *appModel) {
		m.appName = name
	}
}

// WithVersion sets the application version.
//
// If not provided, defaults to version.Version.
func WithVersion(v string) Option {
	return func(m *appModel) {
		m.appVersion = v
	}
}

// WithDisabledCommands hides and disables the given slash commands so they
// are stripped from the command palette, the slash-command parser, and
// completion. Each entry is normalized to start with "/" (so "cost" and
// "/cost" are equivalent) and lower-cased to match the registered slash
// command names (so "/Cost" and "/cost" are equivalent).
func WithDisabledCommands(slashCommands []string) Option {
	return func(m *appModel) {
		if len(slashCommands) == 0 {
			return
		}
		if m.disabledCommands == nil {
			m.disabledCommands = make(map[string]bool, len(slashCommands))
		}
		for _, c := range slashCommands {
			c = strings.ToLower(strings.TrimSpace(c))
			if c == "" {
				continue
			}
			if !strings.HasPrefix(c, "/") {
				c = "/" + c
			}
			m.disabledCommands[c] = true
		}
	}
}

// WithCommandBuilder builds the command categories shown in the command
// palette from the given function. It overrides the default command category
// builder. To include the default commands, the given function should call
// commands.BuildCommandCategories and merge the result with its own.
//
// The tea.Model passed to the builder function must not be accessed during
// the build call itself - it should only be captured for use within command
// Execute functions. There is no guarantee that the tea.Model holds all
// dependencies during the build phase, which may cause [core.Resolve] to panic.
func WithCommandBuilder(
	fn func(context.Context, tea.Model) []commands.Category,
) Option {
	return func(m *appModel) {
		m.buildCommandCategories = fn
	}
}

// WithTranscriber overrides the speech-to-text backend used by the TUI. This
// is intended for tests that need to exercise speech handlers without
// connecting to a real audio device or external API.
func WithTranscriber(t Transcriber) Option {
	return func(m *appModel) {
		if t != nil {
			m.transcriber = t
		}
	}
}

// WithToolRenderers registers custom tool-call renderers, keyed by tool name
// (e.g. "add") or a "category:<name>" key (e.g. "category:compute"). Registered
// renderers take precedence over the built-in ones, letting an embedder customize
// how specific tools are displayed — e.g. typesetting a calculator's result as
// math instead of the generic view.
//
// See pkg/tui/components/tool for the Builder contract; a renderer is typically
// a thin wrapper around toolcommon.NewBase.
func WithToolRenderers(renderers map[string]tool.Builder) Option {
	return func(m *appModel) {
		if m.toolRenderers == nil {
			m.toolRenderers = tool.NewRegistry()
		}
		for key, b := range renderers {
			m.toolRenderers.Register(key, b)
		}
	}
}

// WithSupervisor shares the host's existing view-acquisition owner with this
// shell. New allocates a supervisor only when none was supplied; it never
// duplicates the initial session's observer registration.
func WithSupervisor(owner *supervisor.Supervisor) Option {
	return func(m *appModel) { m.supervisor = owner }
}

// New creates a new Model.
func New(ctx context.Context, spawner SessionSpawner, initialApp *app.App, initialWorkingDir string, cleanup func(), opts ...Option) tea.Model {
	started := time.Now()
	tuiCtx := func() context.Context { return context.WithoutCancel(ctx) }
	themeCtx, cancelThemes := context.WithCancel(ctx)

	ar := animation.NewRuntime()

	// Initialize tab bar with configurable title length from user settings
	userSettings := userconfig.Get()
	applySavedSubagentsPreference(initialApp)
	panelWorkingDir := initialWorkingDir
	if panelWorkingDir == "" {
		panelWorkingDir, _ = os.Getwd()
	}
	tb := tabbar.New(ar, userSettings.GetTabTitleMaxLength())

	// Initialize tab store
	var ts *tuistate.Store
	var tsErr error
	ts, tsErr = tuistate.New(tuiCtx())
	if tsErr != nil {
		slog.WarnContext(ctx, "Failed to open TUI state store, tabs won't persist", "error", tsErr)
	}

	// Initialize shared command history
	historyStore, err := history.New("")
	if err != nil {
		slog.WarnContext(ctx, "Failed to initialize command history", "error", err)
	}

	initialSessionState := service.NewSessionState(initialApp.Session())
	_, asyncSessionSpawn := initialApp.SessionRuntime().(*runtime.SessionTransport)
	spawnCtx, cancelSpawns := context.WithCancel(ctx)
	sessID := initialApp.Session().ID

	m := &appModel{
		ar:            ar,
		toolRenderers: tool.NewRegistry(),
		composerGrip:  grip.NewReveal(ar),
		shutdownDone:  ctx.Done(),
		themeCtx:      themeCtx,
		cancelThemes:  cancelThemes,
		themeChanges:  make(chan messages.ThemeFileChangedMsg),
		buildCommandCategories: func(ctx context.Context, model tea.Model) []commands.Category {
			return commands.BuildCommandCategories(ctx, model.(*appModel).application)
		},
		tabBar:                        tb,
		rootTabBar:                    tb,
		tuiStore:                      ts,
		chatPages:                     map[string]chat.Page{},
		editors:                       map[string]editor.Editor{},
		sessionStates:                 map[string]*service.SessionState{sessID: initialSessionState},
		application:                   initialApp,
		asyncSessionSpawn:             asyncSessionSpawn,
		spawnContext:                  func() context.Context { return spawnCtx },
		cancelSpawns:                  cancelSpawns,
		ctx:                           tuiCtx,
		sessionState:                  initialSessionState,
		history:                       historyStore,
		pendingRestores:               make(map[string]string),
		pendingSidebars:               make(map[string]chat.SidebarSettings),
		stashedDialogs:                make(map[string]stashedDialog),
		notification:                  notification.New(),
		dialogMgr:                     dialog.New(ar),
		completions:                   completion.New(),
		tour:                          tour.New(),
		transcriber:                   transcribe.New(os.Getenv("OPENAI_API_KEY")),
		workingSpinner:                spinner.NewWithStyleProvider(ar, spinner.ModeSpinnerOnly, func() lipgloss.Style { return styles.SpinnerDotsHighlightStyle }),
		focusedPanel:                  PanelEditor,
		editorLines:                   3,
		layoutSettings:                layoutSettingsFromConfig(userSettings.GetLayout()),
		panelSettings:                 panelSettingsFromConfig(userSettings.GetPanel()),
		panelWorkingDir:               panelWorkingDir,
		dimInactivePanes:              userSettings.GetDimInactivePanes(),
		inactivePaneDim:               userSettings.GetInactivePaneDim(),
		transparentBackground:         userSettings.GetTransparentBackground(),
		interruptMode:                 messages.ParseInterruptMode(userSettings.GetInterruptConfirmation()),
		sendMode:                      messages.ParseSendMode(userSettings.GetBusySendMode()),
		closeTabChoice:                messages.ParseCloseTabChoice(userSettings.CloseTabChoice),
		gitDiffSplit:                  messages.ParseGitDiffLayout(userSettings.GetGitDiffLayout()) == messages.GitDiffSplit,
		showBanner:                    userSettings.GetShowBanner(),
		compactWorkLog:                userSettings.GetCompactWorkLog(),
		scrollOnSend:                  userSettings.GetScrollOnSend(),
		agentContextReadings:          userSettings.GetShowAgentContext(),
		visibleReplies:                messages.ParseVisibleReplies(userSettings.GetVisibleReplies()),
		keyboardEnhancementsSupported: termfeatures.SupportsModifiedEnter(os.Getenv),
		dockerDesktop:                 os.Getenv("TERM_PROGRAM") == "docker_desktop",
		appName:                       "docker agent",
		appVersion:                    version.Version,
	}

	// Apply options before creating a supervisor so host injection never
	// allocates a second session/runtime owner.
	for _, opt := range opts {
		opt(m)
	}
	if m.supervisor == nil {
		m.legacyPresentationOnly = initialApp.SessionRuntime() == nil
		m.supervisor = supervisor.New(spawner)
		if err := m.configureCompatibilityHost(ctx, initialApp, initialWorkingDir); err != nil {
			slog.WarnContext(ctx, "Failed to configure embedded session owner", "error", err)
		}
	}
	sv := m.supervisor
	if m.savedTabEntries != nil {
		m.firstFrameStart = started
	}

	m.messageBar = messagebar.NewWithRuntime(m.ar)

	// Create initial editor (after options are applied so command builder is set)
	initialEditor := editor.New(historyStore, m.editorOpts()...)
	m.editors[sessID] = initialEditor
	m.editor = initialEditor

	// Create initial chat page (after options are applied so leanMode is set)
	initialChatPage := chat.New(m.ar, m.ctx(), initialApp, initialSessionState, m.chatPageOpts()...)
	initialChatPage.SetRoutingID(sessID)
	m.chatPages[sessID] = initialChatPage
	m.chatPage = initialChatPage

	// Add the initial session to the supervisor. It borrows the run's
	// runtime like every other tab: closing it must not tear that runtime
	// down under the tabs that still use it, so cleanup is kept at run scope.
	m.runCleanup = cleanup
	if sv.FindBySession(sessID) == nil {
		if _, err := sv.AddSession(ctx, initialApp, initialApp.Session(), initialWorkingDir, nil); err != nil {
			slog.ErrorContext(ctx, "Failed to supervise initial session", "error", err)
		}
	}

	// Restore persisted tabs or persist the initial one.
	m.restoreTabs(ctx, ts, sv, spawner, initialApp, sessID, initialWorkingDir)
	if m.pendingRestores[sessID] == "" {
		m.restoreTabSidebar(sessID)
	}
	if ts != nil && userconfig.Get().GetRestoreTabs() {
		m.restorePaneWorkspaceState(tuiCtx(), ts)
	}

	// Initialize tab bar with current tabs and materialize live members of the
	// restored active pane workspace before the first frame.
	tabs, activeIdx := sv.GetTabs()
	m.initialTabCmd = tea.Batch(tb.SetVisible(!m.leanMode), m.setTabs(tabs, activeIdx), m.ensurePaneWorkspaceComponents())

	return m
}

// Resolve implements dependency resolution for the appModel.
// See core.Resolve for additional information.
func (m *appModel) Resolve(v any) any {
	switch v.(type) {
	case **app.App:
		return m.application
	case **service.SessionState:
		return m.sessionState
	case *chat.Page:
		return m.chatPage
	case *editor.Editor:
		return m.editor
	}

	return nil
}

// SetProgram sets the tea.Program for the supervisor to send routed messages.
// It also starts watching the active theme.
func (m *appModel) SetProgram(p *tea.Program) {
	m.program = p
	m.supervisor.SetProgram(p)

	m.themeWatcher = styles.NewThemeWatcher(m.sendThemeChange)
	m.watchCurrentTheme()
}

// watchCurrentTheme points the theme watcher at the currently applied theme
// so edits to its backing file hot-reload it. The watcher no-ops for themes
// without a user theme file (e.g. built-ins).
func (m *appModel) watchCurrentTheme() {
	m.themeMu.Lock()
	defer m.themeMu.Unlock()

	if m.cancelThemeRun != nil {
		m.cancelThemeRun()
		<-m.themeRunDone
	}
	if m.themeWatcher == nil || m.themeCtx.Err() != nil {
		return
	}
	themeRef := styles.CurrentTheme().Ref
	if themeRef == "" {
		return
	}
	ctx, cancel := context.WithCancel(m.themeCtx)
	m.cancelThemeRun = cancel
	watcher := m.themeWatcher
	ready, done := make(chan struct{}), make(chan struct{})
	m.themeRunDone = done
	go func() {
		defer close(done)
		defer cancel()
		if err := watcher.Run(ctx, themeRef, func() { close(ready) }); err != nil {
			slog.WarnContext(ctx, "Failed to watch theme file", "theme", themeRef, "error", err)
		}
	}()
	select {
	case <-ready:
	case <-done:
	}
}

// sendThemeChange never ties filesystem cleanup to the UI consuming a message.
func (m *appModel) sendThemeChange(ctx context.Context, themeRef string) {
	select {
	case m.themeChanges <- messages.ThemeFileChangedMsg{ThemeRef: themeRef}:
	case <-ctx.Done():
	}
}

// waitForThemeChange returns a command that delivers the next theme change.
// Each handled ThemeFileChangedMsg re-arms it.
func (m *appModel) waitForThemeChange() tea.Cmd {
	ctx, changes := m.themeCtx, m.themeChanges
	if changes == nil {
		return nil
	}
	return func() tea.Msg {
		select {
		case msg := <-changes:
			return msg
		case <-ctx.Done():
			return nil
		}
	}
}

// reapplyKeyboardEnhancements forwards the cached keyboard enhancements message
// to the active chat page and editor so new/replaced instances pick up the
// terminal's key disambiguation support.
func (m *appModel) reapplyKeyboardEnhancements() tea.Cmd {
	if m.keyboardEnhancements == nil {
		return nil
	}
	chatCmd := m.updateChatCmd(*m.keyboardEnhancements)
	editorCmd := m.updateEditorCmd(*m.keyboardEnhancements)
	return tea.Batch(chatCmd, editorCmd)
}

func (m *appModel) commandCategories() []commands.Category {
	categories := m.buildCommandCategories(m.ctx(), m)
	if !m.leanMode {
		categories = append([]commands.Category{m.paneCommandCategory()}, categories...)
	}
	if len(m.disabledCommands) == 0 {
		return categories
	}
	filtered := make([]commands.Category, 0, len(categories))
	for _, cat := range categories {
		items := make([]commands.Item, 0, len(cat.Commands))
		for _, item := range cat.Commands {
			if m.disabledCommands[item.SlashCommand] {
				continue
			}
			items = append(items, item)
		}
		if len(items) == 0 {
			continue
		}
		cat.Commands = items
		filtered = append(filtered, cat)
	}
	return filtered
}

// chatPageOpts returns the chat.PageOption slice derived from the current
// appModel configuration (e.g. lean mode).
func (m *appModel) chatPageOpts() []chat.PageOption {
	opts := []chat.PageOption{
		chat.WithToolRenderers(m.toolRenderers),
		chat.WithCommandParser(commands.NewParser(m.commandCategories()...)),
		chat.WithLayoutSettings(m.layoutSettings),
		chat.WithInterruptMode(m.interruptMode),
		chat.WithSendMode(m.sendMode),
		chat.WithShowBanner(m.showBanner),
		chat.WithCompactWorkLog(m.compactWorkLog),
		chat.WithScrollOnSend(m.scrollOnSend),
		chat.WithAgentContextReadings(m.agentContextReadings),
		chat.WithVisibleReplies(m.visibleReplies),
	}

	if m.leanMode {
		opts = append(opts, chat.WithLeanMode())
	}
	if m.hideSidebar {
		opts = append(opts, chat.WithHideSidebar())
	}
	return opts
}

// editorOpts returns the editor.Option slice derived from the current appModel.
func (m *appModel) editorOpts() []editor.Option {
	opts := []editor.Option{
		editor.WithAnimationRuntime(m.ar),
		editor.WithCompletions(
			completions.NewCommandCompletion(m.commandCategories()),
			completions.NewFileCompletion(m.ctx()),
		),
	}
	if m.application.IsReadOnly() {
		opts = append(opts, editor.WithReadOnly())
	}
	return opts
}

// initSessionComponents creates a new chat page, session state, and editor for
// the given app and stores them in the per-session maps under tabID. The active
// convenience pointers (m.chatPage, m.sessionState, m.editor) are also updated.
func (m *appModel) initSessionComponents(tabID string, a *app.App, sess *session.Session) {
	m.createSessionComponents(tabID, a, sess)
	m.application = a
	m.sessionState = m.sessionStates[tabID]
	m.chatPage = m.chatPages[tabID]
	m.editor = m.editors[tabID]
}

// createSessionComponents builds the canonical components without changing focus.
// Command closures retain the live root resolver, as on normal tab activation;
// this does not create a supervisor, execution owner, or additional observer.
func (m *appModel) createSessionComponents(tabID string, a *app.App, sess *session.Session) {
	applySavedSubagentsPreference(a)
	m.disposeSessionComponents(tabID)
	ss := service.NewSessionState(sess)
	cp := chat.New(m.ar, m.ctx(), a, ss, m.chatPageOpts()...)
	cp.Update(m.planSidebarData)
	cp.SetRoutingID(tabID)
	opts := []editor.Option{editor.WithAnimationRuntime(m.ar), editor.WithCompletions(completions.NewCommandCompletion(m.commandCategories()), completions.NewFileCompletion(m.ctx()))}
	if a.IsReadOnly() {
		opts = append(opts, editor.WithReadOnly())
	}
	ed := editor.New(m.history, opts...)
	if text := m.retainedOpeningInput[tabID]; text != "" {
		ed.SetValue(text)
		delete(m.retainedOpeningInput, tabID)
	}
	m.chatPages[tabID], m.sessionStates[tabID], m.editors[tabID] = cp, ss, ed
}

func (m *appModel) contextShutdownCmd() tea.Cmd {
	return func() tea.Msg {
		go func() {
			<-m.shutdownDone
			m.cleanupManagedResources()
		}()
		return nil
	}
}

// Init initializes the model.
func (m *appModel) Init() tea.Cmd {
	cmd := tea.Batch(m.init(), m.tourStartupCmd(), m.autoThemeInitCmd(), m.preparePanel(), tea.Raw(ansi.WindowOp(ansi.RequestCellSizeWinOp)))
	cmd = tea.Batch(cmd, m.waitForThemeChange())
	cmd = tea.Batch(cmd, m.initTmuxVisibilityCmd())
	if m.ar != nil {
		cmd = tea.Batch(cmd, m.ar.Continue())
	}
	return core.MapCommand(cmd, nil)
}

// autoThemeInitCmd enables DEC mode 2031 (terminal color-scheme reports) so
// terminals that support it push light/dark changes live while the auto
// theme is active. Terminals without the mode ignore the sequence. When the
// auto theme is off nothing is emitted, keeping default runs byte-identical.
func (m *appModel) autoThemeInitCmd() tea.Cmd {
	if !styles.AutoThemeEnabled() {
		return nil
	}
	m.lightDarkModeSet = true
	return tea.Raw(ansi.SetModeLightDark)
}

// quitCmd returns tea.Quit, first resetting DEC mode 2031 when the auto
// theme enabled it, so the terminal stops sending color-scheme reports
// after exit.
func (m *appModel) quitCmd() tea.Cmd {
	// Bubble Tea leaves the final frame in scrollback in lean mode.
	m.paneHidden, m.viewCacheValid = false, false
	m.tmuxVisibilityProbe = nil
	m.visibilityGeneration++
	if !m.lightDarkModeSet {
		return tea.Quit
	}
	m.lightDarkModeSet = false
	return tea.Sequence(tea.Raw(ansi.ResetModeLightDark), tea.Quit)
}

// tourStartupCmd applies the configured startup tour mode: start the tour
// right away or open the first-run offer dialog. The visual tour remains
// full-layout-only; ordinary dialogs are available in both shells.
func (m *appModel) tourStartupCmd() tea.Cmd {
	if m.leanMode {
		return nil
	}
	switch m.tourMode {
	case tourModeStart:
		return core.CmdHandler(messages.StartTourMsg{})
	case tourModeOffer:
		return core.CmdHandler(dialog.OpenDialogMsg{
			Model: dialog.NewTourOfferDialog(m.tourShowTelemetryNotice),
		})
	default:
		return nil
	}
}

func (m *appModel) init() tea.Cmd {
	m.restoringTabs = true
	defer func() { m.restoringTabs = false }()
	tabCmd := m.initialTabCmd
	m.initialTabCmd = nil
	shutdownCmd := tea.Batch(m.contextShutdownCmd(), tabCmd)
	initialCommands := m.application.InitialEventCommands()
	teaInitialCommands := make([]tea.Cmd, 0, len(initialCommands))
	for _, command := range initialCommands {
		teaInitialCommands = append(teaInitialCommands, func() tea.Msg { return command() })
	}
	// If a different tab should be active on startup, switch to it directly.
	// The initial tab's pending restore stays lazy — it will be loaded via
	// handleSwitchTab when the user eventually opens it, just like every
	// other non-active restored tab.
	if m.pendingActiveTab != "" && m.pendingActiveTab != m.supervisor.ActiveID() {
		tabID := m.pendingActiveTab
		m.pendingActiveTab = ""
		_, switchCmd := m.handleSwitchTab(tabID)
		return tea.Batch(m.dialogMgr.Init(), switchCmd, m.syncInputCursor(), shutdownCmd)
	}

	m.pendingActiveTab = ""
	activeID := m.supervisor.ActiveID()
	if persisted := m.pendingRestores[activeID]; persisted != "" {
		return tea.Batch(m.dialogMgr.Init(), m.beginHostedLoad(persisted, activeID, nil), m.syncInputCursor(), shutdownCmd)
	}

	return tea.Batch(
		shutdownCmd,
		m.prepareCommandMetadata(),
		m.dialogMgr.Init(),
		m.chatPage.Init(),
		chat.WatchGitBranch(m.chatPage),
		m.editor.Init(),
		m.editor.Focus(),
		m.syncInputCursor(),
		m.refreshPlanSidebarCmd(),
		tea.Sequence(teaInitialCommands...),
	)
}

// Update handles messages. It wraps update so the getting-started tour can
// observe every message that flows through the TUI (to detect completed
// steps) without ever consuming it. The root owns animation scheduling: commit
// registrations only after all lifecycle postprocessing and preserve the command
// even on pointer-wrapper and other early returns.
func (m *appModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if tick, ok := msg.(cursor.BlinkMsg); ok {
		return m, m.advanceInputCursor(tick)
	}
	model, cmd := m.updateWithLifecycle(msg)
	if notices := m.takeOpeningNotices(); len(notices) > 0 {
		cmd = tea.Batch(append([]tea.Cmd{cmd}, notices...)...)
	}
	cmd = tea.Batch(cmd, m.preparePanel(), m.prepareCommandMetadata(), m.syncInputCursor())
	m.syncNotificationAvoidance()
	if m.ar != nil {
		cmd = tea.Batch(cmd, m.ar.Continue())
	}
	if m.imageWriter != nil {
		// Publish the frame before asking for a write: marker changes can leave
		// Bubble Tea's text-only view identical. Its following View is a cache hit.
		m.View()
		if m.imageWriter.RequestFlush() {
			cmd = tea.Batch(cmd, tea.Raw("\x1b7\x1b8"))
		}
	}
	return model, core.MapCommand(cmd, nil)
}

// updateWithLifecycle processes nested pointer and routed messages without
// scheduling. Only the outer Update commits a timer, after every nested event
// has finished starting, stopping, or replacing its animation registrations.
func (m *appModel) updateWithLifecycle(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg.(type) {
	case core.SequenceMsg, core.ClipboardMsg:
		return m, core.MapCommand(core.CmdHandler(msg), nil)
	}

	switch pointer := msg.(type) {
	case messages.PointerBoundaryMsg:
		_, pendingCmd := m.updateWithLifecycle(pointer.Pending)
		model, eventCmd := m.updateWithLifecycle(pointer.Event)
		return model, tea.Batch(pendingCmd, eventCmd)
	case messages.PointerUpdateMsg:
		if pointer.HasWheel {
			if pointer.WheelHorizontal && (m.leanMode || m.hitTestRegion(pointer.Y) != regionTabBar || pointer.X < m.tabOrigin() || pointer.X >= m.tabOrigin()+m.tabWidth()) {
				return m, nil
			}
			return m.updateWithLifecycle(messages.WheelCoalescedMsg{Delta: pointer.WheelDelta, X: pointer.X, Y: pointer.Y})
		}
		if pointer.Motion != nil {
			return m.updateWithLifecycle(*pointer.Motion)
		}
		return m, nil
	}
	_, tick := msg.(animation.TickMsg)
	contextUsageReady := m.activeContextUsageReady()
	bannerHeight, contentLines := 0, 0
	hadEditorValue := false
	if !tick {
		bannerHeight, contentLines = m.editor.BannerHeight(), m.editor.ContentLineCount()
		hadEditorValue = m.editor.Value() != ""
	}
	var promptCmd tea.Cmd
	switch msg.(type) {
	case tea.KeyPressMsg, tea.BlurMsg:
		promptCmd = m.cancelInteractionHint()
	case tea.PasteMsg, tea.MouseClickMsg, tea.MouseWheelMsg, messages.WheelCoalescedMsg:
		promptCmd = tea.Batch(m.cancelInteractionHint(), m.clearResponsePrompt())
	}
	previousEditor := m.editor
	wasReviewFocused := m.reviewFocused()
	model, cmd := m.update(msg)
	if wasReviewFocused != m.reviewFocused() {
		m.viewCacheValid = false
		target := min(m.composerMaxTextHeight(), max(1, m.editor.ContentLineCount()))
		if m.manualEditorHeight > 0 {
			target = min(m.composerMaxTextHeight(), m.manualEditorHeight)
		}
		if m.reviewFocused() {
			target = 1
		}
		needsReviewCollapse := m.reviewFocused() && (m.editorHeight > 1 || m.editorHeightTarget > 1)
		needsComposerRestore := !m.reviewFocused() && target > 1 && (m.editorHeight == 1 || m.editorHeightTarget == 1)
		if needsReviewCollapse || needsComposerRestore {
			m.editorHeightReviewFocusTransition = true
			cmd = tea.Batch(cmd, m.resizeAll())
		}
	}
	cmd = tea.Batch(cmd, m.syncGitReview())
	if previousEditor != m.editor || m.dialogMgr.Open() || m.paneHidden {
		if hover, ok := previousEditor.(editor.BannerHover); ok {
			if hover.CancelBannerHover() {
				m.viewCacheValid = false
			}
		}
		if hover, ok := m.editor.(editor.BannerHover); ok {
			if hover.CancelBannerHover() {
				m.viewCacheValid = false
			}
		}
	}
	cmd = tea.Batch(promptCmd, cmd)
	if !tick && m.responsePrompt.sessionID != "" && (!m.chatPage.IsWorking() || m.dialogMgr.Open() || m.responsePrompt.generation != m.responseRunGeneration) {
		cmd = tea.Batch(cmd, m.clearResponsePrompt())
	}
	if !tick {
		cmd = tea.Batch(cmd, m.syncContextBar())
		switch msg.(type) {
		case runtime.Event, messages.RoutedMsg, messages.SessionRuntimeEventMsg, messages.SwitchTabMsg:
			cmd = tea.Batch(cmd, m.syncTabAgents())
		}
	}
	editorCleared := !tick && previousEditor == m.editor && hadEditorValue && m.editor.Value() == ""
	if editorCleared {
		m.editorShrinkDelayed = true
		m.manualEditorHeight = 0
		delete(m.paneManualEditorHeights, m.paneFocus())
	}
	if !tick && (editorCleared || bannerHeight != m.editor.BannerHeight() || contentLines != m.editor.ContentLineCount() || contextUsageReady != m.activeContextUsageReady()) {
		cmd = tea.Batch(cmd, m.resizeAll())
	}
	m.validateMessagesScrollbar()
	if !tick {
		m.syncReviewAnimations()
		m.syncScrollbarPointer(msg)
	}
	if obs := m.tour.Observe(msg); obs != nil {
		cmd = tea.Batch(cmd, obs)
	}
	return model, cmd
}

func tabVisualGeneration(tabBar *tabbar.TabBar) uint64 {
	if tabBar == nil {
		return 0
	}
	return tabBar.VisualGeneration()
}

func (m *appModel) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	// Unchanged visibility polls must not invalidate an idle frame.
	switch msg := msg.(type) {
	case tmuxVisibilityPollMsg:
		cmd := m.checkTmuxVisibilityCmd()
		return m, cmd
	case tmuxVisibilityMsg:
		cmd := m.handleTmuxVisibility(msg)
		return m, cmd
	}
	beforeVisual := m.chatPage.VisualGeneration()
	beforePanesValid := m.visiblePaneCacheValid()
	beforeSidebarVisual := sidebarVisualGeneration(m.chatPage)
	beforeTabVisual := tabVisualGeneration(m.tabBar)
	beforeEditorHeight := m.editorHeight
	canRestore := m.canRestorePointerCache(msg)
	defer func() {
		if canRestore && ((!m.visiblePaneCacheValid() && beforePanesValid) || m.chatPage.VisualGeneration() != beforeVisual ||
			sidebarVisualGeneration(m.chatPage) != beforeSidebarVisual ||
			tabVisualGeneration(m.tabBar) != beforeTabVisual ||
			m.editorHeight != beforeEditorHeight) {
			m.viewCacheValid = false
		}
	}()
	if _, isTick := msg.(animation.TickMsg); !isTick && !canRestore {
		m.viewCacheValid = false
	}
	// Lean hides visual geometry only; nonvisual commands keep their canonical
	// handlers and existing dialogs render in the normal-screen shell.
	if m.leanMode {
		switch msg.(type) {
		case messages.OpenPanesMsg, messages.PaneActionMsg, messages.StartTourMsg:
			return m, notification.InfoCmd("Pane geometry and tour are available in the full TUI")
		}
	}

	if handled, cmd := m.openingInput(msg); handled {
		return m, cmd
	}
	switch msg := msg.(type) {
	case capabilityResult:
		// Command metadata belongs to the App/route, not model-picker dialog
		// generation. Opening a picker must not strand completion hydration.
		if msg.refresh {
			if msg.metadataGeneration != m.metadataGeneration {
				return m, nil
			}
			msg.scope.epoch = m.modelPickerGeneration
		}
		if !m.capabilityScopeCurrent(msg.scope) {
			return m, nil
		}
		if msg.branch != nil {
			return m, m.beginHostedLoad(msg.branch.ID, msg.target, msg.send)
		}
		if msg.refresh {
			var warning tea.Cmd
			if msg.metadataErr != nil {
				warning = notification.ErrorCmd("Command metadata unavailable; reopen command palette to retry: " + msg.metadataErr.Error())
			}
			categories := m.commandCategories()
			return m, tea.Batch(warning, m.updateEditorCmd(commands.CategoriesUpdatedMsg{Categories: categories}), m.updateChatCmd(commands.CategoriesUpdatedMsg{Categories: categories}))
		}
		if msg.message != nil {
			return m, m.processCapabilityMessage(msg.message)
		}
		return m, nil
	case messages.PreviewPanelMsg:
		if m.panelPreviewOriginal == nil {
			original := messages.NormalizePanelSettings(m.panelSettings)
			m.panelPreviewOriginal = &original
		}
		return m.applyPanelSettings(msg.Panel)
	case messages.CancelPanelPreviewMsg:
		m.panelPreviewOriginal = nil
		return m.applyPanelSettings(msg.Original)
	case panelTodosMsg:
		return m, m.acceptPanelTodos(msg)
	case panelTitlesMsg:
		return m, m.acceptPanelTitles(msg)
	case messages.OpenTodoEditMsg:
		return m, m.openTodoEditor(msg)
	case messages.SaveTodoDescriptionMsg:
		return m, m.saveTodoDescription(msg)
	case todoDescriptionResult:
		return m, m.finishTodoDescription(msg)
	case messages.OpenTodosMsg:
		return m, m.openTodos(msg)
	case messages.EditTodoMsg:
		return m, m.editTodo(msg)
	case todoRemovalConfirmedMsg:
		return m, m.confirmTodoRemoval(msg)
	case todoMutationMsg:
		return m, m.finishTodoMutation(msg)
	case subagentOpenedMsg:
		cmd := m.finishSubagentOpening(msg)
		return m, cmd
	case messagebar.SetMessageMsg, messagebar.ClearMessageMsg:
		m.ensureMessageBar()
		cmd := m.messageBar.Update(msg)
		if m.focusedPanel == PanelMessageBar && !m.messageBar.Focused() {
			m.focusedPanel = PanelEditor
			cmd = tea.Batch(cmd, m.focusReviewComposer())
		}
		return m, cmd
	// --- Routing & Animation ---

	case focusedCompletionMsg:
		if msg.owner != m.paneFocus() || msg.epoch != m.completionEpoch {
			return m, nil
		}
		return m.updateWithLifecycle(msg.inner)

	case messages.RoutedMsg:
		return m.handleRoutedMsg(msg)

	case chat.GlobalMsg:
		return m.handleChatGlobal(msg)

	case animation.TickMsg:
		accepted, ok := m.ar.Accept(msg)
		if !ok {
			return m, nil
		}
		msg = accepted
		if hover, ok := m.editor.(editor.BannerHover); ok && !m.paneHidden {
			hover.TickBannerHover(msg)
		}
		// Consume but do not fan out or continue ticks while hidden. The
		// Update epilogue re-arms on visibility, or keeps a still-outstanding lease.
		if m.paneHidden {
			return m, nil
		}
		m.tickReviewAnimation(msg)
		if m.composerGrip.Tick(msg) {
			msg.MarkDirty()
		}
		updatedNotification, notificationCmd := m.notification.Update(msg)
		m.notification = updatedNotification
		cmds := []tea.Cmd{notificationCmd, m.tickSessionOpening(msg), m.tickVisiblePanes(msg), m.updateDialogCmd(msg), m.tickResponsePrompt(), m.adoptPaneSource()}
		if m.messageBar != nil {
			cmds = append(cmds, m.messageBar.Update(msg))
			if m.messageBar.TakeVisualDirty() {
				msg.MarkDirty()
			}
		}
		if m.editorHeightMotion.Running() {
			m.editorHeightMotion.Tick()
			if !m.editorHeightMotion.Running() {
				m.editorShrinkDelayed = false
			}
			height := m.editorHeightMotion.Lerp(m.editorHeightFrom, m.editorHeightTarget)
			if height != m.editorHeight {
				m.editorHeight = height
				cmds = append(cmds, m.resizeAll())
				msg.MarkDirty()
			}
		}
		if m.contextBar != nil {
			m.contextBar.Update(msg)
		}
		cmds = append(cmds, m.tabBar.Tick())
		paneTabCmd, paneTabDirty := m.tickPaneTabBars()
		if paneTabCmd != nil {
			cmds = append(cmds, paneTabCmd)
		}
		tabDirty, dialogDirty := m.tabBar.TakeVisualDirty() || paneTabDirty, m.dialogMgr.TakeVisualDirty()
		if tabDirty || dialogDirty {
			msg.MarkDirty()
		}
		// Update working spinner
		if m.chatPage.IsWorking() {
			model, cmd := m.workingSpinner.Update(msg)
			m.workingSpinner = model.(spinner.Spinner)
			cmds = append(cmds, cmd)
		}
		// Root-owned title and tab indicators are time-based rather than stateful
		// children, so include their rendered frame boundaries in the shared
		// dirty decision.
		before, after := msg.ElapsedBounds()
		if m.panelAnimation.IsActive() && animation.Card.FrameIndexAt(before) != animation.Card.FrameIndexAt(after) {
			msg.MarkDirty()
		}
		if (m.chatPage.IsWorking() && animation.Chat.FrameIndexAt(before) != animation.Chat.FrameIndexAt(after)) ||
			(m.hasRunningPane() && animation.Card.FrameIndexAt(before) != animation.Card.FrameIndexAt(after)) {
			msg.MarkDirty()
		}

		if msg.Dirty() {
			m.viewCacheValid = false
		}
		return m, tea.Batch(cmds...)

	// --- Tab management ---

	case paneHydratedMsg:
		cmd := m.finishPaneHydration(msg)
		return m, cmd

	case hostedLoadResult:
		cmd := m.finishHostedLoad(msg)
		return m, cmd

	case paneSourcePreparedMsg:
		cmd := m.finishPaneSourcePrepared(msg)
		return m, cmd

	case paneSourceCommittedMsg:
		cmd := m.finishPaneSourceCommitted(msg)
		return m, cmd

	case paneCatalogRefreshMsg:
		cmd := m.refreshPaneCatalog()
		return m, cmd

	case paneCatalogResult:
		cmd := m.finishPaneCatalog(msg)
		return m, cmd

	case messages.OpenGitReviewMsg:
		return m, m.openGitReview(msg.Files)
	case messages.RevealGitChangesMsg:
		return m, m.revealGitChanges()
	case sidebar.GitRequestMsg:
		return m, m.handleGitSidebarRequest(msg)
	case sidebar.GitWatchMsg:
		return m, m.handleGitWatch(msg)
	case gitAutoRefreshMsg:
		return m, m.handleGitAutoRefresh(msg)
	case gitReviewTaskResult:
		return m, m.applyGitReviewTask(msg)
	case gitReviewIdentityMsg:
		cmd := m.applyGitReviewIdentity(msg)
		return m, cmd
	case gitReviewPeerContent:
		cmd := m.applyGitReviewPeerContent(msg)
		return m, cmd
	case reviewExternalEditorDone:
		return m, m.finishReviewExternalEditor(msg)
	case reviewcomponent.RefreshRequestMsg, reviewcomponent.LoadWorktreeRequestMsg, reviewcomponent.LoadDirectoryRequestMsg, reviewcomponent.OpenDocumentRequestMsg, reviewcomponent.CloseRequestMsg, reviewcomponent.DockToggleRequestMsg, reviewcomponent.FocusRequestMsg, reviewcomponent.CopyRequestMsg, reviewcomponent.SelectionChangedMsg,
		reviewcomponent.HighlightedMsg, reviewcomponent.CommentResultMsg, reviewcomponent.GeneralCommentRequestMsg, reviewcomponent.OpenExternalEditorRequestMsg, reviewcomponent.CounterpartRequestMsg, reviewcomponent.AddCommentMsg, reviewcomponent.EditCommentMsg, reviewcomponent.DeleteCommentMsg, reviewcomponent.PreviewDraftMsg, reviewcomponent.SendDraftMsg, reviewcomponent.CancelPreviewMsg, gitReviewSendResult,
		dialog.ReviewTargetResultMsg, dialog.ReviewTargetMoreMsg, gitReviewCatalogResult, gitReviewResolved, gitReviewAgents:
		return m, m.handleReviewComponentMessage(msg)
	case messages.OpenPanesMsg:
		cmd := m.executePaneArguments(msg.Arguments)
		return m, cmd

	case paneChosenMsg:
		cmd := m.handlePaneChoice(msg)
		return m, cmd

	case messages.PaneActionMsg:
		cmd := m.handlePaneAction(msg)
		return m, cmd

	case messages.TabsUpdatedMsg:
		if (m.paneGesture != nil && !m.paneGestureOrderValid(tabOrderIDs(msg.Tabs))) || (m.paneHydration != nil && !slices.Equal(m.paneHydration.order, tabOrderIDs(msg.Tabs))) {
			m.cancelPaneGesture()
		}
		prevHeight := m.tabBar.Height()
		tabCmd := m.setTabs(msg.Tabs, msg.ActiveIdx)
		if m.tabBar.Height() != prevHeight {
			cmd := m.resizeAll()
			return m, tea.Batch(tabCmd, cmd)
		}
		return m, tabCmd

	case tabbar.DragHoldMsg, tabbar.ScrollDelayMsg:
		return m, m.tabBar.Update(msg)

	case messages.SpawnSessionMsg:
		return m.handleSpawnSession(msg.WorkingDir)

	case spawnedSessionMsg:
		return m.finishSpawnSession(msg)

	case messages.SwitchTabMsg:
		if msg.Workspace {
			msg.SessionID = m.workspaceTabFocus(msg.SessionID)
		}
		return m.handleSwitchTab(msg.SessionID)

	case messages.CloseTabMsg:
		return m.handleCloseTab(msg.SessionID)

	case messages.CloseWorkspaceMsg:
		return m.handleCloseWorkspace(msg.SessionID)

	case workspaceCloseConfirmedMsg:
		return m.confirmCloseWorkspace(msg.request)

	case messages.StopSubagentSubtreeMsg:
		return m, m.stopSubagentSubtree(msg.NodeID)

	case messages.SetUseSubagentsMsg:
		return m, m.setUseSubagents(msg.Enabled)

	case delegationPolicyMsg:
		cmd := m.applyDelegationPolicy(msg)
		return m, cmd

	case messages.ShowSubagentSessionsMsg:
		cmd := m.showSubagentSessions()
		return m, cmd

	case messages.ReturnToPreviousSessionMsg:
		return m.returnToPreviousSession()

	case messages.OpenSubagentMsg:
		return m.handleOpenSubagent(msg)

	case messages.OpenTreeAttentionMsg:
		return m.openTreeAttention()

	case messages.ReorderTabMsg:
		tabCmd := m.handleReorderTab(msg)
		return m, tabCmd

	case messages.SidebarSettingsChangedMsg:
		if m.hideSidebar {
			return m, nil
		}
		m.persistPaneSidebar(m.paneFocus())
		return m, nil

	// --- Focus requests from content view ---

	case messages.RequestFocusMsg:
		switch msg.Target {
		case messages.PanelMessages:
			if m.focusedPanel != PanelContent {
				m.focusedPanel = PanelContent
				m.editor.Blur()
			}
			if msg.ClickX != 0 || msg.ClickY != 0 {
				return m, m.chatPage.FocusMessageAt(msg.ClickX, msg.ClickY)
			}
			return m, m.chatPage.FocusMessages()
		case messages.PanelSidebarTitle:
			if m.focusedPanel != PanelContent {
				m.focusedPanel = PanelContent
				m.chatPage.BlurMessages()
				m.editor.Blur()
			}
			return m, nil
		case messages.PanelEditor:
			if m.focusedPanel != PanelEditor {
				m.focusedPanel = PanelEditor
				m.chatPage.BlurMessages()
				return m, m.focusReviewComposer()
			}
		}
		return m, nil

	// --- Working state from content view ---

	case messages.WorkingStateChangedMsg:
		return m.handleWorkingStateChanged(msg)

	// --- Window / Terminal ---

	case uv.CellSizeEvent:
		cell := tuiimage.CellSize{Width: msg.Width, Height: msg.Height}
		if !cell.Valid() || cell == m.imageCellSize {
			return m, nil
		}
		m.imageCellSize = cell
		m.viewCacheValid = false
		if m.imageWriter != nil {
			m.imageWriter.Invalidate()
		}
		return m, m.updateDialogCmd(dialog.ImageCellSizeMsg(cell))
	case tea.WindowSizeMsg:
		if m.imageWriter != nil {
			m.imageWriter.Invalidate()
		}
		m.wWidth, m.wHeight = msg.Width, msg.Height
		// Old geometry can push stale lean-mode lines into scrollback.
		m.viewCacheInitialized = false
		cmd := m.handleWindowResize(msg.Width, msg.Height)
		return m, tea.Batch(cmd, tea.Raw(ansi.WindowOp(ansi.RequestCellSizeWinOp)))

	case tea.BlurMsg:
		chat.CancelSidebarPointer(m.chatPage)
		m.reviewHoldC = false
		m.cancelPaneGesture()
		m.focused = false
		m.blurred = true
		m.isDragging, m.isHoveringHandle = false, false
		m.resetComposerGrip()
		var barCmd tea.Cmd
		if m.messageBar != nil {
			barCmd = m.messageBar.Update(msg)
		}
		return m, tea.Batch(m.tabBar.Update(msg), barCmd)

	case tea.FocusMsg:
		m.blurred = false
		// Focus proves visibility and supersedes any in-flight tmux snapshot.
		m.visibilityGeneration++
		resume := m.setPaneHidden(false)
		// Filter spurious FocusMsg: RestoreTerminal re-enables focus
		// reporting which delivers a FocusMsg even when we never blurred.
		if m.focused {
			return m, resume
		}
		m.focused = true

		cmds := []tea.Cmd{resume}
		if styles.AutoThemeEnabled() {
			// Terminals without mode 2031 can still flip their appearance
			// while we're in the background; re-query on focus so the auto
			// theme catches up.
			cmds = append(cmds, tea.RequestBackgroundColor)
		}
		if m.dockerDesktop && m.program != nil {
			// Docker Desktop: the terminal may have lost all mode state (alt
			// screen, mouse tracking, keyboard enhancements, background
			// color, etc.). A full release/restore cycle re-emits every mode
			// sequence and forces a complete repaint.
			cmds = append(cmds, func() tea.Msg {
				_ = m.program.ReleaseTerminal()
				_ = m.program.RestoreTerminal()
				return nil
			})
		}
		return m, tea.Batch(cmds...)

	case tea.BackgroundColorMsg:
		return m.handleColorSchemeChange(msg.IsDark())

	// DEC mode 2031 color-scheme reports. bubbletea passes these ultraviolet
	// events through untyped, so they are matched here directly.
	case uv.DarkColorSchemeEvent:
		return m.handleColorSchemeChange(true)

	case uv.LightColorSchemeEvent:
		return m.handleColorSchemeChange(false)

	case tea.KeyboardEnhancementsMsg:
		m.keyboardEnhancements = &msg
		m.keyboardEnhancementsSupported = msg.Flags != 0 || termfeatures.SupportsModifiedEnter(os.Getenv)
		m.keyReleaseSupported = msg.SupportsEventTypes()
		if !m.keyReleaseSupported {
			m.reviewHoldC = false
		}
		return m, tea.Batch(m.updateChatCmd(msg), m.updateEditorCmd(msg))

	// --- Keyboard input ---

	case tea.KeyPressMsg:
		return m.handleKeyPress(msg)

	case tea.KeyReleaseMsg:
		return m.handleKeyRelease(msg)

	case tea.PasteMsg:
		if m.reviewCapturing() {
			return m, m.reviewModel().HandlePaste(msg)
		}
		if m.dialogMgr.Open() {
			return m.forwardDialog(msg)
		}
		// Local message/title edits own paste, not the background composer.
		if m.chatPage.IsInlineEditing() || m.chatPage.IsTitleEditing() {
			return m.forwardChat(msg)
		}
		// Forward paste to editor
		cmd := m.updateEditorCmd(msg)
		if m.reviewCommentInput != nil && m.reviewCommentInput.general {
			if saveCmd := m.captureReviewGeneral(m.reviewCommentInput.owner); saveCmd != nil {
				cmd = tea.Batch(cmd, saveCmd)
			}
		}
		return m, cmd

	// --- Mouse ---

	case tea.MouseWheelMsg:
		if msg.Button == tea.MouseWheelUp || msg.Button == tea.MouseWheelDown {
			delta := 1
			if msg.Button == tea.MouseWheelUp {
				delta = -1
			}
			return m.handleWheelCoalesced(messages.WheelCoalescedMsg{X: msg.X, Y: msg.Y, Delta: delta})
		}
		return m, nil

	case tea.MouseClickMsg:
		return m.handleMouseClick(msg)

	case tea.MouseMotionMsg:
		return m.handleMouseMotion(msg)

	case tea.MouseReleaseMsg:
		return m.handleMouseRelease(msg)

	case messages.WheelCoalescedMsg:
		return m.handleWheelCoalesced(msg)

	// --- Dialog lifecycle ---

	case dialog.OpenDialogMsg:
		m.cancelSidebarPlanEdit()
		if state, ok := msg.Model.(interface{ Disposed() bool }); ok && state.Disposed() {
			return m, nil
		}
		identity := app.InteractionIdentity(msg.OriginatingEvent)
		if identity.InteractionID != "" && m.application != nil {
			if head := m.application.Presentation(); head != nil && !head.HasInteraction(identity) {
				return m, nil
			}
		}
		return m.forwardDialog(msg)
	case dialog.CloseDialogMsg, dialog.CloseDialogByModelMsg, dialog.CloseAllDialogsMsg, dialog.HideDialogMsg, dialog.ClosePlanDetailMsg:
		return m.forwardDialog(msg)

	case dialog.ExitConfirmedMsg:
		m.cleanupAll()
		quit := m.quitCmd()
		return m, quit

	case dialog.CloseRootWithSubagentsConfirmedMsg:
		var rememberCmd tea.Cmd
		if msg.RememberChoice {
			rememberCmd = m.rememberCloseTabChoice(messages.CloseTabYes)
		}
		model, closeCmd := m.closeTab(msg.SessionID)
		return model, tea.Batch(rememberCmd, closeCmd)

	case dialog.RememberCloseTabNoMsg:
		cmd := m.rememberCloseTabChoice(messages.CloseTabNo)
		return m, cmd

	case messages.InteractionResponseMsg:
		return m.handleInteractionResponse(msg)

	case dialog.MultiChoiceResultMsg:
		if msg.DialogID == dialog.ToolRejectionDialogID {
			if msg.Result.IsCancelled {
				return m, nil
			}
			correlation, _ := msg.Context.(messages.InteractionResponseMsg)
			resumeMsg := dialog.HandleToolRejectionResult(msg.Result, correlation)
			if resumeMsg != nil {
				var parent dialog.Dialog
				m.dialogMgr.HasDialog(func(candidate dialog.Dialog) bool {
					owner, ok := candidate.(interface {
						InteractionIdentity() (sessionID, requestID string)
					})
					if !ok {
						return false
					}
					sessionID, requestID := owner.InteractionIdentity()
					if sessionID != correlation.SessionID || requestID != correlation.Response.InteractionID {
						return false
					}
					parent = candidate
					return true
				})
				var closeCmd tea.Cmd
				if parent != nil {
					closeCmd = core.CmdHandler(dialog.CloseDialogByModelMsg{Model: parent})
				}
				return m, tea.Sequence(closeCmd, core.CmdHandler(*resumeMsg))
			}
		}
		return m, nil

	// --- Getting-started tour ---

	case messages.StartTourMsg:
		return m.handleStartTour()

	case messages.TourFinishedMsg:
		return m.handleTourFinished(msg.Completed)

	case dialog.TourOfferResultMsg:
		return m.handleTourOfferResult(msg.Choice)

	// --- Terminal bell ---

	case messages.BellMsg:
		// Ring the terminal bell to alert the user that an inactive tab needs attention.
		// The BEL character (\a) is written to stderr which is typically the terminal.
		_, _ = fmt.Fprint(os.Stderr, "\a")
		return m, nil

	// --- Notifications ---

	case notificationCopiedMsg:
		m.notification = m.notification.MarkCopied(msg.ID)
		return m, nil

	case notification.ShowMsg, notification.HideMsg, notification.DismissMsg, notification.AutoHideMsg:
		updated, cmd := m.notification.Update(msg)
		m.notification = updated
		return m, cmd

	// --- Runtime event specializations ---

	case *runtime.TeamInfoEvent:
		m.applyActiveRuntimeEvent(msg)
		return m.forwardChat(msg)

	case *runtime.AgentInfoEvent:
		m.applyActiveRuntimeEvent(msg)
		return m.forwardChat(msg)

	case *runtime.SessionTitleEvent:
		m.applyActiveRuntimeEvent(msg)
		return m.forwardChat(msg)

	case *runtime.PlanChangedEvent:
		return m.handlePlanChangedEvent(msg)

	// --- New session (slash command /new) ---

	case messages.NewSessionMsg:
		// /new spawns a new tab when a session spawner is configured.
		return m.handleNewSession(msg)

	case messages.ClearSessionMsg:
		// /clear resets the current tab with a fresh session in the same working dir.
		return m.handleClearSession()

	// --- Exit ---

	case messages.ExitSessionMsg:
		// If multiple tabs are open, close only the current tab instead of
		// quitting the entire application (see #2373).
		if m.supervisor != nil && m.supervisor.Count() > 1 {
			return m.handleCloseTab(m.supervisor.ActiveID())
		}
		m.cleanupAll()
		quit := m.quitCmd()
		return m, quit

	case messages.ExitAfterFirstResponseMsg:
		m.cleanupAll()
		quit := m.quitCmd()
		return m, quit

	// --- SendMsg from editor ---

	case messages.RestorePendingMessagesMsg:
		m.editor.SetValue(msg.Content)
		return m, m.focusReviewComposer()

	case openingInputReplayMsg:
		return m.handleOpeningInputReplay(msg)

	case messages.SendMsg:
		m.persistFallbackTab()
		// Forward send messages to the active content view.
		if m.history != nil && !msg.BypassQueue {
			_ = m.history.Add(msg.Content)
		}
		return m.forwardChat(msg)

	// --- File attachments (routed to editor) ---

	case messages.InsertFileRefMsg:
		if err := m.editor.AttachFile(msg.FilePath); err != nil {
			slog.Warn("failed to attach file", "path", msg.FilePath, "error", err)
			return m, nil
		}
		return m, notification.SuccessCmd("File attached: " + msg.FilePath)

	// --- Agent management ---

	case messages.OpenAgentPickerMsg:
		return m.handleOpenAgentPicker()

	case messages.NewAgentSessionMsg:
		return m.handleNewAgentSession(msg)

	case messages.SwitchAgentMsg:
		return m.handleSwitchAgent(msg.AgentName)

	case messages.ShowAgentDetailsMsg:
		return m.handleShowAgentDetails(msg)

	// --- Session browser ---

	case messages.TeamHistoryMsg:
		application, ctx := m.application, m.ctx()
		origin := m.supervisor.ActiveID()
		generation, _ := m.supervisor.RouteGeneration(origin)
		return m, func() tea.Msg {
			text, err := application.TeamHistory(ctx, msg.Argument)
			if err != nil {
				text = err.Error()
			}
			return messages.RoutedMsg{SessionID: origin, RouteGeneration: generation, Inner: dialog.OpenDialogMsg{Model: dialog.NewPanelDetailsDialog("Team history", strings.Split(text, "\n"))}}
		}
	case messages.OpenSessionBrowserMsg:
		return m.handleOpenSessionBrowser()

	case messages.LoadSessionMsg:
		return m.handleLoadSession(msg.SessionID)

	case messages.BranchFromEditMsg:
		return m.handleBranchFromEdit(msg)

	case messages.ForkSessionMsg:
		return m.handleForkSession()

	// --- Session commands (slash commands, command palette) ---

	case messages.ToggleYoloMsg:
		return m.handleToggleYolo()

	case messages.TogglePauseMsg:
		return m.handleTogglePause()

	case messages.ToggleHideToolResultsMsg:
		return m.handleToggleHideToolResults()

	case messages.ToggleSplitDiffMsg:
		return m.handleToggleSplitDiff()

	case messages.CompactSessionMsg:
		return m.handleCompactSession(msg)

	case messages.CopySessionToClipboardMsg:
		return m.handleCopySessionToClipboard()

	case messages.CopyLastResponseToClipboardMsg:
		return m.handleCopyLastResponseToClipboard()

	case messages.UndoSnapshotMsg:
		return m.handleUndoSnapshot()

	case messages.ShowSnapshotsDialogMsg:
		return m.handleShowSnapshotsDialog()

	case messages.ResetSnapshotMsg:
		return m.handleResetSnapshot(msg.Keep)

	case messages.EvalSessionMsg:
		return m.handleEvalSession(msg.Filename)

	case messages.ExportSessionMsg:
		return m.handleExportSession(msg.Filename)

	case messages.ToggleSessionStarMsg:
		sessionID := msg.SessionID
		if sessionID == "" {
			if sess := m.application.Session(); sess != nil {
				sessionID = sess.ID
			} else {
				return m, nil
			}
		}
		return m.handleToggleSessionStar(sessionID)

	case messages.DeleteSessionMsg:
		return m.handleDeleteSession(msg.SessionID)

	case messages.SetSessionTitleMsg:
		return m.handleSetSessionTitle(msg.Title)

	case messages.RegenerateTitleMsg:
		return m.handleRegenerateTitle()

	case messages.ShowCostDialogMsg:
		return m.handleShowCostDialog()

	case messages.ShowContextDialogMsg:
		return m.handleShowContextDialog()

	case messages.DropAttachedFileMsg:
		return m.handleDropAttachedFile(msg.Path)

	case messages.ShowPermissionsDialogMsg:
		return m.handleShowPermissionsDialog()

	case messages.ShowToolsDialogMsg:
		return m.handleShowToolsDialog()

	case messages.ShowSkillsDialogMsg:
		return m.handleShowSkillsDialog()

	// --- Plan browser (/plans) ---

	case messages.ShowPlanBrowserMsg:
		return m.handleShowPlanBrowser()

	case messages.RefreshPlansMsg:
		return m.handleRefreshPlans()

	case messages.OpenPlanDetailMsg:
		return m.handleOpenPlanDetail(msg.Ref)

	case messages.ExportPlanMsg:
		return m.handleExportPlan(msg.Ref)

	case messages.SetPlanStatusMsg:
		return m.handleSetPlanStatus(msg)

	case messages.DeletePlanMsg:
		return m.handleDeletePlan(msg)

	case messages.CreatePlanMsg:
		return m.handleCreatePlan(msg.Name)

	case messages.EditPlanMsg:
		return m.handleEditPlan(msg)
	case messages.EditSidebarPlanMsg:
		return m.handleEditSidebarPlan(msg)

	case planEditorClosedMsg:
		return m.handlePlanEditorClosed(msg)

	// Outcomes of the asynchronous plan persistence commands.
	case planStatusResultMsg:
		return m.handlePlanStatusResult(msg)

	case planDeleteResultMsg:
		return m.handlePlanDeleteResult(msg)

	case planWriteResultMsg:
		return m.handlePlanWriteResult(msg)

	// Outcomes of the asynchronous plan read commands.
	case planBrowserLoadedMsg:
		return m.handlePlanBrowserLoaded(msg)

	case planRefreshedMsg:
		return m.handlePlanRefreshed(msg)
	case planDetailLoadedMsg:
		return m.handlePlanDetailLoaded(msg)

	case planEditReadyMsg:
		return m.handlePlanEditReady(msg)

	case planExportResultMsg:
		return m.handlePlanExportResult(msg)

	case dialog.PlanBrowserDataMsg, dialog.PlanDetailDataMsg, dialog.SessionBrowserLoadedMsg:
		return m.forwardDialog(msg)

	case messages.RestartToolsetMsg:
		return m.handleRestartToolset(msg.Name)

	case messages.AgentCommandMsg:
		return m.handleAgentCommand(msg.Command)

	case messages.StartShellMsg:
		return m.startShell()

	// --- Model picker ---

	case messages.OpenModelPickerMsg:
		return m.handleOpenModelPicker()

	case messages.RefreshModelPickerMsg:
		_, closeCmd := m.dialogMgr.Update(dialog.CloseDialogMsg{})
		model, refreshCmd := m.handleRefreshModelPicker(msg.Query)
		return model, tea.Batch(closeCmd, refreshCmd)

	case messages.ModelPickerLoadedMsg:
		return m.handleModelPickerLoaded(msg)

	case messages.ModelPickerRefreshedMsg:
		return m.handleModelPickerRefreshed(msg)

	case messages.ChangeModelMsg:
		return m.handleChangeModel(msg.ModelRef)

	case messages.ResumeSessionMsg:
		return m.handleResumeSession(msg)

	case messages.CycleThinkingLevelMsg:
		return m.handleScopedThinkingCycle(msg)

	case messages.SetThinkingLevelMsg:
		return m.handleSetThinkingLevel(msg.Level)

	// --- Theme picker ---

	case messages.OpenThemePickerMsg:
		return m.openThemePicker(msg.SettingsID)

	case messages.ChangeThemeMsg:
		if msg.SettingsID != 0 {
			return m.handleSettingsTheme(msg)
		}
		return m.handleChangeTheme(msg.ThemeRef)

	case messages.ThemePreviewMsg:
		if msg.SettingsID != 0 {
			return m.handleSettingsTheme(msg)
		}
		return m.handleThemePreview(msg.ThemeRef)

	case messages.ThemeCancelPreviewMsg:
		if msg.SettingsID != 0 {
			return m.handleSettingsTheme(msg)
		}
		return m.handleThemeCancelPreview(msg.OriginalRef)

	case messages.ThemeChangedMsg:
		return m.applyThemeChanged()

	case messages.ThemeFileChangedMsg:
		model, cmd := m.handleThemeFileChanged(msg.ThemeRef)
		return model, tea.Batch(cmd, m.waitForThemeChange())

	// --- Settings (/settings) ---

	case messages.OpenUserAttachmentPreviewMsg:
		return m.openUserAttachmentPreview(msg)

	case messages.OpenImagePreviewMsg:
		if msg.Preview == nil {
			return m, nil
		}
		if msg.SessionID == "" || m.supervisor.FindBySession(msg.SessionID) == nil || m.dialogMgr.Open() {
			msg.Preview.Close()
			return m, nil
		}
		previewDialog := dialog.NewCachedImagePreviewDialog(m.ar, msg.Preview, m.imageWriter != nil && m.imageWriter.Supported())
		previewDialog.Update(dialog.ImageCellSizeMsg(m.imageCellSize))
		return m.forwardDialog(dialog.OpenDialogMsg{Model: previewDialog})

	case messages.OpenSettingsDialogMsg:
		return m.handleOpenSettingsDialog()

	case messages.PreviewLayoutMsg:
		return m.applyLayoutSettings(msg.Layout)

	case messages.PreviewSettingsMsg:
		return m.handleSettingsPreview(msg)
	case messages.CancelSettingsMsg:
		return m.handleSettingsCancel(msg)
	case messages.ApplySettingsMsg:
		return m.handleApplySettings(msg)

	case messages.CancelLayoutPreviewMsg:
		return m.applyLayoutSettings(msg.Original)

	// --- Speech-to-text ---

	case messages.StartSpeakMsg:
		if !m.transcriber.IsSupported() {
			return m, notification.InfoCmd("Speech-to-text is only supported on macOS")
		}
		return m.handleStartSpeak()

	case messages.StopSpeakMsg:
		return m.handleStopSpeak()

	case messages.SpeakTranscriptMsg:
		m.editor.InsertText(msg.Delta)
		cmd := m.waitForTranscript()
		return m, cmd

	// --- MCP prompts ---

	case messages.ShowMCPPromptInputMsg:
		return m.handleShowMCPPromptInput(msg.PromptName, msg.PromptInfo)

	case messages.MCPPromptMsg:
		return m.handleMCPPrompt(msg.PromptName, msg.Arguments)

	// --- File attachments ---

	case messages.AttachFileMsg:
		return m.handleAttachFile(msg.FilePath)

	case messages.SendAttachmentMsg:
		if m.application.IsReadOnly() {
			return m, notification.WarningCmd("Session is read-only. No new messages can be sent.")
		}
		m.application.RunWithMessage(m.ctx(), nil, msg.Content)
		return m, nil

	// --- URL opening ---

	case messages.OpenPendingRemovalMsg:
		return m.openPendingMessageRemoval(msg)
	case pendingRemovalConfirmedMsg:
		return m.confirmPendingMessageRemoval(msg)
	case messages.OpenPendingEditMsg:
		return m.openPendingMessageEdit(msg)
	case pendingEditResult:
		return m.handlePendingEditResult(msg)

	case interactionHintReadyMsg:
		cmd := m.finishInteractionHint(msg)
		return m, cmd

	case messages.ShowInteractionHintMsg:
		cmd := m.showInteractionHint(msg)
		return m, cmd

	case messages.OpenWorkingDirMsg:
		cmd := m.handleOpenWorkingDirectory(msg.Path)
		return m, cmd

	case messages.OpenURLMsg:
		return m.handleOpenURL(msg.URL)

	case responseCancelCompletedMsg:
		return m, m.finishResponseCancel(msg)
	case responseArmExpiredMsg:
		if m.responsePrompt.noticeToken == msg.token && !time.Now().Before(m.responsePrompt.expiresAt) {
			m.responsePrompt.armed = false
		}
		return m, nil
	case transientNoticeExpiredMsg:
		cmd := m.expireTransientNotice(msg)
		return m, cmd

	case messages.SessionRuntimeEventMsg:
		majorCmd := m.observeMajorEvent(msg)
		var reconcile tea.Cmd
		if msg.Projection != nil {
			reconcile = m.reconcileInteractions(msg.Projection, msg.Event)
		}
		m.applyActiveRuntimeEvent(msg.Event)
		_, cmd := m.forwardChat(msg)
		var plansCmd tea.Cmd
		if _, changed := msg.Event.(*runtime.PlanChangedEvent); changed {
			plansCmd = m.refreshPlanSidebarOrDialogCmd()
		}
		return m, tea.Batch(majorCmd, reconcile, cmd, plansCmd)

	// --- Errors ---

	case error:
		m.err = msg
		return m, nil

	default:
		// Handle runtime events for active session
		if event, isRuntimeEvent := msg.(runtime.Event); isRuntimeEvent {
			m.applyActiveRuntimeEvent(event)
			return m.forwardChat(msg)
		}

		// Forward to dialog if open (and to chat in parallel)
		if m.dialogMgr.Open() {
			return m, tea.Batch(m.updateDialogCmd(msg), m.updateChatCmd(msg))
		}

		// Forward to completion manager, editor, and chat page in parallel
		return m, tea.Batch(m.updateCompletionsCmd(msg), m.updateEditorCmd(msg), m.updateChatCmd(msg))
	}
}

// applyActiveRuntimeEvent applies model-level runtime side effects exactly once
// before the raw event or metadata envelope is forwarded to the chat page.
func (m *appModel) applyActiveRuntimeEvent(event runtime.Event) {
	m.ingestPanelEvent(m.paneFocus(), event)
	switch event.(type) {
	case *runtime.StreamStartedEvent, *runtime.StreamStoppedEvent, *runtime.TurnSettledEvent, *app.SessionResetEvent:
		m.responseRunGeneration++
		m.clearStaleResponseCancelPending()
	}
	if m.application != nil {
		m.trackContextUsage(event, m.application.Session())
	}
	switch event := event.(type) {
	case *app.SessionViewEvent:
		m.sessionState.SetYoloMode(event.Session.IsToolsApproved())
		m.sessionState.SetSessionTitle(event.Session.TitleSnapshot())
	case *app.SessionResetEvent:
		m.modelPickerGeneration++
		m.metadataApp = nil
		if event.Snapshot.Status.AgentName != "" {
			m.sessionState.SetCurrentAgentName(event.Snapshot.Status.AgentName)
		}
		if event.Snapshot.Session != nil {
			m.sessionState.SetSessionTitle(event.Snapshot.Session.TitleSnapshot())
		}
	case *runtime.TokenUsageEvent:
		// Accounting updates do not switch the active agent.
	case *runtime.TeamInfoEvent:
		m.sessionState.SetAvailableAgents(event.AvailableAgents)
		m.sessionState.SetCurrentAgentName(event.CurrentAgent)
	case *runtime.AgentInfoEvent:
		m.sessionState.SetCurrentAgentName(event.AgentName)
		m.application.TrackCurrentAgentModel(event.Model)
	case *runtime.SessionTitleEvent:
		m.sessionState.SetSessionTitle(event.Title)
	default:
		if agentName := event.GetAgentName(); agentName != "" {
			m.sessionState.SetCurrentAgentName(agentName)
		}
	}
	m.applyPauseEvent(m.sessionState, event)
}

// handleChatGlobal applies a page-owned application effect only while its origin
// page and application are still the ones bound to the tab. A hidden tab's effect
// still applies; a retired origin's does not.
func (m *appModel) handleChatGlobal(msg chat.GlobalMsg) (tea.Model, tea.Cmd) {
	if msg.Origin == nil || m.chatPages[msg.TabID] != msg.Origin {
		return m, nil
	}
	runner := m.supervisor.GetRunner(msg.TabID)
	if runner == nil || runner.App != msg.Application {
		return m, nil
	}
	return m.Update(msg.Inner)
}

// handleRoutedMsg processes messages routed to specific sessions.
func (m *appModel) handleRoutedMsg(msg messages.RoutedMsg) (tea.Model, tea.Cmd) {
	var signal tea.Cmd
	if generation, ok := m.supervisor.RouteGeneration(msg.SessionID); ok && (msg.RouteGeneration == 0 || msg.RouteGeneration == generation) {
		signal = m.observeSessionSignals(msg.SessionID, msg.Inner)
	}
	model, cmd := m.deliverRoutedMsg(msg)
	if signal == nil {
		return model, cmd
	}
	return model, tea.Batch(signal, cmd)
}

func (m *appModel) deliverRoutedMsg(msg messages.RoutedMsg) (tea.Model, tea.Cmd) {
	if generation, ok := m.supervisor.RouteGeneration(msg.SessionID); !ok || (msg.RouteGeneration != 0 && msg.RouteGeneration != generation) {
		if image, ok := msg.Inner.(messages.OpenImagePreviewMsg); ok && image.Preview != nil {
			image.Preview.Close()
		}
		if send, ok := msg.Inner.(messages.SendMsg); ok {
			return m, notification.ErrorCmd("Message was not sent: originating session closed or replaced. Unsent draft: " + send.Content)
		}
		return m, nil
	}
	if preview, ok := msg.Inner.(messages.OpenUserAttachmentPreviewMsg); ok {
		if preview.SessionID != msg.SessionID {
			return m, nil
		}
		return m.openUserAttachmentPreview(preview)
	}
	if image, ok := msg.Inner.(messages.OpenImagePreviewMsg); ok {
		if image.SessionID != msg.SessionID {
			if image.Preview != nil {
				image.Preview.Close()
			}
			return m, nil
		}
		return m.updateWithLifecycle(image)
	}
	if _, changed := msg.Inner.(messages.SidebarSettingsChangedMsg); changed {
		m.persistPaneSidebar(msg.SessionID)
		return m, nil
	}
	activeID := m.supervisor.ActiveID()

	if msg.SessionID == activeID {
		// Active session: apply the full lifecycle without committing a nested timer.
		return m.updateWithLifecycle(msg.Inner)
	}

	if resume, ok := msg.Inner.(messages.ResumeSessionMsg); ok {
		return m.handleRoutedResume(msg.SessionID, resume)
	}
	if _, cycle := msg.Inner.(messages.CycleThinkingLevelMsg); cycle {
		return m, nil // A footer action never retargets after focus changes.
	}

	// Background session: update its chat page directly so streaming content accumulates.
	// UI-only cmds (spinners, scroll) are discarded since the page isn't visible.
	chatPage, ok := m.chatPages[msg.SessionID]
	if !ok {
		if bridged, ok := msg.Inner.(messages.SessionRuntimeEventMsg); ok {
			if _, reset := bridged.Event.(*app.SessionResetEvent); reset {
				if m.missedHistoryBaseline == nil {
					m.missedHistoryBaseline = make(map[string]uint64)
				}
				m.missedHistoryBaseline[msg.SessionID] = msg.RouteGeneration
			}
		}
		return m, nil
	}

	visible := m.paneVisible(msg.SessionID)
	presentationCmd := tea.Batch(setPaneVisible(chatPage, visible), chat.SetSidebarPresentationActive(chatPage, visible))
	inner := msg.Inner
	var runtimeEvent runtime.Event
	if bridged, ok := inner.(messages.SessionRuntimeEventMsg); ok {
		presentationCmd = tea.Batch(presentationCmd, m.observeMajorEvent(bridged))
		runtimeEvent = bridged.Event
		if bridged.Projection != nil {
			m.reconcileInteractions(bridged.Projection, bridged.Event)
		}
	} else {
		runtimeEvent, _ = inner.(runtime.Event)
	}
	if runtimeEvent != nil {
		m.ingestPanelEvent(msg.SessionID, runtimeEvent)
		if runner := m.supervisor.GetRunner(msg.SessionID); runner != nil && runner.App != nil {
			m.trackContextUsage(runtimeEvent, runner.App.Session())
		}
		if sessionState, ok := m.sessionStates[msg.SessionID]; ok {
			// Token-usage events are accounting, not agent-switch signals: a
			// background agent task's usage can arrive while the tab is idle
			// and must not move the current-agent marker to that agent.
			switch event := runtimeEvent.(type) {
			case *runtime.TokenUsageEvent:
			case *runtime.TeamInfoEvent:
				sessionState.SetAvailableAgents(event.AvailableAgents)
				sessionState.SetCurrentAgentName(event.CurrentAgent)
			default:
				if agentName := runtimeEvent.GetAgentName(); agentName != "" {
					sessionState.SetCurrentAgentName(agentName)
				}
			}
			m.applyPauseEvent(sessionState, runtimeEvent)
		}
	}

	// Update the inactive chat page. Its Local work (session submissions and turns) keeps
	// running while the tab is hidden and routes back to this page; Visible chrome, dialogs
	// and notifications are dropped. Its routed one-shot timers are collected separately:
	// presentation deadlines (e.g. the sidebar's transfer box) must keep running while the
	// tab is hidden, and their expiry lands back here as a RoutedMsg for this page.
	// Applying such a timer arms no new ones, so this cannot loop.
	updated, effects := updatePageEffects(chatPage, msg.Inner)
	page := updated.(chat.Page)
	m.chatPages[msg.SessionID] = page
	if visible {
		if editor := m.editors[msg.SessionID]; editor != nil {
			presentationCmd = tea.Batch(presentationCmd, editor.SetWorking(page.IsWorking()))
		}
	}
	_, sending := msg.Inner.(messages.SendMsg)
	if visible || sending {
		if sending && m.history != nil {
			send := msg.Inner.(messages.SendMsg)
			if !send.BypassQueue {
				_ = m.history.Add(send.Content)
			}
		}
		return m, tea.Batch(presentationCmd, m.routePaneCmd(msg.SessionID, effects.Cmd(visible)))
	}
	presentationCmd = tea.Batch(presentationCmd, setPaneVisible(page, false))

	// Shared plans are scope-global: a mutation from a background tab's agent
	// must still live-refresh the plan dialogs open on the active tab.
	if _, isPlanChange := runtimeEvent.(*runtime.PlanChangedEvent); isPlanChange && m.planDataVisible() {
		return m, tea.Batch(presentationCmd, page.TakeRoutedTimers(), m.routePaneCmd(msg.SessionID, effects.Cmd(false)), m.planRefreshCmd(false))
	}
	return m, tea.Batch(presentationCmd, page.TakeRoutedTimers(), m.routePaneCmd(msg.SessionID, effects.Cmd(false)))
}

// updatePageEffects applies msg to page and returns the Local/Visible split. Pages
// without the split (test doubles) report everything as Visible.
func updatePageEffects(page chat.Page, msg tea.Msg) (layout.Model, chat.Effects) {
	if split, ok := page.(interface {
		UpdateEffects(msg tea.Msg) (layout.Model, chat.Effects)
	}); ok {
		return split.UpdateEffects(msg)
	}
	model, cmd := page.Update(msg)
	return model, chat.Effects{Visible: cmd}
}

// applyPauseEvent advances a session's pause indicator in response to runtime
// events. The runtime emits a PausedEvent when the loop reaches an
// iteration boundary and blocks, which flips a pending "Pausing…" state to
// "Paused". A stream that stops while still "Pausing…" (e.g. the agent
// happened to finish its final turn before re-entering the loop) is likewise
// resolved to "Paused", since /pause stays armed for the next run. The arm/
// disarm transitions themselves are driven by handleTogglePause.
func (m *appModel) applyPauseEvent(ss *service.SessionState, msg tea.Msg) {
	if ss == nil {
		return
	}
	switch event := msg.(type) {
	case *app.SessionResetEvent:
		status := event.Snapshot.Status
		pause := service.PauseNone
		if status.PauseArmed {
			pause = service.PausePausing
		}
		if status.Paused {
			pause = service.PausePaused
		}
		ss.SetPauseState(pause)
	case *runtime.PauseChangedEvent:
		if event.Paused {
			if ss.PauseState() == service.PauseNone {
				ss.SetPauseState(service.PausePausing)
			}
		} else {
			ss.SetPauseState(service.PauseNone)
		}
	case *runtime.PausedEvent:
		if ss.PauseState() != service.PauseNone {
			ss.SetPauseState(service.PausePaused)
		}
	case *runtime.StreamStoppedEvent:
		if ss.PauseState() == service.PausePausing {
			ss.SetPauseState(service.PausePaused)
		}
	}
}

// handleWorkingStateChanged updates the editor working indicator and resize handle spinner.
func (m *appModel) handleWorkingStateChanged(_ messages.WorkingStateChangedMsg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	// Commands may arrive out of order or after a tab switch; resample the active owner.
	working := m.chatPage.IsWorking()

	// Update editor working state
	cmds = append(cmds, m.editor.SetWorking(working))

	// Start/stop working spinner
	if working {
		cmds = append(cmds, m.workingSpinner.Init())
	} else {
		m.workingSpinner.Stop()
	}

	return m, tea.Batch(cmds...)
}

// handleOpenSessionBrowser opens the session browser immediately and loads its metadata asynchronously.
func (m *appModel) handleOpenSessionBrowser() (tea.Model, tea.Cmd) {
	var loader dialog.SessionSummaryLoader
	if catalog, ok := m.application.SessionRuntime().(runtime.SessionCatalog); ok {
		loader = func(ctx context.Context) ([]session.Summary, error) {
			rows, err := catalog.ListSessions(ctx)
			if err != nil {
				return nil, err
			}
			sessions := make([]session.Summary, 0, len(rows))
			for _, row := range rows {
				sessions = append(sessions, session.Summary{ID: row.SessionID, Title: row.Title, CreatedAt: row.CreatedAt, Starred: row.Starred, NumMessages: row.NumMessages, Cost: row.Cost, WorkingDir: row.WorkingDir})
			}
			return sessions, nil
		}
	} else {
		store := m.application.SessionStore()
		if store == nil {
			return m, notification.InfoCmd("No session store configured")
		}
		loader = store.GetSessionSummaries
	}

	// Resolve the active workspace so the browser can group sessions started
	// in the current directory. This mirrors where a restore would land: the
	// same WorkingDir field drives hosted session adoption.
	var workspaceDir string
	if runner := m.supervisor.GetRunner(m.supervisor.ActiveID()); runner != nil {
		workspaceDir = runner.WorkingDir
	}
	if workspaceDir == "" {
		workspaceDir, _ = os.Getwd()
	}

	return m, core.CmdHandler(dialog.OpenDialogMsg{
		Model: dialog.NewLoadingSessionBrowserDialog(m.ctx(), loader, workspaceDir),
	})
}

// handleLoadSession loads a saved session into the current tab (if empty) or a new tab.
func (m *appModel) handleLoadSession(sessionID string) (tea.Model, tea.Cmd) {
	if tab := m.findTabByPersistedID(sessionID); tab != "" && m.pendingRestores[tab] == "" {
		return m.handleSwitchTab(tab)
	}
	target := ""
	if current := m.application.Session(); current != nil && len(current.Messages) == 0 && current.Title == "" {
		target = m.paneFocus()
	}
	cmd := m.beginHostedLoad(sessionID, target, nil)
	return m, cmd
}

// handleClearSession resets the current tab by creating a fresh session
// in the same working directory.
func (m *appModel) handleClearSession() (tea.Model, tea.Cmd) {
	if cmd, ok := m.prepareReviewInputTransition(); !ok {
		return m, cmd
	}
	activeID := m.supervisor.ActiveID()
	// Capture the persisted ID before NewSession replaces the runner's session.
	oldPersistedID := m.persistedSessionID(activeID)

	// Cleanup old editor for the active session.
	if ed, ok := m.editors[activeID]; ok {
		ed.Cleanup()
	}

	// Create a fresh session in the same app, preserving the working dir.
	m.application.NewSession()
	newSess := m.application.Session()
	m.supervisor.RefreshProjection(m.ctx(), activeID)

	// Rebuild all per-session UI components.
	m.initSessionComponents(activeID, m.application, newSess)
	m.rollbackSettings()
	m.dialogMgr.Cleanup()
	m.dialogMgr = dialog.New(m.ar)
	m.modelPickerGeneration++
	m.pendingRemovalGeneration++
	m.supervisor.SeedTitle(activeID, "")
	m.sessionState.SetSessionTitle("")
	m.sessionState.SetPreviousMessage(nil)

	// Update persisted tab to point to the new session.
	if m.tuiStore != nil {
		ctx := m.ctx()
		if err := m.tuiStore.UpdateTabSessionID(ctx, oldPersistedID, newSess.ID); err != nil {
			slog.WarnContext(ctx, "Failed to update tab session ID after clear", "error", err)
		}
	}
	m.persistActiveTab(newSess.ID)
	m.persistPaneWorkspaceState()

	keyboardCmd := m.reapplyKeyboardEnhancements()

	return m, tea.Batch(
		keyboardCmd,
		tea.Sequence(
			m.chatPage.Init(),
			m.resizeAll(),
			m.editor.Focus(),
		),
		chat.WatchGitBranch(m.chatPage),
	)
}

// handleNewSession handles /new. Without a directory argument it keeps the
// generic behavior (configured default or picker); with one it resolves and
// validates the requested directory before spawning there, so an explicit
// argument wins over the configured default.
func (m *appModel) handleNewSession(msg messages.NewSessionMsg) (tea.Model, tea.Cmd) {
	requested := strings.TrimSpace(msg.WorkingDir)
	if requested == "" {
		return m.handleSpawnSession("")
	}
	workingDir, err := m.resolveNewSessionDir(requested)
	if err != nil {
		return m, notification.ErrorCmd("Cannot start a new session: " + err.Error())
	}
	return m.handleSpawnSession(workingDir)
}

// resolveNewSessionDir preserves remote server paths; local /new arguments
// resolve to absolute, existing directories. ~ and environment variables are expanded; a relative
// path resolves against the active session's working directory rather than
// the process CWD.
func (m *appModel) resolveNewSessionDir(requested string) (string, error) {
	if m.remoteWorkspace {
		if requested == "" || requested == "." || requested == m.defaultNewSessionDir {
			return m.defaultNewSessionDir, nil
		}
		return requested, nil
	}
	dir := path.ExpandPath(requested)
	if dir == "" {
		return "", fmt.Errorf("%q expands to an empty path", requested)
	}
	if !filepath.IsAbs(dir) {
		var base string
		if runner := m.supervisor.GetRunner(m.supervisor.ActiveID()); runner != nil {
			base = runner.WorkingDir
		}
		dir = filepath.Join(base, dir)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	switch {
	case os.IsNotExist(err):
		return "", fmt.Errorf("%s does not exist", abs)
	case err != nil:
		return "", err
	case !info.IsDir():
		return "", fmt.Errorf("%s is not a directory", abs)
	}
	return abs, nil
}

// handleSpawnSession spawns a new session.
func (m *appModel) handleSpawnSession(workingDir string) (tea.Model, tea.Cmd) {
	// A generic request (no directory) inherits the explicit --working-dir
	// default when one is configured; otherwise ask via the picker.
	if workingDir == "" {
		workingDir = m.defaultNewSessionDir
	}
	if workingDir == "" && !m.remoteWorkspace {
		return m.openWorkingDirPicker()
	}

	ctx, owner := m.ctx(), m.supervisor
	if m.asyncSessionSpawn {
		ctx = m.spawnContext()
	}
	spawn := func() spawnedSessionMsg {
		session, err := owner.PrepareSpawn(ctx, workingDir)
		return spawnedSessionMsg{session: session, workingDir: workingDir, err: err}
	}
	if m.asyncSessionSpawn {
		return m, func() tea.Msg { return spawn() }
	}
	return m.finishSpawnSession(spawn())
}

type spawnedSessionMsg struct {
	session    supervisor.SpawnedSession
	workingDir string
	err        error
}

func (m *appModel) finishSpawnSession(msg spawnedSessionMsg) (tea.Model, tea.Cmd) {
	if m.contextClosed {
		if msg.session.App != nil {
			msg.session.App.Close()
		}
		return m, nil
	}
	ctx := m.ctx()
	id, err := "", msg.err
	if err == nil {
		id, err = m.supervisor.AddSpawnedSession(ctx, msg.session, msg.workingDir)
	}
	if err != nil {
		return m, notification.ErrorCmd("Failed to spawn session: " + err.Error())
	}
	var persistCmd tea.Cmd
	if m.tuiStore != nil {
		store := m.tuiStore
		workingDir := msg.workingDir
		if msg.session.Session.WorkingDir != "" {
			workingDir = msg.session.Session.WorkingDir
		}
		persistCmd = func() tea.Msg {
			if err := store.AddTab(ctx, id, workingDir); err != nil {
				slog.WarnContext(ctx, "Failed to persist new tab", "error", err)
			}
			return nil
		}
	}
	model, switchCmd := m.handleSwitchTab(id)
	return model, tea.Batch(persistCmd, switchCmd)
}

// openWorkingDirPicker opens the working directory picker dialog.
func (m *appModel) openWorkingDirPicker() (tea.Model, tea.Cmd) {
	// Use the active session's working directory so the picker reflects it
	// instead of the process CWD. Fall back to the cached panel working dir
	// so opening the picker performs no synchronous I/O on the UI thread.
	var sessionWorkingDir string
	if runner := m.supervisor.GetRunner(m.supervisor.ActiveID()); runner != nil {
		sessionWorkingDir = runner.WorkingDir
	}
	if sessionWorkingDir == "" {
		sessionWorkingDir = m.panelWorkingDir
	}

	return m, core.CmdHandler(dialog.OpenDialogMsg{
		Model: dialog.NewWorkingDirPickerDialog(m.ctx(), nil, nil, m.tuiStore, sessionWorkingDir),
	})
}

// stashedDialog holds a background dialog instance that was on screen when
// the user navigated away from a tab, paired with the runtime event that
// caused it to open. The event is used as an identity check on return: if
// the supervisor's pending event for the tab no longer matches, the agent
// has superseded the prompt and we discard the stash in favour of building
// a fresh dialog from the new event.
type stashedDialog struct {
	dialog dialog.Dialog
	event  tea.Msg
}

// handleOpenSubagent opens (or focuses) a view of a subagent's canonical
// session. Node and session IDs resolve through the portable tree of the
// active view, so in-process and remote owners take the same
// PrepareSessionView route. Attached tabs are not persisted.
func (m *appModel) handleOpenSubagent(msg messages.OpenSubagentMsg) (tea.Model, tea.Cmd) {
	runner := m.supervisor.ActiveRunner()
	if runner == nil || runner.App == nil {
		return m, nil
	}
	target, ok := runner.App.ResolveSubagentTarget(msg.NodeID)
	if !ok {
		// The rendered tree may be newer than the App's (e.g. a tree event).
		if data := m.panelData[m.paneFocus()]; data != nil {
			target, ok = app.FindSubagentTarget(subagentpkg.Snapshot{Nodes: data.treeNodes}, msg.NodeID)
		}
	}
	if !ok {
		return m, notification.WarningCmd("This subagent has no session to open")
	}
	if open := m.supervisor.FindBySession(target.SessionID); open != nil {
		return m.handleSwitchTab(open.ID)
	}
	cmd := m.beginSubagentOpening(target.NodeID, target.SessionID, target.Name, target.Agent)
	return m, cmd
}

// handleSwitchTab switches to a different session.
// Existing chat pages and editors are preserved (not recreated) so that in-flight streaming
// content and draft text are retained when switching back to a tab.
func (m *appModel) handleSwitchTab(sessionID string) (tea.Model, tea.Cmd) {
	if cmd, ok := m.prepareReviewInputTransition(); !ok {
		return m, cmd
	}
	if m.opening != nil {
		if sessionID == m.opening.target {
			return m, nil
		}
		m.cancelSessionOpening()
	}
	if persisted := m.pendingRestores[sessionID]; persisted != "" {
		cmd := m.beginHostedLoad(persisted, sessionID, nil)
		return m, cmd
	}
	previousPaneID := m.paneFocus()
	// If a background dialog (e.g. pending elicitation) is open on the
	// outgoing tab, capture both its originating event and the live dialog
	// instance before the supervisor flips activeID. We only commit the
	// re-stash after SwitchTo succeeds — otherwise a failed switch would
	// leave the supervisor with a stale pending event and the dialog still
	// on screen.
	//
	// Stashing the dialog instance (rather than rebuilding it from the event
	// on return) preserves any in-progress input the user typed — e.g. text
	// already entered into a user_prompt elicitation. See issue #2770.
	var (
		backgroundEvent  tea.Msg
		backgroundDialog dialog.Dialog
		outgoingTabID    string
	)
	if m.dialogMgr.Open() && m.dialogMgr.TopIsBackground() {
		backgroundEvent = m.dialogMgr.TopBackgroundEvent()
		backgroundDialog = m.dialogMgr.TopDialog()
		outgoingTabID = m.supervisor.ActiveID()
	}

	runner := m.supervisor.SwitchTo(sessionID)
	if runner == nil {
		// The id may be a session driven by a tab under another runner key
		// (restored tabs keep their original key). Match by current session so
		// e.g. an attached subagent tab's "parent" link still resolves.
		if bySess := m.supervisor.FindBySession(sessionID); bySess != nil && bySess.ID != sessionID {
			return m.handleSwitchTab(bySess.ID)
		}
		// No open tab — but the id may be a subagent sub-session of the active
		// tab's runtime (e.g. the "parent" link of a nested subagent tab whose
		// parent is itself a subagent). Open an attached tab for it so session
		// links always work.
		if active := m.supervisor.ActiveRunner(); active != nil && active.App != nil {
			// A remote child observes descendants, not necessarily its parent.
			if attached := active.App.AttachedSubagent(); attached != nil && attached.ParentSessionID != "" && attached.ParentSessionID == sessionID {
				if tabID := m.findTabByPersistedID(sessionID); tabID != "" {
					return m.handleSwitchTab(tabID)
				}
				return m, m.beginSubagentOpening("", sessionID, "", attached.ParentAgent)
			}
			if _, ok := active.App.ResolveSubagentTarget(sessionID); ok {
				return m.handleOpenSubagent(messages.OpenSubagentMsg{NodeID: sessionID})
			}
		}
		return m, notification.ErrorCmd("Session not found")
	}

	if previousPaneID != sessionID {
		chat.CancelSidebarPointer(m.chatPage)
		m.completionEpoch++
		m.updateCompletionsCmd(completion.CloseMsg{})
		if owner, ok := m.editor.(interface{ CancelCompletions() }); ok {
			owner.CancelCompletions()
		}
		m.previousSessions = append(m.previousSessions, previousPaneID)
		if len(m.previousSessions) > 64 {
			m.previousSessions = m.previousSessions[len(m.previousSessions)-64:]
		}
		m.cancelInteractionHint()
		if selection, ok := m.chatPages[previousPaneID].(interface{ ClearPresentationSelection() }); ok {
			selection.ClearPresentationSelection()
		}
	}
	paneFocusChanged := m.isPaneFocusChange(previousPaneID, sessionID)
	m.cancelPaneGesture()
	m.selectPaneTab(previousPaneID, sessionID)

	// Now that the switch is committed, finalize the dialog hand-off.
	m.modelPickerGeneration++
	m.pendingRemovalGeneration++
	var closeBackgroundDialogCmd tea.Cmd
	if backgroundEvent != nil && outgoingTabID != "" && outgoingTabID != sessionID {
		m.supervisor.SetPendingEvent(outgoingTabID, backgroundEvent)
		if backgroundDialog != nil {
			if old := m.stashedDialogs[outgoingTabID]; old.dialog != backgroundDialog {
				m.discardStashedDialog(outgoingTabID)
			}
			m.stashedDialogs[outgoingTabID] = stashedDialog{
				dialog: backgroundDialog,
				event:  backgroundEvent,
			}
		}
		closeBackgroundDialogCmd = m.updateDialogCmd(dialog.HideDialogMsg{})
	}

	// Interpolate a replacement sidebar only in the single-pane shell. Crossing
	// between visible panes must not transfer geometry or stop the old pane's animations.
	var sidebarSnapshot sidebar.PresentationSnapshot
	var presentationCmd tea.Cmd
	if !m.panesEnabled() {
		sidebarSnapshot = chat.CaptureSidebarPresentation(m.chatPage)
		presentationCmd = chat.SetSidebarPresentationActive(m.chatPage, false)
	}
	responseClearCmd := tea.Batch(presentationCmd, m.clearResponsePrompt())

	// Blur current editor before switching
	m.editor.Blur()
	m.editorHeightMotion.Cancel()
	m.editorHeightTarget = 0
	m.editorShrinkDelayed = true
	m.editorHistoryValue = ""
	m.manualEditorHeight = 0
	if paneFocusChanged {
		m.editorHeight = 0
		m.skipContextBarAnimation = true
	}

	// Get or create per-session components.
	_, pageExists := m.chatPages[sessionID]
	_, editorExists := m.editors[sessionID]

	if !pageExists || !editorExists {
		// Create all missing components at once.
		m.initSessionComponents(sessionID, runner.App, runner.App.Session())
	} else {
		// Reuse existing components — just update convenience pointers.
		m.application = runner.App
		m.sessionState = m.sessionStates[sessionID]
		m.chatPage = m.chatPages[sessionID]
		m.editor = m.editors[sessionID]
	}

	keyboardCmd := m.reapplyKeyboardEnhancements()
	m.persistActiveTab(m.persistedSessionID(sessionID))
	m.persistPaneWorkspaceState()
	workspaceTabCmd := m.refreshWorkspaceTabs()

	// Sync editor working state and reset working spinner.
	m.editor.SetWorking(m.chatPage.IsWorking())
	m.workingSpinner.Stop()
	m.workingSpinner = spinner.NewWithStyleProvider(m.ar, spinner.ModeSpinnerOnly, func() lipgloss.Style { return styles.SpinnerDotsHighlightStyle })

	m.restoreTabSidebar(sessionID)
	cmds := []tea.Cmd{workspaceTabCmd, responseClearCmd, keyboardCmd, m.ensurePaneWorkspaceComponents(), chat.SetSidebarPresentationActive(m.chatPage, true)}

	if !pageExists || !editorExists {
		if !pageExists {
			cmds = append(cmds, m.initRestoredPage(sessionID, runner.App), chat.WatchGitBranch(m.chatPage))
		}
		if !editorExists {
			cmds = append(cmds, m.editor.Init())
		}
		cmds = append(cmds, m.editor.Focus(), m.resizeAll())
	} else {
		cmds = append(cmds, m.resizeAll(), m.editor.Focus())
	}

	// resizeAll applies geometry synchronously; no Init/history/media replay is
	// needed to animate an already-open or restored destination's sidebar.
	if pageExists && editorExists && !m.panesEnabled() {
		// Only cached destinations inherit the outgoing sidebar placement.
		cmds = append(cmds, chat.TransitionSidebarFrom(m.chatPage, sidebarSnapshot))
	}
	if m.chatPage.IsWorking() {
		cmds = append(cmds, m.workingSpinner.Init())
	}
	if pendingCmd := m.replayPendingEvent(sessionID); pendingCmd != nil {
		cmds = append(cmds, pendingCmd)
	}
	if closeBackgroundDialogCmd != nil {
		cmds = append(cmds, closeBackgroundDialogCmd)
	}
	cmds = append(cmds, m.refreshPlanSidebarCmd())

	return m, tea.Batch(cmds...)
}

func (m *appModel) discardStashedDialog(sessionID string) {
	if stash, ok := m.stashedDialogs[sessionID]; ok {
		dialog.CleanupDialog(stash.dialog)
		delete(m.stashedDialogs, sessionID)
	}
}

// replayPendingEvent checks if a session has pending attention events (e.g.
// tool confirmation, max iterations, elicitation) that were received while
// the tab was inactive. Every queued event is replayed, in arrival order, so
// concurrent attention events (e.g. two background-job elicitations) all
// reopen as stacked dialogs instead of only the most recent one (#3584). Each
// event was already processed by the chat page (updating the message list),
// but the dialog command was discarded for inactive sessions.
//
// If a stashed dialog instance is available for this session and its
// associated event still matches the first pending one, the same instance is
// re-opened so any in-progress input survives the round trip (issue #2770).
// Otherwise the stash is discarded and a fresh dialog is built.
func (m *appModel) replayPendingEvent(sessionID string) tea.Cmd {
	sessionState, ok := m.sessionStates[sessionID]
	if !ok {
		m.discardStashedDialog(sessionID)
		return nil
	}

	var cmds []tea.Cmd
	for first := true; ; first = false {
		pendingEvent := m.supervisor.ConsumePendingEvent(sessionID)
		if pendingEvent == nil {
			if first {
				// No pending event at all: any stash is stale (e.g. the agent finished).
				m.discardStashedDialog(sessionID)
			}
			break
		}

		// Only the first (oldest) event can match a stashed live dialog
		// instance: the stash holds exactly the one dialog that was on
		// screen when the user left the tab.
		if first {
			if stash, ok := m.stashedDialogs[sessionID]; ok {
				delete(m.stashedDialogs, sessionID)
				if app.InteractionIdentity(stash.event) == app.InteractionIdentity(pendingEvent) && stash.dialog != nil {
					cmds = append(cmds, core.CmdHandler(dialog.OpenDialogMsg{
						Model:            stash.dialog,
						OriginatingEvent: pendingEvent,
					}))
					continue
				}
				dialog.CleanupDialog(stash.dialog)
			}
		}

		if cmd := m.dialogCmdForPendingEvent(pendingEvent, sessionState); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}

	if len(cmds) == 0 {
		return nil
	}
	// tea.Sequence (not tea.Batch) is required for deterministic ordering:
	// tea.Batch runs commands concurrently with no ordering guarantee on
	// which resulting Msg reaches Update first, so two concurrent attention
	// events (e.g. two background-job elicitations queued while this tab was
	// inactive) could stack in a random order on every replay even though
	// they were popped off the FIFO queue above in arrival order (#3584
	// should-fix: FIFO replay). tea.Sequence guarantees each OpenDialogMsg is
	// delivered to Update in the order the commands were built, so the
	// dialog stack's bottom-to-top order matches arrival order every time.
	return tea.Sequence(cmds...)
}

// dialogCmdForPendingEvent builds the OpenDialogMsg command for a single
// replayed attention event. Shared by every event replayPendingEvent pops off
// the queue after the first (stash-eligible) one.
func (m *appModel) dialogCmdForPendingEvent(pendingEvent tea.Msg, sessionState *service.SessionState) tea.Cmd {
	switch ev := pendingEvent.(type) {
	case *runtime.ToolCallConfirmationEvent:
		return core.CmdHandler(dialog.OpenDialogMsg{
			Model:            dialog.NewToolConfirmationDialog(m.ar, ev, sessionState, m.toolRenderers),
			OriginatingEvent: ev,
		})

	case *runtime.MaxIterationsReachedEvent:
		return core.CmdHandler(dialog.OpenDialogMsg{
			Model:            dialog.NewMaxIterationsDialog(ev.MaxIterations, ev.SessionID, ev.RequestID),
			OriginatingEvent: ev,
		})

	case *runtime.ElicitationRequestEvent:
		return m.replayElicitationEvent(ev)
	}

	return nil
}

// replayElicitationEvent opens the appropriate elicitation dialog for a pending event.
func (m *appModel) replayElicitationEvent(ev *runtime.ElicitationRequestEvent) tea.Cmd {
	// Check if this is an OAuth flow
	if ev.Meta != nil {
		if elicitationType, ok := ev.Meta["docker-agent/type"].(string); ok && elicitationType == "oauth_flow" {
			var serverURL string
			if url, ok := ev.Meta["docker-agent/server_url"].(string); ok {
				serverURL = url
			}
			return core.CmdHandler(dialog.OpenDialogMsg{
				Model:            dialog.NewOAuthAuthorizationDialog(serverURL, dialog.ElicitationRefFor(ev)),
				OriginatingEvent: ev,
			})
		}
	}

	switch ev.Mode {
	case "url":
		return core.CmdHandler(dialog.OpenDialogMsg{
			Model:            dialog.NewURLElicitationDialog(m.ctx(), ev.Message, ev.URL, dialog.ElicitationRefFor(ev)),
			OriginatingEvent: ev,
		})
	default:
		return core.CmdHandler(dialog.OpenDialogMsg{
			Model:            dialog.NewElicitationDialog(ev.Message, ev.Schema, ev.Meta, dialog.ElicitationRefFor(ev)),
			OriginatingEvent: ev,
		})
	}
}

// Reorder in the originating group even if another pane owns keyboard focus.
func (m *appModel) handleReorderTab(msg messages.ReorderTabMsg) tea.Cmd {
	m.savePaneWorkspace(m.paneFocus())
	owner := m.paneWorkspaces.active
	if owner == nil {
		return nil
	}
	g := owner.focusedGroup()
	if msg.SessionID != "" {
		g = owner.groupByRoute[msg.SessionID]
	}
	if g == nil || msg.FromIdx < 0 || msg.FromIdx >= len(g.tabs) || msg.ToIdx < 0 || msg.ToIdx >= len(g.tabs) || msg.FromIdx == msg.ToIdx {
		return nil
	}
	id := g.tabs[msg.FromIdx]
	if msg.SessionID != "" && msg.SessionID != id {
		return nil
	}
	g.tabs = slices.Delete(g.tabs, msg.FromIdx, msg.FromIdx+1)
	g.tabs = slices.Insert(g.tabs, msg.ToIdx, id)
	m.syncSupervisorTabOrder()
	tabCmd := m.refreshWorkspaceTabs()
	m.viewCacheValid = false
	return tabCmd
}

// descendantAttachedTabs follows session ancestry, not shared runtime identity.
func (m *appModel) descendantAttachedTabs(sessionID string) []string {
	runner := m.supervisor.GetRunner(sessionID)
	if runner == nil || runner.App == nil || runner.App.Session() == nil {
		return nil
	}
	target := runner.App.Session().ID
	parents := make(map[string]string)
	if snapshot := runner.App.SubagentTreeSnapshot(); snapshot != nil {
		nodeSessions := make(map[subagentpkg.NodeID]string)
		var index func([]subagentpkg.NodeSnapshot)
		index = func(nodes []subagentpkg.NodeSnapshot) {
			for _, node := range nodes {
				nodeSessions[node.Node.ID] = node.Node.SessionID
				index(node.Children)
			}
		}
		index(snapshot.Nodes)
		var link func([]subagentpkg.NodeSnapshot)
		link = func(nodes []subagentpkg.NodeSnapshot) {
			for _, node := range nodes {
				if node.Node.SessionID != "" {
					parents[node.Node.SessionID] = nodeSessions[node.Node.Parent]
				}
				link(node.Children)
			}
		}
		link(snapshot.Nodes)
	}
	tabs, _ := m.supervisor.GetTabs()
	for _, tab := range tabs {
		if r := m.supervisor.GetRunner(tab.SessionID); r != nil && r.App != nil && r.App.Session() != nil {
			if attached := r.App.AttachedSubagent(); attached != nil {
				parents[r.App.Session().ID] = attached.ParentSessionID
			}
		}
	}
	var descendants []string
	for _, tab := range tabs {
		if tab.SessionID == sessionID {
			continue
		}
		r := m.supervisor.GetRunner(tab.SessionID)
		if r == nil || r.App == nil || r.App.Session() == nil || r.App.AttachedSubagent() == nil {
			continue
		}
		seen := make(map[string]bool)
		for parent := parents[r.App.Session().ID]; parent != "" && !seen[parent]; parent = parents[parent] {
			if parent == target {
				descendants = append(descendants, tab.SessionID)
				break
			}
			seen[parent] = true
		}
	}
	return descendants
}

func (m *appModel) requestExitConfirmation() (tea.Model, tea.Cmd) {
	if m.dialogMgr.Closing() || m.dialogMgr.TopIsExitConfirmation() {
		return m, nil
	}
	return m, core.CmdHandler(dialog.OpenDialogMsg{Model: dialog.NewExitConfirmationDialog()})
}

func (m *appModel) handleCloseTab(sessionID string) (tea.Model, tea.Cmd) {
	if sessionID == m.supervisor.ActiveID() {
		m.cancelSidebarPlanEdit()
	}
	if cmd, ok := m.prepareReviewInputTransition(); !ok {
		return m, cmd
	}
	if m.opening != nil {
		pending := !m.opening.installed && sessionID == m.opening.target
		m.cancelSessionOpening()
		if pending {
			return m, m.editor.Focus()
		}
	}
	if m.supervisor.Count() == 1 && m.supervisor.GetRunner(sessionID) != nil {
		return m.requestExitConfirmation()
	}
	if m.tabHasRunningSubagents(sessionID) || len(m.descendantAttachedTabs(sessionID)) > 0 {
		switch m.closeTabChoice {
		case messages.CloseTabYes:
			return m.closeTab(sessionID)
		case messages.CloseTabNo:
			return m, notification.InfoCmd("Tab kept open. Change Close tab choice in Settings > Behavior to close it.")
		}
		return m, core.CmdHandler(dialog.OpenDialogMsg{
			Model: dialog.NewCloseRootWithSubagentsDialog(sessionID),
		})
	}
	return m.closeTab(sessionID)
}

func (m *appModel) tabHasRunningSubagents(sessionID string) bool {
	runner := m.supervisor.GetRunner(sessionID)
	if runner == nil || runner.App == nil {
		return false
	}
	rt, ok := runner.App.Runtime().(interface {
		HasRunningSubagents(sessionID string) bool
	})
	if !ok {
		return false
	}
	trackedSessionID := sessionID
	if sess := runner.App.Session(); sess != nil {
		trackedSessionID = sess.ID
	}
	return rt.HasRunningSubagents(trackedSessionID)
}

func (m *appModel) closeTab(sessionID string) (tea.Model, tea.Cmd) {
	return m.closeTabView(sessionID, true)
}

func (m *appModel) closeTabView(sessionID string, selectNext bool) (tea.Model, tea.Cmd) {
	if g := m.paneGesture; g == nil || !g.focusedSource || g.reorder || g.layout.Contains(sessionID) {
		m.cancelPaneGesture()
	}
	wasTiled := m.panesEnabled()
	hintCmd := m.cancelInteractionHint()
	m.closePaneWorkspaceRoute(sessionID)
	if m.tabHasRunningSubagents(sessionID) || len(m.descendantAttachedTabs(sessionID)) > 0 {
		m.supervisor.RetainCleanupUntilShutdown(sessionID)
	}

	wasActive := sessionID == m.supervisor.ActiveID()

	// Capture the working dir before closing so we can reuse it if this is the last tab.
	var closedWorkingDir string
	if runner := m.supervisor.GetRunner(sessionID); runner != nil {
		closedWorkingDir = runner.WorkingDir
	}

	// Compute persisted session-store ID *before* closing (runner goes away).
	persistedID := m.persistedSessionID(sessionID)
	delete(m.contextUsage, persistedID)
	delete(m.contextUsageReady, persistedID)
	delete(m.paneOutcomes, persistedID)
	delete(m.majorEventWater, persistedID)
	delete(m.paneDimCache, sessionID)
	delete(m.paneTitleCache, sessionID)
	delete(m.paneRenderCache.parts, "transcript:"+sessionID)
	delete(m.paneRenderCache.parts, "title:"+sessionID)

	nextActiveID := m.supervisor.CloseSessionAsync(sessionID)
	if wasActive && m.paneWorkspaces.active != nil {
		nextActiveID = m.paneWorkspaces.active.focus
	}

	// Clean up per-session state
	m.disposeSessionComponents(sessionID)
	delete(m.missedHistoryBaseline, sessionID)
	delete(m.panelData, sessionID)
	delete(m.pendingRestores, sessionID)
	delete(m.pendingSidebars, sessionID)
	m.discardStashedDialog(sessionID)

	cmds := []tea.Cmd{hintCmd}
	// Remove from persistent store using the persisted session-store ID.
	if m.tuiStore != nil {
		ctx, cancel := context.WithTimeout(m.ctx(), 1*time.Second)
		defer cancel()
		if err := m.tuiStore.RemoveTab(ctx, persistedID); err != nil {
			slog.ErrorContext(ctx, "Failed to remove tab from store", "error", err)
			cmds = append(cmds, notification.ErrorCmd(fmt.Sprintf("Failed to remove tab from tui state db: %v", err)))
		}
		m.persistPaneWorkspaceState()
	}

	if !selectNext {
		return m, tea.Batch(cmds...)
	}

	// If we closed all tabs, spawn a new one reusing the previous working dir.
	// We always provide a concrete dir to avoid showing the picker — pressing Esc
	// in the picker with zero tabs would leave the TUI in a broken state.
	if m.supervisor.Count() == 0 {
		workingDir := closedWorkingDir
		if workingDir == "" {
			workingDir, _ = os.Getwd()
		}
		if workingDir == "" {
			workingDir = "."
		}
		model, cmd := m.handleSpawnSession(workingDir)
		return model, tea.Batch(append(cmds, cmd)...)
	}

	// If the closed tab was active, switch to the next one
	if wasActive && nextActiveID != "" {
		model, cmd := m.handleSwitchTab(nextActiveID)
		return model, tea.Batch(append(cmds, cmd)...)
	}

	if wasTiled || m.panesEnabled() {
		cmds = append(cmds, m.resizeAll())
	}
	cmds = append(cmds, m.refreshWorkspaceTabs())
	return m, tea.Batch(cmds...)
}

// handleWindowResize handles window resize.
func (m *appModel) handleWindowResize(width, height int) tea.Cmd {
	// Empty transcript/sidebar allocations can share child generations across
	// distinct tiny sizes. The aggregate frame still owns the terminal extent.
	if m.width != width || m.height != height {
		m.viewCacheValid = false
	}
	m.cancelPaneGeometry()
	m.wWidth, m.wHeight = width, height
	chat.CancelSidebarPointer(m.chatPage)

	m.width = width
	m.height = height

	if !m.ready {
		m.ready = true
	}

	return m.resizeAll()
}

const (
	editorShrinkDelay    = 500 * time.Millisecond
	editorShrinkDuration = animation.ShortDuration
)

// Keep the debounce on the shared clock: cancellation cannot leave a delayed
// message that resizes a new draft or a different tab.
func delayedEditorShrink(progress float64) float64 {
	delay := float64(editorShrinkDelay) / float64(editorShrinkDelay+editorShrinkDuration)
	return animation.EaseOutCubic(max(0, (progress-delay)/(1-delay)))
}

func (m *appModel) ensureContextBar() {
	if m.contextBar == nil {
		m.contextBar = contextbar.New(m.ar)
	}
}

func (m *appModel) storeContextUsage(sessionID, agentName string, usage runtime.Usage) {
	if m.contextUsage == nil {
		m.contextUsage = make(map[string]map[string]runtime.Usage)
	}
	if m.contextUsage[sessionID] == nil {
		m.contextUsage[sessionID] = make(map[string]runtime.Usage)
	}
	m.contextUsage[sessionID][agentName] = usage
}

func (m *appModel) setContextUsageReady(sessionID, agentName string, ready bool) {
	if m.contextUsageReady == nil {
		m.contextUsageReady = make(map[string]map[string]bool)
	}
	if m.contextUsageReady[sessionID] == nil {
		m.contextUsageReady[sessionID] = make(map[string]bool)
	}
	m.contextUsageReady[sessionID][agentName] = ready
}

func (m *appModel) activeContextUsageReady() bool {
	if m.application == nil || m.application.Session() == nil || m.sessionState == nil {
		return false
	}
	sessionID, agentName := m.application.Session().ID, m.sessionState.CurrentAgentName()
	return m.contextUsageReady[sessionID][agentName]
}

func sessionHasUsage(sess *session.Session) bool {
	if sess == nil {
		return false
	}
	input, output, cost := sess.TokensAndCost()
	return input != 0 || output != 0 || cost != 0 || sess.TotalCost() != 0
}

func (m *appModel) trackContextUsage(event runtime.Event, sess *session.Session) {
	switch event := event.(type) {
	case *runtime.TokenUsageEvent:
		if event.Usage != nil && event.SessionID != "" {
			usage := *event.Usage
			previous := m.contextUsage[event.SessionID][event.AgentName]
			// Streaming/harness accounting can omit context metadata; only a
			// session reset clears the last known context window.
			if usage.ContextLength <= 0 && usage.ContextLimit <= 0 {
				usage.ContextLength = previous.ContextLength
			}
			if usage.ContextLimit <= 0 {
				usage.ContextLimit = previous.ContextLimit
			}
			m.storeContextUsage(event.SessionID, event.AgentName, usage)
			if event.AgentName != "" {
				m.setContextUsageReady(event.SessionID, event.AgentName, true)
			}
		}
	case *runtime.AgentInfoEvent:
		if sess == nil {
			return
		}
		usage, known := m.contextUsage[sess.ID][event.AgentName]
		if !known {
			usage.InputTokens, usage.OutputTokens = sess.Usage()
			usage.ContextLength = usage.InputTokens + usage.OutputTokens
		}
		if sessionHasUsage(sess) {
			m.setContextUsageReady(sess.ID, event.AgentName, true)
		}
		if event.ContextLimit > 0 {
			usage.ContextLimit = event.ContextLimit
		}
		m.storeContextUsage(sess.ID, event.AgentName, usage)
	case *app.SessionResetEvent:
		sessionID, agentName := event.GetSessionID(), event.Snapshot.Status.AgentName
		if agentName == "" && sessionID == m.contextSessionID {
			agentName = m.contextAgentName
		}
		usage := runtime.Usage{ContextLimit: m.contextUsage[sessionID][agentName].ContextLimit}
		delete(m.contextUsage, sessionID)
		delete(m.contextUsageReady, sessionID)
		if restored := event.Snapshot.Session; restored != nil {
			usage.InputTokens, usage.OutputTokens = restored.Usage()
			usage.ContextLength = usage.InputTokens + usage.OutputTokens
			m.storeContextUsage(sessionID, agentName, usage)
			if sessionHasUsage(restored) {
				m.setContextUsageReady(sessionID, agentName, true)
			}
		}
		if m.contextBar != nil && sessionID == m.contextSessionID {
			m.contextBar.Cancel()
			m.contextBar.SetContextUsageDirect(usage.ContextLength, usage.ContextLimit)
		}
	}
}

func (m *appModel) syncContextBar() tea.Cmd {
	if m.contextClosed {
		return nil
	}
	if m.leanMode {
		if m.contextBar != nil {
			m.contextBar.Cancel()
		}
		return nil
	}
	if m.application == nil || m.application.Session() == nil || m.sessionState == nil {
		return nil
	}
	m.ensureContextBar()
	sessionID, agentName := m.application.Session().ID, m.sessionState.CurrentAgentName()
	usage, known := m.contextUsage[sessionID][agentName]
	changedSession := sessionID != m.contextSessionID || agentName != m.contextAgentName
	initial := m.contextSessionID == ""
	if changedSession {
		m.contextSessionID, m.contextAgentName = sessionID, agentName
	}
	if !m.contextUsageReady[sessionID][agentName] {
		m.contextBar.Cancel()
		m.contextBar.SetContextUsageDirect(0, 0)
		return nil
	}
	skipAnim := m.skipContextBarAnimation
	m.skipContextBarAnimation = false
	if changedSession {
		if skipAnim || initial || !known || usage.ContextLimit <= 0 {
			m.contextBar.Cancel()
			m.contextBar.SetContextUsageDirect(usage.ContextLength, usage.ContextLimit)
			return nil
		}
		// The target belongs to the selected owner; only the displayed
		// position carries across tabs so rapid switches remain continuous.
	}
	return m.contextBar.SetContextUsage(usage.ContextLength, usage.ContextLimit)
}

// resizeAll recalculates all component sizes based on current window dimensions.
func (m *appModel) ensureMessageBar() {
	if m.messageBar == nil {
		m.messageBar = messagebar.NewWithRuntime(m.ar)
	}
}

func messageBarOrigin(width int) int { return min(styles.AppPadding, max(0, width-1)) }

func messageBarWidth(width int) int {
	left := messageBarOrigin(width)
	right := min(styles.AppPadding, max(0, width-left-1))
	return max(0, width-left-right)
}

func (m *appModel) renderMessageBar() string {
	left := messageBarOrigin(m.width)
	right := max(0, m.width-left-messageBarWidth(m.width))
	view := m.panelFrame().Content
	return strings.Repeat(" ", left) + view + strings.Repeat(" ", right)
}

func (m *appModel) messageBarHeight() int {
	if m.messageBar == nil {
		return 0
	}
	return m.messageBar.Height()
}

func (m *appModel) resizeAll() tea.Cmd {
	var cmds []tea.Cmd
	m.ensureMessageBar()
	cmds = append(cmds, m.messageBar.SetSize(messageBarWidth(m.width), min(1, max(0, m.height-4))))
	if m.focusedPanel == PanelMessageBar && !m.messageBar.Focused() {
		m.focusedPanel = PanelEditor
		cmds = append(cmds, m.editor.Focus())
	}

	width, height := m.width, m.height
	if !m.leanMode {
		m.ensureContextBar()
		cmds = append(cmds, m.syncContextBar())
	}
	// Reserve the editable cell first. On genuinely short screens, retire
	// optional shell rows before sizing the textarea, never crop its cursor.
	m.separatorHeight, m.tabsHeight, m.contextHeight = 0, 0, 0
	remaining := max(0, height-1-m.messageBarHeight())
	if !m.leanMode {
		m.separatorHeight = min(1, remaining)
		remaining -= m.separatorHeight
		m.tabsHeight = min(m.tabBar.Height(), remaining)
		remaining -= m.tabsHeight
		m.contextHeight = min(contextbar.Height, remaining)
	}
	if m.tiledPanesActive() {
		m.contentHeight = max(0, height-m.messageBarHeight())
	} else {
		chromeHeight := m.separatorHeight + m.tabsHeight + m.contextHeight + m.messageBarHeight()
		column := m.composerColumn()
		// The dock (tabs, editor, context usage) shares one column; the footer does not.
		if m.tabBar != nil {
			cmds = append(cmds, m.tabBar.SetWidth(m.tabWidth()))
		}
		if !m.leanMode && m.contextBar != nil {
			m.contextBar.SetWidth(max(0, column.W-2*styles.EditorHMargin))
		}
		if viewport, ok := m.editor.(editor.ViewportLayout); ok {
			viewport.SetViewportSize(max(1, column.W), max(1, height-chromeHeight))
		}
		frame := m.editorFrame()
		innerWidth := max(1, column.W-frame.GetHorizontalFrameSize())
		maxTextHeight := m.composerMaxTextHeight()

		// Measure wrapping at the new width without first snapping the displayed height.
		allocatedEditorHeight := max(1, m.editorHeight)
		cmds = append(cmds, m.editor.SetSize(innerWidth, allocatedEditorHeight))
		targetEditorHeight := min(maxTextHeight, max(1, m.editor.ContentLineCount()))
		if m.manualEditorHeight > 0 {
			// A drag chooses a fixed height, not a floor for automatic growth.
			// Keep the choice intact when the terminal temporarily clamps it.
			targetEditorHeight = min(maxTextHeight, m.manualEditorHeight)
		}
		if m.reviewFocused() {
			targetEditorHeight = 1
		}
		// A smaller terminal must clamp immediately, but that is not permission
		// to collapse all the way to shorter content without the usual hold.
		if m.editorHeight > maxTextHeight {
			m.editorHeightMotion.Cancel()
			m.editorHeight = maxTextHeight
			m.editorHeightTarget = 0
		}
		if m.editorHistoryValue != m.editor.Value() {
			m.editorHistoryValue = ""
		}
		if targetEditorHeight == m.editorHeight || m.editorHeight == 0 ||
			(targetEditorHeight > m.editorHeight && m.editorHistoryValue == "" && !m.editorHeightReviewFocusTransition) ||
			(m.manualEditorHeight > 0 && !m.editorHeightReviewFocusTransition) {
			m.editorHeightMotion.Cancel()
			m.editorShrinkDelayed = false
			m.editorHistoryValue = ""
			m.editorHeight = targetEditorHeight
			m.editorHeightTarget = targetEditorHeight
		} else if targetEditorHeight != m.editorHeightTarget ||
			(m.editorHeightReviewFocusTransition && targetEditorHeight != m.editorHeight && m.editorShrinkDelayed) {
			m.editorHeightFrom, m.editorHeightTarget = m.editorHeight, targetEditorHeight
			if !m.editorHeightMotion.Running() {
				m.editorHeightMotion.SetRuntime(m.ar)
			}
			// History growth shares the shrink easing without delaying recalled text.
			duration, easing := editorShrinkDuration, animation.EaseOutCubic
			m.editorShrinkDelayed = targetEditorHeight < m.editorHeight && !m.reviewFocused()
			if m.editorShrinkDelayed {
				duration, easing = editorShrinkDelay+editorShrinkDuration, delayedEditorShrink
			}
			cmds = append(cmds, m.editorHeightMotion.Start(duration, easing))
		}
		m.editorHeightReviewFocusTransition = false
		if m.editorHeight != allocatedEditorHeight {
			cmds = append(cmds, m.editor.SetSize(innerWidth, m.editorHeight))
		}
		_, editorHeight := m.editor.GetSize()
		if banner, ok := m.editor.(editor.BannerLayout); ok {
			banner.SetBannerWidth(max(1, column.W))
		}
		if banner, ok := m.editor.(editor.BannerHeightLimit); ok {
			banner.SetBannerMaxHeight(max(0, height-chromeHeight-editorHeight-paneMinHeight))
		}
		editorRenderedHeight := editorHeight + m.editor.BannerHeight()

		// Content gets remaining space
		m.contentHeight = max(0, height-chromeHeight-editorRenderedHeight)
	}
	// Both shells host canonical dialogs and completions; lean only omits
	// tab/tour geometry, not nonvisual command functionality.
	cmds = append(cmds, m.resizePanes(), m.layoutGitReview(), m.updateDialogCmd(tea.WindowSizeMsg{Width: width, Height: height}))

	if !m.leanMode {
		m.tour.SetSize(width, height, m.contentHeight)
	}

	cmds = append(cmds, m.resizeCompletions())

	m.notification.SetSize(width, height)

	return tea.Batch(cmds...)
}

// Help returns the primary keyboard bindings.
func (m *appModel) Help() help.KeyMap {
	return core.NewSimpleHelp(m.Bindings())
}

// Bindings returns primary hints; the help dialog retains the complete bindings.
func (m *appModel) Bindings() []key.Binding {
	return []key.Binding{core.GetKeys().Quit}
}

// handleKeyPress handles all keyboard input with proper priority routing.
func (m *appModel) handleKeyPress(msg tea.KeyPressMsg) (model tea.Model, cmd tea.Cmd) {
	if m.sidebarPlanEditInFlight && key.Matches(msg, core.UIKeys.Cancel) {
		m.cancelSidebarPlanEdit()
		return m, nil
	}
	if input, ok := m.editor.(reviewCommentEditor); ok && input.CommentInputActive() {
		if handled, inputCmd := m.updateReviewCommentKey(msg); handled {
			return m, inputCmd
		}
	}
	if gestureCmd, handled := m.handlePaneGestureKey(msg); handled {
		return m, gestureCmd
	}
	if !key.Matches(msg, core.UIKeys.Cancel) {
		defer func() { cmd = tea.Batch(cmd, m.clearResponsePrompt()) }()
	}
	if m.dialogMgr.Closing() {
		return m.forwardDialog(msg)
	}
	// Check if we should stop transcription on Enter or Escape
	if m.transcriber.IsRunning() && m.reviewCommentInput == nil && m.reviewModel() == nil {
		switch {
		case key.Matches(msg, core.UIKeys.Confirm):
			model, cmd := m.handleStopSpeak()
			sendCmd := m.stampEditorSend(m.editor.SendContent())
			return model, tea.Batch(cmd, sendCmd)

		case key.Matches(msg, core.UIKeys.Cancel):
			return m.handleStopSpeak()
		}
	}

	keys := core.GetKeys()

	// The quit key is intercepted before any dialog handling so that every
	// dialog reacts to it consistently:
	//   - With no dialog open: open the exit confirmation dialog.
	//   - With any other dialog open: stack the exit confirmation on top so
	//     that the user can confirm exit (a second quit key or Y exits) or
	//     cancel it (N/Esc) and return to the original dialog.
	//   - With the exit confirmation already on top: forward the key so it
	//     can exit the program via its own Yes binding.
	if key.Matches(msg, keys.Quit) {
		if m.dialogMgr.TopIsExitConfirmation() {
			return m.forwardDialog(msg)
		}
		return m.requestExitConfirmation()
	}

	// F1 is always a safe help fallback. Modal inputs retain Ctrl+h/backspace;
	// configured Help aliases apply only outside dialogs. Snapshot before push.
	if msg.String() == "f1" || (!m.dialogMgr.Open() && key.Matches(msg, keys.Help)) {
		if dialog.IsHelpDialog(m.dialogMgr.TopDialog()) {
			return m, nil
		}
		return m, core.CmdHandler(dialog.OpenDialogMsg{Model: dialog.NewHelpDialog(m.helpDocument())})
	}

	// Dialog gets priority when open, EXCEPT for background dialogs (e.g.
	// pending elicitations) which let tab-navigation keys keep working so
	// the user can switch to another conversation while the prompt waits.
	if m.dialogMgr.Open() {
		if !m.dialogMgr.Closing() && m.dialogMgr.TopIsBackground() && !m.leanMode && !m.editor.IsHistorySearchActive() {
			m.tabBar.SetCloseTabEnabled(true)
			if cmd := m.tabBar.Update(msg); cmd != nil {
				return m, cmd
			}
		}
		return m.forwardDialog(msg)
	}

	// Local text editing owns all remaining keys, including Ctrl+w/n/p and
	// Escape. Never close a tab or cancel a response while editing its text.
	if m.chatPage.IsInlineEditing() || m.chatPage.IsTitleEditing() {
		return m.forwardChat(msg)
	}
	if handled, cmd := m.handleReviewKey(msg); handled {
		return m, cmd
	}
	if key.Matches(msg, core.UIKeys.Confirm) && m.focusedPanel == PanelEditor && m.reviewModel() != nil && !m.editor.IsContextBarFocused() && m.reviewCommentInput == nil {
		return m, m.sendReviewFromComposer()
	}
	if handled, cmd := m.handleGitSidebarKey(msg); handled {
		return m, cmd
	}

	if handled, cmd := m.panelKey(msg); handled {
		return m, cmd
	}
	if m.messageBar != nil && m.messageBar.Focused() {
		switch {
		case key.Matches(msg, core.UIKeys.NextField, core.UIKeys.Cancel):
			m.messageBar.SetFocused(false)
			if key.Matches(msg, core.UIKeys.NextField) && m.focusPanel() {
				return m, nil
			}
			m.focusedPanel = PanelEditor
			return m, m.focusReviewComposer()
		case key.Matches(msg, core.UIKeys.PrevField):
			m.messageBar.SetFocused(false)
			m.focusedPanel = PanelContent
			return m, m.focusContent()
		case key.Matches(msg, core.UIKeys.Left, core.UIKeys.Right, core.UIKeys.Confirm, core.UIKeys.Toggle):
			return m, m.messageBar.Update(msg)
		}
	}

	// Tab bar keys (Ctrl+t, Ctrl+p, Ctrl+n, Ctrl+w) are suppressed during
	// history search so that ctrl+n/ctrl+p cycle through matches instead.
	// Ctrl+w (close tab) is disabled when the editor is focused so that the
	// standard "delete word" shortcut works while typing.
	if !m.leanMode && !m.editor.IsHistorySearchActive() {
		m.tabBar.SetCloseTabEnabled(m.focusedPanel != PanelEditor)
		if m.focusedPanel != PanelEditor && m.supervisor != nil && m.supervisor.Count() == 1 && key.Matches(msg, keys.CloseTab) {
			return m.handleCloseTab(m.supervisor.ActiveID())
		}
		if cmd := m.tabBar.Update(msg); cmd != nil {
			return m, cmd
		}
	}

	// Completion popup gets priority when open
	if m.completions.Open() {
		if key.Matches(msg, core.UIKeys.Up, core.UIKeys.Down, core.UIKeys.Confirm, core.UIKeys.NextField, core.UIKeys.Cancel) {
			return m.forwardCompletions(msg)
		}
		// For all other keys (typing), send to both completion (for filtering) and editor
		return m, tea.Batch(m.updateCompletionsCmd(msg), m.updateEditorCmd(msg))
	}

	// Global keyboard shortcuts (active even during history search)
	switch {
	case key.Matches(msg, keys.Suspend):
		return m, tea.Suspend

	case key.Matches(msg, keys.Commands):
		m.metadataApp = nil
		categories := m.commandCategories()
		return m, core.CmdHandler(dialog.OpenDialogMsg{
			Model: dialog.NewCommandPaletteDialog(categories),
		})

	case key.Matches(msg, keys.ToggleYolo):
		return m, core.CmdHandler(messages.ToggleYoloMsg{})

	case key.Matches(msg, keys.ToggleHideToolResults):
		return m, core.CmdHandler(messages.ToggleHideToolResultsMsg{})

	case key.Matches(msg, keys.CycleAgent):
		return m.handleCycleAgent()

	case key.Matches(msg, keys.ModelPicker):
		return m.handleOpenModelPicker()
	}

	if m.editor.IsContextBarFocused() {
		switch {
		case key.Matches(msg, core.UIKeys.Confirm, core.UIKeys.Toggle):
			m.editor.ToggleContextBar()
			cmd := m.resizeAll()
			return m, cmd
		case key.Matches(msg, core.UIKeys.NextField):
			m.editor.SetContextBarFocused(false)
			m.focusedPanel = PanelContent
			return m, m.focusContent()
		default:
			m.editor.SetContextBarFocused(false)
			if ws := m.activeReview(); ws != nil && m.reviewModel() != nil {
				focus := m.startReviewGeneralInput(ws.anchor)
				return m, tea.Batch(focus, m.updateEditorCmd(msg))
			}
			return m, tea.Batch(m.editor.Focus(), m.updateEditorCmd(msg))
		}
	}

	// History search is a modal state — capture all remaining keys before normal routing
	if m.focusedPanel == PanelEditor && m.editor.IsHistorySearchActive() {
		return m.forwardEditor(msg)
	}

	// Getting-started tour controls (Esc to quit, Enter on an empty editor
	// to advance) sit below dialogs and completions but above normal routing.
	if cmd, handled := m.handleTourKey(msg); handled {
		return m, cmd
	}

	switch {
	case key.Matches(msg, keys.EditExternal):
		return m.openExternalEditor()

	case key.Matches(msg, keys.HistorySearch):
		if m.focusedPanel == PanelEditor && !m.editor.IsRecording() {
			model, cmd := m.editor.EnterHistorySearch()
			m.editor = model.(editor.Editor)
			return m, cmd
		}

	// Toggle sidebar (propagates to content view regardless of focus)
	case key.Matches(msg, keys.ToggleSidebar):
		if m.leanMode || m.hideSidebar {
			return m, nil
		}
		return m.forwardChat(msg)

	// Shift+Tab cycles the current model's thinking-effort level
	case key.Matches(msg, key.NewBinding(key.WithKeys("shift+tab"))):
		return m.handleCycleThinkingLevel()

	// Focus switching: Tab key toggles between content and editor
	case key.Matches(msg, keys.SwitchFocus):
		return m.switchFocus()

	// Esc: cancel stream (works regardless of focus)
	case key.Matches(msg, core.UIKeys.Cancel):
		if m.chatPage.IsInlineEditing() {
			return m.forwardChat(msg)
		}
		if msg.IsRepeat {
			return m, nil
		}
		if m.chatPage.IsWorking() {
			cmd := m.handleResponseEscape()
			return m, cmd
		}
		return m.forwardChat(msg)

	}

	// Focus-based routing
	switch m.focusedPanel {
	case PanelEditor:
		return m.forwardEditor(msg)
	case PanelContent:
		return m.forwardChat(msg)
	}

	return m, nil
}

// switchFocus toggles between content and editor panels.
func (m *appModel) switchFocus() (tea.Model, tea.Cmd) {
	switch m.focusedPanel {
	case PanelEditor:
		// Tab-triggered argument completion (e.g. "/toolset-restart ") takes
		// priority over both suggestion-acceptance and switching focus; it's a
		// no-op when not applicable. Checked first so a stale ghost suggestion
		// left over from history (e.g. a previous "/toolset-restart <toolset>")
		// never gets silently accepted in place of opening a fresh, current
		// candidate popup - see regression test for the bug this guards against.
		if cmd := m.editor.TryStartArgumentCompletion(); cmd != nil {
			return m, m.scopeCompletionCommand(cmd)
		}
		// Otherwise, accept a pending suggestion if there is one.
		if cmd := m.editor.AcceptSuggestion(); cmd != nil {
			return m, cmd
		}
		if m.editor.HasContextBar() {
			m.editor.SetContextBarFocused(true)
			m.editor.Blur()
			return m, nil
		}
		m.focusedPanel = PanelContent
		m.editor.Blur()
		return m, m.focusContent()
	case PanelContent:
		if page, ok := m.gitPage(m.paneFocus()); ok && m.gitSidebarFocusable() {
			m.focusGitSidebar(page)
			return m, nil
		}
		if m.messageBar != nil && m.messageBar.HasActions() {
			m.messageBar.SetFocused(true)
			m.focusedPanel = PanelMessageBar
			m.chatPage.BlurMessages()
			return m, nil
		}
		if m.focusPanel() {
			return m, nil
		}
		m.focusedPanel = PanelEditor
		m.chatPage.BlurMessages()
		if ws := m.activeReview(); ws != nil && m.reviewModel() != nil {
			return m, m.startReviewGeneralInput(ws.anchor)
		}
		return m, m.editor.Focus()
	}
	return m, nil
}

func chatVisualGeneration(page chat.Page) uint64 {
	if page == nil {
		return 0
	}
	return page.VisualGeneration()
}

func sidebarVisualGeneration(page chat.Page) uint64 {
	if page, ok := page.(interface{ SidebarVisualGeneration() uint64 }); ok {
		return page.SidebarVisualGeneration()
	}
	return 0
}

func (m *appModel) canRestorePointerCache(msg tea.Msg) bool {
	if m.paneGesture != nil {
		_, motion := msg.(tea.MouseMotionMsg)
		return motion && m.viewCacheValid
	}
	if !m.viewCacheValid || m.tabBar == nil || m.chatPage == nil || m.dialogMgr == nil || m.dialogMgr.Open() ||
		m.chatPage.IsSelecting() || m.notification.Open() {
		return false
	}
	var x, y int
	switch msg := msg.(type) {
	case tea.MouseMotionMsg:
		if msg.Button == tea.MouseLeft && !m.tabBar.HasPointerCapture() && !m.isDragging {
			return false
		}
		x, y = msg.X, msg.Y
	case messages.WheelCoalescedMsg:
		if m.hitTestRegion(msg.Y) == regionEditor {
			return false
		}
		x, y = msg.X, msg.Y
	case *runtime.AgentChoiceEvent:
		return true
	case messages.RoutedMsg:
		return isCachePreservingRoutedEvent(msg.Inner)
	default:
		return false
	}
	if m.hitTestRegion(y) != regionContent {
		switch msg.(type) {
		case tea.MouseMotionMsg:
			return true
		case messages.WheelCoalescedMsg:
			return true
		}
		return false
	}
	_, motion := msg.(tea.MouseMotionMsg)
	if motion {
		return true
	}
	if _, wheel := msg.(messages.WheelCoalescedMsg); wheel {
		return true
	}
	page, ok := m.chatPage.(interface{ PointerTargetsMessages(x, y int) bool })
	return ok && page.PointerTargetsMessages(x, y)
}

func isCachePreservingRoutedEvent(inner tea.Msg) bool {
	if bridged, ok := inner.(messages.SessionRuntimeEventMsg); ok {
		inner = bridged.Event
	}
	switch inner.(type) {
	case *runtime.AgentChoiceEvent,
		*runtime.AgentChoiceReasoningEvent,
		*runtime.TokenUsageEvent,
		*runtime.SubagentTreeEvent:
		return true
	default:
		return false
	}
}

func (m *appModel) paneDockHit(x, y int) (string, composerDock, layoutRegion, bool) {
	if !m.panesEnabled() || len(m.paneDocks) == 0 {
		return "", composerDock{}, regionOutside, false
	}
	for _, id := range m.paneLayout().Sessions() {
		d, ok := m.paneDocks[id]
		if !ok || x < d.column.X || x >= d.column.X+d.column.W || y < d.rows.bannerTop || y >= d.rows.contextBottom {
			continue
		}
		switch {
		case y < d.rows.separatorTop:
			return id, d, regionContextBar, true
		case y < d.rows.tabsTop:
			return id, d, regionResizeHandle, true
		case y < d.rows.editorTop:
			return id, d, regionTabBar, true
		case y < d.rows.editorBottom:
			return id, d, regionEditor, true
		default:
			return id, d, regionContextUsage, true
		}
	}
	return "", composerDock{}, regionOutside, false
}

func (m *appModel) pointerTargetAt(x, y int) (string, composerDock, layoutRegion) {
	if y >= m.height || y < 0 || m.err != nil || !m.ready {
		return "", composerDock{}, regionOutside
	}
	if m.messageBarHeight() > 0 && y >= m.height-m.messageBarHeight() {
		return "", composerDock{}, regionMessageBar
	}
	if id, d, region, ok := m.paneDockHit(x, y); ok {
		return id, d, region
	}
	if m.panesEnabled() && len(m.paneDocks) > 0 {
		return m.paneAt(x, y), composerDock{}, regionContent
	}
	return m.paneFocus(), m.composerDock(), m.hitTestRegion(y)
}

func (m *appModel) dockResizeHit(d composerDock, x, y int) bool {
	return !m.leanMode && m.separatorHeight > 0 && !m.dialogMgr.Open() && m.err == nil && m.ready &&
		y == d.rows.separatorTop && x >= d.column.X && x < d.column.X+d.column.W && y >= 0 && y < m.height
}

// composerResizeHit addresses the restored separator row, never editor text,
// tabs, sidebar content or a modal overlay.
func (m *appModel) composerResizeHit(x, y int) bool {
	column := m.composerColumn()
	return !m.leanMode && m.separatorHeight > 0 && !m.dialogMgr.Open() && m.err == nil && m.ready && y == m.composerLayout().separatorTop &&
		x >= column.X && x < column.X+column.W && y >= 0 && y < m.height
}

func (m *appModel) composerView() string {
	view := m.editor.View()
	if !m.reviewFocused() {
		return view
	}
	fade := styles.NewFadeContext()
	lines := strings.Split(view, "\n")
	for i := range lines {
		lines[i] = styles.FadeLineCtx(lines[i], 0.6, &fade)
	}
	return strings.Join(lines, "\n")
}

// handleMouseClick routes mouse clicks to the appropriate component based on Y coordinate.
func (m *appModel) handleMouseClick(msg tea.MouseClickMsg) (tea.Model, tea.Cmd) {
	if input, ok := m.editor.(reviewCommentEditor); ok && input.CommentInputActive() {
		if m.hitTestRegion(msg.Y) == regionEditor {
			return m, tea.Batch(m.clearVisiblePointerHover(), m.updateEditorCmd(m.reviewCommentMouse(msg)))
		}
		if cmd := m.finishReviewComment(false); func() bool { input, ok := m.editor.(reviewCommentEditor); return ok && input.CommentInputActive() }() {
			return m, cmd
		}
	}
	if msg.Button == tea.MouseLeft {
		m.cancelMessagesScrollbar()
		m.messagesScrollbar = nil
		defer m.captureMessagesScrollbar()
	}
	// Check if click hits a notification close button before handling body clicks.
	if cmd := m.notification.HandleClick(msg.X, msg.Y); cmd != nil {
		return m, cmd
	}
	if id, text, ok := m.notification.CopyHit(msg.X, msg.Y); ok {
		return m, copyNotificationToClipboard(id, text)
	}

	// Dialogs use full-window coordinates (they're positioned over the entire screen)
	if m.dialogMgr.Open() {
		m.clearVisiblePointerHover()
		// Background dialogs (e.g. pending elicitations) let tab-bar clicks
		// pass through so the user can keep navigating between tabs.
		if !m.dialogMgr.Closing() && m.dialogMgr.TopIsBackground() && !m.leanMode {
			if targetPane, dock, region := m.pointerTargetAt(msg.X, msg.Y); region == regionTabBar {
				adjustedMsg := msg
				adjustedMsg.X = msg.X - dock.tabOrigin()
				adjustedMsg.Y = msg.Y - dock.rows.tabsTop
				tb := m.paneTabBar(targetPane)
				if tb == nil {
					tb = m.tabBar
				}
				if cmd := tb.Update(adjustedMsg); cmd != nil {
					return m, cmd
				}
				return m, nil
			}
		}
		return m.forwardDialog(msg)
	}
	if m.reviewOwnsPointer(msg.X, msg.Y) {
		m.clearVisiblePointerHover()
		cmd := m.reviewHandleMouse(msg)
		return m, cmd
	}
	m.blurReviewForChat(msg)

	if msg.Button == tea.MouseLeft && !m.chatPage.IsSelecting() && m.composerResizeHit(msg.X, msg.Y) {
		m.clearVisiblePointerHover()
		m.isDragging, m.isHoveringHandle = true, true
		m.setComposerGripHover(true, m.composerGripHandleAt(msg.X, msg.Y))
		m.setComposerGripDragging(true)
		return m, nil
	}
	if m.beginPaneGesture(msg) {
		return m, nil
	}
	if !m.panesEnabled() && m.sidebarContinuationAt(msg.X, msg.Y) {
		return m.forwardChat(msg)
	}
	targetPane, dock, region := m.pointerTargetAt(msg.X, msg.Y)
	if region != regionContent && (m.panesEnabled() || !m.sidebarContinuationAt(msg.X, msg.Y)) {
		m.clearVisiblePointerHover()
	}
	if region != regionMessageBar {
		m.panelFocused = ""
		if m.focusedPanel == PanelStatus {
			m.focusedPanel = PanelEditor
		}
	}
	if m.messageBar != nil && region != regionMessageBar {
		m.messageBar.SetFocused(false)
		if m.focusedPanel == PanelMessageBar {
			m.focusedPanel = PanelEditor
		}
	}

	switch region {
	case regionMessageBar:
		if msg.Button == tea.MouseLeft {
			if id, ok := m.panelFrame().Hit(msg.X - messageBarOrigin(m.width)); ok {
				return m, m.openPanelElement(id)
			}
		}
		if msg.X < messageBarOrigin(m.width) || msg.X >= messageBarOrigin(m.width)+messageBarWidth(m.width) {
			return m, nil
		}
		adjusted := msg
		adjusted.X = msg.X - messageBarOrigin(m.width)
		adjusted.Y = msg.Y - (m.height - m.messageBarHeight())
		return m, m.messageBar.Update(adjusted)
	case regionContent:
		if m.panePresentationEnabled() {
			return m.forwardPanePointer(msg, msg.X, msg.Y, true)
		}
		return m.forwardChat(msg)

	case regionResizeHandle:
		if msg.Button == tea.MouseLeft {
			var switchCmd tea.Cmd
			if targetPane != "" && targetPane != m.paneFocus() {
				_, switchCmd = m.handleSwitchTab(targetPane)
			}
			if m.dockResizeHit(dock, msg.X, msg.Y) || m.composerResizeHit(msg.X, msg.Y) {
				m.isDragging = true
			}
			return m, switchCmd
		}
		return m, nil

	case regionTabBar:
		var switchCmd tea.Cmd
		if targetPane != "" && targetPane != m.paneFocus() {
			_, switchCmd = m.handleSwitchTab(targetPane)
		}
		tb := m.paneTabBar(targetPane)
		if tb == nil {
			tb = m.tabBar
		}
		// Adjust coordinates for tab bar (relative to its start, accounting for padding)
		adjustedMsg := msg
		adjustedMsg.X = msg.X - dock.tabOrigin()
		adjustedMsg.Y = msg.Y - dock.rows.tabsTop
		return m, tea.Batch(switchCmd, tb.Update(adjustedMsg))

	case regionContextUsage:
		if msg.Button == tea.MouseLeft && targetPane != "" && targetPane != m.paneFocus() {
			_, switchCmd := m.handleSwitchTab(targetPane)
			return m, switchCmd
		}
		return m, nil

	case regionContextBar:
		if msg.Button != tea.MouseLeft {
			return m, nil
		}
		var switchCmd tea.Cmd
		if targetPane != "" && targetPane != m.paneFocus() {
			_, switchCmd = m.handleSwitchTab(targetPane)
		}
		if preview, ok := m.editor.AttachmentAtPosition(msg.X-dock.column.X, msg.Y-dock.rows.bannerTop); ok {
			if preview.IsImage {
				supported := m.imageWriter != nil && m.imageWriter.Supported()
				previewDialog := dialog.NewImageAttachmentPreviewDialog(m.ar, preview.Title, preview.MIME, preview.ImageData, supported)
				previewDialog.Update(dialog.ImageCellSizeMsg(m.imageCellSize))
				model, cmd := m.forwardDialog(dialog.OpenDialogMsg{Model: previewDialog})
				return model, tea.Batch(switchCmd, cmd)
			}
			model, cmd := m.forwardDialog(dialog.OpenDialogMsg{Model: dialog.NewAttachmentPreviewDialog(m.ar, preview.Title, preview.Content)})
			return model, tea.Batch(switchCmd, cmd)
		}
		banner, ok := m.editor.(editor.BannerLayout)
		if !ok || !banner.ContextBarToggleAt(msg.X-dock.column.X, msg.Y-dock.rows.bannerTop) {
			return m, switchCmd
		}
		m.editor.SetContextBarFocused(true)
		m.editor.Blur()
		m.chatPage.BlurMessages()
		m.focusedPanel = PanelEditor
		m.editor.ToggleContextBar()
		cmd := m.resizeAll()
		return m, tea.Batch(switchCmd, cmd)

	case regionEditor:
		column := dock.column
		if msg.X < column.X || msg.X >= column.X+column.W {
			return m, nil
		}
		var switchCmd tea.Cmd
		if targetPane != "" && targetPane != m.paneFocus() {
			_, switchCmd = m.handleSwitchTab(targetPane)
		}
		m.editor.SetContextBarFocused(false)
		if ws := m.activeReview(); ws != nil && m.reviewModel() != nil && m.reviewCommentInput == nil {
			cmd := m.startReviewGeneralInput(ws.anchor)
			if input, ok := m.editor.(reviewCommentEditor); ok && input.CommentInputActive() {
				adjustedMsg := msg
				adjustedMsg.X = msg.X - dock.column.X - m.editorFrame().GetMarginLeft() - m.editorFrame().GetPaddingLeft()
				adjustedMsg.Y = msg.Y - dock.rows.editorTop - m.editorFrame().GetPaddingTop()
				return m, tea.Batch(switchCmd, cmd, m.updateEditorCmd(adjustedMsg))
			}
		}
		if m.focusedPanel != PanelEditor {
			m.focusedPanel = PanelEditor
			m.chatPage.BlurMessages()
		}
		// Adjust coordinates for editor padding
		adjustedMsg := msg
		adjustedMsg.X = msg.X - dock.column.X - m.editorFrame().GetMarginLeft() - m.editorFrame().GetPaddingLeft()
		adjustedMsg.Y = msg.Y - dock.rows.editorTop - m.editorFrame().GetPaddingTop()
		return m, tea.Batch(switchCmd, m.updateEditorCmd(adjustedMsg), m.editor.Focus())
	}

	return m, nil
}

// handleMouseMotion routes mouse motion events with adjusted coordinates.
func (m *appModel) handleMouseMotion(msg tea.MouseMotionMsg) (tea.Model, tea.Cmd) {
	if m.reviewModel() != nil && m.reviewModel().MouseSelecting() {
		return m, tea.Batch(m.clearVisiblePointerHover(), m.handleReviewCommentMouse(msg))
	}
	if input, ok := m.editor.(reviewCommentEditor); ok && input.CommentInputActive() {
		return m, tea.Batch(m.clearVisiblePointerHover(), m.updateEditorCmd(m.reviewCommentMouse(msg)))
	}
	gripHovered := m.composerResizeHit(msg.X, msg.Y)
	m.isHoveringHandle = gripHovered
	m.setComposerGripHover(gripHovered, gripHovered && m.composerGripHandleAt(msg.X, msg.Y))
	if hover, ok := m.editor.(editor.BannerHover); ok {
		if m.dialogMgr.Open() || m.isDragging || m.paneGesture != nil || m.chatPage.IsSelecting() {
			if hover.CancelBannerHover() {
				m.viewCacheValid = false
			}
		} else if targetPane, dock, region := m.pointerTargetAt(msg.X, msg.Y); region == regionContextBar && targetPane == m.paneFocus() {
			hover.HoverBanner(msg.X-dock.column.X, msg.Y-dock.rows.bannerTop)
		} else {
			hover.HoverBanner(-1, -1)
		}
	}
	if cmd, captured := m.routeMessagesScrollbar(msg, false); captured {
		return m, tea.Batch(m.clearVisiblePointerHover(), cmd)
	}
	if chat.SidebarPointerCaptured(m.chatPage) {
		return m.forwardChat(msg)
	}
	if m.paneGesture != nil {
		m.clearVisiblePointerHover()
		cmd := m.movePaneGesture(msg)
		return m, cmd
	}
	if m.dialogMgr.Open() {
		m.clearVisiblePointerHover()
		var hoverCmd tea.Cmd
		if !m.leanMode && !m.dialogMgr.Closing() && m.dialogMgr.TopIsBackground() {
			if len(m.paneDocks) > 0 && m.panesEnabled() {
				var hoverCmds []tea.Cmd
				for _, id := range m.paneLayout().Sessions() {
					d, ok := m.paneDocks[id]
					tb := m.paneTabBar(id)
					if !ok || tb == nil {
						continue
					}
					y := -1
					if msg.X >= d.column.X && msg.X < d.column.X+d.column.W && msg.Y >= d.rows.tabsTop && msg.Y < d.rows.editorTop {
						y = msg.Y - d.rows.tabsTop
					}
					hoverCmds = append(hoverCmds, tb.UpdateHover(msg.X-d.tabOrigin(), y))
				}
				hoverCmd = tea.Batch(hoverCmds...)
			} else {
				y := -1
				if m.hitTestRegion(msg.Y) == regionTabBar {
					y = msg.Y - m.composerLayout().tabsTop
				}
				hoverCmd = m.tabBar.UpdateHover(msg.X-m.tabOrigin(), y)
			}
		}
		dialogCmd := m.updateDialogCmd(msg)
		return m, tea.Batch(hoverCmd, dialogCmd)
	}
	if m.reviewOwnsPointer(msg.X, msg.Y) {
		m.clearVisiblePointerHover()
		cmd := m.reviewHandleMouse(msg)
		return m, cmd
	}
	m.blurReviewForChat(msg)
	var cmds []tea.Cmd
	batchWith := func(cmd tea.Cmd) tea.Cmd {
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
		return tea.Batch(cmds...)
	}

	if !m.leanMode {
		if _, _, hit := m.notification.BodyHit(msg.X, msg.Y); hit {
			m.clearVisiblePointerHover()
			updated, cmd := m.notification.HandleMouseMotion(msg.X, msg.Y)
			m.notification = updated
			if cmd != nil {
				cmds = append(cmds, cmd)
			}
			return m, tea.Batch(cmds...)
		}
		updated, cmd := m.notification.HandleMouseMotion(msg.X, msg.Y)
		m.notification = updated
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
	}

	if m.messageBar != nil && !m.dialogMgr.Open() {
		adjusted := msg
		adjusted.X = msg.X - messageBarOrigin(m.width)
		adjusted.Y = -1
		if m.hitTestRegion(msg.Y) == regionMessageBar {
			adjusted.Y = 0
		}
		cmds = append(cmds, m.messageBar.Update(adjusted))
		if m.messageBar.TakeVisualDirty() {
			m.viewCacheValid = false
		}
	}

	if m.isDragging {
		cmd := m.handleEditorResize(msg.Y)
		return m, batchWith(tea.Batch(m.clearVisiblePointerHover(), cmd))
	}

	if !m.leanMode {
		if len(m.paneDocks) > 0 && m.panesEnabled() {
			for _, id := range m.paneLayout().Sessions() {
				d, ok := m.paneDocks[id]
				tb := m.paneTabBar(id)
				if !ok || tb == nil {
					continue
				}
				captured := tb.HasPointerCapture()
				if !m.dialogMgr.Open() || (!m.dialogMgr.Closing() && m.dialogMgr.TopIsBackground()) || captured {
					adjustedMsg := msg
					adjustedMsg.X = msg.X - d.tabOrigin()
					adjustedMsg.Y = -1
					if msg.X >= d.column.X && msg.X < d.column.X+d.column.W && msg.Y >= d.rows.tabsTop && msg.Y < d.rows.editorTop &&
						(!m.dialogMgr.Open() || (!m.dialogMgr.Closing() && m.dialogMgr.TopIsBackground())) {
						adjustedMsg.Y = msg.Y - d.rows.tabsTop
					}
					cmds = append(cmds, tb.Update(adjustedMsg))
					if captured {
						return m, tea.Batch(append(cmds, m.clearVisiblePointerHover())...)
					}
				}
			}
		} else if !m.dialogMgr.Open() || (!m.dialogMgr.Closing() && m.dialogMgr.TopIsBackground()) || m.tabBar.HasPointerCapture() {
			captured := m.tabBar.HasPointerCapture()
			adjustedMsg := msg
			adjustedMsg.X = msg.X - m.tabOrigin()
			adjustedMsg.Y = -1
			if m.hitTestRegion(msg.Y) == regionTabBar && (!m.dialogMgr.Open() || (!m.dialogMgr.Closing() && m.dialogMgr.TopIsBackground())) {
				adjustedMsg.Y = msg.Y - m.composerLayout().tabsTop
			}
			cmds = append(cmds, m.tabBar.Update(adjustedMsg))
			if captured {
				return m, tea.Batch(append(cmds, m.clearVisiblePointerHover())...)
			}
		}
	}

	if m.dialogMgr.Open() {
		model, cmd := m.forwardDialog(msg)
		return model, batchWith(cmd)
	}

	// A text-selection drag must keep receiving motion wherever the cursor
	// goes (editor, tab bar, context strip), otherwise the selection freezes
	// and the release-copy pair is lost.
	if m.chatPage.IsSelecting() {
		m.clearVisiblePointerHover()
		model, cmd := m.forwardChat(msg)
		return model, batchWith(cmd)
	}

	// Update hover state for resize handle
	_, _, region := m.pointerTargetAt(msg.X, msg.Y)
	handleHovered := m.composerResizeHit(msg.X, msg.Y)
	m.isHoveringHandle = handleHovered
	m.setComposerGripHover(handleHovered, handleHovered && m.composerGripHandleAt(msg.X, msg.Y))
	if !m.panesEnabled() && m.sidebarContinuationAt(msg.X, msg.Y) {
		m.clearVisiblePointerHoverExcept(m.paneFocus())
		model, cmd := m.forwardChat(msg)
		return model, batchWith(cmd)
	}
	if region != regionContent {
		// The chat page sees no motion outside the content region, so end its
		// sidebar edge hover here rather than leaving the grip lit.
		chat.ClearSidebarEdgeHover(m.chatPage)
		if m.panePresentationEnabled() {
			for _, id := range m.panes.Sessions() {
				if id != m.paneFocus() && m.paneVisible(id) {
					chat.ClearSidebarEdgeHover(m.chatPages[id])
				}
			}
		}
		m.clearVisiblePointerHover()
	}
	switch region {
	case regionContent:
		if m.panePresentationEnabled() {
			model, cmd := m.forwardPanePointer(msg, msg.X, msg.Y, false)
			return model, batchWith(cmd)
		}
		model, cmd := m.forwardChat(msg)
		return model, batchWith(cmd)
	case regionEditor:
		// bubbles/textarea has no motion behavior; clicks, releases, wheel and
		// keyboard input still take their normal routed paths.
		return m, tea.Batch(cmds...)
	}

	return m, tea.Batch(cmds...)
}

func (m *appModel) clearVisiblePointerHover() tea.Cmd {
	var cmds []tea.Cmd
	add := func(page chat.Page) {
		if page != nil {
			cmds = append(cmds, chat.ClearSidebarHover(page))
		}
	}
	add(m.chatPage)
	if m.panePresentationEnabled() {
		for _, id := range m.panes.Sessions() {
			if id != m.paneFocus() && m.paneVisible(id) {
				add(m.chatPages[id])
			}
		}
	}
	return tea.Batch(cmds...)
}

func (m *appModel) clearVisiblePointerHoverExcept(except string) tea.Cmd {
	var cmds []tea.Cmd
	if m.paneFocus() != except {
		cmds = append(cmds, chat.ClearSidebarHover(m.chatPage))
	}
	if m.panePresentationEnabled() {
		for _, id := range m.panes.Sessions() {
			if id != except && id != m.paneFocus() && m.paneVisible(id) {
				cmds = append(cmds, chat.ClearSidebarHover(m.chatPages[id]))
			}
		}
	}
	return tea.Batch(cmds...)
}

// handleMouseRelease routes mouse release events with adjusted coordinates.
func (m *appModel) handleMouseRelease(msg tea.MouseReleaseMsg) (tea.Model, tea.Cmd) {
	if m.reviewModel() != nil && m.reviewModel().MouseSelecting() {
		m.clearVisiblePointerHover()
		return m, m.handleReviewCommentMouse(msg)
	}
	if input, ok := m.editor.(reviewCommentEditor); ok && input.CommentInputActive() {
		return m, tea.Batch(m.clearVisiblePointerHover(), m.updateEditorCmd(m.reviewCommentMouse(msg)))
	}
	if cmd, captured := m.routeMessagesScrollbar(msg, true); captured {
		return m, cmd
	}
	if chat.SidebarPointerCaptured(m.chatPage) {
		return m.forwardChat(msg)
	}
	if m.paneGesture != nil {
		cmd := m.releasePaneGesture(msg)
		return m, cmd
	}
	if m.isDragging {
		m.isDragging = false
		m.setComposerGripDragging(false)
		m.isHoveringHandle = m.composerResizeHit(msg.X, msg.Y)
		m.setComposerGripHover(m.isHoveringHandle, m.isHoveringHandle && m.composerGripHandleAt(msg.X, msg.Y))
		return m, nil
	}

	// Forward release to tab bar when a tab drag is active.
	if len(m.paneDocks) > 0 && m.panesEnabled() {
		for _, id := range m.paneLayout().Sessions() {
			tb := m.paneTabBar(id)
			if tb == nil || !tb.HasPointerCapture() {
				continue
			}
			d := m.paneDockFor(id)
			adjustedMsg := msg
			adjustedMsg.X = msg.X - d.tabOrigin()
			adjustedMsg.Y = msg.Y - d.rows.tabsTop
			if m.dialogMgr.Open() && (!m.dialogMgr.TopIsBackground() || m.dialogMgr.Closing()) {
				adjustedMsg.Y = -1
			}
			if cmd := tb.Update(adjustedMsg); cmd != nil {
				return m, cmd
			}
			return m, nil
		}
	} else if m.tabBar.HasPointerCapture() {
		adjustedMsg := msg
		adjustedMsg.X = msg.X - m.tabOrigin()
		adjustedMsg.Y = msg.Y - m.composerLayout().tabsTop
		if m.dialogMgr.Open() && (!m.dialogMgr.TopIsBackground() || m.dialogMgr.Closing()) {
			adjustedMsg.Y = -1
		}
		if cmd := m.tabBar.Update(adjustedMsg); cmd != nil {
			return m, cmd
		}
		return m, nil
	}

	if m.dialogMgr.Open() {
		return m.forwardDialog(msg)
	}
	if m.reviewOwnsPointer(msg.X, msg.Y) {
		cmd := m.reviewHandleMouse(msg)
		return m, cmd
	}
	m.blurReviewForChat(msg)

	// Finish a text-selection drag in the chat no matter where the button
	// was released; this is what triggers the selection copy.
	if m.chatPage.IsSelecting() {
		return m.forwardChat(msg)
	}

	if !m.panesEnabled() && m.sidebarContinuationAt(msg.X, msg.Y) {
		return m.forwardChat(msg)
	}
	targetPane, dock, region := m.pointerTargetAt(msg.X, msg.Y)
	switch region {
	case regionContent:
		if m.panePresentationEnabled() {
			return m.forwardPanePointer(msg, msg.X, msg.Y, false)
		}
		return m.forwardChat(msg)
	case regionEditor:
		adjustedMsg := msg
		adjustedMsg.X = msg.X - dock.column.X - m.editorFrame().GetMarginLeft() - m.editorFrame().GetPaddingLeft()
		adjustedMsg.Y = msg.Y - dock.rows.editorTop - m.editorFrame().GetPaddingTop()
		if targetPane != "" && targetPane != m.paneFocus() {
			if ed, ok := m.editors[targetPane]; ok && ed != nil {
				updated, cmd := ed.Update(adjustedMsg)
				m.editors[targetPane] = updated.(editor.Editor)
				return m, m.routePaneCmd(targetPane, cmd)
			}
		}
		return m.forwardEditor(adjustedMsg)
	}

	return m, nil
}

// handleWheelCoalesced routes coalesced wheel events with adjusted coordinates.
func (m *appModel) handleWheelCoalesced(msg messages.WheelCoalescedMsg) (tea.Model, tea.Cmd) {
	if msg.Delta == 0 {
		return m, nil
	}
	if m.dialogMgr.Open() {
		return m, tea.Batch(m.clearVisiblePointerHover(), m.updateDialogCmd(msg))
	}
	if model := m.reviewModel(); model != nil {
		if bounds, ok := m.chatPage.(interface{ ContentOverlayBounds() (int, int, int, int) }); ok {
			if overlay, ok := m.chatPage.(interface{ ContentOverlayActive() bool }); ok && overlay.ContentOverlayActive() {
				ox, oy, width, height := bounds.ContentOverlayBounds()
				if msg.X >= ox && msg.X < ox+width && msg.Y >= oy && msg.Y < oy+height {
					m.reviewHandleWheelDelta(msg.X, msg.Y, msg.Delta)
					return m, nil
				}
			}
		}
	}
	if m.reviewOwnsPointer(msg.X, msg.Y) {
		m.clearVisiblePointerHover()
		if model := m.reviewModel(); model != nil {
			button := tea.MouseWheelDown
			if msg.Delta < 0 {
				button = tea.MouseWheelUp
			}
			return m, m.reviewHandleMouse(tea.MouseWheelMsg{X: msg.X, Y: msg.Y, Button: button})
		}
	}

	if !m.panesEnabled() && m.sidebarContinuationAt(msg.X, msg.Y) {
		return m.forwardChat(msg)
	}
	targetPane, dock, region := m.pointerTargetAt(msg.X, msg.Y)
	switch region {
	case regionTabBar:
		if msg.X < dock.tabOrigin() || msg.X >= dock.tabOrigin()+dock.tabWidth() {
			return m, nil
		}
		tb := m.paneTabBar(targetPane)
		if tb == nil {
			tb = m.tabBar
		}
		return m, tb.Update(messages.WheelCoalescedMsg{Delta: msg.Delta, X: msg.X - dock.tabOrigin(), Y: msg.Y - dock.rows.tabsTop})
	case regionContent:
		if m.panePresentationEnabled() {
			return m.forwardPanePointer(msg, msg.X, msg.Y, false)
		}
		return m.forwardChat(msg)
	case regionEditor:
		column := dock.column
		if msg.X >= column.X && msg.X < column.X+column.W {
			if targetPane != "" && targetPane != m.paneFocus() {
				if ed, ok := m.editors[targetPane]; ok && ed != nil {
					ed.ScrollByWheel(msg.Delta)
				}
			} else {
				m.editor.ScrollByWheel(msg.Delta)
			}
		}
		return m, nil
	}

	return m, nil
}

// layoutRegion represents a vertical region in the TUI layout.
type layoutRegion int

const (
	regionContent layoutRegion = iota
	regionResizeHandle
	regionTabBar
	regionEditor
	regionContextBar
	regionContextUsage
	regionMessageBar
	regionOutside
)

// hitTestRegion determines which layout region a Y coordinate falls in.
func (m *appModel) hitTestRegion(y int) layoutRegion {
	if y >= m.height || y < 0 || m.err != nil || !m.ready {
		return regionOutside
	}
	if m.messageBarHeight() > 0 && y >= m.height-m.messageBarHeight() {
		return regionMessageBar
	}
	g := m.composerLayout()
	switch {
	case y < g.bannerTop:
		return regionContent
	case y < g.separatorTop:
		return regionContextBar
	case y < g.tabsTop:
		return regionResizeHandle
	case y < g.editorTop:
		return regionTabBar
	case y < g.editorBottom:
		return regionEditor
	case y < g.contextBottom:
		return regionContextUsage
	default:
		return regionOutside
	}
}

// hitTestLeanRegion is the pure layout calculation used in lean mode where
// the screen is split between content and editor only.
func hitTestLeanRegion(y, contentHeight int) layoutRegion {
	if y < contentHeight {
		return regionContent
	}
	return regionEditor
}

// hitTestFullRegion is the pure layout calculation used in full mode where the
// screen is content | resize separator | tab bar | editor | context strip.
// It is exported as a free function (rather than a method) so that it can be
// unit-tested without constructing a full appModel.
func hitTestFullRegion(y, contentHeight, tabBarHeight, editorHeight int) layoutRegion {
	tabBarTop := contentHeight + 1
	editorTop := tabBarTop + tabBarHeight

	switch {
	case y < contentHeight:
		return regionContent
	case y < tabBarTop:
		return regionResizeHandle
	case y < editorTop:
		return regionTabBar
	default:
		if y < editorTop+editorHeight {
			return regionEditor
		}
		if y < editorTop+editorHeight+contextbar.Height {
			return regionContextUsage
		}
		return regionOutside
	}
}

func (m *appModel) editorFrame() lipgloss.Style {
	if viewport, ok := m.editor.(editor.ViewportLayout); ok {
		return viewport.Frame()
	}
	return styles.EditorStyle
}

// handleEditorResize adjusts editor height based on drag position.
func (m *appModel) applyEditorResize(y int) bool {
	if m.panesEnabled() {
		if dock, ok := m.focusedPaneDock(); ok {
			focus := m.paneFocus()
			sepH := dock.rows.tabsTop - dock.rows.separatorTop
			tabsH := dock.rows.editorTop - dock.rows.tabsTop
			ctxH := dock.rows.contextBottom - dock.rows.editorBottom
			paneH := dock.rows.contextBottom
			if leaf, ok := m.paneGeometry.Panes[focus]; ok && leaf.H > 0 {
				paneH = leaf.H
			}
			maxTextH := m.paneMaxTextHeight(paneH, sepH+tabsH+ctxH)
			textHeight := max(1, min(dock.rows.contextBottom-y-sepH-tabsH-m.editorFrame().GetVerticalFrameSize()-ctxH, maxTextH))
			if m.paneManualEditorHeights == nil {
				m.paneManualEditorHeights = make(map[string]int)
			}
			if m.paneManualEditorHeights[focus] == textHeight {
				return false
			}
			m.paneManualEditorHeights[focus] = textHeight
			m.editorShrinkDelayed = false
			m.editorHeightMotion.Cancel()
			m.editorHeight, m.editorHeightTarget = textHeight, textHeight
			m.viewCacheValid = false
			return true
		}
	}
	// Attachments are above y, the separator row. Only subtract the rows
	// below the handle; pickup at its current position must not resize.
	textHeight := max(1, min(m.height-y-m.separatorHeight-m.tabsHeight-m.editorFrame().GetVerticalFrameSize()-m.contextHeight-m.messageBarHeight(), m.composerMaxTextHeight()))
	if textHeight == m.editorHeight {
		return false
	}
	m.editorShrinkDelayed = false
	m.editorHeightMotion.Cancel()
	m.editorHeight, m.editorHeightTarget = textHeight, textHeight
	m.editorLines, m.manualEditorHeight = textHeight+1, textHeight
	m.viewCacheValid = false
	return true
}

func (m *appModel) handleEditorResize(y int) tea.Cmd {
	if !m.applyEditorResize(y) {
		return nil
	}
	return m.resizeAll()
}

// renderResizeHandle restores the original separator and centered grip, without
// the former Working/Esc/spinner suffix. Activity remains in tabs and notices.
func (m *appModel) renderResizeHandle(width int) string {
	innerWidth := width - appPaddingHorizontal
	if innerWidth <= 0 {
		return ""
	}
	return lipgloss.NewStyle().Padding(0, styles.AppPadding).Render(grip.Horizontal(innerWidth, m.composerGrip.HandleHighlight(), m.composerGrip.Dragging(), m.composerGrip.Visibility()))
}

// lineWithSuffix appends a status suffix to the centered handle line,
// truncating so the total never exceeds width. lipgloss ignores non-positive
// MaxWidth values, so a suffix wider than the line must be truncated itself
// or the row would overflow on narrow terminals.
func lineWithSuffix(line, suffix string, width int) string {
	suffixWidth := lipgloss.Width(suffix)
	if suffixWidth >= width {
		return lipgloss.NewStyle().MaxWidth(width).Render(suffix)
	}
	return lipgloss.NewStyle().MaxWidth(width-suffixWidth).Render(line) + suffix
}

// SettledPresentation observes the currently rendered presentation only. Call
// on the event loop after Update/View. It does not promise absence of future
// deadlines, queued runtime events, or work in hidden sessions. Notice entry
// acquires its animation lease synchronously in SetNotice, before its first
// tick command is returned, so queued entry commands cannot appear settled.
func (m *appModel) SettledPresentation() bool {
	if !m.ready || m.paneHidden || m.paneGesture != nil || m.paneHydration != nil || m.paneSource != nil ||
		m.isDragging || m.editorHeightMotion.Running() || m.dialogMgr.Closing() || m.ar.ActiveCount() != 0 {
		return false
	}
	if m.messageBar != nil && !m.messageBar.SettledPresentation() {
		return false
	}
	for id, page := range m.chatPages {
		if m.paneVisible(id) && page.IsWorking() {
			return false
		}
	}
	return m.chatPage != nil && !m.chatPage.IsWorking()
}

// View renders the model.
func (m *appModel) View() tea.View {
	if m.viewCacheValid && m.viewThemeGeneration == styles.ThemeGeneration() &&
		m.viewAgentColorGeneration == styles.AgentColorGeneration() &&
		m.viewTabGeneration == tabVisualGeneration(m.tabBar) &&
		m.viewChatGeneration == chatVisualGeneration(m.chatPage) &&
		m.viewSidebarGeneration == sidebarVisualGeneration(m.chatPage) && m.visiblePaneCacheValid() && m.paneStatusesMatch(m.viewPaneStatuses) {
		m.viewCache.Cursor = m.nativeInputCursor()
		return m.viewCache
	}
	if m.paneHidden && m.viewCacheInitialized && m.err == nil {
		// Keep completion signals live without composing the hidden transcript.
		view := m.viewCache
		view.WindowTitle = m.windowTitle()
		view.ProgressBar = nil
		view.Cursor = nil
		if m.chatPage.IsWorking() {
			view.ProgressBar = tea.NewProgressBar(tea.ProgressBarIndeterminate, 0)
		}
		return view
	}
	statuses := m.visiblePaneStatuses()
	m.composingPaneStatuses = statuses
	view := m.composeView()
	view.Cursor = m.nativeInputCursor()
	m.composingPaneStatuses = nil
	m.viewThemeGeneration = styles.ThemeGeneration()
	m.viewAgentColorGeneration = styles.AgentColorGeneration()
	m.viewTabGeneration = tabVisualGeneration(m.tabBar)
	m.viewChatGeneration = chatVisualGeneration(m.chatPage)
	m.viewSidebarGeneration = sidebarVisualGeneration(m.chatPage)
	m.cachePaneGenerations()
	m.viewPaneStatuses = statuses
	m.viewCache = view
	m.viewCacheValid = true
	m.viewCacheInitialized = true
	if !m.firstFrameStart.IsZero() && m.width > 0 && m.height > 0 && !chat.Loading(m.chatPage) {
		slog.DebugContext(m.ctx(), "Session presentation timing", "phase", "first_frame", "elapsed", time.Since(m.firstFrameStart))
		m.firstFrameStart = time.Time{}
	}
	return view
}

func (m *appModel) composeView() tea.View {
	windowTitle := m.windowTitle()
	if m.opening != nil {
		windowTitle = "Opening " + m.opening.title
	}

	if m.err != nil {
		return m.canvasView(paneClipped(styles.ErrorStyle.Render(m.err.Error()), m.wWidth, m.wHeight), windowTitle, false, m.leanMode)
	}

	if !m.ready {
		return m.canvasView(
			styles.CenterStyle.
				Width(m.wWidth).
				Height(m.wHeight).
				Render(styles.MutedStyle.Render("Loading…")),
			windowTitle,
			false,
			m.leanMode,
		)
	}

	// Content area (messages + sidebar) -- swaps per tab
	var contentView string
	switch {
	case m.reviewSurface() != nil:
		contentView = m.reviewContentView()
	case m.opening != nil:
		contentView = m.openingContent()
	case m.panePresentationEnabled():
		contentView = m.composePanes()
	default:
		contentView = m.chatPage.View()
	}
	// Pane presentation already offsets its rows by the main inset; wrapping
	// the chat-in opening again would shift the transcript by one row.
	paneOwnsInset := m.opening != nil && m.opening.phase == openingChatIn && m.panePresentationEnabled()
	if m.mainContentInset() > 0 && (m.reviewSurface() != nil || (m.opening != nil && !paneOwnsInset) || !m.panePresentationEnabled()) {
		contentView = mainContentWithInset(contentView, m.width, m.mainContentHeight(), m.mainContentInset())
	}

	// Lean mode: editor appears right after the last message, with empty
	// space pushed to the top via bottom-alignment.
	if m.leanMode {
		var viewParts []string
		if m.contentHeight > 0 {
			viewParts = append(viewParts, paneClipped(lipgloss.PlaceVertical(m.contentHeight, lipgloss.Bottom, contentView), m.width, m.contentHeight))
		}
		if banner := m.editor.BannerView(m.width); banner != "" {
			viewParts = append(viewParts, banner)
		}
		viewParts = append(viewParts, m.composerView())
		if m.messageBarHeight() > 0 {
			viewParts = append(viewParts, m.renderMessageBar())
		}
		inner := lipgloss.JoinVertical(lipgloss.Top, viewParts...)
		baseView := lipgloss.PlaceVertical(m.height, lipgloss.Bottom, inner)
		layers := []*lipgloss.Layer{lipgloss.NewLayer(baseView)}
		if m.dialogMgr.Open() {
			for _, layer := range m.dialogMgr.GetLayerInfos() {
				layers = append(layers, lipgloss.NewLayer(layer.Content).X(layer.X).Y(layer.Y))
			}
		}
		if m.notification.Open() {
			layers = append(layers, m.notification.GetLayers()...)
		}
		if m.completions.Open() && !m.dialogMgr.Open() && m.opening == nil {
			layers = append(layers, m.completionLayers()...)
		}
		return m.canvasView(paneClipped(composeRootLayers(layers, m.width, m.height), m.width, m.height), windowTitle, m.chatPage.IsWorking(), true)
	}

	tiledPanes := m.tiledPanesActive()

	// Combine: content | attachments | resize separator | tab bar | editor | context strip
	var viewParts []string
	if m.contentHeight > 0 {
		viewParts = append(viewParts, contentView)
	}
	if !tiledPanes {
		// Tab bar (above editor)
		tabBarView := m.tabBar.View()

		// Editor (fixed position, per-session state)
		editorView := m.composerView()

		dock := m.composerDock()
		if dock.height() > 0 {
			block := m.composerDockView(tabBarView, editorView)
			viewParts = append(viewParts, positionedClipped(block, m.width, dock.column.X, dock.column.W, dock.height()))
		}
	}
	if m.messageBarHeight() > 0 {
		viewParts = append(viewParts, m.renderMessageBar())
	}
	baseView := lipgloss.JoinVertical(lipgloss.Top, viewParts...)
	if !tiledPanes {
		baseView = m.extendAlignedSidebar(baseView)
	}

	// Handle overlays
	hasOverlays := m.dialogMgr.Open() || m.notification.Open() || m.completions.Open() || m.tour.Active() || m.hasTabOverlay() || m.paneGesture != nil || m.paneHydration != nil || m.paneSource != nil

	if hasOverlays {
		baseLayer := lipgloss.NewLayer(baseView)
		var allLayers []*lipgloss.Layer
		allLayers = append(allLayers, baseLayer)

		// The tour card sits above the base UI but below dialogs, so the
		// step it teaches (palette, tool approval…) is never hidden by it.
		if tourLayer := m.tour.Layer(); tourLayer != nil {
			allLayers = append(allLayers, tourLayer)
		}

		if (m.paneHydration != nil || m.paneSource != nil) && !m.dialogMgr.Open() {
			allLayers = append(allLayers, lipgloss.NewLayer(paneClipped("Loading session for pane… (Esc cancels)", m.width, 1)).Y(max(0, m.contentHeight-1)))
		}
		if preview := m.paneGestureLayer(); preview != nil {
			allLayers = append(allLayers, preview)
		}
		if ghost := m.paneGhostLayer(); ghost != nil {
			allLayers = append(allLayers, ghost)
		}
		if !m.dialogMgr.Open() {
			allLayers = m.appendTabOverlays(allLayers)
		}
		if m.dialogMgr.Open() {
			for _, layer := range m.dialogMgr.GetLayerInfos() {
				allLayers = append(allLayers, lipgloss.NewLayer(layer.Content).X(layer.X).Y(layer.Y))
			}
		}

		if m.notification.Open() {
			allLayers = append(allLayers, m.notification.GetLayers()...)
		}

		if m.completions.Open() && !m.dialogMgr.Open() && m.opening == nil {
			allLayers = append(allLayers, m.completionLayers()...)
		}

		return m.fullscreenView(composeRootLayers(allLayers, m.width, m.height), windowTitle)
	}

	return m.fullscreenView(baseView, windowTitle)
}

func (m *appModel) sidebarContinuationHeight() int {
	if !m.layoutSettings.AlignInputWithMessages || m.leanMode || m.contentHeight <= 0 {
		return 0
	}
	return max(0, m.sidebarContinuationEndY()-m.mainContentInset())
}

func (m *appModel) sidebarContinuationEndY() int {
	return max(m.contentHeight, m.footerTop())
}

func (m *appModel) sidebarContinuationGeometry() (sidebarRect, handle chat.PresentationRect, ok bool) {
	if !m.layoutSettings.AlignInputWithMessages || m.leanMode || m.contentHeight <= 0 || m.tiledPanesActive() {
		return chat.PresentationRect{}, chat.PresentationRect{}, false
	}
	if m.panePresentationEnabled() {
		return m.paneShell.Sidebar, m.paneShell.SidebarHandle, m.paneShell.SidebarHandle.Height > 1
	}
	page, ok := m.chatPage.(chat.SplitPresentation)
	if !ok {
		return chat.PresentationRect{}, chat.PresentationRect{}, false
	}
	pageWidth := m.width
	if m.reviewDocked() {
		pageWidth = m.reviewDockChatWidth()
	}
	shell := page.MeasureSplitShell(pageWidth, m.mainContentHeight())
	if shell.SidebarHandle.Height <= 1 {
		return chat.PresentationRect{}, chat.PresentationRect{}, false
	}
	endY := m.sidebarContinuationEndY()
	inset := m.mainContentInset()
	shell.Sidebar.Y += inset
	shell.Sidebar.Height = max(shell.Sidebar.Height, endY-shell.Sidebar.Y)
	shell.SidebarHandle.Y += inset
	shell.SidebarHandle.Height = max(shell.SidebarHandle.Height, endY-shell.SidebarHandle.Y)
	return shell.Sidebar, shell.SidebarHandle, true
}

func (m *appModel) sidebarContinuationAt(x, y int) bool {
	sidebarRect, handle, ok := m.sidebarContinuationGeometry()
	if !ok || y < m.contentHeight || y >= m.sidebarContinuationEndY() {
		return false
	}
	return inPane(paneRect(sidebarRect), x, y) || inPane(paneRect(handle), x, y)
}

// Measure in local leaf coordinates so a short bottom pane cannot cover its neighbor.
func (m *appModel) resizeCompletions() tea.Cmd {
	top, height := 0, m.height
	if m.tiledPanesActive() {
		r := m.paneGeometry.Panes[m.paneFocus()]
		top, height = r.Y, r.H
	}
	d := m.composerDock()
	m.completions.SetEditorBottom(max(0, top+height-d.rows.bannerTop))
	return m.updateCompletionsCmd(tea.WindowSizeMsg{Width: max(1, d.column.W), Height: height})
}

func (m *appModel) completionLayers() []*lipgloss.Layer {
	layers := m.completions.GetLayers()
	column := m.composerColumn()
	y := 0
	if m.tiledPanesActive() {
		y = m.paneGeometry.Panes[m.paneFocus()].Y
	}
	for _, layer := range layers {
		layer.X(column.X + layer.GetX()).Y(y + layer.GetY())
	}
	return layers
}

// mainContentWithInset reserves one app-level row without adding nested
// per-pane spacers. The body remains exactly the requested usable height.
func mainContentWithInset(content string, width, bodyHeight, inset int) string {
	if inset <= 0 {
		return paneClipped(content, width, bodyHeight)
	}
	rows := make([]string, 0, inset+max(0, bodyHeight))
	for range inset {
		rows = append(rows, strings.Repeat(" ", max(0, width)))
	}
	if bodyHeight > 0 {
		rows = append(rows, strings.Split(paneClipped(content, width, bodyHeight), "\n")...)
	}
	return strings.Join(rows, "\n")
}

// positionedClipped returns a full-width row block with content confined to
// the composer/messages column while leaving the surrounding cells blank.
func positionedClipped(content string, totalWidth, x, width, height int) string {
	if totalWidth <= 0 || width <= 0 || height <= 0 {
		return ""
	}
	lines := strings.Split(content, "\n")
	rows := make([]string, height)
	for i := range rows {
		row := ""
		if i < len(lines) {
			row = paneClipped(lines[i], width, 1)
		}
		rows[i] = strings.Repeat(" ", max(0, x)) + row + strings.Repeat(" ", max(0, totalWidth-x-width))
	}
	return strings.Join(rows, "\n")
}

func (m *appModel) fullscreenView(content, windowTitle string) tea.View {
	if m.imageWriter != nil {
		content = m.imageWriter.SetContent(content)
	}
	return m.canvasView(paneClipped(content, m.width, m.height), windowTitle, m.chatPage.IsWorking(), m.leanMode)
}

// windowTitle returns the terminal window title for the current model state.
// When the agent is working, a rotating spinner character is prepended so that
// terminal multiplexers (tmux) can detect activity in the pane.
func (m *appModel) windowTitle() string {
	return formatWindowTitle(m.ar.Now(), m.appName, m.sessionState.SessionTitle(), m.chatPage.IsWorking())
}

// formatWindowTitle assembles the terminal window title string from the
// individual inputs that contribute to it. Pure function — extracted from the
// windowTitle method so that it can be unit-tested without constructing a
// full appModel.
func formatWindowTitle(elapsed time.Duration, appName, sessionTitle string, working bool) string {
	title := appName
	if sessionTitle != "" {
		title = sessionTitle + " - " + appName
	}
	if working {
		title = animation.Chat.FrameAt(elapsed) + " " + title
	}
	return title
}

// defaultExitFunc is the process-exit function used by the shutdown safety
// net when the graceful exit times out. It is a package var (not a const)
// only so the os.Exit indirection is testable at the package level; per-model
// overrides go through appModel.exitFunc.
var defaultExitFunc = os.Exit

const defaultShutdownTimeout = 5 * time.Second

// exitFn returns the exit function for this model, falling back to the
// package default when unset.
func (m *appModel) exitFn() func(int) {
	if m.exitFunc != nil {
		return m.exitFunc
	}
	return defaultExitFunc
}

// shutdownTimeoutOrDefault returns the shutdown grace period for this model,
// falling back to the package default when unset.
func (m *appModel) shutdownTimeoutOrDefault() time.Duration {
	if m.shutdownTimeout > 0 {
		return m.shutdownTimeout
	}
	return defaultShutdownTimeout
}

// cleanupManagedResources shuts down resources owned by the top-level TUI
// lifecycle. It is safe to call from both the Bubble Tea event loop (normal
// exit) and the context watcher (external cancellation).
func (m *appModel) cleanupManagedResources() {
	m.cleanupOnce.Do(func() {
		m.gitReviewScopes.closeAll()
		if m.cancelSpawns != nil {
			m.cancelSpawns()
		}
		if m.cancelThemes != nil {
			m.cancelThemes()
		}
		m.themeMu.Lock()
		if m.themeRunDone != nil {
			<-m.themeRunDone
		}
		m.themeMu.Unlock()
		if m.tuiStore != nil {
			_ = m.tuiStore.Close()
		}
		if m.supervisor != nil {
			m.supervisor.Shutdown()
		}
		if m.runCleanup != nil {
			m.runCleanup()
		}
	})
}

// Shutdown releases the resources the TUI owns (theme watcher, tab-state
// store, session supervisor, and each chat page's context-bound watchers such
// as the sidebar's git-branch watcher) and returns once they are closed. It is
// for callers that stop the program without going through the exit dialogs —
// notably the tuitest harness, which must have tui_state.db closed before
// t.TempDir removes it (Windows cannot delete an open file). The context
// watcher started by contextShutdownCmd performs the same once-guarded
// cleanup, so calling both is safe: whichever runs second either finds the
// work done or blocks until it is.
func (m *appModel) Shutdown() {
	m.rollbackSettings()
	m.notification.Cleanup()
	m.panelAnimation.Stop()
	// Chat pages cancel their own context on cleanup, which stops the sidebar's
	// git-branch watcher. Without this, every harness-stopped TUI keeps an
	// inotify instance and goroutine alive for the rest of the process.
	for _, page := range m.chatPages {
		chat.Cleanup(page)
	}
	for _, ed := range m.editors {
		ed.Cleanup()
	}
	m.cleanupManagedResources()
}

// cleanupAll cleans up all sessions, editors, and resources. It is invoked
// from several message handlers (ExitSessionMsg, ExitConfirmedMsg, …) and may
// be called more than once on the same model; the entire shutdown sequence is
// once-guarded so repeat calls are no-ops and cannot pile up goroutines on a
// wedged cleanup or arm parallel safety nets.
func (m *appModel) cleanupAll() {
	m.cleanupAllOnce.Do(func() {
		m.notification.Cleanup()
		m.panelAnimation.Stop()
		m.stopReviewAnimations()
		m.gitReviewScopes.closeAll()
		m.contextClosed = true
		if m.cancelSpawns != nil {
			m.cancelSpawns()
		}
		m.cancelSessionOpening()
		if m.hostedLoad != nil {
			m.hostedLoad.cancel()
			m.hostedLoad = nil
		}
		m.clearResponsePrompt()
		if m.messageBar != nil {
			animation.StopView(m.messageBar)
		}
		m.modelPickerGeneration++
		m.pendingRemovalGeneration++
		m.rollbackSettings()
		m.dialogMgr.Cleanup()
		m.editorHeightMotion.Cancel()
		if m.contextBar != nil {
			m.contextBar.Cancel()
		}
		if m.tabBar != nil {
			m.tabBar.StopAnimations()
		}
		m.stopPaneTabBarAnimations()
		for sessionID := range m.stashedDialogs {
			m.discardStashedDialog(sessionID)
		}
		m.transcriber.Stop()
		m.closeTranscriptCh()
		for _, ed := range m.editors {
			ed.Cleanup()
		}
		for _, page := range m.chatPages {
			chat.Cleanup(page)
		}

		// Shut down managed resources (supervisor, TUI state store) in the
		// background: supervisor.Shutdown stops every session's toolsets, which
		// can block indefinitely (e.g. an MCP toolset wedged behind a broken
		// Docker daemon). Running it synchronously here would freeze the Update
		// loop before tea.Quit is ever returned, leaving the exit confirmation
		// apparently ignored.
		cleanupDone := make(chan struct{})
		go func() {
			defer close(cleanupDone)
			m.cleanupManagedResources()
		}()

		// Safety net: bubbletea's renderer can deadlock on shutdown if stdout
		// is wedged — the final flush re-acquires the mutex that the still
		// blocked previous flush is holding — and the resource cleanup above can
		// likewise stall forever. Race both against a deadline and force-exit if
		// shutdown stalls. Snapshot the program and package globals so they
		// can't race with t.Cleanup. Without a program (tests, exit before
		// SetProgram) there is no renderer to deadlock and no UI left to
		// unblock, so no safety net is armed; the background cleanup still runs.
		program := m.program
		if program == nil {
			return
		}
		m.program = nil
		timeout := m.shutdownTimeoutOrDefault()
		exit := m.exitFn()
		go func() {
			done := make(chan struct{})
			go func() {
				program.Wait()
				close(done)
			}()

			deadline := time.After(timeout)
			for _, ch := range []<-chan struct{}{done, cleanupDone} {
				select {
				case <-ch:
				case <-deadline:
					slog.Warn("Graceful shutdown timed out, forcing exit")
					// ReleaseTerminal grabs the same mutex that's stuck, so
					// fire-and-forget; exit either way.
					go func() { _ = program.ReleaseTerminal() }()
					exit(0)
					return
				}
			}
		}()
	})
}

// openExternalEditor opens the current editor content in an external editor.
func (m *appModel) openExternalEditor() (tea.Model, tea.Cmd) {
	content := m.editor.Value()

	// Create a temporary file with the current content
	tmpFile, err := os.CreateTemp("", "cagent-*.md")
	if err != nil {
		return m, notification.ErrorCmd(fmt.Sprintf("Failed to create temp file: %v", err))
	}
	tmpPath := tmpFile.Name()

	if _, err := tmpFile.WriteString(content); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return m, notification.ErrorCmd(fmt.Sprintf("Failed to write temp file: %v", err))
	}
	_ = tmpFile.Close()

	cmd := editorname.Command(tmpPath)

	ed := m.editor
	return m, tea.ExecProcess(cmd, externalEditorCallback(ed, tmpPath))
}

// externalEditorCallback builds the tea.ExecProcess callback that reads the
// edited temp file back into the editor once the external editor exits.
func externalEditorCallback(ed editor.Editor, tmpPath string) func(error) tea.Msg {
	return func(err error) tea.Msg {
		if err != nil {
			os.Remove(tmpPath)
			return notification.ShowMsg{Text: fmt.Sprintf("Editor error: %v", err), Type: notification.TypeError}
		}

		updatedContent, readErr := os.ReadFile(tmpPath)
		os.Remove(tmpPath)

		if readErr != nil {
			return notification.ShowMsg{Text: fmt.Sprintf("Failed to read edited file: %v", readErr), Type: notification.TypeError}
		}

		// Trim trailing newline that editors often add
		c := strings.TrimSuffix(string(updatedContent), "\n")

		if strings.TrimSpace(c) == "" {
			ed.SetValue("")
		} else {
			ed.SetValue(c)
		}

		// Ctrl+g works from any panel, so make sure the editor has focus:
		// otherwise Enter goes to the content panel and the edited text is
		// never sent (or queued while the agent is working).
		return messages.RequestFocusMsg{Target: messages.PanelEditor}
	}
}

func (m *appModel) canvasView(content, windowTitle string, working, leanMode bool) tea.View {
	if !m.transparentBackground {
		content = paintRootBackground(content)
	}
	return toFullscreenView(content, windowTitle, working, leanMode)
}

func toFullscreenView(content, windowTitle string, working, leanMode bool) tea.View {
	view := tea.NewView(content)
	view.AltScreen = !leanMode
	view.MouseMode = tea.MouseModeAllMotion
	view.KeyboardEnhancements.ReportEventTypes = true
	// Preserve terminal-default cells; OSC 11 still follows the selected theme.
	view.BackgroundColor = styles.Background
	view.WindowTitle = windowTitle
	view.ReportFocus = true
	if working {
		view.ProgressBar = tea.NewProgressBar(tea.ProgressBarIndeterminate, 0)
	}
	return view
}

// reconcileInteractions preserves live dialog instances (including drafts and
// nested rejection flows), pruning only exact IDs absent from the shared head.
func (m *appModel) reconcileInteractions(head *app.PresentationState, event runtime.Event) tea.Cmd {
	sessionID := head.Status.SessionID
	if resolved, ok := event.(*runtime.InteractionResolvedEvent); ok {
		sessionID = resolved.SessionID
	}
	if reset, ok := event.(*app.SessionResetEvent); ok {
		sessionID = reset.GetSessionID()
	}
	if sessionID == "" {
		return nil
	}
	for id, stash := range m.stashedDialogs {
		identity := app.InteractionIdentity(stash.event)
		if identity.SessionID == sessionID && identity.InteractionID != "" && !head.HasInteraction(identity) {
			m.discardStashedDialog(id)
		}
	}
	_, cmd := m.dialogMgr.Update(dialog.ReconcileInteractionsMsg{SessionID: sessionID, Projection: head})
	reset, ok := event.(*app.SessionResetEvent)
	if !ok || m.application == nil || m.application.Session() == nil || m.application.Session().ID != sessionID {
		return cmd
	}
	var cmds []tea.Cmd
	cmds = append(cmds, cmd)
	for _, interaction := range reset.Snapshot.Interactions {
		if interaction.Event != nil {
			cmds = append(cmds, m.dialogCmdForPendingEvent(interaction.Event, m.sessionState))
		}
	}
	return tea.Sequence(cmds...)
}
