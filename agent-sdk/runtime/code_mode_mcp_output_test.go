package runtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode/gojaexec"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestCodeModeMCPOutputFormatAndHostReceipt(t *testing.T) {
	t.Parallel()
	const (
		outputKey  = "dev.caelis.dtw/output"
		summaryKey = "dev.caelis.dtw/action-summary"
		mixed      = "{\"execution_id\":\"exe_fixture\"}\n\nElements (id role \"name\")\n  w1.e1 button \"Save\" [press]"
		failed     = "{\"error\":{\"code\":\"selector_not_found\"}}\n\nAction issues\n  call=1 code=\"selector_not_found\""
		typed      = `{"execution_id":"exe_fixture","view":{"elements":[{"id":"w1.e1"}]}}`
	)
	for _, tc := range []struct {
		name, body, checks string
		explicit, fail     bool
	}{
		{"mixed", mixed, `const r=await dtw.exec(args);if(r.data!==undefined||r.media.length!==1||!r.text.includes("w1.e1"))throw Error("mixed Body changed");`, false, false},
		{"typed", typed, `const r=await tools.call("dtw__exec",args,{output:"json"});if(r.data.view.elements[0].id!=="w1.e1"||r.text!=="")throw Error("typed Body changed");`, true, false},
		{"failed", failed, `const failed=await dtw.exec(args);const r=failed.result;if(failed.ok!==false||!r.text.includes("selector_not_found"))throw Error("failed Body changed");`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, active, root := codeModeStore(t)
			var bitmap bytes.Buffer
			if err := png.Encode(&bitmap, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "dtw-fixture", Version: "0.7.0"}, nil)
			server.AddTool(&mcpsdk.Tool{Name: "exec", InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
				calls.Add(1)
				var want any
				if tc.explicit {
					want = "json"
				}
				if got := req.Params.Meta[outputKey]; got != want {
					t.Errorf("metadata on first MCP call = %v, want %v", got, want)
				}
				if string(req.Params.Arguments) != `{"app":"fixture","source":"return 1;"}` {
					t.Errorf("output option changed MCP arguments: %s", req.Params.Arguments)
				}
				res := &mcpsdk.CallToolResult{
					Meta:    mcpsdk.Meta{summaryKey: json.RawMessage(`{"execution_id":"exe_fixture","effects":{"dispatch":{"dispatched":1},"acknowledgements":[{"call":1,"operation":"scene.setValue","confirmed":"element_value_set"}]}}`)},
					IsError: tc.fail, Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: tc.body}},
				}
				if !tc.fail {
					res.Content = append(res.Content, &mcpsdk.ImageContent{Data: bitmap.Bytes(), MIMEType: "image/png"})
				}
				if tc.explicit {
					res.StructuredContent = json.RawMessage(typed)
				}
				return res, nil
			})
			endpoint := httptest.NewServer(mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return server }, nil))
			defer endpoint.Close()
			manager, err := mcp.NewManager(t.Context(), []mcp.ServerSpec{{PluginID: "desktop-world", Name: "dtw", URL: endpoint.URL, PrefixTools: []string{"exec"}}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer manager.Close()
			<-manager.Initialized()
			script := `const args={app:"fixture",source:"return 1;"};` + tc.checks +
				`if(r["dev.caelis.dtw/action-summary"]!==undefined||r.host_metadata!==undefined)throw Error("host metadata leaked");return r;`
			driver := &mcpScriptModel{steps: func(i int, _ *model.Request) []model.ToolCall {
				if i == 0 {
					raw, _ := json.Marshal(map[string]string{"code": script})
					return []model.ToolCall{{ID: "script", Name: codemode.ToolName, Args: string(raw)}}
				}
				return nil
			}}
			js := &codemode.Tool{Name: codemode.ToolName, Executor: &gojaexec.Executor{}, JSONOutputMetadataKey: func(def tool.Definition) string {
				if def.Name == "dtw__exec" {
					return outputKey
				}
				return ""
			}}
			live, _ := runCodeMode(t, store, active, agent.AgentSpec{Model: codeModeImageModel{driver}, DeferredTools: manager, Tools: []tool.Tool{js}}, nil, nil)
			if calls.Load() != 1 || len(driver.requests) != 2 {
				t.Fatalf("tool calls=%d requests=%d; expected one execution and follow-up", calls.Load(), len(driver.requests))
			}
			got := errorDeliveryModelResult(t, driver.requests[1], "script")
			visible, err := json.Marshal(got)
			if err != nil || bytes.Contains(visible, []byte(summaryKey)) || bytes.Contains(visible, []byte("element_value_set")) || got.IsError {
				t.Fatalf("unexpected model result (or leaked host evidence): %s, %v", visible, err)
			}
			if tc.fail {
				if !bytes.Contains(visible, []byte("selector_not_found")) || bytes.Contains(visible, []byte("failed Body changed")) {
					t.Fatalf("failed Body not preserved: %s", visible)
				}
			} else {
				if len(got.Content) != 2 {
					t.Fatalf("expected one payload and original PNG: %s", visible)
				}
				p, img := got.Content[0], got.Content[1].Media
				if tc.explicit {
					img, p = got.Content[0].Media, got.Content[1]
				}
				if img == nil || img.MimeType != "image/png" || img.Source.Data != base64.StdEncoding.EncodeToString(bitmap.Bytes()) {
					t.Fatalf("image changed: %s", visible)
				}
				if tc.explicit && (p.JSON == nil || string(p.JSON.Value) != typed) || !tc.explicit && (p.Text == nil || p.Text.Text != mixed) {
					t.Fatalf("payload changed: %s", visible)
				}
			}

			reopened := newLogicalFileStore(t, sessionfile.Config{RootDir: filepath.Join(root, "sessions")})
			replay, err := reopened.Events(t.Context(), session.EventsRequest{SessionRef: active.SessionRef, IncludeTransient: true})
			if err != nil {
				t.Fatal(err)
			}
			var expected string
			for _, events := range [][]*session.Event{live, replay} {
				count := 0
				for _, event := range events {
					if event.Tool == nil || event.Tool.Result == nil {
						continue
					}
					summary := string(event.Tool.Result.HostMetadata[summaryKey])
					if event.Tool.Name == codemode.ToolName && summary != "" {
						t.Fatal("outer script inherited child host evidence")
					}
					if event.Tool.Name != "dtw__exec" {
						continue
					}
					count++
					if event.Tool.Binding == nil || !strings.Contains(summary, `"execution_id":"exe_fixture"`) {
						t.Fatalf("lost verified same-call evidence: %+v, %s", event.Tool.Binding, summary)
					}
					if expected == "" {
						expected = summary
					} else if summary != expected {
						t.Fatalf("changed durable summary: %s != %s", summary, expected)
					}
				}
				if count != 1 {
					t.Fatalf("expected exactly one settled child result, got %d", count)
				}
			}
		})
	}
}
