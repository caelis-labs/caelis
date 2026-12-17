package modelconfig

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/judgment"
)

func TestCustomDecisionsChecksDistributionAndPredicates(t *testing.T) {
	const good = `{"model":"gpt-6-luna","answers":[{"type":"predicate","name":"p","probability":0},{"type":"choice","name":"q","choice":"x","confidence":1,"probabilities":[{"value":"x","probability":1},{"value":"y","probability":0}]}],"usage":{"input_tokens":155,"output_tokens":0}}`
	req := judgment.Request{State: map[string]string{"input": "synthetic"}, Questions: map[string]judgment.Question{
		"q": {Type: judgment.Choice, Instructions: "Select", Criteria: map[string]string{"x": "First", "y": "Second"}},
		"p": {Type: judgment.Noul, Instructions: "Known?"},
	}}
	for _, tc := range []struct{ name, from, to string }{
		{"valid", "", ""},
		{"missing predicate", `,"probability":0`, ""},
		{"null predicate", `"probability":0`, `"probability":null`},
		{"null competitor", `"y","probability":0`, `"y","probability":null`},
		{"missing competitor", `,{"value":"y","probability":0}`, ""},
		{"duplicate value", `"value":"y"`, `"value":"x"`},
		{"additional duplicate", `"probabilities":[`, `"probabilities":[{"value":"x","probability":1},`},
		{"duplicate question", `"answers":[`, `"answers":[{"name":"p","type":"predicate","probability":0},`},
		{"unknown option", `"value":"y"`, `"value":"z"`},
		{"wrong top", `"choice":"x"`, `"choice":"y"`},
		{"refusal", `"type":"choice"`, `"type":"refusal"`},
		{"wrong sum", `"probability":1`, `"probability":0.9`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: modelconfigRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				var body struct{ Model string }
				if r.Method != "POST" || r.URL.Path != "/v1/decisions" || json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != "gpt-6-luna" {
					t.Error("wrong Decisions route or upstream ID")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(strings.Replace(good, tc.from, tc.to, 1)))}, nil
			})}
			configs, err := AssembleConnect(t.Context(), ConnectRequest{Provider: "custom-decisions", BaseURL: "https://example.invalid/v1", Models: []ModelSelection{{Name: "gpt-6-luna"}}, HTTPClient: client, APIKey: "fixture"}, ConnectOptions{})
			if err != nil || len(configs) != 1 || !IsJudgment(configs[0]) || !strings.HasPrefix(configs[0].EndpointID, "decisions-") {
				t.Fatalf("custom protocol %v", err)
			}
			ev, err := BuildJudgment(configs[0])
			if err != nil {
				t.Fatal(err)
			}
			got, err := ev.Evaluate(t.Context(), req)
			if calls != 1 {
				t.Fatalf("made %d calls", calls)
			}
			if tc.name != "valid" {
				if !errors.Is(err, ErrInvalidJudgment) {
					t.Fatalf("accepted malformed response: %v", err)
				}
				return
			}
			if err != nil || got.Answers["q"].Choice != "x" || *got.Answers["p"].Noul != 0 || got.Usage.InputTokens != 155 {
				t.Fatalf("result=%v err=%v", got, err)
			}
		})
	}
}
