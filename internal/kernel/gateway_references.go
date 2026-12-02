package kernel

import (
	"context"
	"strings"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

type SubmissionReferenceProjectionRequest struct {
	Session session.Session
	Input   string
}

// SubmissionReferenceProjection is the model-visible text after resolving
// surface shorthand references for one user submission.
type SubmissionReferenceProjection struct {
	Input   string
	Changed bool
}

// SubmissionReferenceProjector resolves user shorthand references at the
// canonical gateway turn boundary.
type SubmissionReferenceProjector interface {
	ProjectSubmissionReferences(context.Context, SubmissionReferenceProjectionRequest) (SubmissionReferenceProjection, error)
}

// SubmissionReferenceProjectorFunc adapts a function to
// SubmissionReferenceProjector.
type SubmissionReferenceProjectorFunc func(context.Context, SubmissionReferenceProjectionRequest) (SubmissionReferenceProjection, error)

func (f SubmissionReferenceProjectorFunc) ProjectSubmissionReferences(ctx context.Context, req SubmissionReferenceProjectionRequest) (SubmissionReferenceProjection, error) {
	return f(ctx, req)
}

func (g *Gateway) prepareBeginTurnRequest(ctx context.Context, activeSession session.Session, req BeginTurnRequest) (BeginTurnRequest, error) {
	if req.InputKind == "" {
		req.InputKind = SubmissionKindConversation
	}
	if req.InputKind == SubmissionKindAgentCommunication {
		if len(req.Inputs) > 0 {
			if strings.TrimSpace(req.Input) != "" || strings.TrimSpace(req.DisplayInput) != "" ||
				len(req.ContentParts) > 0 || session.ActorRefHasIdentity(req.InputActor) {
				return BeginTurnRequest{}, invalidSubmissionKind(req.InputKind)
			}
			req.Inputs = clonePreparedAgentCommunicationInputs(req.Inputs)
			for _, item := range req.Inputs {
				if err := session.ValidateAgentCommunicationActor(item.Source); err != nil {
					return BeginTurnRequest{}, invalidAgentCommunication(err)
				}
			}
			return req, nil
		}
		if err := session.ValidateAgentCommunicationActor(req.InputActor); err != nil {
			return BeginTurnRequest{}, invalidAgentCommunication(err)
		}
		req.Input = strings.TrimSpace(req.Input)
		req.DisplayInput = strings.TrimSpace(req.DisplayInput)
		req.ContentParts = append([]model.ContentPart(nil), req.ContentParts...)
		return req, nil
	}
	if req.InputKind != SubmissionKindConversation {
		return BeginTurnRequest{}, invalidSubmissionKind(req.InputKind)
	}
	if req.ControllerTargetSessionID != "" {
		// An ACP command carries the selected wire text and explicit attachments.
		return req, nil
	}
	input, displayInput, parts, meta, err := g.prepareUserInput(ctx, activeSession, req.Input, req.DisplayInput, req.ContentParts, req.Metadata)
	if err != nil {
		return BeginTurnRequest{}, err
	}
	req.Input = input
	req.DisplayInput = displayInput
	req.ContentParts = parts
	req.Metadata = meta
	return req, nil
}

func (g *Gateway) preparePromptParticipantRequest(ctx context.Context, activeSession session.Session, req PromptParticipantRequest) (PromptParticipantRequest, error) {
	input, displayInput, parts, _, err := g.prepareUserInput(ctx, activeSession, req.Input, req.DisplayInput, req.ContentParts, nil)
	if err != nil {
		return PromptParticipantRequest{}, err
	}
	req.Input = input
	req.DisplayInput = displayInput
	req.ContentParts = parts
	return req, nil
}

func (g *Gateway) prepareSubmitRequest(ctx context.Context, activeSession session.Session, req SubmitRequest) (SubmitRequest, error) {
	if req.Kind == SubmissionKindAgentCommunication {
		if len(req.Inputs) > 0 {
			if err := agent.ValidateSubmissionInputs(runnerSubmissionFromSubmitRequest(req)); err != nil {
				return SubmitRequest{}, invalidAgentCommunication(err)
			}
			req.Inputs = clonePreparedAgentCommunicationInputs(req.Inputs)
			return req, nil
		}
		if err := session.ValidateAgentCommunicationActor(req.Actor); err != nil {
			return SubmitRequest{}, invalidAgentCommunication(err)
		}
		req.Text = strings.TrimSpace(req.Text)
		req.DisplayText = strings.TrimSpace(req.DisplayText)
		req.ContentParts = append([]model.ContentPart(nil), req.ContentParts...)
		return req, nil
	}
	if req.Kind != SubmissionKindConversation {
		return req, nil
	}
	input, displayInput, parts, meta, err := g.prepareUserInput(ctx, activeSession, req.Text, req.DisplayText, req.ContentParts, req.Metadata)
	if err != nil {
		return SubmitRequest{}, err
	}
	req.Text = input
	req.DisplayText = displayInput
	req.ContentParts = parts
	req.Metadata = meta
	return req, nil
}

func clonePreparedAgentCommunicationInputs(inputs []agent.AgentCommunicationInput) []agent.AgentCommunicationInput {
	out := agent.CloneAgentCommunicationInputs(inputs)
	for i := range out {
		out[i].Input = strings.TrimSpace(out[i].Input)
		out[i].DisplayInput = strings.TrimSpace(out[i].DisplayInput)
		out[i].ContentParts = append([]model.ContentPart(nil), out[i].ContentParts...)
	}
	return out
}

func invalidAgentCommunication(err error) error {
	return &Error{
		Kind:        KindValidation,
		Code:        CodeInvalidRequest,
		UserVisible: true,
		Message:     "gateway: invalid Agent communication",
		Detail:      err.Error(),
	}
}

func (g *Gateway) prepareUserInput(
	ctx context.Context,
	activeSession session.Session,
	input string,
	displayInput string,
	parts []model.ContentPart,
	meta map[string]any,
) (string, string, []model.ContentPart, map[string]any, error) {
	rawInput := strings.TrimSpace(input)
	displayInput = session.ResolveDisplayInput(displayInput, meta)
	modelInput := rawInput
	preparedParts := append([]model.ContentPart(nil), parts...)
	if g != nil && g.submissionReferences != nil && rawInput != "" {
		projection, err := g.submissionReferences.ProjectSubmissionReferences(ctx, SubmissionReferenceProjectionRequest{
			Session: activeSession,
			Input:   rawInput,
		})
		if err != nil {
			return "", "", nil, nil, err
		}
		projected := strings.TrimSpace(projection.Input)
		if projected != "" {
			modelInput = projected
		}
		if projection.Changed {
			if displayInput == "" {
				displayInput = rawInput
			}
			preparedParts = projectedContentParts(preparedParts, modelInput)
		}
	}
	displayInput, meta = canonicalDisplayInput(modelInput, displayInput, preparedParts, meta)
	return modelInput, displayInput, preparedParts, meta, nil
}

func canonicalDisplayInput(input string, displayInput string, parts []model.ContentPart, meta map[string]any) (string, map[string]any) {
	message, displayText, outMeta := session.ResolveUserDisplay(input, displayInput, parts, meta)
	if strings.TrimSpace(displayText) == "" || strings.TrimSpace(displayText) == strings.TrimSpace(message.TextContent()) {
		displayText = ""
	}
	return displayText, outMeta
}

func projectedContentParts(parts []model.ContentPart, projected string) []model.ContentPart {
	projected = strings.TrimSpace(projected)
	if len(parts) == 0 || projected == "" {
		return parts
	}
	out := make([]model.ContentPart, 0, len(parts)+1)
	out = append(out, model.ContentPart{Type: model.ContentPartText, Text: projected})
	for _, part := range parts {
		if part.Type == model.ContentPartText {
			continue
		}
		out = append(out, part)
	}
	return out
}
