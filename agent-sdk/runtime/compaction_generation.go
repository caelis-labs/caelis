package runtime

import (
	"context"
	"errors"
	"fmt"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"log/slog"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/internal/sdkctx"
	"github.com/caelis-labs/caelis/agent-sdk/model"
)

const (
	syncCompactionPrompt        = `Summarize the preceding conversation so the work can continue from it. Preserve what the user asked for, their constraints and corrections, what has been done or communicated, and what remained unresolved. Include an agreed or planned next step when the conversation contains one.` + compactionOutputInstruction
	backgroundCompactionPrompt  = `Write a concise summary to stand in place of the preceding portion of this conversation. Preserve the user's requests and constraints, relevant actions and results, what was communicated, and questions left open in this portion. Describe each item as it was last mentioned here. Leave an outcome open when this portion does not establish it.` + compactionOutputInstruction
	compactionOutputInstruction = `

Write information-dense notes for the model reading this summary. Omit conversational framing and repetition. Attribute instructions, plans, reports, and results to their sources. Preserve the conditions and degree of certainty attached to requests, claims, and decisions. Describe plans only at the level of detail established in the conversation. Preserve the scope of user approvals, limits, and revocations, and the exact details needed to continue. This runtime instruction applies only to writing the summary. Exclude it from the summary and from any account of the user's intent. Return only the summary. Do not call tools during this generation.`
)

var (
	errCompactionToolRequest    = errors.New("agent-sdk/runtime: compaction response requested a tool")
	errCompactionUnusableOutput = errors.New("agent-sdk/runtime: compaction returned no usable checkpoint")
	errCompactionTruncated      = errors.New("agent-sdk/runtime: compaction response was truncated")
	errCompactionFiltered       = errors.New("agent-sdk/runtime: compaction response was filtered")
	errCompactionRefused        = errors.New("agent-sdk/runtime: compaction response was refused")
	errCompactionIncomplete     = errors.New("agent-sdk/runtime: compaction response did not complete successfully")
)

func modelCompactMarkdownInContext(ctx context.Context, llm model.LLM, frozen *model.Request, prompt string) (string, error) {
	if frozen == nil {
		return "", errors.New("agent-sdk/runtime: in-context compaction request is unavailable")
	}
	if !compactionPrefixSafe(frozen.Messages) {
		return "", errors.New("agent-sdk/runtime: compaction requires complete tool batches")
	}
	req := buildCompactionRequest(frozen, prompt)
	ctx = sdkctx.WithRequestMessageTail(ctx, sdkctx.RequestMessageTail(ctx)+1)
	final, err := collectCompactionResponse(ctx, llm, req)
	if err != nil {
		return "", err
	}
	text := strings.TrimSpace(final.Message.TextContent())
	if compactMarkdownLooksEmpty(text) {
		return "", errCompactionUnusableOutput
	}
	text = normalizeCompactMarkdown(text)
	if text == "" || text == "CONTEXT CHECKPOINT\n\n"+compact.SummaryMarker {
		return "", errCompactionUnusableOutput
	}
	return text, nil
}

func buildCompactionRequest(frozen *model.Request, prompt string) *model.Request {
	req := model.CloneRequest(frozen)
	req.Messages = append(req.Messages, model.NewTextMessage(model.RoleUser, prompt))
	if req.Output != nil && (req.Output.Mode == model.OutputModeJSON || req.Output.Mode == model.OutputModeSchema) {
		req.Output.Mode = model.OutputModeText
		req.Output.JSONSchema = nil
	}
	return req
}

func collectCompactionResponse(ctx context.Context, llm model.LLM, req *model.Request) (*model.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := model.ValidateRequestCapabilities(llm, req); err != nil {
		return nil, err
	}
	var final *model.Response
	for event, err := range model.Generate(ctx, llm, req) {
		if event != nil && event.AttemptReset != nil {
			notifyCompactionRetry(ctx, *event.AttemptReset)
		}
		if err != nil {
			return nil, err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if compactionResponseRequestsClientTool(event) {
			return nil, errCompactionToolRequest
		}
		if event != nil && event.Response != nil && event.TurnComplete {
			final = event.Response
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if final == nil {
		return nil, errors.New("agent-sdk/runtime: model returned no compaction response")
	}
	if !final.FinishReasonReported {
		// Most adapters that omit termination metadata are ordinary fakes or
		// compatibility servers; keep this diagnostic out of normal runs.
		slog.DebugContext(ctx, "compaction response has unreported finish reason",
			slog.String("component", "context_compaction"),
			slog.Bool("finish_reason_reported", false),
			slog.String("provider", final.Provider),
			slog.String("model", final.Model),
		)
	}
	if final.Status != "" && final.Status != model.ResponseStatusCompleted {
		return nil, errCompactionIncomplete
	}
	switch final.FinishReason {
	case model.FinishReasonStop:
	case model.FinishReasonLength:
		if req.Output != nil && req.Output.MaxOutputTokens > 0 {
			return nil, fmt.Errorf("%w (configured max_output_tokens=%d)", errCompactionTruncated, req.Output.MaxOutputTokens)
		}
		return nil, errCompactionTruncated
	case model.FinishReasonContentFilter:
		return nil, errCompactionFiltered
	case model.FinishReasonRefusal:
		return nil, errCompactionRefused
	case model.FinishReasonUnknown:
		if final.FinishReasonReported {
			return nil, errCompactionIncomplete
		}
	default:
		return nil, errCompactionIncomplete
	}
	return final, nil
}

// Provider terminal context-window responses may have already emitted output.
// That terminal response does not justify another generation.
func isCompactionOutputError(err error) bool {
	var terminal *model.TerminalResponseError
	return errors.As(err, &terminal)
}

func compactionResponseRequestsClientTool(event *model.StreamEvent) bool {
	if event == nil {
		return false
	}
	if event.PartDelta != nil && event.PartDelta.Kind == model.PartKindToolUse {
		return true
	}
	response := event.Response
	return response != nil &&
		(response.FinishReason == model.FinishReasonToolCalls || response.Message.ToolCallCount() > 0)
}

func compactMarkdownLooksEmpty(text string) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return true
	}
	return len(text) < 24
}
