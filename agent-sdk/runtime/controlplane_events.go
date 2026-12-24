package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/controller"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

func participantBinding(activeSession session.Session, participantID string) (session.ParticipantBinding, bool) {
	participantID = strings.TrimSpace(participantID)
	for _, item := range activeSession.Participants {
		if strings.TrimSpace(item.ID) == participantID {
			return session.CloneParticipantBinding(item), true
		}
	}
	return session.ParticipantBinding{}, false
}

func participantLifecycleEvent(activeSession session.Session, binding session.ParticipantBinding, action string, now time.Time) *session.Event {
	text := strings.TrimSpace(action + " participant " + firstNonEmpty(binding.Label, binding.ID))
	return &session.Event{
		IdempotencyKey: participantLifecycleIdempotencyKey(activeSession, binding, action),
		Type:           session.EventTypeParticipant,
		Visibility:     session.VisibilityCanonical,
		Time:           now,
		Actor:          session.ActorRef{Kind: session.ActorKindSystem, Name: "runtime"},
		Text:           text,
		Protocol:       new(session.NewParticipantProtocol(session.ProtocolParticipant{Action: action})),
		Scope: &session.EventScope{
			Source: "control_plane",
			Controller: session.ControllerRef{
				Kind:    activeSession.Controller.Kind,
				ID:      activeSession.Controller.ControllerID,
				EpochID: activeSession.Controller.EpochID,
			},
			Participant: session.ParticipantRef{
				ID:           binding.ID,
				Kind:         binding.Kind,
				Role:         binding.Role,
				DelegationID: binding.DelegationID,
			},
			ACP: session.ACPRef{
				SessionID: strings.TrimSpace(binding.SessionID),
			},
		},
		Meta: map[string]any{
			"participant_id":        binding.ID,
			"agent":                 binding.AgentName,
			"handle":                strings.TrimPrefix(strings.TrimSpace(binding.Label), "@"),
			"label":                 binding.Label,
			"profile_id":            binding.Placement.ProfileID,
			"reasoning_effort":      binding.Placement.ReasoningEffort,
			"session_id":            binding.SessionID,
			"controller_ref":        binding.ControllerRef,
			"delegation_id":         binding.DelegationID,
			"attachment_generation": binding.AttachmentGeneration,
		},
	}
}

func participantLifecycleIdempotencyKey(activeSession session.Session, binding session.ParticipantBinding, action string) string {
	raw := strings.Join([]string{
		strings.TrimSpace(activeSession.SessionID),
		strings.TrimSpace(action),
		strings.TrimSpace(binding.ID),
		strings.TrimSpace(binding.DelegationID),
		strings.TrimSpace(binding.AttachmentGeneration),
	}, "\x00")
	sum := sha256.Sum256([]byte(raw))
	return "participant-lifecycle-" + hex.EncodeToString(sum[:12])
}

type controllerApprovalRequester struct {
	runtime              *Runtime
	requester            approval.Requester
	guard                session.MutationGuard
	sessionRef           session.SessionRef
	session              session.Session
	runID                string
	turnID               string
	participantID        string
	participantKind      string
	participantSessionID string
}

func (r controllerApprovalRequester) RequestControllerApproval(ctx context.Context, req controller.ApprovalRequest) (controller.ApprovalResponse, error) {
	options := make([]session.ProtocolApprovalOption, 0, len(req.Options))
	for _, item := range req.Options {
		options = append(options, session.ProtocolApprovalOption{
			ID:   item.ID,
			Name: strings.TrimSpace(item.Name),
			Kind: item.Kind,
		})
	}
	toolName := firstNonEmpty(req.ToolCall.Name, req.ToolCall.Kind)
	approvalToolName := toolName
	if req.ToolCall.NamePresent != nil && *req.ToolCall.NamePresent {
		approvalToolName = req.ToolCall.Name
	}
	rawInput := session.CloneState(req.ToolCall.RawInput)
	var callInput json.RawMessage
	if len(rawInput) > 0 {
		if data, marshalErr := json.Marshal(rawInput); marshalErr == nil {
			callInput = data
		}
	}
	metadata := map[string]any{
		"agent": strings.TrimSpace(req.Agent),
	}
	if strings.TrimSpace(r.participantID) != "" || strings.TrimSpace(r.participantSessionID) != "" {
		metadata["scope"] = "participant"
		metadata["scope_id"] = strings.TrimSpace(r.turnID)
		metadata["participant_id"] = strings.TrimSpace(r.participantID)
		metadata["participant_kind"] = strings.TrimSpace(r.participantKind)
		metadata["participant_session_id"] = strings.TrimSpace(r.participantSessionID)
		metadata["source"] = "acp_participant"
	}
	origin := &approval.Origin{
		WorkingDirectory: firstNonEmpty(strings.TrimSpace(req.WorkingDirectory), strings.TrimSpace(r.session.CWD)),
		Role:             approval.RoleMain,
		Endpoint:         approval.EndpointExternalACP,
		SessionID:        req.EndpointSessionID,
		ToolCallID:       req.ToolCall.ID,
		Agent:            req.Agent,
		ParticipantID:    r.participantID,
	}

	if r.participantID != "" {
		origin.Role = approval.RoleParticipant
		origin.ParentSessionID = r.sessionRef.SessionID
	}
	runtimeRequest := approval.Request{
		Origin:     origin,
		SessionRef: session.NormalizeSessionRef(r.sessionRef),
		Session:    session.CloneSession(r.session),
		RunID:      strings.TrimSpace(r.runID),
		TurnID:     strings.TrimSpace(r.turnID),
		Tool: tool.Definition{
			Name:        toolName,
			Description: firstNonEmpty(req.ToolCall.Title, req.ToolCall.Kind, "ACP controller requested permission"),
		},
		Call: tool.Call{
			ID:    strings.TrimSpace(req.ToolCall.ID),
			Name:  toolName,
			Input: callInput,
		},
		Approval: &session.ProtocolApproval{
			ToolCall: session.ProtocolToolCall{
				ID:          strings.TrimSpace(req.ToolCall.ID),
				Name:        approvalToolName,
				NamePresent: req.ToolCall.NamePresent,
				Kind:        strings.TrimSpace(req.ToolCall.Kind),
				Title:       strings.TrimSpace(req.ToolCall.Title),
				Status:      strings.TrimSpace(req.ToolCall.Status),
				RawInput:    rawInput,
				RawOutput:   session.CloneState(req.ToolCall.RawOutput),
				Locations:   session.CloneProtocolToolCallLocations(req.ToolCall.Locations),
				Content:     session.CloneProtocolToolCallContent(req.ToolCall.Content),
			},
			Options: options,
		},
		Metadata: metadata,
	}
	runtimeRequest = preserveEndpointApproval(runtimeRequest, req.Approval)
	if r.runtime != nil {
		if response, handled, err := r.runtime.resolveEndpointApprovalByPolicy(ctx, req.Mode, runtimeRequest); handled {
			return response, err
		}
	}
	if r.requester == nil {
		return controller.ApprovalResponse{}, nil
	}
	permission := cloneApproval(runtimeRequest.Approval)
	var resp approval.Response
	var err error
	if r.runtime != nil {
		// The ACP callback runs on the connection context. Use the fence
		// captured when Runtime admitted the owning Turn.
		resp, err = r.runtime.requestApprovalWithGuard(ctx, runtimeRequest, r.requester, r.guard)
	} else {
		resp, err = r.requester.RequestApproval(ctx, runtimeRequest)
	}
	if err != nil {
		return controller.ApprovalResponse{}, err
	}
	resp, err = approval.ResolveNativeResponse(permission, resp)
	if err != nil {
		return controller.ApprovalResponse{}, err
	}
	return controller.ApprovalResponse{
		Outcome:  strings.TrimSpace(resp.Outcome),
		OptionID: strings.TrimSpace(resp.OptionID),
		Approved: resp.Approved,
	}, nil
}

func isACPControllerUserEcho(event *session.Event) bool {
	if event == nil || event.Scope == nil {
		return false
	}
	if session.EventTypeOf(event) != session.EventTypeUser {
		return false
	}
	if event.Scope.Participant.ID != "" {
		return false
	}
	return event.Scope.Controller.Kind == session.ControllerKindACP
}

func isACPParticipantUserEcho(event *session.Event) bool {
	if event == nil || event.Scope == nil {
		return false
	}
	if session.EventTypeOf(event) != session.EventTypeUser {
		return false
	}
	if event.Scope.Participant.ID == "" {
		return false
	}
	return event.Scope.Participant.Kind == session.ParticipantKindACP
}
