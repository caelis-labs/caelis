package providers

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
)

func TestChatGPTSearchCollectsDoneItemsExactlyOnce(t *testing.T) {
	for _, source := range []string{"event", "item", "both"} {
		t.Run(source, func(t *testing.T) {
			server := newProviderTestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				tools := body["tools"].([]any)
				if r.URL.Path != "/responses" || body["store"] != false || body["stream"] != true || body["model"] != "gpt-6-luna" || tools[0].(map[string]any)["type"] != "web_search" {
					t.Errorf("bad search: %v", body)
				}
				call := map[string]any{"type": "web_search_call", "id": "ws", "status": "completed"}
				citation := map[string]any{"type": "url_citation", "url": "https://example.org/page", "title": "source", "start_index": 0, "end_index": 6}
				part := map[string]any{"type": "output_text", "text": "answer"}
				if source != "event" {
					part["annotations"] = []any{citation}
				}
				msg := map[string]any{"type": "message", "id": "m", "status": "completed", "content": []any{part}}
				output := []any{}
				if source == "both" {
					output = []any{call, msg}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				writeChatGPTSSE(t, w,
					map[string]any{"type": "response.output_item.done", "output_index": 0, "item": call},
					map[string]any{"type": "response.output_text.delta", "output_index": 1, "item_id": "m", "delta": "answer"})
				if source != "item" {
					writeChatGPTSSE(t, w, map[string]any{"type": "response.output_text.annotation.added", "output_index": 1, "item_id": "m", "content_index": 0, "annotation_index": 0, "annotation": citation})
				}
				writeChatGPTSSE(t, w,
					map[string]any{"type": "response.output_item.done", "output_index": 1, "item": msg},
					map[string]any{"type": "response.completed", "response": map[string]any{"status": "completed", "output": output}})
			}))
			l := newChatGPT(Config{Provider: "chatgpt", Model: "gpt-6-luna", BaseURL: server.URL, HTTPClient: server.Client()})
			out, err := l.SearchWeb(t.Context(), model.WebSearchRequest{Query: "example"})
			server.Close()
			if err != nil || out.Answer != "answer" || len(out.Citations) != 1 || len(out.Results) != 1 || len(out.Citations[0].Sources) != 1 || out.Citations[0].Sources[0].RefID != out.Results[0].RefID || out.Results[0].URL != "https://example.org/page" {
				t.Fatalf("%+v %v", out, err)
			}
		})
	}
}
