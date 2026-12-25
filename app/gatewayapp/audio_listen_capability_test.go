package gatewayapp_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/hook"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/policy"
	"github.com/caelis-labs/caelis/agent-sdk/runtime"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/host"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/filesystem"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode"
	"github.com/caelis-labs/caelis/control/modelconfig"
)

type audioFixtureRoundTripFunc func(*http.Request) (*http.Response, error)

func (f audioFixtureRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type audioFixtureAllowPolicy struct{}

func (audioFixtureAllowPolicy) Lookup(context.Context, string) (policy.Mode, bool, error) {
	return policy.NamedMode{
		ID: "allow-all",
		Decide: func(context.Context, policy.ToolContext) (policy.Decision, error) {
			return policy.Decision{Action: policy.ActionAllow}, nil
		},
	}, true, nil
}

func makeSyntheticWAV(freqHz float64, durationSec float64) []byte {
	const sampleRate = 16000
	numSamples := int(float64(sampleRate) * durationSec)
	dataSize := numSamples * 2
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36+dataSize))
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sampleRate*2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(16))
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(dataSize))
	for i := 0; i < numSamples; i++ {
		t := float64(i) / float64(sampleRate)
		sample := int16(math.Sin(2*math.Pi*freqHz*t) * 12000)
		_ = binary.Write(&buf, binary.LittleEndian, sample)
	}
	return buf.Bytes()
}

func responsesToolNames(rawBody []byte) []string {
	var body struct {
		Tools []struct {
			Type  string `json:"type"`
			Name  string `json:"name"`
			Tools []struct {
				Type string `json:"type"`
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(rawBody, &body); err != nil {
		return nil
	}
	var names []string
	for _, t := range body.Tools {
		if t.Type == "namespace" {
			for _, nested := range t.Tools {
				if nested.Name != "" {
					names = append(names, nested.Name)
				}
			}
			continue
		}
		if t.Name != "" {
			names = append(names, t.Name)
		}
	}
	return names
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func extractFunctionCallOutputAudio(t *testing.T, rawBody []byte, callID string) [][]byte {
	t.Helper()
	var body struct {
		Input []struct {
			Type   string          `json:"type"`
			CallID string          `json:"call_id"`
			Output json.RawMessage `json:"output"`
		} `json:"input"`
	}
	if err := json.Unmarshal(rawBody, &body); err != nil {
		t.Fatalf("unmarshal responses request: %v", err)
	}
	var decoded [][]byte
	for _, item := range body.Input {
		if item.Type != "function_call_output" {
			continue
		}
		if callID != "" && item.CallID != callID {
			continue
		}
		var parts []struct {
			Type     string `json:"type"`
			AudioURL string `json:"audio_url"`
		}
		if err := json.Unmarshal(item.Output, &parts); err != nil {
			continue
		}
		for _, part := range parts {
			if part.Type != "input_audio" {
				continue
			}
			b64, ok := strings.CutPrefix(part.AudioURL, "data:audio/wav;base64,")
			if !ok {
				t.Fatalf("unexpected audio_url prefix: %q", part.AudioURL)
			}
			raw, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				t.Fatalf("decode audio_url base64: %v", err)
			}
			decoded = append(decoded, raw)
		}
	}
	return decoded
}

func extractSearchToolsResult(t *testing.T, rawBody []byte, callID string) map[string]struct {
	HasEntry  bool
	ErrorCode string
} {
	t.Helper()
	var body struct {
		Input []struct {
			Type   string          `json:"type"`
			CallID string          `json:"call_id"`
			Output json.RawMessage `json:"output"`
		} `json:"input"`
	}
	if err := json.Unmarshal(rawBody, &body); err != nil {
		t.Fatalf("unmarshal responses request: %v", err)
	}
	for _, item := range body.Input {
		if item.Type != "function_call_output" || item.CallID != callID {
			continue
		}
		var outputText string
		if err := json.Unmarshal(item.Output, &outputText); err != nil {
			t.Fatalf("expected string function_call_output for %s: %s", callID, string(item.Output))
		}
		var payload struct {
			Tools []struct {
				Name      string          `json:"name"`
				Entry     json.RawMessage `json:"entry"`
				ErrorCode string          `json:"error_code"`
			} `json:"tools"`
		}
		if err := json.Unmarshal([]byte(outputText), &payload); err != nil {
			t.Fatalf("parse tools.search output %q: %v", outputText, err)
		}
		out := make(map[string]struct {
			HasEntry  bool
			ErrorCode string
		}, len(payload.Tools))
		for _, entry := range payload.Tools {
			out[entry.Name] = struct {
				HasEntry  bool
				ErrorCode string
			}{
				HasEntry:  len(entry.Entry) > 0 && string(entry.Entry) != "null",
				ErrorCode: entry.ErrorCode,
			}
		}
		return out
	}
	t.Fatalf("function_call_output %q not found in request: %s", callID, string(rawBody))
	return nil
}

func makeResponsesHTTPResponse(stream bool, modelName string, outputItemJSON string) *http.Response {
	if stream {
		var body strings.Builder
		fmt.Fprintf(&body, "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":%s}\n\n", outputItemJSON)
		fmt.Fprintf(&body, "data: {\"type\":\"response.completed\",\"response\":{\"model\":%q,\"status\":\"completed\",\"output\":[]}}\n\n", modelName)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(body.String())),
		}
	}
	body := fmt.Sprintf(`{"model":%q,"status":"completed","output":[%s]}`, modelName, outputItemJSON)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestListenCapabilityFollowsModelDeclarationNotWhitelist(t *testing.T) {
	t.Parallel()
	yes, no := true, false

	type providerCase struct {
		name            string
		wantListen      bool
		wantImage       bool
		stream          bool
		buildConfigFunc func(t *testing.T, client *http.Client) modelconfig.Config
	}

	cases := []providerCase{
		{
			name:       "magpie non-default url declared audio",
			wantListen: true,
			wantImage:  true,
			buildConfigFunc: func(t *testing.T, client *http.Client) modelconfig.Config {
				configs, err := modelconfig.AssembleConnect(t.Context(), modelconfig.ConnectRequest{
					Provider:   "magpie",
					BaseURL:    "https://gateway-a.invalid/v1",
					APIKey:     "fixture-token",
					HTTPClient: client,
					Models:     []modelconfig.ModelSelection{{Name: "acme/audio-v1"}},
				}, modelconfig.ConnectOptions{})
				if err != nil || len(configs) != 1 {
					t.Fatalf("AssembleConnect() = %#v, %v", configs, err)
				}
				return configs[0]
			},
		},
		{
			name:       "custom responses explicit audio declaration",
			wantListen: true,
			wantImage:  true,
			buildConfigFunc: func(t *testing.T, client *http.Client) modelconfig.Config {
				configs, err := modelconfig.AssembleConnect(t.Context(), modelconfig.ConnectRequest{
					Provider:   "custom-responses",
					BaseURL:    "https://gateway-b.invalid/v1",
					APIKey:     "fixture-token",
					HTTPClient: client,
					Models:     []modelconfig.ModelSelection{{Name: "other/audio-v2", ImageInput: &yes, AudioInput: &yes}},
				}, modelconfig.ConnectOptions{})
				if err != nil || len(configs) != 1 {
					t.Fatalf("AssembleConnect() = %#v, %v", configs, err)
				}
				return configs[0]
			},
		},
		{
			name:       "old magpie whitelist route without audio modality stays hidden",
			wantListen: false,
			wantImage:  true,
			buildConfigFunc: func(t *testing.T, client *http.Client) modelconfig.Config {
				configs, err := modelconfig.AssembleConnect(t.Context(), modelconfig.ConnectRequest{
					Provider:   "magpie",
					BaseURL:    "http://127.0.0.1:3425/v1",
					HTTPClient: client,
					Models:     []modelconfig.ModelSelection{{Name: "codex/gpt-6.3-astra"}},
				}, modelconfig.ConnectOptions{})
				if err != nil || len(configs) != 1 {
					t.Fatalf("AssembleConnect() = %#v, %v", configs, err)
				}
				return configs[0]
			},
		},
		{
			name:       "custom responses non-audio hides Listen",
			wantListen: false,
			wantImage:  true,
			buildConfigFunc: func(t *testing.T, client *http.Client) modelconfig.Config {
				configs, err := modelconfig.AssembleConnect(t.Context(), modelconfig.ConnectRequest{
					Provider:   "custom-responses",
					BaseURL:    "https://gateway-b.invalid/v1",
					APIKey:     "fixture-token",
					HTTPClient: client,
					Models:     []modelconfig.ModelSelection{{Name: "other/vision-only", ImageInput: &yes, AudioInput: &no}},
				}, modelconfig.ConnectOptions{})
				if err != nil || len(configs) != 1 {
					t.Fatalf("AssembleConnect() = %#v, %v", configs, err)
				}
				return configs[0]
			},
		},
		{
			name:       "chatgpt subscription gpt-6.3-astra keeps Listen hidden despite account catalog audio modality",
			wantListen: false,
			wantImage:  true,
			stream:     true,
			buildConfigFunc: func(t *testing.T, client *http.Client) modelconfig.Config {
				configs, err := modelconfig.AssembleConnect(t.Context(), modelconfig.ConnectRequest{
					Provider:   "chatgpt",
					HTTPClient: client,
					Models:     []modelconfig.ModelSelection{{Name: "gpt-6.3-astra"}},
				}, modelconfig.ConnectOptions{
					Authenticate: func(context.Context, modelconfig.AuthenticateRequest) error { return nil },
					ChatGPTModels: func(ctx context.Context) ([]modelconfig.SelectableModel, error) {
						return modelconfig.ChatGPTModels(ctx, client)
					},
				})
				if err != nil || len(configs) != 1 {
					t.Fatalf("AssembleConnect(chatgpt) = %#v, %v", configs, err)
				}
				if declared := modelconfig.ModelAudioInput(configs[0]); declared == nil || !*declared {
					t.Fatalf("ChatGPT ModelAudioInput = %v, want true from /v1/models input_modalities", declared)
				}
				return configs[0]
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var requests [][]byte
			client := &http.Client{Transport: audioFixtureRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
					if r.URL.Host == "api.openai.com" {
						body := `{"models":[{"slug":"gpt-6.3-astra","display_name":"GPT-6.3-Astra","visibility":"list","context_window":272000,"input_modalities":["text","image","audio"],"supported_reasoning_levels":[{"effort":"low"}],"default_reasoning_level":"low"}]}`
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
					}
					body := `{"data":[
						{"id":"acme/audio-v1","context_window":258400,"max_output_tokens":32768,"reasoning":false,"modalities":{"input":["text","image","audio"]}},
						{"id":"codex/gpt-6.3-astra","context_window":258400,"max_output_tokens":32768,"reasoning":false,"modalities":{"input":["text","image"]}}
					]}`
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
				}
				if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
					return nil, fmt.Errorf("unexpected HTTP request %s %s", r.Method, r.URL.String())
				}
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				requests = append(requests, raw)
				var output string
				if len(requests) == 1 {
					args, _ := json.Marshal(map[string]any{"code": `return await tools.search({names: ['Listen', 'ViewImage']});`})
					if tc.stream {
						output = fmt.Sprintf(`{"type":"function_call","namespace":"caelis","id":"fc_1","call_id":"call_search","name":%q,"arguments":%q,"status":"completed"}`, codemode.ToolName, string(args))
					} else {
						output = fmt.Sprintf(`{"type":"function_call","call_id":"call_search","name":%q,"arguments":%q}`, codemode.ToolName, string(args))
					}
				} else {
					output = `{"type":"message","role":"assistant","id":"msg_1","content":[{"type":"output_text","text":"done"}]}`
				}
				return makeResponsesHTTPResponse(tc.stream, "fixture-model", output), nil
			})}

			cfg := tc.buildConfigFunc(t, client)
			if got := modelconfig.ModelSupportsAudio(cfg); got != tc.wantListen {
				t.Fatalf("ModelSupportsAudio() = %v, want %v", got, tc.wantListen)
			}
			resolved, err := modelconfig.BuildModel(cfg, modelconfig.ModelBuildOptions{})
			if err != nil {
				t.Fatalf("BuildModel() error = %v", err)
			}
			caps, declared := model.CapabilitiesOf(resolved.Model)
			if !declared || caps.AudioInput != tc.wantListen || caps.ImageInput != tc.wantImage {
				t.Fatalf("Capabilities() = %+v (declared=%v), want AudioInput=%v ImageInput=%v", caps, declared, tc.wantListen, tc.wantImage)
			}

			workspace := t.TempDir()
			store := sessionfile.NewStore(sessionfile.Config{RootDir: filepath.Join(t.TempDir(), "sessions")})
			active, err := store.StartSession(t.Context(), session.StartSessionRequest{
				AppName: "audio-test", UserID: "user", Workspace: session.WorkspaceRef{Key: "audio-test", CWD: workspace},
			})
			if err != nil {
				t.Fatal(err)
			}
			sb, err := host.New(host.Config{CWD: workspace})
			if err != nil {
				t.Fatal(err)
			}
			defer sb.Close()
			tools, err := builtin.BuildCoreTools(builtin.CoreToolsConfig{Runtime: sb})
			if err != nil {
				t.Fatal(err)
			}
			rt, err := runtime.New(runtime.Config{
				Sessions:          store,
				TaskStore:         sessionfile.NewTaskStore(store),
				AgentFactory:      chat.Factory{},
				Hooks:             hook.Set{ToolPolicy: audioFixtureAllowPolicy{}},
				DefaultPolicyMode: "allow-all",
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rt.ReleaseCodeModeEnvironments() }()

			stream := tc.stream
			run, err := rt.Run(t.Context(), agent.RunRequest{
				SessionRef: active.SessionRef,
				Input:      "inspect Listen and ViewImage availability",
				AgentSpec: agent.AgentSpec{
					Name:    "chat",
					Model:   resolved.Model,
					Tools:   tools,
					Request: agent.ModelRequestOptions{Stream: &stream},
				},
			})
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if err := run.Handle.WaitCompletion(t.Context()); err != nil {
				t.Fatalf("WaitCompletion() error = %v", err)
			}
			if len(requests) != 2 {
				t.Fatalf("HTTP requests = %d, want 2", len(requests))
			}

			directTools := responsesToolNames(requests[0])
			if got := containsString(directTools, filesystem.ListenToolName); got != tc.wantListen {
				t.Fatalf("direct model tools contains Listen = %v, want %v (tools=%v)", got, tc.wantListen, directTools)
			}
			if got := containsString(directTools, filesystem.ViewImageToolName); got != tc.wantImage {
				t.Fatalf("direct model tools contains ViewImage = %v, want %v (tools=%v)", got, tc.wantImage, directTools)
			}

			searchResults := extractSearchToolsResult(t, requests[1], "call_search")
			listenRes, ok := searchResults[filesystem.ListenToolName]
			if !ok {
				t.Fatalf("tools.search omitted Listen entry: %+v", searchResults)
			}
			if tc.wantListen {
				if !listenRes.HasEntry || listenRes.ErrorCode != "" {
					t.Fatalf("js_exec tools.search(Listen) = %+v, want entry without error", listenRes)
				}
			} else {
				if listenRes.HasEntry || listenRes.ErrorCode != "not_found" {
					t.Fatalf("js_exec tools.search(Listen) = %+v, want error_code=not_found", listenRes)
				}
			}
			viewImageRes, ok := searchResults[filesystem.ViewImageToolName]
			if !ok || viewImageRes.HasEntry != tc.wantImage {
				t.Fatalf("js_exec tools.search(ViewImage) = %+v, want HasEntry=%v", viewImageRes, tc.wantImage)
			}
		})
	}
}

func TestListenShortSyntheticWAVRequestReadbackAndModelSwitchReplay(t *testing.T) {
	t.Parallel()
	yes, no := true, false
	wavBytes := makeSyntheticWAV(440, 0.1)

	for _, viaJSExec := range []bool{false, true} {
		modeName := "direct_tool_call"
		if viaJSExec {
			modeName = "js_exec_tool_call"
		}
		t.Run(modeName, func(t *testing.T) {
			t.Parallel()
			sessionsRoot := filepath.Join(t.TempDir(), "sessions")
			workspace := t.TempDir()
			clipPath := filepath.Join(workspace, "clip.wav")
			if err := os.WriteFile(clipPath, wavBytes, 0o600); err != nil {
				t.Fatal(err)
			}

			openStore := func() *sessionfile.Store {
				return sessionfile.NewStore(sessionfile.Config{RootDir: sessionsRoot})
			}
			active, err := openStore().StartSession(t.Context(), session.StartSessionRequest{
				AppName: "audio-replay", UserID: "user", Workspace: session.WorkspaceRef{Key: "audio-replay", CWD: workspace},
			})
			if err != nil {
				t.Fatal(err)
			}

			type turnScript struct {
				callID string
				name   string
				args   string
			}
			var captured [][]byte
			var pendingScripts []turnScript
			client := &http.Client{Transport: audioFixtureRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
					body := `{"data":[{"id":"vendor/audio-v1","context_window":258400,"max_output_tokens":32768,"reasoning":false,"modalities":{"input":["text","image","audio"]}}]}`
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
				}
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				captured = append(captured, raw)
				var output string
				if len(pendingScripts) > 0 {
					next := pendingScripts[0]
					pendingScripts = pendingScripts[1:]
					output = fmt.Sprintf(`{"type":"function_call","call_id":%q,"name":%q,"arguments":%q}`, next.callID, next.name, next.args)
				} else {
					output = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"readback-ok"}]}`
				}
				return makeResponsesHTTPResponse(false, "fixture-model", output), nil
			})}

			// Provider A (Magpie on non-default URL with discovered audio modality)
			audioConfigsA, err := modelconfig.AssembleConnect(t.Context(), modelconfig.ConnectRequest{
				Provider: "magpie", BaseURL: "https://gateway-a.invalid/v1", APIKey: "fixture", HTTPClient: client,
				Models: []modelconfig.ModelSelection{{Name: "vendor/audio-v1"}},
			}, modelconfig.ConnectOptions{})
			if err != nil {
				t.Fatal(err)
			}
			audioModelA, err := modelconfig.BuildModel(audioConfigsA[0], modelconfig.ModelBuildOptions{})
			if err != nil {
				t.Fatal(err)
			}

			// Provider B (custom-responses with explicit non-audio model and audio model)
			customConfigs, err := modelconfig.AssembleConnect(t.Context(), modelconfig.ConnectRequest{
				Provider: "custom-responses", BaseURL: "https://gateway-b.invalid/v1", APIKey: "fixture", HTTPClient: client,
				Models: []modelconfig.ModelSelection{
					{Name: "acme/no-audio", ImageInput: &yes, AudioInput: &no},
					{Name: "acme/audio-v2", ImageInput: &yes, AudioInput: &yes},
				},
			}, modelconfig.ConnectOptions{})
			if err != nil {
				t.Fatal(err)
			}
			noAudioModel, err := modelconfig.BuildModel(customConfigs[0], modelconfig.ModelBuildOptions{})
			if err != nil {
				t.Fatal(err)
			}
			audioModelB, err := modelconfig.BuildModel(customConfigs[1], modelconfig.ModelBuildOptions{})
			if err != nil {
				t.Fatal(err)
			}

			runTurn := func(llm model.LLM, input string, scripts ...turnScript) [][]byte {
				t.Helper()
				before := len(captured)
				pendingScripts = append([]turnScript(nil), scripts...)
				store := openStore()
				sb, err := host.New(host.Config{CWD: workspace})
				if err != nil {
					t.Fatal(err)
				}
				defer sb.Close()
				tools, err := builtin.BuildCoreTools(builtin.CoreToolsConfig{Runtime: sb})
				if err != nil {
					t.Fatal(err)
				}
				rt, err := runtime.New(runtime.Config{
					Sessions:          store,
					TaskStore:         sessionfile.NewTaskStore(store),
					AgentFactory:      chat.Factory{},
					Hooks:             hook.Set{ToolPolicy: audioFixtureAllowPolicy{}},
					DefaultPolicyMode: "allow-all",
				})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = rt.ReleaseCodeModeEnvironments() }()
				stream := false
				run, err := rt.Run(t.Context(), agent.RunRequest{
					SessionRef: active.SessionRef,
					Input:      input,
					AgentSpec: agent.AgentSpec{
						Name:    "chat",
						Model:   llm,
						Tools:   tools,
						Request: agent.ModelRequestOptions{Stream: &stream},
					},
				})
				if err != nil {
					t.Fatalf("Run(%q) error = %v", input, err)
				}
				if err := run.Handle.WaitCompletion(t.Context()); err != nil {
					t.Fatalf("WaitCompletion(%q) error = %v", input, err)
				}
				return captured[before:]
			}

			// Turn 1: Invoke Listen (directly or via js_exec) on Provider A and verify WAV enters next request.
			var listenCallID string
			var turn1Reqs [][]byte
			if viaJSExec {
				listenCallID = "call_listen_js"
				code, _ := json.Marshal(map[string]any{
					"code": `const found = await tools.search({names: ['Listen']}); if (!found.tools[0].entry) throw Error('Listen missing'); return await Listen({path: 'clip.wav'});`,
				})
				turn1Reqs = runTurn(audioModelA.Model, "listen via js_exec", turnScript{callID: listenCallID, name: codemode.ToolName, args: string(code)})
			} else {
				listenCallID = "call_listen_direct"
				turn1Reqs = runTurn(audioModelA.Model, "listen directly", turnScript{callID: listenCallID, name: filesystem.ListenToolName, args: `{"path":"clip.wav"}`})
			}
			if len(turn1Reqs) != 2 {
				t.Fatalf("turn 1 requests = %d, want 2", len(turn1Reqs))
			}
			if !containsString(responsesToolNames(turn1Reqs[0]), filesystem.ListenToolName) {
				t.Fatalf("turn 1 direct tools missing Listen: %v", responsesToolNames(turn1Reqs[0]))
			}
			turn1Audios := extractFunctionCallOutputAudio(t, turn1Reqs[1], listenCallID)
			if len(turn1Audios) != 1 || !bytes.Equal(turn1Audios[0], wavBytes) {
				t.Fatalf("turn 1 next request audio count=%d exact_match=%v, want 1 exact WAV match", len(turn1Audios), len(turn1Audios) == 1 && bytes.Equal(turn1Audios[0], wavBytes))
			}

			// Remove the source WAV from disk before replay turns to prove readback comes from persisted Session events.
			if err := os.Remove(clipPath); err != nil {
				t.Fatal(err)
			}

			// Turn 2: Reopen store and switch to a non-audio model; verify Listen hidden in direct tools and js_exec and historical audio omitted.
			searchArgs, _ := json.Marshal(map[string]any{"code": `return await tools.search({names: ['Listen']});`})
			turn2Reqs := runTurn(noAudioModel.Model, "continue on non-audio model", turnScript{callID: "call_search_hidden", name: codemode.ToolName, args: string(searchArgs)})
			if len(turn2Reqs) != 2 {
				t.Fatalf("turn 2 requests = %d, want 2", len(turn2Reqs))
			}
			if containsString(responsesToolNames(turn2Reqs[0]), filesystem.ListenToolName) {
				t.Fatalf("non-audio model advertised Listen in direct tools: %v", responsesToolNames(turn2Reqs[0]))
			}
			if bytes.Contains(turn2Reqs[0], []byte(`"type":"input_audio"`)) || bytes.Contains(turn2Reqs[0], []byte(`data:audio/`)) {
				t.Fatal("non-audio model received raw inline audio in replayed history")
			}
			if !bytes.Contains(turn2Reqs[0], []byte("[Historical audio omitted: the current model does not support audio input.]")) {
				t.Fatalf("non-audio model missing omitted audio placeholder: %s", string(turn2Reqs[0]))
			}
			hiddenSearch := extractSearchToolsResult(t, turn2Reqs[1], "call_search_hidden")
			if hiddenSearch[filesystem.ListenToolName].HasEntry || hiddenSearch[filesystem.ListenToolName].ErrorCode != "not_found" {
				t.Fatalf("non-audio js_exec tools.search(Listen) = %+v, want not_found", hiddenSearch[filesystem.ListenToolName])
			}

			// Turn 3: Reopen store and switch to audio-capable Provider B; verify Listen reappears and exact WAV bytes are read back from persisted history.
			turn3Reqs := runTurn(audioModelB.Model, "continue on audio model B", turnScript{callID: "call_search_restored", name: codemode.ToolName, args: string(searchArgs)})
			if len(turn3Reqs) != 2 {
				t.Fatalf("turn 3 requests = %d, want 2", len(turn3Reqs))
			}
			if !containsString(responsesToolNames(turn3Reqs[0]), filesystem.ListenToolName) {
				t.Fatalf("restored audio model B missing Listen in direct tools: %v", responsesToolNames(turn3Reqs[0]))
			}
			restoredSearch := extractSearchToolsResult(t, turn3Reqs[1], "call_search_restored")
			if !restoredSearch[filesystem.ListenToolName].HasEntry || restoredSearch[filesystem.ListenToolName].ErrorCode != "" {
				t.Fatalf("restored audio model B js_exec tools.search(Listen) = %+v, want entry", restoredSearch[filesystem.ListenToolName])
			}
			replayedAudios := extractFunctionCallOutputAudio(t, turn3Reqs[0], listenCallID)
			if len(replayedAudios) != 1 || !bytes.Equal(replayedAudios[0], wavBytes) {
				t.Fatalf("replayed audio count=%d exact_match=%v, want 1 exact WAV match from durable session history", len(replayedAudios), len(replayedAudios) == 1 && bytes.Equal(replayedAudios[0], wavBytes))
			}
		})
	}
}
