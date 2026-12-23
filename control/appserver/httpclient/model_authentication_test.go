package httpclient

import (
	"net/http"
	"testing"

	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/modelconfig"
)

func TestChatGPTSignInStreamRequiresMatchingReceipt(t *testing.T) {
	for _, failure := range []string{"interrupted", "foreign progress", "foreign receipt"} {
		t.Run(failure, func(t *testing.T) {
			const op = "login"
			revision := uint64(9)
			attempts, links := 0, 0
			client, closeServer := newFixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
				attempts++
				assertFixtureRequest(t, r, http.MethodPost, op)
				if r.Header.Get("Accept") != "text/event-stream" || r.Header.Get("If-Match") != `"9"` {
					t.Error("missing authentication stream or revision headers")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				snapshot := appserver.ModelAuthenticationSnapshot{OperationID: op, Sequence: 2, Phase: "waiting_for_browser", VerificationURL: "https://example.invalid/auth"}
				if failure == "foreign progress" {
					snapshot.OperationID = "other"
				}
				writeFixtureSSE(t, w, "model_authentication", "", snapshot)
				if failure == "foreign receipt" {
					writeFixtureSSE(t, w, "model_authentication", "", appserver.ModelAuthenticationSnapshot{
						OperationID: op, Sequence: 5, Phase: "finished", Result: &appserver.CommandResult{OperationID: "other", Outcome: appserver.OutcomeCommitted},
					})
				}
			})
			defer closeServer()
			ctx := modelconfig.WithAuthProgress(t.Context(), func(modelconfig.AuthProgress) { links++ })
			result, err := client.ConnectModel(ctx, appserver.ConnectModelRequest{
				WriteBase: appserver.WriteBase{OperationID: op, ExpectedRevision: &revision},
				Config:    appserver.ConnectConfig{Provider: "chatgpt"}, AuthenticateOnly: true,
			})
			if err == nil || result.Outcome != appserver.OutcomeUnknown || result.OperationID != op || attempts != 1 {
				t.Fatalf("unproven result: %+v err=%v attempts=%d", result, err, attempts)
			}
			if (failure == "foreign progress" && links != 0) || (failure != "foreign progress" && links != 1) {
				t.Fatalf("delivered %d unexpected progress updates", links)
			}
		})
	}
}
