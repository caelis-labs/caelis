package gatewayapp

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	sdkruntime "github.com/caelis-labs/caelis/agent-sdk/runtime"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

const guardianCompactionSummary = "The user requested a synthetic inspection. Initial probe completed. Continue with the pending reviewed probe."

func TestGuardianReviewPreservesParentAsyncCompaction(t *testing.T) {
	t.Parallel()
	for _, stopParent := range []bool{false, true} {
		name := "adopt after approval"
		if stopParent {
			name = "stop after approval"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			service, active := newApprovalReviewerTestSession(t, ctx)
			appendApprovalReviewerTextEvent(t, ctx, service, active, session.EventTypeUser, model.RoleUser,
				strings.Repeat("covered history; ", 800))
			fence, err := service.(session.SessionFenceService).AcquireSessionFence(ctx, session.AcquireSessionFenceRequest{
				SessionRef: active.SessionRef, OwnerID: "parent-runtime",
			})
			if err != nil {
				t.Fatal(err)
			}
			reviewer := newGuardianApprovalApprover(service)
			defer reviewer.Close()

			started := make(chan context.Context, 1)
			approved := make(chan context.Context, 1)
			requestAfter := make(chan *model.Request, 1)
			allowSummary, allowTool, holdCancelledSummary := make(chan struct{}), make(chan struct{}), make(chan struct{})
			releaseSummary := sync.OnceFunc(func() { close(allowSummary) })
			step := 0
			mainModel := guardianCompactionProbeModel(func(ctx context.Context, req *model.Request) (model.Message, error) {
				prompt := req.Messages[len(req.Messages)-1].TextContent()
				switch {
				case strings.HasPrefix(prompt, "Write a concise summary"):
					started <- ctx
					select {
					case <-allowSummary:
						return model.NewTextMessage(model.RoleAssistant, guardianCompactionSummary), nil
					case <-ctx.Done():
						select {
						case <-holdCancelledSummary:
							<-allowSummary
						default:
						}
						return model.Message{}, ctx.Err()
					}
				case strings.HasPrefix(prompt, "Summarize the preceding conversation"):
					return model.Message{}, errors.New("unexpected synchronous compaction fallback")
				}
				step++
				switch step {
				case 1:
					return model.NewMessage(model.RoleAssistant, model.NewToolUsePart("initial", "InitialProbe", []byte("{}"))), nil
				case 2:
					return model.NewMessage(model.RoleAssistant, model.NewToolUsePart("reviewed", "ReviewedProbe", []byte("{}"))), nil
				default:
					requestAfter <- model.CloneRequest(req)
					return model.NewTextMessage(model.RoleAssistant, "Inspection complete."), nil
				}
			})
			tail := "reviewed tool result: " + strings.Repeat("new fact; ", 850)
			jsonObject := map[string]any{"type": "object"}
			guardian := &approvalReviewerFakeModel{responses: []string{`{"option_id":"allow_once"}`}}
			runtime, err := sdkruntime.New(sdkruntime.Config{
				Sessions: service, AgentFactory: chat.Factory{}, Compaction: sdkruntime.CompactionConfig{
					Enabled: true, WatermarkRatio: .5, ForceWatermarkRatio: .75, ReserveOutputTokens: 100, SafetyMarginTokens: 100,
					Async: sdkruntime.AsyncCompactionConfig{Enabled: true, StartRatio: .25},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			run, err := runtime.Run(session.ContextWithRuntimeFence(ctx, fence), agent.RunRequest{
				SessionRef: active.SessionRef, Input: "Inspect the fixture.", AgentSpec: agent.AgentSpec{
					Name: "main", Model: mainModel, Tools: []tool.Tool{
						tool.NamedTool{Def: tool.Definition{Name: "InitialProbe", InputSchema: jsonObject}, Invoke: func(context.Context, tool.Call) (tool.Result, error) {
							return tool.Result{Content: []tool.ContentBlock{tool.Text("Initial probe complete.")}}, nil
						}},
						tool.NamedTool{Def: tool.Definition{Name: "ReviewedProbe", InputSchema: jsonObject}, Invoke: func(ctx context.Context, _ tool.Call) (tool.Result, error) {
							select {
							case <-ctx.Done():
								return tool.Result{}, ctx.Err()
							case candidateCtx := <-started:
								result, err := reviewer.ReviewApproval(ctx, approvalReviewerTestRequest(active, guardian, "review fixture", nil))
								if err := errors.Join(err, ctx.Err()); err != nil {
									return tool.Result{}, fmt.Errorf("review parent tool: %w", err)
								}
								if !result.Approved || result.OptionID != "allow_once" {
									return tool.Result{}, fmt.Errorf("Guardian did not approve the parent tool: %+v", result)
								}
								approved <- candidateCtx
							}
							select {
							case <-ctx.Done():
								return tool.Result{}, ctx.Err()
							case <-allowTool:
								return tool.Result{Content: []tool.ContentBlock{tool.Text(tail)}}, nil
							}
						}},
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = run.Handle.Close()
				releaseSummary()
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = run.Handle.WaitCompletion(cleanup)
			}()

			candidateCtx := receiveGuardianCompaction(t, ctx, approved)
			if err := candidateCtx.Err(); err != nil {
				t.Fatalf("Guardian approved while the parent tool was live, but its staging Turn canceled the parent summary: %v", err)
			}
			if stopParent {
				close(holdCancelledSummary)
				if err := run.Handle.Cancel().Err; err != nil {
					t.Fatal(err)
				}
				receiveGuardianCompaction(t, ctx, candidateCtx.Done())
				wait, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
				defer cancel()
				if err := run.Handle.WaitCompletion(wait); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("parent completed before its canceled candidate returned: %v", err)
				}
				releaseSummary()
				if err := run.Handle.WaitCompletion(ctx); !errors.Is(err, context.Canceled) {
					t.Fatalf("stopped parent Turn: %v", err)
				}
			} else {
				releaseSummary()
				// The tail crosses the foreground watermark with the old history,
				// so pre-dispatch waits for the matching candidate if still finishing.
				close(allowTool)
				req := receiveGuardianCompaction(t, ctx, requestAfter)
				hasSummary, hasTail := false, false
				for _, message := range req.Messages {
					hasSummary = hasSummary || strings.Contains(message.TextContent(), guardianCompactionSummary)
					if strings.Contains(message.TextContent(), "covered history;") {
						t.Fatal("covered history leaked into the rebuilt request")
					}
					for _, part := range message.Parts {
						if result := part.ToolResult; result != nil && result.ToolUseID == "reviewed" && !result.IsError {
							for _, content := range result.Content {
								hasTail = hasTail || content.Text != nil && content.Text.Text == tail
							}
						}
					}
				}
				if !hasSummary || !hasTail {
					t.Fatalf("rebuilt request summary=%v post-cut tool result=%v", hasSummary, hasTail)
				}
				if err := run.Handle.WaitCompletion(ctx); err != nil {
					t.Fatal(err)
				}
			}
			loaded, err := service.LoadSession(ctx, session.LoadSessionRequest{SessionRef: active.SessionRef})
			if err != nil {
				t.Fatal(err)
			}
			_, checkpoint, found := compact.LatestCompactEvent(loaded.Events)
			if stopParent && found || !stopParent && (!found || checkpoint.Trigger != "async_candidate") {
				t.Fatalf("stop=%v checkpoint found=%v trigger=%q", stopParent, found, checkpoint.Trigger)
			}
		})
	}
}

func receiveGuardianCompaction[T any](t *testing.T, ctx context.Context, value <-chan T) T {
	t.Helper()
	select {
	case got := <-value:
		return got
	case <-ctx.Done():
		t.Fatalf("waiting for Guardian compaction fixture: %v", ctx.Err())
		var zero T
		return zero
	}
}

type guardianCompactionProbeModel func(context.Context, *model.Request) (model.Message, error)

func (guardianCompactionProbeModel) Name() string             { return "compaction-fixture" }
func (guardianCompactionProbeModel) ProviderName() string     { return "fixture" }
func (guardianCompactionProbeModel) ContextWindowTokens() int { return 10000 }
func (guardianCompactionProbeModel) Capabilities() model.Capabilities {
	return model.Capabilities{ToolCalls: true, Streaming: true}
}

func (m guardianCompactionProbeModel) Generate(ctx context.Context, req *model.Request) iter.Seq2[*model.StreamEvent, error] {
	return func(yield func(*model.StreamEvent, error) bool) {
		message, err := m(ctx, req)
		if err != nil {
			yield(nil, err)
			return
		}
		yield(model.StreamEventFromResponse(&model.Response{Message: message, StepComplete: true, TurnComplete: true}), nil)
	}
}
