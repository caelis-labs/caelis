package tuiapp

import (
	"context"
	"image/color"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/progress"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"

	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/control/appserver/taskstream"
	"github.com/caelis-labs/caelis/control/collaboration"
	controlstatus "github.com/caelis-labs/caelis/control/status"
	"github.com/caelis-labs/caelis/internal/controlprompt"
	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
)

const maxInputBarRows = 4
const ctrlCExitWindow = 2 * time.Second
const terminalResponseGuardDuration = 1500 * time.Millisecond
const terminalResponsePendingFlushDelay = 120 * time.Millisecond
const copyHintDuration = 1600 * time.Millisecond
const inputHorizontalInset = tuikit.InputInset
const paletteAnimationInterval = 16 * time.Millisecond
const paletteAnimationStep = 3
const systemHintDuration = 1800 * time.Millisecond
const streamSmoothingTickIntervalDefault = 16 * time.Millisecond
const streamSmoothingWarmDelayDefault = 40 * time.Millisecond
const streamSmoothingTargetLagDefault = 160 * time.Millisecond
const streamSmoothingNormalCPSDefault = 68.0
const streamSmoothingCatchupCPSDefault = 128.0
const streamSmoothingNormalMaxPerFrameDefault = 5
const streamSmoothingCatchupMaxPerFrameDefault = 12
const scrollbarVisibleDuration = 900 * time.Millisecond
const offscreenViewportSyncIntervalFloor = 80 * time.Millisecond
const offscreenViewportSyncIntervalMax = 160 * time.Millisecond
const completionRefreshDebounce = 50 * time.Millisecond
const sandboxProgressOverlayWidth = 24
const sandboxProgressOverlayMinWidth = 10
const sandboxProgressOverlayTopInset = 1
const sandboxProgressOverlayRightInset = inputHorizontalInset * 2

type hintEntry struct {
	id             uint64
	text           string
	priority       HintPriority
	clearOnMessage bool
}

type liveTurnState struct {
	Active          bool
	Mode            SubmissionMode
	Divider         bool
	StartedAt       time.Time
	LastDuration    time.Duration
	HasLastDuration bool
	generation      uint64
	// observed distinguishes a Host-owned Turn from provisional local admission.
	observed bool
}

type compactNoticePairState struct {
	key                string
	canonicalUnmatched int
	transientUnmatched int
	lastTransient      eventstream.TransientFeedPosition
}

var runningSpinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

type Diagnostics struct {
	Frames                      uint64
	IncrementalFrames           uint64
	FullRepaints                uint64
	SlowFrames                  uint64
	LastFrameDuration           time.Duration
	AvgFrameDuration            time.Duration
	MaxFrameDuration            time.Duration
	RenderBytes                 uint64
	PeakFrameBytes              uint64
	ViewportFullSyncs           uint64
	ViewportIncrementalSyncs    uint64
	ViewportQueuedSyncs         uint64
	ViewportSkippedSyncs        uint64
	ViewportSetContentLines     uint64
	ViewportSetContentLineCount uint64
	ViewportSetContentBytes     uint64
	SelectionVisibleRenders     uint64
	UpdateMessagesByLane        map[renderEventLane]uint64
	UpdateMessagesByType        map[string]uint64
	ViewportSetContentReason    map[string]uint64
	BlockRenderCallsByKind      map[BlockKind]uint64
	StreamSmoothingFlushReason  map[string]uint64
	FullscreenNormalizeCalls    uint64
	GlamourRenderCalls          uint64
	InlineMarkdownCalls         uint64
	ControlStatusCalls          uint64
	DiagnosticsDebugWriteErrors uint64
	ProgramSendsAfterClose      uint64
	LastRenderAt                time.Time
	LastInputAt                 time.Time
	LastInputLatency            time.Duration
	AvgInputLatency             time.Duration
	P95InputLatency             time.Duration
	LastMentionLatency          time.Duration
	LastSlashSkillLatency       time.Duration
	LastSlashArgLatency         time.Duration
	RedrawMode                  string
}

type viewportFollowState int

const (
	viewportFollowTail viewportFollowState = iota
	viewportPinnedHistory
	viewportSelecting
)

type Config struct {
	SyncBackground         bool // Direct terminal with OSC 11 support and exit restoration.
	controllerConfig       map[string]controlprompt.ControllerConfigCommand
	controllerEpoch        string
	Experimental           appserver.ExperimentalClient
	ExperimentalInitialize func(context.Context) (appserver.ServerInfo, error)
	SubagentInputs         appserver.SubagentInputClient
	InputReceipts          appserver.OperationClient
	UIPreferences          appserver.UIPreferencesClient
	Context                context.Context
	AppName                string
	Version                string
	Workspace              string
	WorkspaceKey           string // Launch workspace key, paired with the initial Workspace path.
	ModelAlias             string
	ShowWelcomeCard        bool
	WelcomeNotice          string // Optional product announcement; empty uses the default command hint.
	FullAccessMode         bool   // process-owned Host escape; persistent YOLO footer badge
	InitialSessionID       string
	InitialLogs            []string
	InitialPrompt          *PromptRequestMsg
	Commands               []string
	CommandDetails         map[string]string
	Wizards                []WizardDef
	ControlService         ControlServices
	TaskStreams            taskstream.Client
	ProgramSender          *ProgramSender
	PromptRouterFactory    controlprompt.RouterFactory
	OnStart                func()
	OnUpdateRequested      func()
	ExecuteLine            func(Submission) TaskResultMsg
	executeLineCmd         func(Submission) tea.Msg
	CanSubmitRunningPrompt func() bool
	CancelRunning          func() bool
	cancelSession          func(string) bool
	ToggleMode             func() (string, error)
	ModeLabel              func() string
	RefreshWorkspace       func() string
	RefreshStatus          func() (string, string)
	RefreshStatusUsage     func() controlstatus.StatusUsage
	RefreshStatusView      func() StatusViewModel
	FileComplete           func(context.Context, string, int) ([]CompletionCandidate, error)
	SkillComplete          func(string, int) ([]CompletionCandidate, error)
	ListSessions           func(context.Context) ([]ResumeCandidate, error)
	SessionWorkbench       func(context.Context, appserver.SessionWorkbenchRequest) (appserver.SessionWorkbenchPage, error)
	SetSessionPinned       func(context.Context, string, bool) error
	AcknowledgeSessionRead func(context.Context, string, appserver.SessionReadReceipt) error
	SlashArgComplete       func(context.Context, string, string, int) ([]SlashArgCandidate, error)
	ReadClipboardText      func() (string, error) // Clipboard readers run in commands and may outlive cancellation.
	WriteClipboardText     func(string) error
	systemClipboardImages  clipboardImageReader
	HasClipboardImage      func() bool
	PasteClipboardImage    func() ([]string, string, error) // Second result is the generated temporary image, if any.
	ClearAttachments       func() []string
	SetAttachments         func([]string) []string
	OnDiagnostics          func(Diagnostics)
	DiagnosticsDebugFile   string
	StreamTickInterval     time.Duration
	StreamWarmDelay        time.Duration
	StreamNormalCPS        float64
	StreamCatchupCPS       float64
	StreamTargetLag        time.Duration
	StreamThreshold        int
	StreamNormalMaxTick    int
	StreamCatchupMaxTick   int
	NoColor                bool
	NoAnimation            bool
	// RenderFPS is a Bubble Tea renderer cap only. Stream coalescing remains
	// owned by the TUI frame scheduler.
	RenderFPS    int
	ColorProfile colorprofile.Profile
}

type CompletionCandidate struct {
	Value   string
	Display string
	Kind    string
	Detail  string
	Path    string
}

type ResumeCandidate struct {
	Running      bool
	SessionID    string
	Title        string
	Prompt       string
	Model        string
	Workspace    string
	WorkspaceKey string
	PinOrder     uint64
	Unread       bool
	Failed       bool
	Age          string
	UpdatedAt    time.Time
}

type SlashArgCandidate struct {
	acpGroup bool
	// ModelConfigID is the Control-supplied durable provider identity, separate
	// from the public selector in Value.
	ModelConfigID         string
	ModelSelection        *appserver.ModelSelection
	Value                 string
	Display               string
	Detail                string
	NoAuth                bool
	ModelMetadataComplete bool
	ModelImageInputKnown  bool
}

type commandItem struct {
	name        string
	description string
}

func (i commandItem) Title() string { return "/" + i.name }
func (i commandItem) Description() string {
	if i.description != "" {
		return i.description
	}
	return "Run slash command " + i.name
}
func (i commandItem) FilterValue() string { return i.name }

type streamSmoothingState struct {
	targetKind   string
	pending      []string
	firstSeen    time.Time
	firstPaint   time.Time
	pendingSince time.Time
	lastTick     time.Time
	budget       float64
	upstreamDone bool
	rendered     int
}

type streamPlaybackMetrics struct {
	FirstByteLatency     time.Duration
	BacklogRunes         int
	MaxBacklogRunes      int
	LastFrameAppendRunes int
	LastFrameRenderCost  time.Duration
	LastFrameAt          time.Time
	Frames               uint64
}

type promptState struct {
	dismiss             func()
	approvalRequestID   string
	title               string
	prompt              string
	details             []PromptDetail
	secret              bool
	input               []rune
	cursor              int
	choices             []promptChoice
	choiceIndex         int
	scrollOffset        int
	filter              []rune
	filterable          bool
	multiSelect         bool
	allowEmptySelection bool
	allowFreeformInput  bool
	stackedChoices      bool
	selected            map[string]struct{}
	response            chan PromptResponse
}

type promptChoice struct {
	label         string
	value         string
	detail        string
	tone          PromptTone
	alwaysVisible bool
}

type textSelectionPoint struct {
	line int
	col  int
}

type fixedSelectionArea string

const (
	fixedSelectionNone   fixedSelectionArea = ""
	fixedSelectionHint   fixedSelectionArea = "hint"
	fixedSelectionHeader fixedSelectionArea = "header"
	fixedSelectionFooter fixedSelectionArea = "footer"
)

// inputAttachment is metadata for a sentinel rune in the textarea value.
// Each token has a stable ID encoded into a Private-Use sentinel so deletes
// mid-list cannot rebind the wrong payload. Images share a preparation until Name is available. Pastes use Content.
type inputAttachment struct {
	preparation *imagePreparation
	ID          uint32
	Kind        attachmentKind
	Name        string
	Offset      int    // rune index of the sentinel in the textarea value
	Content     string // full paste body when Kind == attachmentKindPaste
}

type planEntryState struct {
	Content string
	Status  string
}

type btwOverlayState struct {
	Question string
	Answer   string
	Loading  bool
	Scroll   int
}

type sandboxProgressState struct {
	Title     string
	Source    string
	Phase     string
	Message   string
	Step      int
	Total     int
	Done      bool
	UpdatedAt time.Time
}

type Model struct {
	slashCatalogSequence uint64
	uiPreferences        uiPreferencesState
	workspace            subagentWorkspaceState
	cfg                  Config
	theme                tuikit.Theme
	themeCacheKey        string
	themeName            string
	terminalBg           color.Color
	backgroundOwned      bool
	backgroundPainter    *tuikit.BackgroundFramePainter
	terminalDark         bool
	themePicker          *themePickerState
	noColor              bool
	noAnimation          bool
	colorProfile         colorprofile.Profile
	keys                 appKeyMap
	help                 help.Model

	width                int
	height               int
	focused              bool
	sessionRead          sessionReadState
	clipboardImageKey    string
	clipboardHintUntil   time.Time
	terminalPasteSeq     uint64
	cancelClipboardProbe context.CancelFunc
	paste                *clipboardPaste
	preparing            []*imagePreparation
	nextClipboardProbe   time.Time

	terminalResponseGuardUntil time.Time
	terminalResponsePending    string
	terminalResponsePendingSeq uint64

	// --- Document model (source of truth for viewport content) ---
	doc *Document

	// Main transcript routing is timeline-first. Unanchored main events append
	// to mainTimelineTailID; only stable entity anchors use mainAnchorBlockIDs.
	mainTimelineTailID             string
	mainAnchorBlockIDs             map[string]string
	participantTurnIDs             map[string]string
	activeParticipantTurnSessionID string

	streamLine             string
	pendingLogBuffer       logChunkBuffer
	logStreamBuffer        logStreamBuffer
	lastCommittedStyle     tuikit.LineStyle
	lastCommittedRaw       string
	hasCommittedLine       bool
	planEntries            []planEntryState
	welcomeCardPending     bool
	welcomeMouse           *tea.Mouse
	liveTurn               liveTurnState
	nextLiveTurnGeneration uint64
	submissionDispatches   map[uint64]scheduledSubmissionDispatch
	compactNoticePair      compactNoticePairState
	seenCompactCheckpoints map[string]bool // notice seen, value records canonical budget delivery

	// Task output is transient and independently subscribed from the Session
	// feed. Spawn output views and RunCommand panels own subscriptions by their
	// producer call ID; Task control calls never own or redirect them. These maps
	// are mutated only by the Bubble Tea update loop.
	sessionObservationRecovering  bool
	sessionApprovalRefreshPending string

	viewGeneration           uint64
	sessionSwitchPending     bool
	sessionHistoryBefore     string
	earlierHistory           map[string]*earlierHistoryBuild
	sessionHistory           *sessionHistoryBuild
	historyBuilding          bool
	historyReplay            bool
	sessionHistoryFailed     bool
	sessionDrafts            map[string]sessionDraft
	currentSessionID         string
	taskStreamWanted         map[string]bool
	taskStreamTokens         map[string]uint64
	taskStreamCancels        map[string]context.CancelFunc
	taskStreamSubscriptions  map[string]taskstream.Subscription
	taskStreamCursors        map[string]string
	taskStreamHandlesByID    map[string]string
	taskStreamIDsByCallID    map[string]string
	taskStreamCallIDsByID    map[string]string
	taskStreamResolveTokens  map[string]uint64
	taskStreamResolveRetries map[string]int
	taskStreamRetries        map[string]int
	taskStreamRecovery       map[string]time.Time
	taskStreamFollowing      map[string]time.Time
	taskStreamNextToken      uint64
	// Subagent output views are transient Surface projections keyed by the
	// parent Spawn call. They are never persisted or used as Task identity.
	subagentOutputViews             map[string]*subagentOutputView
	subagentRosterTasks             map[string]taskstream.TaskDescriptor
	subagentFocusTaskID             string
	subagentPendingReceipts         map[string][]collaboration.UserInputStatus
	subagentDirectorySubscription   taskstream.DirectorySubscription
	subagentDirectoryCancel         context.CancelFunc
	subagentDirectoryStarting       bool
	subagentDirectoryRetryScheduled bool
	subagentDirectoryRetries        int
	subagentDirectoryRevision       uint64
	subagentDirectoryGeneration     uint64

	// Transient log replacement tracking — now uses block IDs.
	transientBlockID string
	transientIsRetry bool
	transientRemove  bool

	// Viewport caches — populated by syncViewportContent from Document.
	viewportStyledLines           []string
	viewportPlainLines            []string
	viewportSelectionIndents      []int
	viewportBlockIDs              []string
	viewportClickTokens           []string
	viewportClickAltTokens        []string
	viewportClickBounds           []clickColumnRange
	frameTopTrim                  int
	viewport                      viewport.Model
	viewportFollowState           viewportFollowState
	userScrolledUp                bool
	ready                         bool
	viewportScrollbarVisibleUntil time.Time
	scrollbarDrag                 scrollbarDragState

	selecting           bool
	selectionStart      textSelectionPoint
	selectionEnd        textSelectionPoint
	selectionAutoScroll selectionAutoScrollState

	inputSelecting      bool
	inputSelectionStart textSelectionPoint
	inputSelectionEnd   textSelectionPoint

	fixedSelecting      bool
	fixedSelectionArea  fixedSelectionArea
	fixedSelectionStart textSelectionPoint
	fixedSelectionEnd   textSelectionPoint

	// --- Composer (independent sub-model for input management) ---
	Composer
	composerViewSnapshot *composerInputLayout

	// --- Overlay state (unified overlay management) ---
	OverlayState

	spinner spinner.Model
	quit    bool

	runningInterruptRequested bool
	runningActivity           runningActivityState
	runningHintTracker        runningHintTracker

	statusModel                string
	statusContext              string
	statusUsageTotal           int
	statusEstimatedTotal       int
	statusUsageWindow          int
	statusUsageControllerEpoch string
	statusUsageIdentityKnown   bool
	statusModeLabel            string
	statusView                 StatusViewModel
	stableWorkspaceDisplay     string
	statusRefreshInFlight      bool
	sandboxProgress            *sandboxProgressState
	sandboxProgressBar         progress.Model
	hint                       string
	hintEntries                []hintEntry
	nextHintID                 uint64
	updateOffered              bool
	updateHintID               uint64

	pendingInputAt            time.Time
	inputLatencyWindow        []time.Duration
	inputLatencyCount         uint64
	diag                      Diagnostics
	lastDiagnosticsDebugWrite time.Time

	ctrlCArmed  bool
	lastCtrlCAt time.Time
	ctrlCArmSeq uint64

	streamSmoothing                map[string]*streamSmoothingState
	streamSmoothingTickScheduled   bool
	pendingRenderEvents            pendingRenderEvents
	renderDrainTickScheduled       bool
	spinnerTickScheduled           bool
	deferredBatchTickScheduled     bool
	offscreenViewportDirty         bool
	offscreenViewportTickScheduled bool
	offscreenViewportSyncAt        time.Time
	viewportSyncPending            bool
	viewportSyncTickScheduled      bool
	scrollbarTickScheduled         bool
	streamPlayback                 streamPlaybackMetrics
	viewportRenderEntries          []viewportRenderEntry
	viewportDocument               *Document
	viewportDocumentRevision       uint64
	viewportMaterialized           []int
	lastViewportRenderContextKey   string
	lastViewportRenderHeight       int
	dirtyViewportBlocks            map[string]struct{}
	viewportStructureDirty         bool
	viewportContentVersion         uint64
	lastViewportContentVersion     uint64
	viewportSelectionVersion       uint64
	lastViewportContent            string
	viewportContentStale           bool
	viewportUsingPlaceholders      bool
	viewportPlaceholderLines       []string
	lastViewportStreamLine         string
	lastViewportViewKey            string
	lastViewportViewRendered       string
	viewportSyncDepth              int
	viewportDirty                  bool
}
