package gatewayapp_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

type nativeModelTool struct{ Name, Input string }
type nativeModelScript struct {
	mu           sync.Mutex
	calls        []nativeModelTool
	index        int
	callSequence int
	seen         [][]byte
}

func (m *nativeModelScript) set(calls ...nativeModelTool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = calls
	m.index = 0
}
func (m *nativeModelScript) RoundTrip(req *http.Request) (*http.Response, error) {
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.seen = append(m.seen, append([]byte(nil), raw...))
	var message map[string]any
	finish := "stop"
	if m.index < len(m.calls) {
		call := m.calls[m.index]
		m.index++
		m.callSequence++
		message = map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": fmt.Sprintf("native-%d", m.callSequence), "index": 0, "type": "function", "function": map[string]any{"name": call.Name, "arguments": call.Input}}}}
		finish = "tool_calls"
	} else {
		message = map[string]any{"role": "assistant", "content": "Native operation complete."}
	}
	m.mu.Unlock()
	body, err := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": message, "finish_reason": finish}}})
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: " + string(body) + "\n\ndata: [DONE]\n\n")), Request: req}, nil
}
