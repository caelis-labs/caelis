package transcript

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
)

type SurfaceProjector interface {
	ProjectToolCall(ToolProjectionInput) Event
	ProjectToolResult(ToolProjectionInput, string) (Event, bool)
	ApprovalCommandPreview(map[string]any) string
}

type ToolProjectionInput struct {
	Scope      Scope
	ScopeID    string
	Actor      string
	OccurredAt time.Time
	Meta       map[string]any

	CallID   string
	ToolName string
	// ToolNameExplicit preserves a standard name patch, including an empty string.
	ToolNameExplicit bool
	ToolKind         string
	ToolTitle        string
	Status           string
	// StatusExplicit distinguishes a producer-supplied lifecycle value from
	// the Surface default used to materialize a sparse tool_call_update.
	StatusExplicit bool
	ReplacedFields []string

	RawInput  map[string]any
	RawOutput any
	Content   []eventstream.ToolCallContent
	// ContentPresent distinguishes an omitted sparse-patch field from an
	// explicitly empty ACP content collection. A present collection replaces
	// the previous collection even when it renders no text.
	ContentPresent bool
	Locations      []eventstream.ToolCallLocation
	Error          bool

	GatewayProjection bool
}

func ProjectACPEventToEvents(env eventstream.Envelope, surface SurfaceProjector) []Event {
	scope := ACPEventScope(env.Scope)
	scopeID := ACPEventScopeID(env)
	occurredAt := env.OccurredAt
	meta := MergeMeta(eventstream.UpdateMeta(env.Update), env.Meta)
	typedObservation := env.Delivery != nil && env.Delivery.Mode == eventstream.DeliveryTransient &&
		env.ParentTool != nil && strings.TrimSpace(env.ParentTool.ToolCallID) != ""
	parentToolCallID, parentToolName := acpParentToolRelation(env, meta)
	out := make([]Event, 0, 2)
	switch env.Kind {
	case eventstream.KindSessionUpdate:
		out = append(out, projectACPSessionUpdate(env, meta, scope, scopeID, surface)...)
	case eventstream.KindRequestPermission:
		if env.Permission != nil && strings.TrimSpace(string(env.ApprovalRequestID)) != "" {
			options := make([]ApprovalOption, 0, len(env.Permission.Options))
			for _, option := range env.Permission.Options {
				options = append(options, ApprovalOption{
					ID: strings.TrimSpace(string(option.OptionId)), Name: strings.TrimSpace(option.Name), Kind: strings.TrimSpace(string(option.Kind)),
				})
			}
			out = append(out, Event{
				Kind:              EventApprovalRequest,
				Scope:             scope,
				ScopeID:           scopeID,
				Actor:             strings.TrimSpace(env.Actor),
				OccurredAt:        occurredAt,
				Meta:              meta,
				ToolCallID:        strings.TrimSpace(env.Permission.ToolCall.ToolCallID),
				ApprovalTool:      firstNonEmptyString(ToolNameFromUpdate(env.Permission.ToolCall.Name, meta), StringFromPtr(env.Permission.ToolCall.Title), StringFromPtr(env.Permission.ToolCall.Kind)),
				ApprovalRequestID: strings.TrimSpace(string(env.ApprovalRequestID)),
				ApprovalOptions:   options,
			})
		}
	case eventstream.KindNotice:
		if text := strings.TrimSpace(env.Notice); text != "" {
			out = append(out, Event{
				Kind:          EventNotice,
				NoticeKind:    NoticeKind(env.NoticeKind),
				Scope:         scope,
				ScopeID:       scopeID,
				Actor:         strings.TrimSpace(env.Actor),
				OccurredAt:    occurredAt,
				NarrativeKind: NarrativeNotice,
				Text:          text,
				Final:         true,
			})
		}
	case eventstream.KindParticipant:
		if env.Participant != nil && strings.TrimSpace(env.Participant.State) != "" {
			out = append(out, Event{
				Kind:       EventParticipant,
				Scope:      scope,
				ScopeID:    scopeID,
				Actor:      strings.TrimSpace(env.Actor),
				OccurredAt: occurredAt,
				Meta:       meta,
				State:      strings.TrimSpace(env.Participant.State),
			})
		}
	case eventstream.KindLifecycle:
		if env.Lifecycle != nil && strings.TrimSpace(env.Lifecycle.State) != "" {
			state := strings.TrimSpace(env.Lifecycle.State)
			eventMeta := attemptResetSurfaceMeta(state, meta)
			out = append(out, Event{
				Kind:       EventLifecycle,
				Scope:      scope,
				ScopeID:    scopeID,
				Actor:      strings.TrimSpace(env.Actor),
				OccurredAt: occurredAt,
				Meta:       eventMeta,
				State:      state,
				Reason:     strings.TrimSpace(env.Lifecycle.Reason),
				StopReason: strings.TrimSpace(env.Lifecycle.StopReason),
			})
			if notice := attemptResetNoticeText(state, eventMeta); notice != "" {
				out = append(out, Event{
					Kind:          EventNotice,
					Scope:         scope,
					ScopeID:       scopeID,
					Actor:         strings.TrimSpace(env.Actor),
					OccurredAt:    occurredAt,
					Meta:          eventMeta,
					NarrativeKind: NarrativeNotice,
					NoticeKind:    NoticeKindModelRetry,
					Text:          notice,
					Final:         true,
				})
			}
		}
	case eventstream.KindAgentCommunication:
		if communication := env.AgentCommunication; communication != nil && communication.Source.HasIdentity() && strings.TrimSpace(communication.Text) != "" {
			out = append(out, Event{
				Kind:            EventAgentCommunication,
				Scope:           scope,
				ScopeID:         scopeID,
				Actor:           firstNonEmptyString(strings.TrimSpace(communication.Source.Name), strings.TrimSpace(communication.Source.ID), strings.TrimSpace(env.Actor)),
				OccurredAt:      occurredAt,
				Text:            strings.TrimSpace(communication.Text),
				AgentSourceKind: strings.TrimSpace(communication.Source.Kind),
				AgentSourceID:   strings.TrimSpace(communication.Source.ID),
				AgentSourceRole: strings.TrimSpace(communication.Source.Role),
				AgentSourceName: strings.TrimSpace(communication.Source.Name),
			})
		}
	case eventstream.KindApprovalReview:
		if event, ok := projectACPApprovalReview(env, meta, scope, scopeID, surface); ok {
			out = append(out, event)
		}
	case eventstream.KindError:
		if text := strings.TrimSpace(env.Error); text != "" {
			out = append(out, Event{
				Kind: EventError, Scope: scope, ScopeID: scopeID, Actor: strings.TrimSpace(env.Actor), OccurredAt: occurredAt, Text: text,
			})
		}
	}
	for i := range out {
		out[i].SourceEventID = strings.TrimSpace(env.EventID)
		out[i].SessionID = env.SessionID
		out[i].InputOperationID = env.InputOperationID
		out[i].InputStatus = env.InputStatus
		out[i].SourceProjectionID = strings.TrimSpace(env.ProjectionID)
		if env.Delivery != nil {
			out[i].DeliveryMode = env.Delivery.Mode
		}
		out[i].RunID = strings.TrimSpace(env.RunID)
		out[i].TurnID = strings.TrimSpace(env.TurnID)
		out[i].ParticipantID = strings.TrimSpace(env.ParticipantID)
		out[i].Observation = typedObservation
		out[i].AnchorToolCallID = parentToolCallID
		out[i].AnchorToolName = parentToolName
	}
	return out
}

// acpParentToolRelation keeps the legacy metadata fallback at its sole
// presentation consumer. Typed Envelope identity always wins, including an
// explicitly present zero-value relation.
func acpParentToolRelation(env eventstream.Envelope, meta map[string]any) (string, string) {
	if env.ParentTool != nil {
		return strings.TrimSpace(env.ParentTool.ToolCallID), strings.TrimSpace(env.ParentTool.ToolName)
	}
	return MetaString(meta, "caelis", "runtime", "stream", "parent_call_id"),
		MetaString(meta, "caelis", "runtime", "stream", "parent_tool")
}

func attemptResetSurfaceMeta(state string, meta map[string]any) map[string]any {
	if !strings.EqualFold(strings.TrimSpace(state), "attempt_reset") {
		return meta
	}
	caelis, ok := meta["caelis"].(map[string]any)
	if !ok {
		return meta
	}
	runtimeMeta, ok := caelis["runtime"].(map[string]any)
	if !ok {
		return meta
	}
	attemptMeta, ok := runtimeMeta["attempt_reset"].(map[string]any)
	if !ok {
		return meta
	}
	if _, ok := attemptMeta["cause"]; !ok {
		return meta
	}
	// Legacy/replay defense: current runtime no longer writes provider causes
	// into attempt_reset meta, but older streams may still carry them.
	out := CloneAnyMap(meta)
	caelisOut := CloneAnyMap(caelis)
	runtimeOut := CloneAnyMap(runtimeMeta)
	attemptOut := CloneAnyMap(attemptMeta)
	delete(attemptOut, "cause")
	runtimeOut["attempt_reset"] = attemptOut
	caelisOut["runtime"] = runtimeOut
	out["caelis"] = caelisOut
	return out
}

func attemptResetNoticeText(state string, meta map[string]any) string {
	if !strings.EqualFold(strings.TrimSpace(state), "attempt_reset") {
		return ""
	}
	if !MetaBool(meta, "caelis", "runtime", "attempt_reset", "retrying") {
		return ""
	}
	attempt := MetaInt(meta, "caelis", "runtime", "attempt_reset", "attempt")
	maxRetries := MetaInt(meta, "caelis", "runtime", "attempt_reset", "max_retries")
	retryDelayMillis := MetaInt(meta, "caelis", "runtime", "attempt_reset", "retry_delay_ms")
	parts := make([]string, 0, 2)
	switch {
	case attempt > 0 && maxRetries > 0:
		parts = append(parts, fmt.Sprintf("%d/%d", attempt, maxRetries))
	case attempt > 0:
		parts = append(parts, fmt.Sprintf("attempt %d", attempt))
	}
	if retryDelay := retryNoticeDelayText(retryDelayMillis); retryDelay != "" {
		parts = append(parts, retryDelay)
	}
	if len(parts) == 0 {
		return "Retrying model request"
	}
	return "Retrying model request (" + strings.Join(parts, ", ") + ")"
}

func retryNoticeDelayText(milliseconds int) string {
	if milliseconds <= 0 {
		return ""
	}
	delay := time.Duration(milliseconds) * time.Millisecond
	rounded := delay.Round(time.Second)
	if rounded < time.Second {
		rounded = time.Second
	}
	if rounded < time.Minute {
		return fmt.Sprintf("retry in %ds", int(rounded/time.Second))
	}
	minutes := int(rounded / time.Minute)
	seconds := int((rounded % time.Minute) / time.Second)
	if seconds == 0 {
		return fmt.Sprintf("retry in %dm", minutes)
	}
	return fmt.Sprintf("retry in %dm%02ds", minutes, seconds)
}

func projectACPSessionUpdate(env eventstream.Envelope, meta map[string]any, scope Scope, scopeID string, surface SurfaceProjector) []Event {
	switch update := env.Update.(type) {
	case eventstream.ContentChunk:
		return projectACPContentChunk(env, update, meta, scope, scopeID)
	case eventstream.ToolCall:
		if surface == nil || ToolIsPlan(update.Title, update.Kind) {
			return nil
		}
		input := ToolProjectionInput{
			Scope:            scope,
			ScopeID:          scopeID,
			Actor:            strings.TrimSpace(env.Actor),
			OccurredAt:       env.OccurredAt,
			Meta:             meta,
			CallID:           update.ToolCallID,
			ToolName:         ToolNameFromUpdate(update.Name, meta),
			ToolNameExplicit: update.Name != nil,
			ToolKind:         update.Kind,
			ToolTitle:        update.Title,
			Status:           update.Status,
			StatusExplicit:   strings.TrimSpace(update.Status) != "",
			RawInput:         RawMap(update.RawInput),
			RawOutput:        update.RawOutput,
			Content:          update.Content,
			ContentPresent:   update.Content != nil,
			Locations:        update.Locations,
		}
		// ACP permits tool_call to carry any lifecycle status. Some agents emit a
		// complete one-shot snapshot instead of a start followed by a patch, so
		// terminal status must use the same final projection authority.
		if ToolStatusFinal(update.Status, false) {
			event, ok := surface.ProjectToolResult(input, eventstream.ToolStatusCompleted)
			if !ok {
				return nil
			}
			return []Event{event}
		}
		return []Event{surface.ProjectToolCall(input)}
	case eventstream.ToolCallUpdate:
		if surface == nil {
			return nil
		}
		title := StringFromPtr(update.Title)
		kind := StringFromPtr(update.Kind)
		if ToolIsPlan(title, kind) {
			return nil
		}
		event, ok := surface.ProjectToolResult(ToolProjectionInput{
			Scope:             scope,
			ScopeID:           scopeID,
			Actor:             strings.TrimSpace(env.Actor),
			OccurredAt:        env.OccurredAt,
			Meta:              meta,
			CallID:            update.ToolCallID,
			ToolName:          toolPatchName(update, meta),
			ToolNameExplicit:  update.Name != nil || hasReplacedField(update.ReplacedFields, "name"),
			ToolKind:          kind,
			ToolTitle:         title,
			Status:            StringFromPtr(update.Status),
			StatusExplicit:    update.Status != nil,
			RawInput:          RawMap(update.RawInput),
			RawOutput:         update.RawOutput,
			Content:           update.Content,
			ContentPresent:    update.Content != nil || hasReplacedField(update.ReplacedFields, "content"),
			ReplacedFields:    append([]string(nil), update.ReplacedFields...),
			Locations:         update.Locations,
			Error:             ToolUpdateError(update),
			GatewayProjection: GatewayProjection(meta),
		}, "in_progress")
		if !ok {
			return nil
		}
		return []Event{event}
	case eventstream.PlanUpdate:
		entries := make([]PlanEntry, 0, len(update.Entries))
		for _, entry := range update.Entries {
			entries = append(entries, PlanEntry{Content: entry.Content, Status: entry.Status, Priority: entry.Priority})
		}
		if len(entries) == 0 {
			return nil
		}
		return []Event{{
			Kind:        EventPlan,
			Scope:       scope,
			ScopeID:     scopeID,
			Actor:       strings.TrimSpace(env.Actor),
			OccurredAt:  env.OccurredAt,
			Meta:        meta,
			PlanEntries: entries,
		}}
	case eventstream.UsageUpdate:
		usage := eventstream.UsageSnapshotFromEnvelope(env)
		if usage == nil {
			return nil
		}
		return []Event{{
			Kind:         EventUsage,
			Scope:        scope,
			ScopeID:      scopeID,
			Actor:        strings.TrimSpace(env.Actor),
			OccurredAt:   env.OccurredAt,
			Usage:        usage,
			UsageReplace: eventstream.UsageEnvelopeReplacesContext(env),
		}}
	case eventstream.RawUpdate:
		raw := append(json.RawMessage(nil), update.Raw...)
		if len(raw) == 0 {
			raw, _ = json.Marshal(update)
		}
		return []Event{{
			Kind:             EventRawExtension,
			Scope:            scope,
			ScopeID:          scopeID,
			Actor:            strings.TrimSpace(env.Actor),
			OccurredAt:       env.OccurredAt,
			RawSessionUpdate: strings.TrimSpace(update.SessionUpdate),
			RawUpdate:        raw,
		}}
	default:
		return nil
	}
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func projectACPContentChunk(env eventstream.Envelope, update eventstream.ContentChunk, meta map[string]any, scope Scope, scopeID string) []Event {
	text := ProtocolTextContent(update.Content)
	if text == "" && !update.Replacement {
		return nil
	}
	switch strings.TrimSpace(update.SessionUpdate) {
	case eventstream.UpdateUserMessage:
		if scope != ScopeMain && scope != ScopeParticipant && scope != ScopeSubagent {
			return nil
		}
		if source := env.AgentCommunicationSource; source != nil {
			if !source.HasIdentity() {
				return nil
			}
			communicationMeta := MergeMeta(meta, update.Meta)
			return []Event{{
				Kind:            EventAgentCommunication,
				Scope:           scope,
				ScopeID:         scopeID,
				Actor:           firstNonEmptyString(source.Name, source.ID, strings.TrimSpace(env.Actor)),
				OccurredAt:      env.OccurredAt,
				Meta:            communicationMeta,
				MessageID:       update.MessageID,
				Text:            text,
				Final:           true,
				Replacement:     update.Replacement,
				AgentSourceKind: source.Kind,
				AgentSourceID:   source.ID,
				AgentSourceRole: source.Role,
				AgentSourceName: source.Name,
			}}
		}
		return []Event{{
			Kind:          EventNarrative,
			Scope:         scope,
			ScopeID:       scopeID,
			Actor:         strings.TrimSpace(env.Actor),
			OccurredAt:    env.OccurredAt,
			Meta:          meta,
			NarrativeKind: NarrativeUser,
			MessageID:     update.MessageID,
			Text:          text,
			Final:         true,
			Replacement:   update.Replacement,
		}}
	case eventstream.UpdateAgentMessage:
		return []Event{{
			Kind:          EventNarrative,
			Scope:         scope,
			ScopeID:       scopeID,
			Actor:         strings.TrimSpace(env.Actor),
			OccurredAt:    env.OccurredAt,
			Meta:          meta,
			NarrativeKind: NarrativeAssistant,
			MessageID:     update.MessageID,
			Text:          text,
			Final:         env.Final,
			Replacement:   update.Replacement,
			Citations:     CitationsFromMeta(meta, text),
		}}
	case eventstream.UpdateAgentThought:
		return []Event{{
			Kind:          EventNarrative,
			Scope:         scope,
			ScopeID:       scopeID,
			Actor:         strings.TrimSpace(env.Actor),
			OccurredAt:    env.OccurredAt,
			Meta:          meta,
			NarrativeKind: NarrativeReasoning,
			MessageID:     update.MessageID,
			Text:          text,
			Final:         env.Final,
			Replacement:   update.Replacement,
		}}
	case eventstream.UpdateCompact:
		data, _ := session.CheckpointDataFromEvent(&session.Event{Meta: meta})
		return []Event{{
			CheckpointEstimate: &ContextEstimate{TotalTokens: data.TotalTokens, ContextWindowTokens: data.ContextWindowTokens},
			Kind:               EventNotice,
			Scope:              scope,
			ScopeID:            scopeID,
			Actor:              strings.TrimSpace(env.Actor),
			OccurredAt:         env.OccurredAt,
			Meta:               meta,
			NarrativeKind:      NarrativeNotice,
			NoticeKind:         NoticeKindCompact,
			Text:               CompactNoticeLabel,
			Final:              true,
			Replacement:        update.Replacement,
		}}
	default:
		return nil
	}
}

func projectACPApprovalReview(env eventstream.Envelope, meta map[string]any, scope Scope, scopeID string, surface SurfaceProjector) (Event, bool) {
	if env.ApprovalReview == nil {
		return Event{}, false
	}
	text := acpApprovalReviewDisplayText(*env.ApprovalReview)
	if text == "" {
		return Event{}, false
	}
	preview := ""
	if subject := session.CloneApprovalSubject(env.ApprovalSubject); subject != nil {
		if subject.Kind == "command" && len(subject.Targets) > 0 && subject.Targets[0].State == session.ApprovalFieldKnown {
			preview = subject.Targets[0].Text
		}
	} else if surface != nil {
		// Compatibility display for reviewed decisions written before subjects.
		preview = surface.ApprovalCommandPreview(env.ApprovalReview.RawInput)
	}
	display := ApprovalReviewDisplayParts(env.ApprovalReview.Status, text)
	return Event{
		Kind:            EventApproval,
		Scope:           scope,
		ScopeID:         scopeID,
		Actor:           strings.TrimSpace(env.Actor),
		OccurredAt:      env.OccurredAt,
		Meta:            meta,
		ToolCallID:      strings.TrimSpace(env.ApprovalReview.ToolCallID),
		ApprovalTool:    strings.TrimSpace(env.ApprovalReview.ToolName),
		ApprovalCommand: preview,
		ApprovalStatus:  display.Status,
		ApprovalText:    text,
		Final:           true,
	}, true
}

func acpApprovalReviewDisplayText(review eventstream.ApprovalReview) string {
	switch strings.ToLower(strings.TrimSpace(review.Status)) {
	case "approved", "denied", "timed_out", "failed", "needs_user", "needs user", "needs-user":
		return FirstNonEmpty(strings.TrimSpace(review.Text), strings.TrimSpace(review.Status))
	default:
		return strings.TrimSpace(review.Text)
	}
}

func ACPEventScope(scope eventstream.Scope) Scope {
	switch scope {
	case eventstream.ScopeParticipant:
		return ScopeParticipant
	case eventstream.ScopeSubagent:
		return ScopeSubagent
	default:
		return ScopeMain
	}
}

func ACPEventScopeID(env eventstream.Envelope) string {
	if scopeID := strings.TrimSpace(env.ScopeID); scopeID != "" {
		return scopeID
	}
	if sessionID := strings.TrimSpace(env.SessionID); sessionID != "" {
		return sessionID
	}
	return strings.TrimSpace(env.TurnID)
}

func ToolIsPlan(values ...string) bool {
	for _, value := range values {
		if transcriptToolIsPlan(value) {
			return true
		}
	}
	return false
}

func ToolUpdateError(update eventstream.ToolCallUpdate) bool {
	status := strings.ToLower(strings.TrimSpace(StringFromPtr(update.Status)))
	if status == "failed" || status == "error" {
		return true
	}
	rawOutput := RawMap(update.RawOutput)
	if value, ok := rawOutput["is_error"].(bool); ok && value {
		return true
	}
	if value, ok := rawOutput["error"].(string); ok && strings.TrimSpace(value) != "" && status != "completed" {
		return true
	}
	return false
}

func RawMap(raw any) map[string]any {
	return session.NormalizeProtocolRawMap(raw)
}

func GatewayProjection(meta map[string]any) bool {
	return strings.EqualFold(MetaString(meta, "caelis", "bridge", "source"), "gateway_projection")
}

// ToolNameFromUpdate prefers the standard ACP name, including an empty value,
// over retained metadata used by older producers.
func ToolNameFromUpdate(name *string, meta map[string]any) string {
	if name != nil {
		return strings.TrimSpace(*name)
	}
	return ToolNameFromMeta(meta)
}

// ToolNameFromMeta returns the exact runtime tool identity when the producer
// supplied one. Standard ACP kind and title remain separate presentation
// fields and are deliberately not used as identity fallbacks.
func ToolNameFromMeta(meta map[string]any) string {
	return MetaString(meta, "caelis", "runtime", "tool", "name")
}

func StringFromPtr(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

func MetaString(meta map[string]any, path ...string) string {
	if len(meta) == 0 {
		return ""
	}
	var current any = meta
	for _, key := range path {
		mapped, ok := current.(map[string]any)
		if !ok {
			return ""
		}
		current = mapped[strings.TrimSpace(key)]
	}
	value, _ := current.(string)
	return strings.TrimSpace(value)
}

func MetaBool(meta map[string]any, path ...string) bool {
	if len(meta) == 0 {
		return false
	}
	var current any = meta
	for _, key := range path {
		mapped, ok := current.(map[string]any)
		if !ok {
			return false
		}
		current = mapped[strings.TrimSpace(key)]
	}
	value, _ := current.(bool)
	return value
}

func MetaInt(meta map[string]any, path ...string) int {
	if len(meta) == 0 {
		return 0
	}
	var current any = meta
	for _, key := range path {
		mapped, ok := current.(map[string]any)
		if !ok {
			return 0
		}
		current = mapped[strings.TrimSpace(key)]
	}
	switch value := current.(type) {
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	case json.Number:
		parsed, err := value.Int64()
		if err != nil {
			return 0
		}
		return int(parsed)
	case string:
		var parsed int
		if _, err := fmt.Sscanf(strings.TrimSpace(value), "%d", &parsed); err != nil {
			return 0
		}
		return parsed
	default:
		return 0
	}
}

func ProtocolTextContent(raw any) string {
	switch typed := raw.(type) {
	case nil:
		return ""
	case map[string]any:
		if typ, _ := typed["type"].(string); !strings.EqualFold(strings.TrimSpace(typ), "text") {
			return ""
		}
		text, _ := typed["text"].(string)
		return text
	default:
		data, err := json.Marshal(raw)
		if err != nil {
			return ""
		}
		var decoded struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(data, &decoded); err != nil {
			return ""
		}
		if !strings.EqualFold(strings.TrimSpace(decoded.Type), "text") {
			return ""
		}
		return decoded.Text
	}
}

func FirstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func hasReplacedField(fields []string, want string) bool {
	for _, field := range fields {
		if field == want {
			return true
		}
	}
	return false
}

func toolPatchName(update eventstream.ToolCallUpdate, meta map[string]any) string {
	if update.Name == nil && hasReplacedField(update.ReplacedFields, "name") {
		return ""
	}
	return ToolNameFromUpdate(update.Name, meta)
}
