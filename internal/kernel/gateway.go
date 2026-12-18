package kernel

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/control/plugin"
	"github.com/caelis-labs/caelis/internal/controlplane"
)

// SessionStore supplies the Session lifecycle, history and settings used by Gateway.
type SessionStore interface {
	session.Lifecycle
	session.Reader
	session.EventAppender
	session.StateStore
}

type Config struct {
	Sessions SessionStore
	Runtime  agent.Runtime
	// TurnStartGate is a Control-owned readiness barrier checked before any
	// main or participant Turn can mutate runtime state.
	TurnStartGate TurnStartGate
	// Control is injected by the product host; Gateway does not infer
	// orchestration authority from the execution Runtime.
	Control       controlplane.SessionControlPlane
	Resolver      TurnResolver
	RequestPolicy RequestPolicy
	// ExecutionValidator is injected by Control to validate the final assembled
	// request after surface defaults are applied and before Runtime starts.
	ExecutionValidator  ExecutionRequirementsValidator
	ApprovalScope       approvalModeResolver
	DefaultApprovalMode ApprovalMode
	// ApprovalApprover is the canonical automatic-approval authority.
	ApprovalApprover approval.Approver
	// ApprovalReviewer is a legacy injection compatibility path. Gateway adapts
	// it to ApprovalApprover only when no canonical Approver was supplied; it is
	// never populated from an Approver.
	ApprovalReviewer ApprovalReviewer
	// SubmissionReferences projects internal skill references and @file
	// before a turn reaches the model/runtime boundary.
	SubmissionReferences SubmissionReferenceProjector
	Clock                func() time.Time
	SessionStartHooks    []plugin.HookSpec
}

type Gateway struct {
	sessions             SessionStore
	runtime              agent.Runtime
	turnStartGate        TurnStartGate
	control              controlplane.SessionControlPlane
	resolver             TurnResolver
	request              RequestPolicy
	executionValidator   ExecutionRequirementsValidator
	approvalScope        approvalModeResolver
	defaultApprovalMode  ApprovalMode
	approvalApprover     approval.Approver
	approvalReviewer     ApprovalReviewer
	submissionReferences SubmissionReferenceProjector
	clock                func() time.Time
	sessionStartHooks    []plugin.HookSpec

	mu                   sync.Mutex
	approvalAccountingMu sync.Mutex
	active               map[string]*turnHandle
	turnAdmissionBlocks  map[string]uint64
	quiescing            bool
	activeChanged        chan struct{}
	approvals            map[string]*approvalCoordinator
	bindings             map[string]sessionBinding
	nextID               atomic.Uint64
}

// TurnStartGate blocks Turn creation until Control startup invariants hold.
type TurnStartGate interface {
	Wait(context.Context) error
}

// ExecutionRequirementsValidator checks a fully assembled local invocation
// after surface request defaults have been applied.
type ExecutionRequirementsValidator interface {
	ValidateExecutionRequest(agent.RunRequest) error
}

type sessionBinding struct {
	current         session.SessionRef
	surface         string
	actorKind       string
	actorID         string
	owner           string
	boundAt         time.Time
	updatedAt       time.Time
	expiresAt       time.Time
	lastHandleID    string
	lastRunID       string
	lastTurnID      string
	lastEventCursor string
}

func New(cfg Config) (*Gateway, error) {
	if cfg.Sessions == nil {
		return nil, fmt.Errorf("gateway: sessions service is required")
	}
	if cfg.Runtime == nil {
		return nil, fmt.Errorf("gateway: runtime is required")
	}
	if cfg.Resolver == nil {
		return nil, fmt.Errorf("gateway: turn resolver is required")
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.RequestPolicy == nil {
		cfg.RequestPolicy = defaultRequestPolicy{}
	}
	if cfg.ApprovalApprover == nil {
		if cfg.ApprovalReviewer != nil {
			cfg.ApprovalApprover = approval.ReviewerAdapter{Reviewer: cfg.ApprovalReviewer}
		} else {
			cfg.ApprovalApprover = denyingApprovalApprover{}
		}
	}
	return &Gateway{
		sessions:             cfg.Sessions,
		runtime:              cfg.Runtime,
		turnStartGate:        cfg.TurnStartGate,
		control:              cfg.Control,
		resolver:             cfg.Resolver,
		request:              cfg.RequestPolicy,
		executionValidator:   cfg.ExecutionValidator,
		approvalScope:        cfg.ApprovalScope,
		defaultApprovalMode:  NormalizeApprovalMode(string(cfg.DefaultApprovalMode)),
		approvalApprover:     cfg.ApprovalApprover,
		approvalReviewer:     cfg.ApprovalReviewer,
		submissionReferences: cfg.SubmissionReferences,
		clock:                cfg.Clock,
		sessionStartHooks:    cfg.SessionStartHooks,
		active:               map[string]*turnHandle{},
		turnAdmissionBlocks:  map[string]uint64{},
		activeChanged:        make(chan struct{}),
		approvals:            map[string]*approvalCoordinator{},
		bindings:             map[string]sessionBinding{},
	}, nil
}

// Resolve a binding once so the Session checked by Control is also the
// one used to attach a participant or start a Turn. A global gate still
// runs before any Session I/O.
func (g *Gateway) turnStartTarget(ctx context.Context, ref session.SessionRef, bindingKey string) (session.SessionRef, error) {
	scoped, ok := g.turnStartGate.(interface {
		WaitSession(context.Context, session.SessionRef) error
	})
	if !ok && g.turnStartGate != nil {
		if err := g.turnStartGate.Wait(ctx); err != nil {
			return session.SessionRef{}, err
		}
	}
	target, err := g.sessionTarget(ref, bindingKey)
	if err != nil {
		return session.SessionRef{}, err
	}
	if ok {
		if err := scoped.WaitSession(ctx, target); err != nil {
			return session.SessionRef{}, err
		}
	}
	return target, nil
}

func (g *Gateway) sessionApprovals(ref session.SessionRef) *approvalCoordinator {
	if g == nil {
		return nil
	}
	ref = session.NormalizeSessionRef(ref)
	g.mu.Lock()
	defer g.mu.Unlock()
	coordinator := g.approvals[ref.SessionID]
	if coordinator == nil {
		coordinator = newApprovalCoordinator(ref)
		g.approvals[ref.SessionID] = coordinator
	}
	return coordinator
}

func (g *Gateway) Terminals() task.TerminalController {
	if g == nil || g.runtime == nil {
		return nil
	}
	provider, ok := g.runtime.(task.TerminalProvider)
	if !ok {
		return nil
	}
	return provider.Terminals()
}

// Resolver returns the underlying *AssemblyResolver if the gateway's
// TurnResolver is one. Returns nil otherwise.
func (g *Gateway) Resolver() *AssemblyResolver {
	if g == nil {
		return nil
	}
	r, _ := g.resolver.(*AssemblyResolver)
	return r
}

// ResolveCompaction resolves the model assembly needed by canonical
// compaction. A source-bound resolver may implement this separately so a
// Control operation never fabricates a work-bearing Turn source.
func (g *Gateway) ResolveCompaction(ctx context.Context, ref session.SessionRef) (ResolvedTurn, error) {
	if g == nil || g.resolver == nil {
		return ResolvedTurn{}, fmt.Errorf("gateway: turn resolver is unavailable")
	}
	var resolved ResolvedTurn
	var err error
	if resolver, ok := g.resolver.(interface {
		ResolveCompaction(context.Context, session.SessionRef) (ResolvedTurn, error)
	}); ok {
		resolved, err = resolver.ResolveCompaction(ctx, ref)
	} else {
		resolved, err = g.resolver.ResolveTurn(ctx, TurnIntent{SessionRef: ref})
	}
	if err != nil {
		return ResolvedTurn{}, err
	}
	resolved.RunRequest.Request = resolved.RunRequest.Request.WithDefaults(g.requestOptions(BeginTurnRequest{SessionRef: ref}))
	return resolved, nil
}

func (g *Gateway) Interrupt(ctx context.Context, req InterruptRequest) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ref, err := g.interruptTarget(req)
	if err != nil {
		return err
	}
	g.mu.Lock()
	handle, ok := g.active[ref.SessionID]
	if ok && handle != nil && !interruptMatchesHandle(req, handle) {
		g.mu.Unlock()
		return &Error{
			Kind: KindConflict, Code: CodeActiveRunConflict, UserVisible: true,
			Message: "gateway: active run does not match interrupt target",
		}
	}
	g.mu.Unlock()
	if !ok || handle == nil {
		return &Error{
			Kind:        KindConflict,
			Code:        CodeNoActiveRun,
			UserVisible: true,
			Message:     "gateway: session has no active run",
		}
	}
	if !handle.Cancel().Cancelled() {
		return &Error{
			Kind:        KindConflict,
			Code:        CodeNoActiveRun,
			UserVisible: true,
			Message:     "gateway: session has no active run",
		}
	}
	return nil
}

func interruptMatchesHandle(req InterruptRequest, handle *turnHandle) bool {
	if handle == nil {
		return false
	}
	if value := strings.TrimSpace(req.HandleID); value != "" && value != handle.HandleID() {
		return false
	}
	if value := strings.TrimSpace(req.RunID); value != "" && value != handle.RunID() {
		return false
	}
	if value := strings.TrimSpace(req.TurnID); value != "" && value != handle.TurnID() {
		return false
	}
	if req.Kind != "" && req.Kind != handle.ActiveKind() {
		return false
	}
	if value := strings.TrimSpace(req.ParticipantID); value != "" && value != handle.ParticipantID() {
		return false
	}
	return true
}
