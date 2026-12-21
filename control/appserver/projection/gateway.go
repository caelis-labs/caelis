package projection

import (
	"strings"

	agentsdk "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/names"
	"github.com/caelis-labs/caelis/control/acppermission"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/control/appserver/internal/eventmeta"
	"github.com/caelis-labs/caelis/control/display"
)

// ProjectSessionEventEnvelope projects one canonical session event into
// ACP-native client envelopes using the supplied envelope metadata as the
// transport context.
func ProjectSessionEventEnvelope(base eventstream.Envelope, event *session.Event) []eventstream.Envelope {
	return projectSessionEventEnvelope(base, event)
}

// DurableSessionResultSequence returns the position of a committed main reply
// that projects as visible assistant content.
func DurableSessionResultSequence(ref session.SessionRef, event *session.Event) uint64 {
	if event == nil || event.Seq == 0 || session.EventTypeOf(event) != session.EventTypeAssistant {
		return 0
	}
	base := EnvelopeBaseFromSessionEvent(ref, event, SessionEventTransport{})
	for _, env := range ProjectSessionEventEnvelope(base, event) {
		if seq := eventstream.SessionResultSequence(env); seq != 0 {
			return seq
		}
	}
	return 0
}

// ProjectSessionEventLiveSupplementEnvelope projects a canonical final while
// omitting only the content streams with a separate live incremental owner.
// Final state, usage, and unowned content streams still flow.
func ProjectSessionEventLiveSupplementEnvelope(base eventstream.Envelope, event *session.Event, published agentsdk.PublishedContent) []eventstream.Envelope {
	out := projectSessionEventEnvelope(base, event)
	if event == nil || event.Visibility == session.VisibilityUIOnly || isLiveStreamingNarrativeEvent(event) {
		return out
	}
	return WithoutPublishedContent(out, published)
}

// WithoutPublishedContent omits content with an already accepted live owner
// from a canonical projection, retaining its original projection positions and
// non-content updates. It must not be applied to fresh canonical replay.
func WithoutPublishedContent(events []eventstream.Envelope, published agentsdk.PublishedContent) []eventstream.Envelope {
	if published == 0 {
		return events
	}
	out := make([]eventstream.Envelope, 0, len(events))
	for _, env := range events {
		switch update := env.Update.(type) {
		case eventstream.ContentChunk:
			switch eventstream.UpdateType(update) {
			case eventstream.UpdateAgentMessage:
				if published.Has(agentsdk.PublishedAssistantMessage) {
					continue
				}
			case eventstream.UpdateAgentThought:
				if published.Has(agentsdk.PublishedAssistantThought) {
					continue
				}
			}
		case eventstream.ToolCall:
			if published.Has(agentsdk.PublishedTerminal) {
				update.Meta = withoutPublishedTerminalContent(update.Meta)
				env.Meta = withoutPublishedTerminalContent(env.Meta)
				env.Update = update
			}
		case eventstream.ToolCallUpdate:
			if published.Has(agentsdk.PublishedTerminal) {
				update.Meta = withoutPublishedTerminalContent(update.Meta)
				env.Meta = withoutPublishedTerminalContent(env.Meta)
				env.Update = update
			}
		}
		out = append(out, env)
	}
	return out
}

func withoutPublishedTerminalContent(meta map[string]any) map[string]any {
	meta = eventmeta.WithoutTerminalOutput(meta)
	return eventmeta.WithoutRuntimeSectionKeys(meta, eventmeta.RuntimeTask, eventmeta.RuntimeOutputDelta, eventmeta.RuntimeOutputWindowTruncated)
}

// SessionEventTransport carries live transport ids that are unavailable from
// durable session events but should be attached to projected client envelopes.
type SessionEventTransport struct {
	HandleID string
	RunID    string
	TurnID   string
}

// EnvelopeBaseFromSessionEvent returns the canonical eventstream envelope
// metadata derived from one session event plus optional live transport context.
func EnvelopeBaseFromSessionEvent(ref session.SessionRef, event *session.Event, transport SessionEventTransport) eventstream.Envelope {
	base := eventstream.Envelope{
		SessionID: strings.TrimSpace(ref.SessionID),
		HandleID:  strings.TrimSpace(transport.HandleID),
		RunID:     strings.TrimSpace(transport.RunID),
		Scope:     eventstream.ScopeMain,
		ScopeID:   strings.TrimSpace(ref.SessionID),
	}
	if event == nil {
		base.TurnID = strings.TrimSpace(transport.TurnID)
		return base
	}
	base.EventID = strings.TrimSpace(event.ID)
	base.ApprovalRequestID = eventstream.ApprovalRequestID(strings.TrimSpace(event.ApprovalRequestID))
	base.TurnID = firstNonEmpty(sessionEventTurnID(event), strings.TrimSpace(transport.TurnID))
	base.OccurredAt = event.Time
	base.Final = !event.IntermediateReply && event.Visibility != session.VisibilityUIOnly && !isLiveStreamingNarrativeEvent(event)
	base.Delivery = sessionEventDelivery(event)
	base.Meta = cloneAnyMap(event.Meta)
	if event.Visibility == session.VisibilityCanonical && event.Seq > 0 && event.Type == session.EventTypeUser {
		id, _ := event.Meta["input_operation_id"].(string)
		if id == "" {
			id, _ = event.Meta["steering_operation_id"].(string)
		}
		if id != "" {
			base.InputOperationID, base.InputStatus = id, "applied"
		}
	}
	base.Actor = firstNonEmpty(strings.TrimSpace(event.Actor.Name), strings.TrimSpace(event.Actor.ID))
	base.ParentTool = canonicalTaskParentToolRelation(event)
	if event.Tool != nil && event.Tool.Parent != nil {
		base.ParentTool = &eventstream.ParentToolRelation{ToolCallID: event.Tool.Parent.CallID, ToolName: event.Tool.Parent.Name}
	}
	if event.ChildOrigin != nil {
		origin := session.CloneEventChildOrigin(*event.ChildOrigin)
		base.ScopeID = firstNonEmpty(origin.ScopeID, origin.TaskID, origin.DelegationID, base.ScopeID)
		base.ParticipantID = origin.ParticipantID
		switch origin.Scope {
		case session.EventChildScopeSubagent:
			base.Scope = eventstream.ScopeSubagent
		case session.EventChildScopeParticipant:
			base.Scope = eventstream.ScopeParticipant
		}
		if (event.Tool == nil || event.Tool.Parent == nil || event.Tool.Parent.CallID == "") && origin.ParentTool.CallID != "" {
			base.ParentTool = &eventstream.ParentToolRelation{
				ToolCallID: origin.ParentTool.CallID,
				ToolName:   origin.ParentTool.Name,
			}
		}
		return base
	}
	if event.Scope == nil {
		if token := session.ResolvedApprovalReview(event); token != nil {
			origin := ApprovalOriginFromMetadata(token.Metadata, ref, token.TurnID)
			base.Scope, base.ScopeID = origin.Scope, origin.ScopeID
			base.Actor, base.ParticipantID = origin.Actor, origin.ParticipantID
			base.ParentTool = origin.ParentTool
		}
		return base
	}
	participantID := strings.TrimSpace(event.Scope.Participant.ID)
	base.ParticipantID = participantID
	switch {
	case participantID != "" && event.Scope.Participant.Kind == session.ParticipantKindSubagent:
		base.Scope = eventstream.ScopeSubagent
		base.ScopeID = firstNonEmpty(strings.TrimSpace(event.Scope.Participant.DelegationID), strings.TrimSpace(event.Scope.ACP.SessionID), participantID, base.ScopeID)
	case participantID != "":
		base.Scope = eventstream.ScopeParticipant
		base.ScopeID = firstNonEmpty(strings.TrimSpace(event.Scope.TurnID), strings.TrimSpace(event.Scope.ACP.SessionID), participantID, base.ScopeID)
	default:
		base.ScopeID = firstNonEmpty(strings.TrimSpace(event.Scope.TurnID), base.ScopeID)
	}
	return base
}

// canonicalTaskParentToolRelation recovers the physical panel relation from a
// model-visible Task read/wait result. The relationship is deliberately read
// only from canonical tool input/output fields: _meta is not an ordering or
// correlation contract.
func canonicalTaskParentToolRelation(event *session.Event) *eventstream.ParentToolRelation {
	if event == nil || event.Tool == nil || event.ChildOrigin != nil ||
		(event.Scope != nil && strings.TrimSpace(event.Scope.Participant.ID) != "") {
		return nil
	}
	if session.EventTypeOf(event) != session.EventTypeToolResult || !canonicalTaskResultFinal(event.Tool.Status) {
		return nil
	}
	action := strings.ToLower(display.MapString(event.Tool.Input, "action"))
	if event.Tool.Name != names.Task || (action != "read" && action != "wait") {
		return nil
	}
	var expectedParent string
	switch strings.ToLower(display.MapString(event.Tool.Output, "target_kind")) {
	case "subagent":
		expectedParent = names.StartThread
	case "command", "terminal":
		expectedParent = names.RunCommand
	default:
		return nil
	}
	parentCall := display.MapString(event.Tool.Output, "parent_call")
	parentName := display.MapString(event.Tool.Output, "parent_tool")
	validParent := parentName == expectedParent || (expectedParent == names.StartThread && parentName == "Spawn")
	if parentCall == "" || !validParent {
		return nil
	}
	return &eventstream.ParentToolRelation{
		ToolCallID: parentCall,
		ToolName:   expectedParent,
	}
}

func canonicalTaskResultFinal(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "failed", "interrupted", "cancelled", "canceled", "terminated":
		return true
	default:
		return false
	}
}

func sessionEventDelivery(event *session.Event) *eventstream.Delivery {
	switch {
	case event == nil:
		return nil
	case session.IsMirror(event), session.ResolvedApprovalReview(event) != nil:
		return &eventstream.Delivery{Mode: eventstream.DeliveryMirror}
	case session.IsTransient(event):
		return &eventstream.Delivery{Mode: eventstream.DeliveryTransient}
	case session.IsCanonicalHistoryEvent(event):
		return &eventstream.Delivery{Mode: eventstream.DeliveryCanonical}
	default:
		return nil
	}
}

func isLiveStreamingNarrativeEvent(event *session.Event) bool {
	if event == nil {
		return false
	}
	durableChildMirror := session.IsMirror(event) && event.ChildOrigin != nil
	if strings.TrimSpace(event.ID) != "" && !durableChildMirror {
		return false
	}
	if event.Scope == nil && !durableChildMirror {
		return false
	}
	updateType := strings.TrimSpace(session.ProtocolSessionUpdateType(event))
	if updateType == "" && event.Scope != nil {
		// Canonical storage removes a redundant Protocol.Update when Message
		// already carries the same text. Child ACP chunks still retain their
		// normalized update identity on EventScope.ACP; use it so durable mirror
		// replay does not turn every delta into a final transcript boundary.
		updateType = strings.TrimSpace(event.Scope.ACP.EventType)
	}
	switch updateType {
	case string(session.ProtocolUpdateTypeAgentMessage), string(session.ProtocolUpdateTypeAgentThought):
		return true
	default:
		return false
	}
}

func sessionEventTurnID(event *session.Event) string {
	if token := session.ResolvedApprovalReview(event); token != nil {
		return strings.TrimSpace(token.TurnID)
	}
	if event == nil || event.Scope == nil {
		return ""
	}
	return strings.TrimSpace(event.Scope.TurnID)
}

func projectSessionEventEnvelope(base eventstream.Envelope, event *session.Event) []eventstream.Envelope {
	// Reviewed decisions have a narrow client projection. Other journal facts
	// never become client lifecycle, permission, usage or tool updates.
	if session.IsJournal(event) {
		return stampDurableProjectionPositions(event, projectApprovalReview(base, event))
	}
	out := projectSessionEventToACPEnvelopes(base, event)
	if len(out) == 0 {
		out = append(out, projectSessionEventstreamOnlyEvents(base, event)...)
	}
	if usage := session.UsageSnapshotFromSessionEvent(event); usage != nil && !containsUsageUpdate(out) {
		out = append(out, gatewayUsageEnvelope(base, event, usage))
	}
	return stampDurableProjectionPositions(event, out)
}

func stampDurableProjectionPositions(event *session.Event, events []eventstream.Envelope) []eventstream.Envelope {
	if len(events) == 0 {
		return events
	}
	if event == nil || event.Seq == 0 || strings.TrimSpace(event.ID) == "" {
		return demoteUnpositionedDurableProjections(events)
	}
	out := make([]eventstream.Envelope, len(events))
	for index, env := range events {
		env.EventID = strings.TrimSpace(event.ID)
		env.ProjectionID = formatProjectionID(event.ID, index)
		env.Position = &eventstream.FeedPosition{Durable: &eventstream.DurableFeedPosition{
			Seq:             event.Seq,
			ProjectionIndex: uint32(index),
		}}
		out[index] = env
	}
	return out
}

// demoteUnpositionedDurableProjections prevents an unstored live event from
// claiming canonical or mirror replay guarantees. ProjectSessionEventEnvelope
// cannot return an error without changing its established projection API, so
// transient delivery is the only safe representation until a stored Event ID
// and Session sequence are available.
func demoteUnpositionedDurableProjections(events []eventstream.Envelope) []eventstream.Envelope {
	out := make([]eventstream.Envelope, len(events))
	for index, env := range events {
		if env.Delivery != nil && (env.Delivery.Mode == eventstream.DeliveryCanonical || env.Delivery.Mode == eventstream.DeliveryMirror) {
			env.Delivery = &eventstream.Delivery{Mode: eventstream.DeliveryTransient}
			env.Position = nil
		}
		out[index] = env
	}
	return out
}

func projectSessionEventToACPEnvelopes(base eventstream.Envelope, sessionEvent *session.Event) []eventstream.Envelope {
	out := make([]eventstream.Envelope, 0, 2)
	if permission, ok, err := projectPermissionRequest(sessionEvent); err != nil {
		return []eventstream.Envelope{eventstream.Error(err)}
	} else if ok && permission != nil {
		next := base
		next.Kind = eventstream.KindRequestPermission
		permission.Meta = mergeACPEventMeta(permission.Meta, base.Meta)
		if meta := permissionToolMeta(base.Meta, sessionEvent); len(meta) > 0 {
			permission.ToolCall.Meta = mergeACPEventMeta(permission.ToolCall.Meta, meta)
		}
		next.Permission = permission
		next.ApprovalSubject = session.ApprovalDisplaySubjectOf(session.ProtocolPermissionOf(sessionEvent))
		out = append(out, next)
	}
	updates, err := ProjectEvent(sessionEvent)
	if err != nil {
		return []eventstream.Envelope{eventstream.Error(err)}
	}
	var updateMeta map[string]any
	if update := session.ProtocolUpdateOf(sessionEvent); update != nil {
		updateMeta = update.Meta
	}
	for _, update := range updates {
		if update == nil {
			continue
		}
		next := base
		next.Kind = eventstream.KindSessionUpdate
		next.Update = update
		if session.IsAgentCommunicationProtocol(sessionEvent) {
			source := agentCommunicationSource(sessionEvent.Actor)
			next.AgentCommunicationSource = &source
		}
		if len(updateMeta) > 0 {
			next.Meta = mergeACPEventMeta(updateMeta, next.Meta)
		}
		if tool, ok := update.(eventstream.ToolCallUpdate); ok {
			next.Meta = withoutDuplicateCommandObservation(next.Meta, tool.Meta)
		}
		out = append(out, next)
	}
	return out
}

func gatewayUsageEnvelope(base eventstream.Envelope, event *session.Event, usage *session.UsageSnapshot) eventstream.Envelope {
	if usage == nil {
		return eventstream.Envelope{}
	}
	update := eventstream.UsageUpdateFromSnapshot(*usage, base.Meta)
	semantics := eventstream.UsageSemanticsProviderUsage
	if event != nil && event.ContextUsage != nil {
		update = eventstream.UsageUpdateFromContextUsage(*event.ContextUsage, base.Meta)
		semantics = eventstream.UsageSemanticsContextGauge
	}
	return eventstream.Envelope{
		Kind:           eventstream.KindSessionUpdate,
		Cursor:         base.Cursor,
		EventID:        base.EventID,
		ProjectionID:   base.ProjectionID,
		Position:       eventstream.CloneFeedPosition(base.Position),
		SessionID:      base.SessionID,
		HandleID:       base.HandleID,
		RunID:          base.RunID,
		TurnID:         base.TurnID,
		OccurredAt:     base.OccurredAt,
		Scope:          base.Scope,
		ScopeID:        base.ScopeID,
		Actor:          base.Actor,
		ParticipantID:  base.ParticipantID,
		UsageSemantics: semantics,
		ParentTool:     cloneParentToolRelation(base.ParentTool),
		Delivery:       cloneDelivery(base.Delivery),
		Update:         update,
	}
}

func cloneParentToolRelation(in *eventstream.ParentToolRelation) *eventstream.ParentToolRelation {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func cloneDelivery(in *eventstream.Delivery) *eventstream.Delivery {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func containsUsageUpdate(events []eventstream.Envelope) bool {
	for _, env := range events {
		if eventstream.UpdateType(env.Update) == eventstream.UpdateUsage {
			return true
		}
	}
	return false
}

func projectSessionEventstreamOnlyEvents(base eventstream.Envelope, event *session.Event) []eventstream.Envelope {
	if event == nil {
		return nil
	}
	switch session.EventTypeOf(event) {
	case session.EventTypeContext:
		return nil
	case session.EventTypeNotice:
		notice, ok := session.NoticeOf(event)
		if !ok || strings.TrimSpace(notice.Text) == "" {
			return nil
		}
		next := base
		next.Kind = eventstream.KindNotice
		next.Notice = strings.TrimSpace(notice.Text)
		next.NoticeKind = projectNoticeKind(notice)
		return []eventstream.Envelope{next}
	case session.EventTypeParticipant:
		participant := session.ProtocolParticipantOf(event)
		if participant == nil {
			return nil
		}
		return participantEventstreamEnvelope(base, participant.Action, firstNonEmpty(strings.TrimSpace(base.Actor), strings.TrimSpace(event.Actor.Name), strings.TrimSpace(event.Actor.ID)))
	case session.EventTypeHandoff:
		handoff := session.ProtocolHandoffOf(event)
		if handoff == nil {
			return nil
		}
		return lifecycleEventstreamEnvelope(base, handoff.Phase, "", firstNonEmpty(strings.TrimSpace(base.Actor), strings.TrimSpace(event.Actor.Name), strings.TrimSpace(event.Actor.ID)))
	case session.EventTypeLifecycle:
		if event.Lifecycle == nil {
			return nil
		}
		return lifecycleEventstreamEnvelope(base, event.Lifecycle.Status, event.Lifecycle.Reason, firstNonEmpty(strings.TrimSpace(base.Actor), strings.TrimSpace(event.Actor.Name), strings.TrimSpace(event.Actor.ID)))
	default:
		return nil
	}
}

func projectNoticeKind(notice session.EventNotice) eventstream.NoticeKind {
	switch strings.TrimSpace(notice.Kind) {
	case session.EventNoticeKindCompact:
		return eventstream.NoticeKindCompact
	case session.EventNoticeKindCompactFailed:
		return eventstream.NoticeKindCompactFailed
	case "":
		// Compact success notices written before typed notice kinds used this
		// stable display label. Upgrade them once at the ACP replay boundary so
		// Surfaces never need to reconstruct lifecycle semantics from text.
		if strings.TrimSpace(notice.Text) == display.CompactNoticeLabel {
			return eventstream.NoticeKindCompact
		}
	}
	return ""
}

func participantEventstreamEnvelope(base eventstream.Envelope, state string, actor string) []eventstream.Envelope {
	state = strings.TrimSpace(state)
	if state == "" {
		return nil
	}
	next := base
	next.Kind = eventstream.KindParticipant
	next.Actor = strings.TrimSpace(actor)
	next.Participant = &eventstream.Participant{State: state}
	return []eventstream.Envelope{next}
}

func lifecycleEventstreamEnvelope(base eventstream.Envelope, state string, reason string, actor string) []eventstream.Envelope {
	state = strings.TrimSpace(state)
	reason = strings.TrimSpace(reason)
	if state == "" && reason == "" {
		return nil
	}
	next := base
	next.Kind = eventstream.KindLifecycle
	next.Actor = strings.TrimSpace(actor)
	next.Lifecycle = &eventstream.Lifecycle{
		State:  strings.ToLower(state),
		Reason: reason,
	}
	return []eventstream.Envelope{next}
}

func mergeACPEventMeta(base map[string]any, overlay map[string]any) map[string]any {
	return eventmeta.Merge(base, overlay)
}

func permissionToolMeta(baseMeta map[string]any, sessionEvent *session.Event) map[string]any {
	toolName := ""
	if sessionEvent != nil && sessionEvent.Protocol != nil {
		if permission := session.ProtocolPermissionOf(sessionEvent); permission != nil {
			toolName = strings.TrimSpace(permission.ToolCall.Name)
		}
	}
	return acpMetaWithToolName(baseMeta, toolName)
}

func acpMetaWithToolName(meta map[string]any, toolName string) map[string]any {
	toolName = strings.TrimSpace(toolName)
	if toolName == "" {
		return cloneAnyMap(meta)
	}
	return eventmeta.WithRuntimeSection(meta, eventmeta.RuntimeTool, map[string]any{
		eventmeta.RuntimeToolName: toolName,
	})
}

func permissionRequestFromProtocol(sessionID string, meta map[string]any, approval *session.ProtocolApproval) *eventstream.RequestPermissionRequest {
	if approval == nil {
		return nil
	}
	req, err := acppermission.EncodePermissionRequest(session.SessionRef{SessionID: sessionID}, approval, meta)
	if err != nil {
		return nil
	}
	if approval.Context != nil {
		// Independent permissions preserve an optional actual tool call and
		// bounded prompt facts. Display defaults must not fabricate a tool or
		// refill fields deliberately withheld by the approval owner.
		return &req
	}
	// Permission wire semantics come from acppermission.EncodePermissionRequest.
	// Projection may add display-only defaults without changing canonical
	// identity, input, output, options, or approval meaning.
	displayToolCall := permissionToolCallUpdateFromProtocol(approval.ToolCall)
	if req.ToolCall.Title == nil {
		req.ToolCall.Title = displayToolCall.Title
	}
	if req.ToolCall.Kind == nil {
		req.ToolCall.Kind = displayToolCall.Kind
	}
	if req.ToolCall.Status == nil {
		req.ToolCall.Status = displayToolCall.Status
	}
	if len(req.ToolCall.Content) == 0 {
		req.ToolCall.Content = displayToolCall.Content
	}
	req.ToolCall.Meta = mergeACPEventMeta(req.ToolCall.Meta, displayToolCall.Meta)
	if strings.TrimSpace(req.ToolCall.ToolCallID) == "" &&
		req.ToolCall.Title == nil &&
		req.ToolCall.Kind == nil &&
		len(approval.Options) == 0 &&
		len(session.NormalizeProtocolRawMap(req.ToolCall.RawInput)) == 0 {
		return nil
	}
	return &req
}

func stringFromPtr(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}
