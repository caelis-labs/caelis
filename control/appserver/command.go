package appserver

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/sessionprofile"
)

// Principal is trusted adapter context. It is never decoded from a command
// body or query parameter.
type Principal struct {
	ID    string   `json:"id"`
	Roles []string `json:"roles,omitempty"`
}

const (
	// RoleACPIngress identifies the product ACP presentation process. Control
	// uses this adapter-bound authority to create an ACP-originated Session with
	// the local Kernel controller atomically; request payloads cannot grant it.
	RoleACPIngress = "acp-ingress"

	// RoleSystemSessionRuntime allows a dedicated internal Turn-delivery client
	// to observe a system-managed Session without being its owner. Owner exact-
	// target Reconnect/Inspect remain available without this role so product ACP
	// and managed child observation can follow children. Surface tokens must
	// not receive this role, and managed Sessions stay hidden from list/load/resume.
	RoleSystemSessionRuntime = "system-session-runtime"
)

// HasRole reports whether the principal has role, ignoring surrounding
// whitespace and case.
func (p Principal) HasRole(role string) bool {
	role = strings.TrimSpace(role)
	if role == "" {
		return false
	}
	for _, assigned := range p.Roles {
		if strings.EqualFold(strings.TrimSpace(assigned), role) {
			return true
		}
	}
	return false
}

type Action string

const (
	ActionSessionCreate             Action = "session.create"
	ActionSessionClose              Action = "session.close"
	ActionSessionInterrupt          Action = "session.interrupt"
	ActionSessionCompact            Action = "session.compact"
	ActionSessionMCPRefresh         Action = "session.mcp.refresh"
	ActionPrompt                    Action = "turn.prompt"
	ActionSteer                     Action = "turn.steer"
	ActionCancel                    Action = "turn.cancel"
	ActionApprovalResolve           Action = "approval.resolve"
	ActionParticipantAttach         Action = "participant.attach"
	ActionParticipantList           Action = "participant.list"
	ActionParticipantStart          Action = "participant.start"
	ActionSubagentInput             Action = "subagent.input"
	ActionParticipantPrompt         Action = "participant.prompt"
	ActionParticipantCancel         Action = "participant.cancel"
	ActionParticipantDetach         Action = "participant.detach"
	ActionControllerHandoff         Action = "controller.handoff"
	ActionSessionList               Action = "session.list"
	ActionSessionInspect            Action = "session.inspect"
	ActionSessionConfigure          Action = "session.configure"
	ActionSessionResource           Action = "session.resource.create"
	ActionSessionApprovalMode       Action = "configuration.session.approval-mode"
	ActionSessionModel              Action = "configuration.session.model"
	ActionSessionControllerMode     Action = "configuration.session.controller-mode"
	ActionSessionPresentationMode   Action = "configuration.session.presentation-mode"
	ActionSessionPresentationConfig Action = "configuration.session.presentation-config"
	ActionModelConnect              Action = "configuration.model.connect"
	ActionModelUse                  Action = "configuration.model.use"
	ActionModelDelete               Action = "configuration.model.delete"
	ActionSandboxBackend            Action = "configuration.sandbox.backend"
	ActionSandboxPrepare            Action = "configuration.sandbox.prepare"
	ActionSandboxRepair             Action = "configuration.sandbox.repair"
	ActionSandboxReset              Action = "configuration.sandbox.reset"
	ActionSandboxRefresh            Action = "configuration.sandbox.refresh"
	ActionExperimental              Action = "configuration.experimental"
	ActionWorkspaceTrust            Action = "configuration.workspace.trust"
	ActionAgentBindingBind          Action = "configuration.agent-binding.bind"
	ActionAgentBindingReset         Action = "configuration.agent-binding.reset"
	ActionAgentRoleCreate           Action = "configuration.agent-role.create"
	ActionAgentRoleDelete           Action = "configuration.agent-role.delete"
	ActionAgentBindingSetSave       Action = "configuration.agent-binding-set.save"
	ActionAgentBindingSetApply      Action = "configuration.agent-binding-set.apply"
	ActionAgentBindingSetDelete     Action = "configuration.agent-binding-set.delete"
	ActionACPAgentPrepare           Action = "configuration.agent.acp.prepare"
	ActionACPAgentPrepareAuth       Action = "configuration.agent.acp.prepare-auth"
	ActionACPAgentConnect           Action = "configuration.agent.acp.connect"
	ActionACPAgentDisconnect        Action = "configuration.agent.acp.disconnect"
	ActionPluginMarketplaceAdd      Action = "configuration.plugin.marketplace.add"
	ActionPluginMarketplaceUpdate   Action = "configuration.plugin.marketplace.update"
	ActionPluginMarketplaceRemove   Action = "configuration.plugin.marketplace.remove"
	ActionPluginAddPath             Action = "configuration.plugin.add-path"
	ActionPluginInstall             Action = "configuration.plugin.install"
	ActionPluginEnable              Action = "configuration.plugin.enable"
	ActionPluginDisable             Action = "configuration.plugin.disable"
	ActionPluginRemove              Action = "configuration.plugin.remove"
)

type Outcome string

const (
	OutcomeAccepted   Outcome = "accepted"
	OutcomeCommitted  Outcome = "committed"
	OutcomeConflicted Outcome = "conflicted"
	OutcomeRejected   Outcome = "rejected"
	OutcomeUnknown    Outcome = "unknown"
)

// OutcomeError lets a backend classify recovery without transport coupling.
type OutcomeError struct {
	Outcome Outcome
	Err     error
}

func (e *OutcomeError) Error() string {
	if e == nil || e.Err == nil {
		return string(e.Outcome)
	}
	return e.Err.Error()
}

func (e *OutcomeError) Unwrap() error { return e.Err }

// WriteBase is required on every mutating request.
type WriteBase struct {
	OperationID             string  `json:"operation_id"`
	SessionID               string  `json:"session_id,omitempty"`
	ExpectedRevision        *uint64 `json:"expected_revision,omitempty"`
	ExpectedControllerEpoch string  `json:"expected_controller_epoch,omitempty"`
}

type TurnTarget struct {
	HandleID string `json:"handle_id,omitempty"`
	RunID    string `json:"run_id,omitempty"`
	TurnID   string `json:"turn_id,omitempty"`
}

// CommandResource identifies one durable product resource created or consumed
// by a command. Ref is opaque to clients; Digest lets a subsequent command
// bind to the exact resource content it observed.
type CommandResource struct {
	Kind   string `json:"kind,omitempty"`
	Ref    string `json:"ref,omitempty"`
	Digest string `json:"digest,omitempty"`
}

const (
	CommandResourceACPPreparation  = "acp_preparation"
	CommandResourceModelProfile    = "model_profile"
	CommandResourcePlugin          = "plugin"
	CommandResourceMarketplace     = "plugin_marketplace"
	CommandResourceParticipantTask = "participant_task"
)

type CreateSessionRequest struct {
	WriteBase
	// Profile explicitly assembles this Session. Omission retains the ordinary
	// Host configuration; it is not a different client identity or permission.
	Profile            *sessionprofile.Profile  `json:"profile,omitempty"`
	PreferredSessionID string                   `json:"preferred_session_id,omitempty"`
	WorkspaceKey       string                   `json:"workspace_key,omitempty"`
	CWD                string                   `json:"cwd,omitempty"`
	ExecutionConfig    *sandbox.ExecutionConfig `json:"execution_config,omitempty"`
	Title              string                   `json:"title,omitempty"`
	// Initial model selection uses the ordinary native Session configuration owner.
	Model           string         `json:"model,omitempty"`
	ReasoningEffort string         `json:"reasoning_effort,omitempty"`
	FastMode        bool           `json:"fast_mode,omitempty"`
	Metadata        map[string]any `json:"metadata,omitempty"`
}

type CloseSessionRequest struct{ WriteBase }

// SessionInterruptRequest interrupts the addressed Session's current Turn and
// managed delegation subtree, including when its main Turn is idle.
// ExpectedRevision is required; ExpectedControllerEpoch adds a controller fence
// when supplied. Acceptance acknowledges cancellation requests; producer terminal
// state is observed separately. The Session remains open for subsequent input.
type SessionInterruptRequest struct {
	WriteBase
	Reason string `json:"reason,omitempty"`
}

// CompactSessionRequest starts one manual model-backed checkpoint for the
// addressed Session Runtime.
type CompactSessionRequest struct{ WriteBase }

type PromptRequest struct {
	WriteBase
	// ExpectedRemoteSessionID sends a controller command once on its announced route.
	ExpectedRemoteSessionID string `json:"expected_remote_session_id,omitempty"`
	// SourceKind defaults to user. Non-user input retains its provenance through
	// execution; authorized_background additionally requires the original grant.
	SourceKind   string              `json:"source_kind,omitempty"`
	GrantID      string              `json:"grant_id,omitempty"`
	Input        string              `json:"input,omitempty"`
	DisplayInput string              `json:"display_input,omitempty"`
	ContentParts []model.ContentPart `json:"content_parts,omitempty"`
}

type SteerRequest struct {
	WriteBase
	Target       TurnTarget          `json:"target"`
	Input        string              `json:"input,omitempty"`
	DisplayInput string              `json:"display_input,omitempty"`
	ContentParts []model.ContentPart `json:"content_parts,omitempty"`
}

type CancelRequest struct {
	WriteBase
	Target TurnTarget `json:"target"`
	Reason string     `json:"reason,omitempty"`
}

type ResolveApprovalRequest struct {
	WriteBase
	Target            TurnTarget `json:"target"`
	ApprovalRequestID string     `json:"approval_request_id"`
	Outcome           string     `json:"outcome"`
	OptionID          string     `json:"option_id,omitempty"`
	Approved          bool       `json:"approved"`
	Reason            string     `json:"reason,omitempty"`
	ReviewText        string     `json:"review_text,omitempty"`
}

type AttachParticipantRequest struct {
	WriteBase
	ProfileID string                  `json:"profile_id"`
	Effort    string                  `json:"effort"`
	Role      session.ParticipantRole `json:"role,omitempty"`
	Label     string                  `json:"label,omitempty"`
	Source    string                  `json:"source,omitempty"`
}

// StartParticipantRequest atomically attaches one handle-selected participant
// and starts its first input, either in a foreground Turn or a background Task.
// Handle resolution occurs inside the addressed
// Session Runtime so an active workspace composition cannot observe later Host
// configuration changes.
type StartParticipantRequest struct {
	WriteBase
	// Background starts a durable child Task without claiming the main Turn.
	Background bool                    `json:"background,omitempty"`
	Handle     string                  `json:"handle"`
	Role       session.ParticipantRole `json:"role,omitempty"`
	// Label is a display label for foreground starts. For a background Task it
	// is the requested Task handle: optional @, case-insensitive, at most 32
	// canonical characters, a leading letter then letters/digits/hyphens; parent
	// is reserved. Empty selects an allocated handle.
	Label          string              `json:"label,omitempty"`
	Source         string              `json:"source,omitempty"`
	Input          string              `json:"input,omitempty"`
	DisplayInput   string              `json:"display_input,omitempty"`
	DisplayAddress string              `json:"display_address,omitempty"`
	DisplayTitle   string              `json:"display_title,omitempty"`
	ContentParts   []model.ContentPart `json:"content_parts,omitempty"`
	Transient      bool                `json:"transient,omitempty"`
	DetachSource   string              `json:"detach_source,omitempty"`
}

type PromptParticipantRequest struct {
	WriteBase
	ParticipantID  string              `json:"participant_id"`
	Input          string              `json:"input,omitempty"`
	DisplayInput   string              `json:"display_input,omitempty"`
	DisplayAddress string              `json:"display_address,omitempty"`
	DisplayTitle   string              `json:"display_title,omitempty"`
	ContentParts   []model.ContentPart `json:"content_parts,omitempty"`
	Source         string              `json:"source,omitempty"`
}

type CancelParticipantRequest struct {
	WriteBase
	ParticipantID string     `json:"participant_id"`
	Target        TurnTarget `json:"target"`
	Reason        string     `json:"reason,omitempty"`
}

type DetachParticipantRequest struct {
	WriteBase
	ParticipantID string `json:"participant_id"`
	Source        string `json:"source,omitempty"`
}

type HandoffRequest struct {
	WriteBase
	Kind   session.ControllerKind `json:"kind"`
	Agent  string                 `json:"agent,omitempty"`
	Source string                 `json:"source,omitempty"`
	Reason string                 `json:"reason,omitempty"`
}

// CommandResult is the typed recovery result persisted by the operation ledger.
type CommandResult struct {
	// CheckpointID identifies the durable event committed by a successful manual compact.
	CheckpointID string `json:"checkpoint_id,omitempty"`

	// SandboxRepair is the verified result of an addressed Windows repair.
	SandboxRepair *sandbox.RepairVerification `json:"sandbox_repair,omitempty"`
	// InputStatus is accepted when steering is admitted to the exact Turn.
	// Application at a safe point is reported by a canonical feed input receipt.
	InputStatus     string                          `json:"input_status,omitempty"`
	OperationID     string                          `json:"operation_id"`
	Outcome         Outcome                         `json:"outcome"`
	SessionID       string                          `json:"session_id,omitempty"`
	Revision        uint64                          `json:"revision,omitempty"`
	Target          TurnTarget                      `json:"target,omitempty"`
	ParticipantID   string                          `json:"participant_id,omitempty"`
	Resource        *CommandResource                `json:"resource,omitempty"`
	ACPConnect      *ACPConnectReceipt              `json:"acp_connect,omitempty"`
	Configuration   *sessionprofile.Configuration   `json:"configuration,omitempty"`
	SessionResource *sessionprofile.Resource        `json:"session_resource,omitempty"`
	BackgroundGrant *sessionprofile.BackgroundGrant `json:"background_grant,omitempty"`
	Detail          string                          `json:"detail,omitempty"`
	ErrorCode       errorcode.Code                  `json:"error_code,omitempty"`
	ErrorKind       ErrorKind                       `json:"error_kind,omitempty"`
}

// CommandReceiptError preserves a typed mutation receipt when a caller cannot
// safely report success, including a non-terminal outcome or a failed
// post-commit observation. Callers can inspect Receipt and must not retry a
// committed operation merely because the observation failed.
type CommandReceiptError struct {
	Receipt CommandResult
	Err     error
}

func (e *CommandReceiptError) Error() string {
	if e == nil || e.Err == nil {
		return "controlclient: command receipt error"
	}
	return e.Err.Error()
}

func (e *CommandReceiptError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// CommandBackend executes already-authorized request-scoped commands.
type CommandBackend interface {
	ExecuteControlCommand(context.Context, Principal, Action, any) (CommandResult, error)
}

// CommandRecoveryBackend may prove a result from domain-owned durable evidence
// after the operation ledger contains only its intent. Recovery must be
// observational: it must never repeat an external or durable effect. The
// capability allowlist is evaluated from Control's canonical Action before
// the operation intent is created; unknown actions must return false.
type CommandRecoveryBackend interface {
	CanRecoverControlCommand(Action) bool
	RecoverControlCommand(context.Context, Principal, OperationIntent, any) (CommandResult, bool, error)
}

// CommandClient is the complete transport-neutral Control write contract.
type CommandClient interface {
	CreateSession(context.Context, Principal, CreateSessionRequest) (CommandResult, error)
	CloseSession(context.Context, Principal, CloseSessionRequest) (CommandResult, error)
	InterruptSession(context.Context, Principal, SessionInterruptRequest) (CommandResult, error)
	CompactSession(context.Context, Principal, CompactSessionRequest) (CommandResult, error)
	Prompt(context.Context, Principal, PromptRequest) (CommandResult, error)
	Steer(context.Context, Principal, SteerRequest) (CommandResult, error)
	Cancel(context.Context, Principal, CancelRequest) (CommandResult, error)
	ResolveApproval(context.Context, Principal, ResolveApprovalRequest) (CommandResult, error)
	AttachParticipant(context.Context, Principal, AttachParticipantRequest) (CommandResult, error)
	PromptParticipant(context.Context, Principal, PromptParticipantRequest) (CommandResult, error)
	CancelParticipant(context.Context, Principal, CancelParticipantRequest) (CommandResult, error)
	DetachParticipant(context.Context, Principal, DetachParticipantRequest) (CommandResult, error)
	Handoff(context.Context, Principal, HandoffRequest) (CommandResult, error)
}

// ParticipantStarter is the principal-aware server-side capability used to
// assemble the focused ParticipantClient exposed by AppServer transports.
type ParticipantStarter interface {
	StartParticipant(context.Context, Principal, StartParticipantRequest) (CommandResult, error)
}

func (o Outcome) Valid() bool {
	switch o {
	case OutcomeAccepted, OutcomeCommitted, OutcomeConflicted, OutcomeRejected, OutcomeUnknown:
		return true
	default:
		return false
	}
}

func NewOutcomeError(outcome Outcome, err error) error {
	if !outcome.Valid() {
		return fmt.Errorf("controlclient: invalid outcome %q: %w", outcome, err)
	}
	return &OutcomeError{Outcome: outcome, Err: err}
}

func commandOutcomeUnknown(result CommandResult, err error) bool {
	if result.Outcome == OutcomeUnknown {
		return true
	}
	var outcomeErr *OutcomeError
	if errors.As(err, &outcomeErr) && outcomeErr.Outcome == OutcomeUnknown {
		return true
	}
	return errorcode.CodeOf(err) == errorcode.UnknownOutcome
}

func commandReceiptOutcome(result CommandResult, err error) Outcome {
	if result.Outcome.Valid() {
		return result.Outcome
	}
	var outcomeErr *OutcomeError
	if errors.As(err, &outcomeErr) && outcomeErr.Outcome.Valid() {
		return outcomeErr.Outcome
	}
	if errorcode.CodeOf(err) == errorcode.UnknownOutcome {
		return OutcomeUnknown
	}
	return ""
}

// CommandMutationError normalizes transport and in-process command behavior.
// The in-process service may replay a persisted rejected result with a nil Go
// error, while HTTP clients return an OutcomeError for the same receipt.
func CommandMutationError(result CommandResult, err error) error {
	outcome := commandReceiptOutcome(result, err)
	if err == nil && (outcome == OutcomeAccepted || outcome == OutcomeCommitted) {
		return nil
	}
	if err == nil {
		detail := strings.TrimSpace(result.Detail)
		if detail == "" {
			if outcome == "" {
				detail = "command returned no terminal outcome"
			} else {
				detail = string(outcome)
			}
		}
		if outcome == "" {
			outcome = OutcomeUnknown
			result.Outcome = outcome
		}
		err = NewOutcomeError(outcome, errors.New(detail))
	}
	return &CommandReceiptError{Receipt: result, Err: err}
}

func unknownTurnAdmissionError(result CommandResult, err error) error {
	if err == nil {
		err = errorcode.New(errorcode.UnknownOutcome, "controlclient: turn admission outcome cannot be proven")
	}
	if result.Outcome == "" {
		result.Outcome = OutcomeUnknown
	}
	return &CommandReceiptError{Receipt: result, Err: err}
}
