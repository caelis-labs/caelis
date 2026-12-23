package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/internal/sdkctx"
	"github.com/caelis-labs/caelis/agent-sdk/model"
)

// responsesStreamConfig separates wire decoding from endpoint authentication
// and request policy. The same decoder serves API-key and subscription clients.
type responsesStreamConfig struct {
	observe             func(chatGPTOutputItem)
	name                string
	provider            string
	model               string
	replayProvider      string
	contextWindowTokens int
	firstEventTimeout   time.Duration
	idleTimeout         time.Duration
	plainReasoning      bool
	terminalErrorCodes  map[string]responsesErrorClassification
}

func readResponsesStream(ctx context.Context, body io.ReadCloser, req *model.Request, cfg responsesStreamConfig, yield func(*model.StreamEvent, error) bool) {
	accumulator := newOpenAIResponsesAccumulator(cfg.replayProvider)
	accumulator.plainReasoning = cfg.plainReasoning
	terminalSeen := false
	stopped := false
	err := readSSEWithActivityTimeout(body, cfg.firstEventTimeout, cfg.idleTimeout, responsesSSEHasSemanticActivity, func(data []byte) error {
		var event chatGPTStreamWire
		if err := json.Unmarshal(data, &event); err != nil {
			return fmt.Errorf("%s: decode stream event: %w", cfg.name, err)
		}
		if event.Response != nil && event.Response.Usage != nil {
			model.RecordInvocationUsage(ctx, event.Response.Usage.toKernelUsage())
		}
		switch event.Type {
		case "response.output_item.added", "response.output_item.done":
			if event.Item != nil {
				if err := cfg.apply(accumulator, *event.Item, event.OutputIndex, event.Type == "response.output_item.done"); err != nil {
					return err
				}
			}
		case "response.output_text.annotation.added":
			if cfg.name == "chatgpt" && event.Annotation != nil {
				entry := accumulator.slot(event.OutputIndex, event.ItemID, "message")
				entry.addAnnotation(event.ContentIndex, *event.Annotation)
				if cfg.observe != nil {
					cfg.observe(chatGPTOutputItem{Type: "message", Content: []chatGPTOutputContent{{Annotations: []chatGPTURLAnnotation{*event.Annotation}}}})
				}
			}
		case "response.output_text.delta", "response.refusal.delta":
			if event.Delta == "" {
				return nil
			}
			accumulator.appendText(event)
			if req.Stream && !yield(&model.StreamEvent{
				Type:      model.StreamEventPartDelta,
				PartDelta: &model.PartDelta{Index: event.OutputIndex, Kind: model.PartKindText, TextDelta: event.Delta},
			}, nil) {
				stopped = true
				return errStopSSE
			}
		case "response.reasoning_text.delta", "response.reasoning_summary.delta", "response.reasoning_summary_text.delta":
			if event.Delta == "" {
				return nil
			}
			delta := accumulator.appendReasoning(event)
			if req.Stream && !yield(&model.StreamEvent{
				Type:      model.StreamEventPartDelta,
				PartDelta: &model.PartDelta{Index: event.OutputIndex, Kind: model.PartKindReasoning, TextDelta: delta},
			}, nil) {
				stopped = true
				return errStopSSE
			}
		case "response.function_call_arguments.delta":
			if event.Delta == "" {
				return nil
			}
			accumulator.appendArguments(event)
			if req.Stream && !yield(&model.StreamEvent{
				Type:      model.StreamEventPartDelta,
				PartDelta: &model.PartDelta{Index: event.OutputIndex, Kind: model.PartKindToolUse},
			}, nil) {
				stopped = true
				return errStopSSE
			}
		case "response.completed", "response.incomplete":
			if event.Response == nil {
				return errorcode.New(errorcode.Internal, cfg.name+": terminal response is empty")
			}
			if event.Type == "response.incomplete" {
				if cfg.name == "chatgpt" {
					return fmt.Errorf("chatgpt: incomplete response")
				}
				event.Response.Status = "incomplete"
			}
			response, err := cfg.response(ctx, req, event.Response, accumulator)
			if err != nil {
				return err
			}
			terminalSeen = true
			if !yield(&model.StreamEvent{Type: model.StreamEventTurnDone, Response: response}, nil) {
				stopped = true
			}
			return errStopSSE
		case "response.failed", "error":
			return responsesStreamError(cfg.name, event, cfg.terminalErrorCodes)
		}
		return nil
	})
	if stopped {
		return
	}
	if err != nil {
		yield(nil, err)
		return
	}
	if !terminalSeen {
		yield(nil, fmt.Errorf("%s: stream ended before a terminal response: %w", cfg.name, io.ErrUnexpectedEOF))
	}
}

func (cfg responsesStreamConfig) response(ctx context.Context, req *model.Request, wire *chatGPTResponseWire, accumulator *chatGPTAccumulator) (*model.Response, error) {
	for index, item := range wire.Output {
		if err := cfg.apply(accumulator, item, index, true); err != nil {
			return nil, err
		}
	}
	allowToolRepair := len(req.Tools) > 0 && !req.DisableTools && sdkctx.AllowsToolRepair(ctx, req)
	message, err := accumulator.message(allowToolRepair)
	if err != nil {
		return nil, err
	}
	finishReason, rawFinishReason := chatGPTFinishReason(wire, accumulator.hasToolCall, accumulator.hasRefusal)
	usage := model.Usage{}
	if wire.Usage != nil {
		usage = wire.Usage.toKernelUsage()
	}
	return &model.Response{
		Message:              message,
		StepComplete:         true,
		TurnComplete:         true,
		Status:               model.ResponseStatusCompleted,
		FinishReason:         finishReason,
		RawFinishReason:      rawFinishReason,
		FinishReasonReported: true,
		Usage:                usage,
		Model:                firstNonEmptyString(wire.Model, cfg.model),
		Provider:             cfg.provider,
		ContextWindowTokens:  cfg.contextWindowTokens,
	}, nil
}

func (cfg responsesStreamConfig) apply(a *chatGPTAccumulator, item chatGPTOutputItem, index int, done bool) error {
	if cfg.name == "chatgpt" && item.Type == "function_call" && item.Namespace != "" && item.Namespace != "caelis" {
		return fmt.Errorf("chatgpt: unexpected function namespace")
	}
	if done && cfg.observe != nil {
		cfg.observe(item)
	}
	a.applyItem(item, index)
	return nil
}
