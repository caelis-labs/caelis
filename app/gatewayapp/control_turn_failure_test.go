package gatewayapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/runtime"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/session/memory"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/internal/controlplane"
	"github.com/caelis-labs/caelis/internal/kernel"
)

// Exercise the SDK's source observer and completion waiter, the fence, the
// Session spool and the HTTP client. Only the Agent and reviewer are synthetic.
func TestControlHTTPProducerFailureAfterApprovalCancellation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome error
		want    string
	}{
		{"producer deadline", context.DeadlineExceeded, "timeout"},
		{"typed cause", errorcode.Wrap(errorcode.Overloaded, "provider busy", errors.New("PRIVATE_CAUSE")), "overloaded"},
		{"private code", errorcode.New("PRIVATE_CODE", "external failure"), "unknown"},
		{"untyped prose", errors.New("context deadline exceeded"), "unknown"},
		{"approval cancellation alone", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			store := inmemory.NewStore(inmemory.Config{})
			active, err := store.StartSession(ctx, session.StartSessionRequest{AppName: "caelis", UserID: "owner", PreferredSessionID: "test-session"})
			if err != nil {
				t.Fatal(err)
			}
			engine, err := runtime.New(runtime.Config{Sessions: store, AgentFactory: chat.Factory{}})
			if err != nil {
				t.Fatal(err)
			}
			reviewCtx, stopReview := context.WithCancel(ctx)
			defer stopReview()
			inner := &reviewRuntime{Runtime: engine, reviewCtx: reviewCtx, reviewing: make(chan struct{}), outcome: tc.outcome}
			root := t.TempDir()
			logger := newRuntimeDiagnosticsLogger(root)
			fenced, err := controlplane.NewFencedRuntime(controlplane.FencedRuntimeConfig{
				Runtime: inner, Fences: store, OwnerID: "test-host", Diagnostics: logger,
			})
			if err != nil {
				t.Fatal(err)
			}
			gateway, err := kernel.New(kernel.Config{
				Sessions: store, Runtime: fenced, Resolver: controlClientIngressResolver{},
				ApprovalApprover: inner, DefaultApprovalMode: kernel.ApprovalModeAutoReview,
			})
			if err != nil {
				t.Fatal(err)
			}
			stack, sender, client := newControlHTTPClients(t, store, gateway, logger)
			observed, err := client.Reconnect(ctx, appserver.ReconnectRequest{SessionID: active.SessionID})
			if err != nil {
				t.Fatal(err)
			}
			defer observed.Subscription.Close()
			req := appserver.PromptRequest{WriteBase: appserver.WriteBase{OperationID: "test-operation", SessionID: active.SessionID}, Input: "PRIVATE_PROMPT"}
			receipt, err := sender.Prompt(ctx, req)
			if err != nil || receipt.OperationID != req.OperationID || receipt.Target.TurnID == "" {
				t.Fatalf("admission = %v, %v", receipt.Outcome, err)
			}
			select {
			case <-inner.reviewing:
				stopReview()
			case <-ctx.Done():
				t.Fatal("review did not start")
			}
			var assembler appserver.FeedDeliveryAssembler
			var codes []string
			state := ""
			for state == "" {
				events, _, err := nextGatewayFeedEvents(ctx, observed.Subscription, &assembler)
				if err != nil {
					t.Fatal(err)
				}
				for _, event := range events {
					terminal := eventstream.IsTurnTerminalLifecycle(event)
					if !terminal && event.Kind != eventstream.KindError {
						continue
					}
					if event.TurnID != receipt.Target.TurnID {
						t.Fatal("failure associated with another Turn")
					}
					if terminal {
						state = event.Lifecycle.State
					}
					raw, err := json.Marshal(event)
					if err != nil || bytes.Contains(raw, []byte("PRIVATE_")) {
						t.Fatal("invalid or unsafe client event")
					}
					codes = append(codes, string(event.ErrorCode))
				}
			}
			if err := stack.Close(); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(root, "logs", runtimeDiagnosticsFilename))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			got := string(data)
			if strings.Contains(got, "PRIVATE_") {
				t.Fatal("private diagnostics")
			}
			t.Logf("HTTP state=%s codes=%q logs=%s", state, codes, got)
			if tc.outcome == nil {
				if state != "completed" || len(codes) != 1 || codes[0] != "" || strings.Contains(got, `"outcome":"deadline"`) || strings.Contains(got, "Control Turn failed") {
					t.Fatal("review cancellation affected main Turn")
				}
				return
			}
			if state != "failed" || len(codes) != 2 || codes[0] != tc.want || codes[1] != tc.want {
				t.Errorf("HTTP error and terminal must both carry %s", tc.want)
			}
			hash := sha256.Sum256([]byte(receipt.Target.TurnID))
			correlation := fmt.Sprintf(`"turn_hash":"%x"`, hash[:12])
			for _, marker := range []string{`"phase":"wait_producer"`, `"msg":"Control Turn failed"`} {
				if strings.Count(got, marker) != 1 {
					t.Fatalf("expected one %s", marker)
				}
				for line := range strings.Lines(got) {
					if strings.Contains(line, marker) && !strings.Contains(line, correlation) {
						t.Errorf("missing Turn correlation on %s", marker)
					}
				}
			}
			if !strings.Contains(got, `"operation_id":"test-operation"`) || !strings.Contains(got, `"code":"`+tc.want+`"`) {
				t.Errorf("missing classified failure on original operation for %s", tc.want)
			}
		})
	}
}

type reviewRuntime struct {
	*runtime.Runtime
	reviewCtx context.Context
	reviewing chan struct{}
	outcome   error
}

func (r *reviewRuntime) Decide(ctx context.Context, _ approval.ReviewRequest) (approval.ReviewResult, error) {
	close(r.reviewing)
	<-ctx.Done()
	return approval.ReviewResult{}, ctx.Err()
}

func (r *reviewRuntime) Run(ctx context.Context, req agent.RunRequest) (agent.RunResult, error) {
	req.Agent = reviewedAgent{r, req}
	return r.Runtime.Run(ctx, req)
}

type reviewedAgent struct {
	r   *reviewRuntime
	req agent.RunRequest
}

func (a reviewedAgent) Name() string { return "review-fixture" }
func (a reviewedAgent) Run(ctx agent.Context) iter.Seq2[*session.Event, error] {
	return func(yield func(*session.Event, error) bool) {
		resp, err := a.req.ApprovalRequester.RequestApproval(a.r.reviewCtx, approval.Request{
			SessionRef: a.req.SessionRef, TurnID: a.req.TurnID, Call: tool.Call{ID: "reviewed", Name: "SyntheticTool"},
		})
		if !errors.Is(err, context.Canceled) || resp.Approved || ctx.Err() != nil {
			yield(nil, errors.New("unexpected review outcome"))
			return
		}
		if a.r.outcome != nil {
			yield(nil, a.r.outcome)
		}
	}
}
