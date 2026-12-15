package transcript

import (
	"encoding/json"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/control/display"
)

type Scope string

const (
	ScopeMain        Scope = "main"
	ScopeParticipant Scope = "participant"
	ScopeSubagent    Scope = "subagent"
)

type EventKind string

const (
	EventNarrative          EventKind = "narrative"
	EventNotice             EventKind = "notice"
	EventPlan               EventKind = "plan"
	EventTool               EventKind = "tool"
	EventApprovalRequest    EventKind = "approval_request"
	EventApproval           EventKind = "approval"
	EventParticipant        EventKind = "participant"
	EventLifecycle          EventKind = "lifecycle"
	EventUsage              EventKind = "usage"
	EventAgentCommunication EventKind = "agent_communication"
	EventError              EventKind = "error"
	EventRawExtension       EventKind = "raw_extension"
)

type NarrativeKind string

const (
	NarrativeUser      NarrativeKind = "user"
	NarrativeAssistant NarrativeKind = "assistant"
	NarrativeReasoning NarrativeKind = "reasoning"
	NarrativeSystem    NarrativeKind = "system"
	NarrativeNotice    NarrativeKind = "notice"
)

const CompactNoticeLabel = display.CompactNoticeLabel

// NoticeKind identifies structured notices that need behavior beyond display.
type NoticeKind string

const (
	NoticeKindCompact       NoticeKind = "compact"
	NoticeKindCompactFailed NoticeKind = "compact_failed"
	NoticeKindModelRetry    NoticeKind = "model_retry"
)

type PlanEntry struct {
	Content  string
	Status   string
	Priority string
}

type ApprovalOption struct {
	ID   string
	Name string
	Kind string
}

type Event struct {
	Kind    EventKind
	Scope   Scope
	ScopeID string
	// SourceEventID and SourceProjectionID preserve the stable identities of
	// the ACP Envelope that produced this Surface event. They are reducer
	// inputs only: Surfaces must not persist them as a second transcript.
	SourceEventID      string
	SourceProjectionID string
	// SessionID is distinct from ScopeID, which can be a Turn or delegation.
	SessionID string
	// InputOperationID and InputStatus correlate local intent across replay.
	InputOperationID string
	InputStatus      string
	// ResultSequence is the durable position of a visible main Assistant result.
	ResultSequence uint64
	// DeliveryMode distinguishes parent Session summaries from the Task-owned
	// child stream without inferring ownership from narrative text or IDs.
	DeliveryMode  eventstream.DeliveryMode
	RunID         string
	TurnID        string
	Actor         string
	ParticipantID string
	OccurredAt    time.Time
	Meta          map[string]any
	// Observation marks a typed transient parent-tool Envelope. It is
	// presentation provenance only: compatibility metadata cannot grant it.
	Observation bool

	NarrativeKind NarrativeKind
	NoticeKind    NoticeKind
	MessageID     string
	Text          string
	Final         bool
	Replacement   bool
	Citations     []Citation

	AgentSourceKind string
	AgentSourceID   string
	AgentSourceRole string
	AgentSourceName string

	ToolCallID          string
	ToolName            string
	ToolNameExplicit    bool
	ToolKind            string
	ToolTitle           string
	ToolExplorationVerb string
	ToolArgs            string
	ToolFullArgs        string
	ToolOutput          string
	ToolStream          string
	ToolStatus          string
	// ToolStatusExplicit reports whether the source ACP update supplied status.
	// Reducers use it to distinguish a stale lifecycle downgrade from a sparse
	// content patch whose missing status must retain the settled lifecycle.
	ToolStatusExplicit    bool
	ToolReplacedFields    []string
	ToolOutputReplacement bool
	ToolError             bool
	ToolTerminal          bool
	// ToolTerminalID retains the existing terminal content identity for local
	// presentation correlation, without establishing execution ownership.
	ToolTerminalID           string `json:"-"`
	ToolOutputSynthetic      bool
	ToolClearSyntheticOutput bool
	// ToolOutputCollection marks a present standard ACP content collection.
	// Reducers replace the prior collection even when ToolOutput is empty.
	ToolOutputCollection bool
	// ToolOutputExact preserves rendered structured-diff bytes. Only typed
	// changes presence sets this display flag; it grants no terminal ownership.
	ToolOutputExact bool
	// ToolDiffSummary is a typed affected-file display summary. It follows
	// content collection replacement and never replaces invocation arguments.
	ToolDiffSummary string
	// ToolOutputTerminal marks an exact terminal byte delta. Control orders and
	// resumes these records; the Surface only appends the bytes it receives.
	ToolOutputTerminal bool
	// ToolTaskHandle is the Session-scoped public identity shown to users. It
	// must never carry the opaque TaskID used by Task stream endpoints.
	ToolTaskHandle     string
	ToolTaskAction     string
	ToolTaskInput      string
	ToolTaskTargetKind string
	// ToolTaskState is the lifecycle of the operation targeted by a control
	// tool. It is deliberately separate from ToolStatus, which describes the
	// tool invocation itself.
	ToolTaskState string
	// ToolMessageTarget carries the structured SendMessage destination for
	// display. Delivery state remains in the result payload and never controls
	// Task observation.
	ToolMessageTarget string

	PlanEntries []PlanEntry

	ApprovalTool      string
	ApprovalRequestID string
	ApprovalOptions   []ApprovalOption
	ApprovalCommand   string
	ApprovalStatus    string
	ApprovalText      string

	State      string
	Reason     string
	StopReason string

	// CheckpointEstimate is a projected context size, never provider usage.
	CheckpointEstimate *ContextEstimate
	Usage              *session.UsageSnapshot
	UsageReplace       bool

	RawSessionUpdate string
	RawUpdate        json.RawMessage

	// Parent-tool fields flatten the Envelope relationship. They do not make
	// transcript state authoritative.
	AnchorToolCallID string
	AnchorToolName   string
}

// ContextEstimate describes the locally projected prompt after compaction.
type ContextEstimate struct {
	TotalTokens         int
	ContextWindowTokens int
}
