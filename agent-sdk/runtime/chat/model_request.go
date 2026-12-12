package chat

import (
	"context"
	"slices"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/internal/requestmeta"
)

func (a *Agent) refreshModelRequest(ctx agent.Context) error {
	if a.resolveModelRequest == nil {
		return nil
	}
	// The previous response's tools have finished before the next step begins.
	if a.releaseModelRequest != nil {
		a.releaseModelRequest()
		a.releaseModelRequest = nil
	}
	snapshot, err := a.resolveModelRequest(ctx)
	if err != nil {
		return err
	}
	snapshot = agent.CloneModelRequestSnapshot(snapshot)
	next, err := NewWithTools(a.name, snapshot.Model, snapshot.Tools, "")
	if err != nil {
		if snapshot.Release != nil {
			snapshot.Release()
		}
		return err
	}
	next.models = snapshot.Models
	next.modelRevision = snapshot.Revision
	next.validateModelRequest = snapshot.Validate
	next.instructions, next.reasoning, next.request = snapshot.Instructions, snapshot.Reasoning, snapshot.Request
	next.admitModelRequest = snapshot.Admit
	next.releaseModelRequest = snapshot.Release
	next.resolveModelRequest = a.resolveModelRequest
	next.resolveSessionInstructions = a.resolveSessionInstructions
	next.summaryID = a.summaryID
	*a = *next
	return nil
}

// AssembleCompactionRequest samples the same Chat prefix as a normal request,
// without admitting a Turn, invoking hooks, or persisting session instructions.
// The caller owns release and uses validate only around checkpoint commit.
func (a *Agent) AssembleCompactionRequest(ctx agent.Context) (model.LLM, *model.Request, func(context.Context) (func(), error), func(), error) {
	capture := *a
	if err := capture.refreshModelRequest(ctx); err != nil {
		return nil, nil, nil, nil, err
	}
	history, err := messagesFromContextChecked(ctx, "")
	if err == nil {
		if events := ctx.Events(); events.Len() > 0 {
			capture.summaryID = promptSummaryID(events.At(0))
		}
		request := capture.modelRequest(history.messages(), newToolVisibility(capture.tools))
		capture.applyModelToolPresentation(request)
		request = history.projectRequest(request, capture.model)
		if _, err = capture.addSessionInstructions(ctx, request); err == nil {
			return capture.model, request, capture.validateModelRequest, capture.releaseModelRequest, nil
		}
	}
	if capture.releaseModelRequest != nil {
		capture.releaseModelRequest()
	}
	return nil, nil, nil, nil, err
}

// Only the normalized history has source turns. Live tool results and
// steering appended by the loop are never eligible. A standalone compaction
// assembles only history, with no active input turn.
func (h chatHistory) projectRequest(req *model.Request, llm model.LLM) *model.Request {
	caps, _ := model.CapabilitiesOf(llm)
	if caps.AudioInput && caps.ImageInput {
		return req
	}
	out := req
	for i, entry := range h.prefix {
		if !entry.prior {
			continue
		}
		message, changed := requestmeta.HistoryMedia(entry.Message, caps)
		if !changed {
			continue
		}
		if out == req {
			copy := *req
			copy.Messages = slices.Clone(req.Messages)
			out = &copy
		}
		out.Messages[i] = message
	}
	return out
}

func (a *Agent) modelRequest(messages []model.Message, visibility toolVisibility) *model.Request {
	stream := a.request.StreamEnabled(false)
	request := &model.Request{
		Messages:    messages,
		Tools:       visibility.modelSpecs(),
		Reasoning:   a.reasoning,
		Output:      a.request.OutputSpec(),
		ServiceTier: a.request.ServiceTier,
		Stream:      stream,
	}
	if a.resolveModelRequest != nil {
		request.Instructions = model.CloneParts(a.instructions)
	} else if a.systemPrompt != "" {
		request.Instructions = []model.Part{model.NewTextPart(a.systemPrompt)}
	} else {
		request.Instructions = []model.Part{}
	}
	request.BaseInstructionCount = len(request.Instructions)
	return request
}

func (a *Agent) addSessionInstructions(ctx agent.Context, request *model.Request) (func(context.Context) error, error) {
	if a.resolveSessionInstructions == nil {
		return nil, nil
	}
	instructions, persist, err := a.resolveSessionInstructions(ctx, a.summaryID)
	if err == nil && instructions != "" {
		request.Instructions = slices.Insert(request.Instructions, request.BaseInstructionCount, model.NewTextPart(instructions))
		request.BaseInstructionCount++
	}
	return persist, err
}
