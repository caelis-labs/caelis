package tuiapp

// control_service_bridge.go bridges focused controlprompt contracts into TUI
// Config callback fields.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/control/agentbinding"
	controlagents "github.com/caelis-labs/caelis/control/agents"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	controlstatus "github.com/caelis-labs/caelis/control/status"
	"github.com/caelis-labs/caelis/internal/controlprompt"
	"github.com/caelis-labs/caelis/surfaces/internal/promptview"
)

// ProgramSender is set after the tea.Program is created so that the
// ExecuteLine goroutine can send intermediate TUI messages.
type ProgramSender struct {
	Send              func(tea.Msg)
	mu                sync.Mutex
	ctx               context.Context
	cancel            context.CancelFunc
	nextRunID         uint64
	viewGeneration    uint64
	viewSessionID     string
	viewCancel        context.CancelFunc
	resumeSession     func(context.Context, string) (controlprompt.SessionSnapshot, error)
	recoveryCancel    context.CancelFunc
	sessionCommands   sync.Mutex
	statusReads       sync.Mutex
	runCancels        []activeRunCancel
	forwarders        sync.WaitGroup
	closed            atomic.Bool
	droppedAfterClose atomic.Uint64
}

type activeRunCancel struct {
	id         uint64
	cancel     context.CancelFunc
	interrupt  context.CancelFunc
	generation uint64
	admitting  bool
}

type programSenderBoundContextKey struct{}
type programSenderRunContextKey struct{}

const programSenderCloseTimeout = 250 * time.Millisecond

// resumeReplayTranscriptBatchSize bounds one Bubble Tea update while a large
// Session history is projected. Each batch is a separate message so keyboard
// and resize input can be scheduled between replay mutations.
const resumeReplayTranscriptBatchSize = 64

func (s *ProgramSender) sendFunc() func(tea.Msg) {
	if s == nil {
		return nil
	}
	_, generation := s.sessionView()
	return s.sessionSend(generation)
}

func (s *ProgramSender) SendMsg(msg tea.Msg) {
	if s == nil {
		return
	}
	if s.closed.Load() {
		s.droppedAfterClose.Add(1)
		return
	}
	if s.Send != nil {
		s.Send(msg)
	}
}

func (s *ProgramSender) Close() {
	if s == nil {
		return
	}
	if s.closed.Swap(true) {
		return
	}
	s.mu.Lock()
	cancel := s.cancel
	runCancels := append([]activeRunCancel(nil), s.runCancels...)
	s.runCancels = nil
	s.mu.Unlock()
	for _, run := range runCancels {
		if run.cancel != nil {
			run.cancel()
		}
	}
	if cancel != nil {
		cancel()
	}
	s.waitForwarders(programSenderCloseTimeout)
}

func (s *ProgramSender) DroppedAfterClose() uint64 {
	if s == nil {
		return 0
	}
	return s.droppedAfterClose.Load()
}

func (s *ProgramSender) bindContext(parent context.Context) context.Context {
	parent = contextOrBackground(parent)
	if s == nil {
		return parent
	}
	if bound, ok := parent.Value(programSenderBoundContextKey{}).(*ProgramSender); ok && bound == s {
		return parent
	}
	return s.observationContext(parent)
}

// observationContext returns the Program-lifetime feed context. Esc interrupt
// must cancel the Host turn, not this observation.
func (s *ProgramSender) observationContext(parent context.Context) context.Context {
	parent = contextOrBackground(parent)
	if s == nil {
		return parent
	}
	if s.closed.Load() {
		ctx, cancel := context.WithCancel(parent)
		cancel()
		return ctx
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx == nil {
		s.ctx, s.cancel = context.WithCancel(parent)
		s.ctx = context.WithValue(s.ctx, programSenderBoundContextKey{}, s)
	}
	return s.ctx
}

func (s *ProgramSender) beginRunContext(parent context.Context) (context.Context, func()) {
	parent = contextOrBackground(parent)
	if s == nil {
		return parent, func() {}
	}
	base := s.bindContext(parent)
	ctx, cancelCause := context.WithCancelCause(base)
	cancel := func() { cancelCause(context.Canceled) }
	s.mu.Lock()
	if s.closed.Load() {
		s.mu.Unlock()
		cancel()
		return ctx, func() {}
	}
	s.nextRunID++
	id := s.nextRunID
	s.runCancels = append(s.runCancels, activeRunCancel{
		id: id, cancel: cancel, admitting: true, generation: s.viewGeneration,
		interrupt: func() { cancelCause(controlprompt.ErrUserInterrupt) },
	})
	s.mu.Unlock()
	ctx = context.WithValue(ctx, programSenderRunContextKey{}, id)
	return ctx, func() {
		s.mu.Lock()
		for i, run := range s.runCancels {
			if run.id == id {
				s.runCancels = append(s.runCancels[:i], s.runCancels[i+1:]...)
				break
			}
		}
		s.mu.Unlock()
		cancel()
	}
}

// markRunAdmitted prevents the local Esc fallback from pretending it stopped
// an already-addressable Host Turn. From this point onward only Control's
// Interrupt may report acceptance; observation remains attached.
func (s *ProgramSender) markRunAdmitted(ctx context.Context) {
	if s == nil || ctx == nil {
		return
	}
	id, _ := ctx.Value(programSenderRunContextKey{}).(uint64)
	if id == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.runCancels {
		if s.runCancels[i].id == id {
			s.runCancels[i].admitting = false
			return
		}
	}
}

// CancelPendingRuns aborts only requests that have not returned an
// addressable Turn. Live Turn observation is Program-scoped and is never
// detached by this fallback.
func (s *ProgramSender) CancelPendingRuns() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.runCancels))
	for _, run := range s.runCancels {
		if run.admitting && run.generation == s.viewGeneration && run.interrupt != nil {
			cancels = append(cancels, run.interrupt)
		}
	}
	s.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	return len(cancels) > 0
}

func (s *ProgramSender) beginForwarder() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	if s.closed.Load() {
		s.mu.Unlock()
		return false
	}
	s.forwarders.Add(1)
	s.mu.Unlock()
	return true
}

func (s *ProgramSender) startForwarder(fn func()) bool {
	if fn == nil || !s.beginForwarder() {
		return false
	}
	go func() {
		defer s.forwarders.Done()
		fn()
	}()
	return true
}

func (s *ProgramSender) waitForwarders(timeout time.Duration) bool {
	if s == nil {
		return true
	}
	done := make(chan struct{})
	go func() {
		s.forwarders.Wait()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return true
	}
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// ControlServices is the consumer-owned set of Control facets required by the
// TUI. ACP onboarding remains separate from this presentation-only aggregate.
type ControlServices interface {
	controlprompt.RouterService
	controlprompt.RunningPromptAdmissionProvider
	WorkspaceDir() string
	Interrupt(context.Context) error
	Connect(context.Context, controlprompt.ConnectConfig) (controlstatus.StatusSnapshot, error)
	DeleteModels(context.Context, []string) ([]string, error)
	controlprompt.SessionModeService
	controlprompt.CompletionService
	controlprompt.PluginService
	controlagents.Connector
	agentbinding.Service
}

// ConfigFromControlService populates Config callbacks from Control services.
// When sender is non-nil, its Send field is populated after Program creation
// but before the user can trigger ExecuteLine.
func ConfigFromControlService(service ControlServices, sender *ProgramSender, base Config) Config {
	base.ControlService = service
	if base.StreamTickInterval <= 0 {
		base.StreamTickInterval = streamSmoothingTickIntervalDefault
	}
	ctx := contextOrBackground(base.Context)
	if sender != nil {
		ctx = sender.bindContext(ctx)
		base.Context = ctx
		base.ProgramSender = sender
		sender.resumeSession = service.ResumeSession
	}
	initial := agentSlashSnapshot(ctx, service, base.Commands)
	base.Commands = initial.Commands
	base.controllerConfig, base.controllerEpoch = initial.controllerConfig, initial.controllerEpoch
	for name, detail := range initial.Details {
		if base.CommandDetails == nil {
			base.CommandDetails = map[string]string{}
		}
		base.CommandDetails[name] = detail
	}
	promptRouterFactory := base.PromptRouterFactory
	var cachedModeLabel string
	var cachedStatusView StatusViewModel
	var cachedStatusUsage controlstatus.StatusUsage
	var statusCacheMu sync.Mutex

	if base.ExecuteLine == nil {
		runExecuteLine := func(sub Submission) executeLineResult {
			runCtx := sub.requestContext
			if runCtx == nil {
				runCtx = ctx
			} else if err := runCtx.Err(); err != nil {
				if wizardSubmissionCanceledByUser(runCtx, err) {
					return executeLineResult{completion: TaskResultMsg{Interrupted: true}}
				}
				return executeLineResult{completion: TaskResultMsg{Err: err}}
			}
			finish := func() {}
			if sender != nil {
				runCtx, finish = sender.beginRunContext(runCtx)
			}
			defer finish()
			if sender != nil {
				if _, ok := service.(interface{ SessionID() string }); ok {
					if isSessionSelectionLine(sub.Text) {
						sender.cancelSessionRecovery()
					}
					sender.sessionCommands.Lock()
					defer sender.sessionCommands.Unlock()
					_, generation := sender.sessionView()
					if generation != sub.viewGeneration && !isSessionSelectionLine(sub.Text) {
						return executeLineResult{undispatched: &submissionUndispatchedMsg{localID: sub.localID, operationID: sub.OperationID}}
					}
				}
			}
			result := executeLineViaControlServiceWithContextResult(runCtx, service, sender, sub, promptRouterFactory)
			if sub.requestContext != nil && wizardSubmissionCanceledByUser(runCtx, result.completion.Err) {
				result.completion.Err = nil
				result.completion.Interrupted = true
			}
			return result
		}
		base.ExecuteLine = func(sub Submission) TaskResultMsg {
			return runExecuteLine(sub).completion
		}
		base.executeLineCmd = func(sub Submission) tea.Msg {
			return runExecuteLine(sub).commandMessage()
		}
	}
	if base.CanSubmitRunningPrompt == nil {
		base.CanSubmitRunningPrompt = service.CanSubmitRunningPrompt
	}

	if base.RefreshStatus == nil {
		base.RefreshStatus = func() (string, string) {
			status, err := refreshStatusSnapshot(ctx, service)
			if err != nil {
				statusCacheMu.Lock()
				cachedModeLabel = ""
				cachedStatusView = StatusViewModel{}
				cachedStatusUsage = controlstatus.StatusUsage{}
				statusCacheMu.Unlock()
				return "not configured", ""
			}
			statusCacheMu.Lock()
			cachedModeLabel = strings.TrimSpace(status.Session.ModeLabel)
			cachedStatusView = statusViewModelFromSnapshot(status)
			cachedStatusUsage = status.Usage
			statusCacheMu.Unlock()
			return statusModelDisplay(status.ModelStatus.Display), promptview.FormatContextUsage(status.Usage.TotalTokens, status.Usage.ContextWindowTokens)
		}
	}
	if base.RefreshStatusUsage == nil {
		base.RefreshStatusUsage = func() controlstatus.StatusUsage {
			statusCacheMu.Lock()
			defer statusCacheMu.Unlock()
			return cachedStatusUsage
		}
	}
	if base.RefreshStatusView == nil {
		base.RefreshStatusView = func() StatusViewModel {
			statusCacheMu.Lock()
			defer statusCacheMu.Unlock()
			return cachedStatusView
		}
	}
	if base.ModeLabel == nil {
		base.ModeLabel = func() string {
			statusCacheMu.Lock()
			defer statusCacheMu.Unlock()
			return cachedModeLabel
		}
	}

	if base.RefreshWorkspace == nil {
		base.RefreshWorkspace = func() string {
			return service.WorkspaceDir()
		}
	}

	if base.FileComplete == nil {
		base.FileComplete = func(requestCtx context.Context, query string, limit int) ([]CompletionCandidate, error) {
			candidates, err := service.CompleteFile(contextOrBackground(requestCtx), query, limit)
			if err != nil {
				return nil, err
			}
			out := make([]CompletionCandidate, len(candidates))
			for i, c := range candidates {
				out[i] = CompletionCandidate{
					Value:   c.Value,
					Display: c.Display,
					Kind:    c.Kind,
					Detail:  c.Detail,
					Path:    c.Path,
				}
			}
			return out, nil
		}
	}

	if base.SkillComplete == nil {
		base.SkillComplete = func(query string, limit int) ([]CompletionCandidate, error) {
			candidates, err := service.CompleteSkill(ctx, query, limit)
			if err != nil {
				return nil, err
			}
			out := make([]CompletionCandidate, len(candidates))
			for i, c := range candidates {
				out[i] = CompletionCandidate{
					Value:   c.Value,
					Display: c.Display,
					Kind:    c.Kind,
					Detail:  c.Detail,
					Path:    c.Path,
				}
			}
			return out, nil
		}
	}

	if base.ListSessions == nil {
		base.ListSessions = sessionListLoader(service)
	}
	if pins, ok := service.(appserver.SessionPinClient); ok {
		base.SetSessionPinned = pins.SetSessionPinned
	}
	if workbench, ok := service.(appserver.SessionWorkbenchClient); ok {
		base.SessionWorkbench = workbench.ListSessionWorkbench
		base.AcknowledgeSessionRead = workbench.AcknowledgeSessionRead
	}

	if base.SlashArgComplete == nil {
		base.SlashArgComplete = func(requestCtx context.Context, command string, query string, limit int) ([]SlashArgCandidate, error) {
			candidates, err := service.CompleteSlashArg(contextOrBackground(requestCtx), command, query, limit)
			if err != nil {
				return nil, err
			}
			// TUI owns this fallback for Hosts with only the original source menu;
			// remove it when those Hosts are no longer supported.
			if command == "connect-presets" && query == "" && len(candidates) == 0 {
				candidates, err = service.CompleteSlashArg(contextOrBackground(requestCtx), "connect", query, limit)
				if err != nil {
					return nil, err
				}
			}
			out := make([]SlashArgCandidate, len(candidates))
			for i, c := range candidates {
				out[i] = SlashArgCandidate{
					Value:                 c.Value,
					Display:               c.Display,
					Detail:                c.Detail,
					NoAuth:                c.NoAuth,
					ModelConfigID:         c.ModelConfigID,
					ModelSelection:        c.ModelSelection,
					ModelMetadataComplete: c.ModelMetadataComplete,
					ModelImageInputKnown:  c.ModelImageInputKnown,
				}
			}
			return out, nil
		}
	}

	if addressed, ok := service.(interface {
		InterruptSession(context.Context, string) error
	}); ok {
		base.cancelSession = func(sessionID string) bool {
			return addressed.InterruptSession(ctx, sessionID) == nil
		}
	}
	if base.CancelRunning == nil {
		base.CancelRunning = func() bool {
			// Ask Control to cancel the Host turn. Observation stays on the
			// Program-lifetime context so the cancelled lifecycle can still arrive.
			if service.Interrupt(ctx) == nil {
				return true
			}
			return sender != nil && sender.CancelPendingRuns()
		}
	}

	if base.ToggleMode == nil {
		base.ToggleMode = func() (string, error) {
			status, err := service.CycleSessionMode(ctx)
			if err != nil {
				return "", err
			}
			return controlprompt.ModeToggleHint(status), nil
		}
	}

	if base.WriteClipboardText == nil {
		base.WriteClipboardText = defaultWriteClipboardText
	}

	if base.PasteClipboardImage == nil {
		base.systemClipboardImages = readClipboardImage
	}

	return base
}

func refreshStatusSnapshot(ctx context.Context, service controlprompt.StatusService) (controlstatus.StatusSnapshot, error) {
	if lightweight, ok := service.(controlprompt.LightweightStatusProvider); ok {
		return lightweight.LightweightStatus(ctx)
	}
	return service.Status(ctx)
}

// ---------------------------------------------------------------------------
// ExecuteLine: the single submission entry point
// ---------------------------------------------------------------------------

type executeLineResult struct {
	completion   TaskResultMsg
	queued       bool
	undispatched *submissionUndispatchedMsg
}

func (r executeLineResult) commandMessage() tea.Msg {
	if r.undispatched != nil {
		return *r.undispatched
	}
	if r.queued {
		return nil
	}
	return r.completion
}

func executeLineViaControlServiceWithContextResult(ctx context.Context, service ControlServices, sender *ProgramSender, sub Submission, routerFactory controlprompt.RouterFactory) executeLineResult {
	// Keep the executeLine run context for Route/Submit. Live observation is
	// rebound onto the Program context inside the event-stream forwarder.
	ctx = contextOrBackground(ctx)
	if routerFactory == nil {
		return executeLineResult{completion: TaskResultMsg{Err: fmt.Errorf("control prompt router factory is required")}}
	}

	router := routerFactory(controlprompt.RouterConfig{
		Service: service,
		CommandNames: func(ctx context.Context, service controlprompt.RouterService) []string {
			return appendAgentSlashCommandsWithContext(ctx, service, DefaultCommands())
		},
		PrivateSlashHandler: func(ctx context.Context, req controlprompt.PrivateSlashRequest) (controlprompt.Result, bool, error) {
			result, ok := executeTUIPrivateSlashCommandWithContext(ctx, service, sender, req.Command, req.Args)
			if !ok {
				return controlprompt.Result{}, false, nil
			}
			return controlprompt.Result{
				Handled:             true,
				SuppressTurnDivider: result.completion.SuppressTurnDivider,
				PrivateResult:       result,
			}, true, nil
		},
	})
	if router == nil {
		return executeLineResult{completion: TaskResultMsg{Err: fmt.Errorf("control prompt router factory returned nil")}}
	}
	displayText := strings.TrimSpace(firstNonEmpty(sub.DisplayText, sub.Text))
	op := appserver.InputOperation{ID: sub.OperationID, ExpectedTarget: sub.expectedTarget}
	if sender != nil && op.ID != "" {
		op.OnReceipt = func(r appserver.CommandResult) { sender.SendMsg(inputReceiptMsg{result: r}) }
	}
	promptResult, err := router.Route(ctx, controlprompt.Request{
		Submission: controlprompt.Submission{
			Operation:   op,
			Text:        sub.Text,
			DisplayText: displayText,
			Mode:        sub.Mode,
			Attachments: convertAttachments(sub.Attachments),
		},
		NewSessionWorkspace: sub.newSessionWorkspace,
		BeforeCommand: func(context.Context) error {
			if sender != nil && op.ID != "" {
				sender.SendMsg(localCommandRoutedMsg(op.ID))
			}
			if sender != nil && sub.controlCommandEcho != "" {
				sender.sessionSend(sub.viewGeneration)(localSlashEchoMsg(sub.controlCommandEcho))
			}
			return nil
		},
		Progress: func(text string) {
			if send := sender.sendFunc(); send != nil {
				send(SlashNoticeMsg{Text: text})
			}
		},
	})
	if err != nil {
		if sender != nil {
			sender.markRunAdmitted(ctx)
		}
		if errors.Is(err, context.Canceled) {
			return executeLineResult{completion: TaskResultMsg{Interrupted: true}}
		}
		if promptResult.SlashResult != nil && promptResult.SlashResult.Kind == controlprompt.SlashCommandResultDoctor && sender != nil && sender.Send != nil {
			// The report carries the failed repair receipt. Display it once as a
			// diagnostic command result rather than adding a second turn failure.
			return executeControlPromptResult(ctx, service, sender, promptResult)
		}
		return executeLineResult{completion: TaskResultMsg{Err: err}}
	}
	if privateResult, ok := promptResult.PrivateResult.(executeLineResult); ok {
		if sender != nil {
			sender.markRunAdmitted(ctx)
		}
		return privateResult
	}
	if promptResult.Handled {
		if sender != nil {
			sender.markRunAdmitted(ctx)
		}
		return executeControlPromptResult(ctx, service, sender, promptResult)
	}

	// Router-declined slash input falls back to a normal prompt submission.
	submitText := strings.TrimSpace(sub.Text)
	turn, err := service.Submit(ctx, controlprompt.Submission{
		Operation:   op,
		Text:        submitText,
		DisplayText: displayText,
		Mode:        sub.Mode,
		Attachments: convertAttachments(sub.Attachments),
	})
	if sender != nil {
		sender.markRunAdmitted(ctx)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return executeLineResult{completion: TaskResultMsg{Interrupted: true}}
		}
		return executeLineResult{completion: TaskResultMsg{Err: controlprompt.FriendlyCommandError("submit", err)}}
	}
	if turn == nil {
		return executeLineResult{completion: TaskResultMsg{ContinueRunning: true, SuppressTurnDivider: true}}
	}
	if observed, ok := attachAdmittedSession(ctx, service, sender, turn); ok {
		return observed
	}
	defer turn.Close()

	send := sender.sendFunc()
	if send != nil {
		return forwardTurnEventStream(ctx, turn, sender)
	} else {
		for range turn.Events() {
		}
	}

	return executeLineResult{completion: TaskResultMsg{}}
}

func executeControlPromptResult(ctx context.Context, service ControlServices, sender *ProgramSender, result controlprompt.Result) executeLineResult {
	send := sender.sendFunc()
	if child := result.ParticipantTask; child != nil && child.TaskID != "" && sender != nil {
		selected, _ := sender.sessionView()
		if selected == "" {
			snapshot, err := service.ResumeSession(ctx, child.SessionID)
			if err != nil {
				return executeLineResult{completion: TaskResultMsg{Err: err}}
			}
			if snapshot.Reconnect == nil {
				return executeLineResult{completion: TaskResultMsg{Err: fmt.Errorf("participant Session observation is unavailable")}}
			}
			observeSelectedSession(ctx, sender, snapshot.Reconnect, true)
		}
		_, generation := sender.sessionView()
		sender.sessionSend(generation)(participantTaskFocusMsg{
			sessionID: child.SessionID,
			taskID:    child.TaskID,
			receipt:   child.InputReceipt,
		})
	}
	if result.Reconnect != nil {
		if sender != nil {
			observed := observeSelectedSession(ctx, sender, result.Reconnect, false)
			if result.RefreshCommands && service != nil {
				refreshAgentSlashCommandsViaSendWithContext(ctx, service, sender.sendFunc())
			}
			return observed
		}
		defer result.Reconnect.Close()
		if err := streamReconnectBackfill(ctx, result.Reconnect, nil); err != nil {
			return executeLineResult{completion: TaskResultMsg{Err: controlprompt.FriendlyCommandError("resume session feed", err)}}
		}
		return executeLineResult{completion: TaskResultMsg{SuppressTurnDivider: result.SuppressTurnDivider}}
	} else if result.ClearHistory && sender != nil {
		_, generation := sender.replaceSessionView(ctx, "")
		sender.SendMsg(sessionViewStartMsg{generation: generation})
		send = sender.sessionSend(generation)
		// An empty selection has no history feed to provide its commit boundary.
		send(sessionHistoryReadyMsg{})
	}
	for _, event := range result.Events {
		if send == nil {
			continue
		}
		if event.Kind == eventstream.KindNotice {
			sendControlSlashNotice(send, event)
			continue
		}
		send(event)
	}
	if result.SlashResult != nil && send != nil {
		send(SlashCommandResultMsg{Result: *result.SlashResult})
	}
	if result.StatusUpdate != nil {
		sendStatusUpdate(send, *result.StatusUpdate)
	}
	if result.RefreshStatus && send != nil {
		send(statusRefreshRequestMsg{})
	}
	if result.RefreshCommands {
		refreshAgentSlashCommandsViaSendWithContext(ctx, service, send)
	}
	if result.Turn != nil {
		if observed, ok := attachAdmittedSession(ctx, service, sender, result.Turn); ok {
			return observed
		}
		return runSubagentTurn(ctx, sender, result.Turn)
	}
	if result.ContinueRunning {
		return executeLineResult{completion: TaskResultMsg{ContinueRunning: true, SuppressTurnDivider: true}}
	}
	return executeLineResult{completion: TaskResultMsg{SuppressTurnDivider: result.SuppressTurnDivider}}
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func appendAgentSlashCommandsWithContext(ctx context.Context, service controlprompt.RouterService, commands []string) []string {
	return agentSlashSnapshot(ctx, service, commands).Commands
}

func profileCommandDetailsWithContext(ctx context.Context, service controlprompt.RouterService) map[string]string {
	return agentSlashSnapshot(ctx, service, nil).Details
}

var slashSnapshotSequence atomic.Uint64

func agentSlashSnapshot(ctx context.Context, service controlprompt.RouterService, commands []string) SetCommandsMsg {
	sequence := slashSnapshotSequence.Add(1)
	ctx = contextOrBackground(ctx)
	if len(commands) == 0 {
		commands = DefaultCommands()
	}
	details := map[string]string{}
	configs := map[string]controlprompt.ControllerConfigCommand{}
	if service == nil {
		return SetCommandsMsg{Commands: commands, Details: details, controllerConfig: configs, catalogSequence: sequence}
	}
	status, err := service.AgentStatus(ctx)
	if err != nil {
		status = controlprompt.AgentStatusSnapshot{}
	}
	host := controlprompt.ReadHostAgentSlashes(ctx, service, status, nil)
	commands = host.AppendTo(commands)
	for _, handle := range host.Bound {
		details[string(handle.Definition.Handle)] = agentProfileCommandDetail(handle)
	}
	for _, name := range host.RunNames {
		agent, handle, ok := controlagents.ParseRunName(name)
		if !ok {
			continue
		}
		details[name] = fmt.Sprintf("Continue /%s as %s", agent, handle)
		if _, configured := details[handle]; !configured && slices.Contains(host.RunNames, handle) && !controlprompt.IsKnown(handle) {
			details[handle] = details[name]
		}
	}
	if err == nil {
		commands = controlprompt.AppendControllerSlash(commands, status, host)
		for name, wire := range controlprompt.ControllerAgentSlashes(status, host) {
			details[name] = compactSingleLine(status.ControllerCommandDetails[wire])
		}
		for _, config := range controlprompt.ControllerConfigCommands(status, host) {
			configs[config.Name] = config
			label := firstNonEmpty(config.Option.Name, config.Option.ID)
			if current := controlprompt.ControllerConfigLabel(config.Option); current != "" {
				label += " · " + current
			}
			details[config.Name] = label
		}
	} else {
		commands = controlprompt.WithoutNames(commands, "compact")
	}
	return SetCommandsMsg{Commands: commands, Details: details, controllerConfig: configs, controllerEpoch: status.ControllerEpoch, catalogSequence: sequence}
}

func refreshAgentSlashCommandsViaSendWithContext(ctx context.Context, service controlprompt.RouterService, send func(tea.Msg)) {
	if send != nil {
		send(agentSlashSnapshot(ctx, service, nil))
	}
}

func sendStatusUpdate(send func(tea.Msg), status controlstatus.StatusSnapshot) {
	if send != nil {
		send(SetStatusMsg{
			Workspace:            status.Session.Workspace,
			Model:                statusModelDisplay(status.ModelStatus.Display),
			Context:              promptview.FormatContextUsage(status.Usage.TotalTokens, status.Usage.ContextWindowTokens),
			TotalTokens:          status.Usage.TotalTokens,
			ContextWindowTokens:  status.Usage.ContextWindowTokens,
			HasUsage:             statusContextUsageAvailable(status.Usage),
			UsageReplace:         status.Usage.ContextUsageReplace,
			UsageControllerEpoch: strings.TrimSpace(status.Usage.ContextUsageControllerEpoch),
			ModeLabel:            strings.TrimSpace(status.Session.ModeLabel),
			Status:               statusViewModelFromSnapshot(status),
		})
	}
}

func statusContextUsageAvailable(usage controlstatus.StatusUsage) bool {
	return usage.ContextUsageAvailable
}

func statusModelDisplay(model string) string {
	return normalizeStatusModel(model)
}

func approvalCommandPreview(raw map[string]any) string {
	if len(raw) == 0 {
		return ""
	}
	if preview := approvalKnownInputPreview(raw); preview != "" {
		return preview
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return ""
	}
	return compactString(string(data), 240)
}

type approvalSubmitter interface {
	SubmitApproval(context.Context, controlprompt.ApprovalDecision) error
}

func sendApprovalPrompt(ctx context.Context, turn approvalSubmitter, req *approvalPayload, send func(tea.Msg)) {
	if turn == nil || req == nil || send == nil {
		return
	}
	responses := make(chan PromptResponse, 1)
	ctx, cancel := context.WithCancel(contextOrBackground(ctx))
	prompt := approvalToPromptRequest(req, responses)
	prompt.ApprovalRequestID = string(req.RequestID)
	prompt.dismiss = cancel
	send(prompt)
	go func() {
		defer cancel()
		awaitApprovalPrompt(ctx, turn, req, responses, send)
	}()
}

func awaitApprovalPrompt(ctx context.Context, turn approvalSubmitter, req *approvalPayload, responses <-chan PromptResponse, send func(tea.Msg)) {
	ctx = contextOrBackground(ctx)
	var response PromptResponse
	select {
	case <-ctx.Done():
		return
	case next, ok := <-responses:
		if !ok {
			return
		}
		response = next
	}
	if ctx.Err() != nil {
		return
	}
	decision := approvalDecisionFromPrompt(req, response)
	if err := turn.SubmitApproval(ctx, decision); err != nil {
		if send != nil && ctx.Err() == nil {
			send(LogChunkMsg{Chunk: fmt.Sprintf("approval submit failed: %v\n", err)})
		}
	}
}

func approvalDecisionFromPrompt(req *approvalPayload, response PromptResponse) controlprompt.ApprovalDecision {
	requestID := eventstream.ApprovalRequestID("")
	if req != nil {
		requestID = req.RequestID
	}
	selected := strings.TrimSpace(response.Line)
	if response.Err != nil || selected == "" {
		return rejectionApprovalDecision(req)
	}
	if req != nil && len(req.Options) > 0 {
		option, decision, err := approval.ResolveStrictOption(strictApprovalOptions(req.Options), selected)
		if err != nil {
			return rejectionApprovalDecision(req)
		}
		return controlprompt.ApprovalDecision{
			RequestID: req.RequestID,
			Outcome:   approvalStatusSelected,
			OptionID:  option.ID,
			Approved:  decision == approval.OptionDecisionAllow,
		}
	}
	switch strings.ToLower(selected) {
	case "approve", "allow", "yes", "y":
		return controlprompt.ApprovalDecision{RequestID: requestID, Outcome: approvalStatusApproved, Approved: true}
	default:
		return rejectionApprovalDecision(req)
	}
}

func rejectionApprovalDecision(req *approvalPayload) controlprompt.ApprovalDecision {
	if req != nil {
		optionID, ok, err := approval.StrictOptionIDForDecision(strictApprovalOptions(req.Options), approval.OptionDecisionDeny)
		if err == nil && ok {
			return controlprompt.ApprovalDecision{
				RequestID: req.RequestID,
				Outcome:   approvalStatusSelected,
				OptionID:  optionID,
				Approved:  false,
			}
		}
	}
	requestID := eventstream.ApprovalRequestID("")
	if req != nil {
		requestID = req.RequestID
	}
	return controlprompt.ApprovalDecision{RequestID: requestID, Outcome: approvalStatusRejected, Approved: false}
}

func strictApprovalOptions(options []approvalOption) []approval.Option {
	out := make([]approval.Option, 0, len(options))
	for _, option := range options {
		out = append(out, approval.Option{ID: option.ID, Name: option.Name, Kind: option.Kind})
	}
	return out
}
