package runtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"testing"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/model/providers"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

func TestHistoricalMediaResponsesWirePrefix(t *testing.T) {
	t.Parallel()
	const instructions = "Keep the fixture context."
	const summary = "The screenshot and audio clip were reviewed."
	const imageOmitted = "[Historical image omitted: the current model does not support image input.]"
	const audioOmitted = "[Historical audio omitted: the current model does not support audio input.]"
	ctx, root := t.Context(), t.TempDir()
	openStore := func() *sessionfile.Store {
		return newLogicalFileStore(t, sessionfile.Config{RootDir: root})
	}
	active, err := openStore().StartSession(ctx, session.StartSessionRequest{AppName: "test", UserID: "user", Workspace: session.WorkspaceRef{CWD: t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	newRuntime := func() *Runtime {
		t.Helper()
		rt, err := New(Config{Sessions: openStore(), AgentFactory: chat.Factory{SystemPrompt: instructions}})
		if err != nil {
			t.Fatal(err)
		}
		return rt
	}

	var screenshot bytes.Buffer
	if err := png.Encode(&screenshot, image.NewNRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	audio := []byte("fixture audio samples")
	var calls int
	media := tool.NamedTool{Def: tool.Definition{Name: "ECHO", Description: "Return a screenshot and an audio clip"}, Invoke: func(context.Context, tool.Call) (tool.Result, error) {
		calls++
		return tool.Result{Content: []tool.ContentBlock{
			tool.Image{Data: screenshot.Bytes(), MIMEType: "image/png", Name: "screen.png"},
			tool.Audio{Data: audio, MIMEType: "audio/wav", Name: "clip.wav"},
		}}, nil
	}}

	type request struct {
		Model        string          `json:"model"`
		Input        json.RawMessage `json:"input"`
		Tools        json.RawMessage `json:"tools"`
		body, prefix []byte
	}
	var requests []request
	client := &http.Client{Transport: compactionTerminalTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		wire := request{body: body}
		if err := json.Unmarshal(body, &wire); err != nil {
			return nil, err
		}
		head, _, ok := bytes.Cut(body, wire.Input)
		if !ok || len(wire.Input) < 2 || wire.Input[0] != '[' {
			return nil, fmt.Errorf("Responses request is missing its input array")
		}
		// Compare the original body through the last input item, preserving item separators.
		wire.prefix = body[:len(head)+len(wire.Input)-1]
		requests = append(requests, wire)

		text := "done"
		if bytes.Contains(body, []byte(jsonStringForTest(syncCompactionPrompt))) {
			text = summary
		}
		output := fmt.Sprintf(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}`, text)
		if len(requests) == 1 {
			output = `{"type":"function_call","name":"ECHO","call_id":"media-call","arguments":"{}"}`
		}
		return compactionResponsesFixture(req, false, `{"status":"completed","output":[`+output+`]}`), nil
	})}
	newSpec := func(name string, supportsMedia bool) agent.AgentSpec {
		t.Helper()
		llm, err := providers.New(providers.Config{
			API: model.APIOpenAI, Model: name, Auth: providers.AuthConfig{Type: model.AuthNone}, HTTPClient: client,
			ImageInput: supportsMedia, AudioInput: supportsMedia,
		})
		if err != nil {
			t.Fatal(err)
		}
		return agent.AgentSpec{Model: llm, Tools: []tool.Tool{media}, Request: agent.ModelRequestOptions{Stream: new(false)}}
	}
	a, b := newSpec("media-a", true), newSpec("text-b", false)
	run := func(spec agent.AgentSpec, input string, wantRequests int) request {
		t.Helper()
		before := len(requests)
		turn, err := newRuntime().Run(ctx, agent.RunRequest{SessionRef: active.SessionRef, AgentSpec: spec, Input: input})
		if err == nil {
			err = turn.Handle.WaitCompletion(ctx)
		}
		if err != nil {
			t.Fatalf("%s: %v", input, err)
		}
		if got := len(requests) - before; got != wantRequests {
			t.Fatalf("%s: got %d requests, want %d", input, got, wantRequests)
		}
		last := requests[len(requests)-1]
		if last.Model != spec.Model.Name() {
			t.Fatalf("%s: got model %q, want %q", input, last.Model, spec.Model.Name())
		}
		return last
	}
	assertAppended := func(step string, old, next request) {
		t.Helper()
		if !bytes.HasPrefix(next.prefix, old.prefix) || len(next.prefix) <= len(old.prefix) || next.prefix[len(old.prefix)] != ',' || !bytes.Equal(old.Tools, next.Tools) {
			t.Fatalf("%s: provider prefix (%d bytes) or tools changed", step, len(old.prefix))
		}
		t.Logf("%s: %d HTTP body prefix bytes and %d tool declaration bytes match", step, len(old.prefix), len(old.Tools))
	}
	assertNoMedia := func(step string, wire request) {
		t.Helper()
		if bytes.Contains(wire.body, []byte(`"type":"input_image"`)) || bytes.Contains(wire.body, []byte(`"type":"input_audio"`)) ||
			bytes.Contains(wire.body, []byte(`data:image/`)) || bytes.Contains(wire.body, []byte(`data:audio/`)) {
			t.Fatalf("%s: provider received media", step)
		}
	}

	original := run(a, "Collect the media", 2)
	if !bytes.Contains(original.prefix, []byte(instructions)) || !bytes.Contains(original.Tools, []byte(`"name":"ECHO"`)) ||
		!bytes.Contains(original.Input, []byte(`"type":"function_call_output"`)) ||
		!bytes.Contains(original.Input, []byte(`"image_url":"data:image/png;base64,`+base64.StdEncoding.EncodeToString(screenshot.Bytes())+`"`)) ||
		!bytes.Contains(original.Input, []byte(`"audio_url":"data:audio/wav;base64,`+base64.StdEncoding.EncodeToString(audio)+`"`)) {
		t.Fatal("initial A request is missing instructions, tool declarations, or the original tool media")
	}
	direct := run(a, "Continue on A", 1)
	assertAppended("A to A", original, direct)
	textOnly := run(b, "Continue on B", 1)
	assertNoMedia("B", textOnly)
	if !bytes.Contains(textOnly.Input, []byte(`"type":"function_call_output"`)) ||
		!bytes.Contains(textOnly.Input, []byte(imageOmitted)) || !bytes.Contains(textOnly.Input, []byte(audioOmitted)) {
		t.Fatal("B did not receive both historical media placeholders in the tool history")
	}
	restored := run(a, "Return to A", 1)
	assertAppended("A to B to A", direct, restored)

	events, err := openStore().Events(ctx, session.EventsRequest{SessionRef: active.SessionRef})
	if err != nil {
		t.Fatal(err)
	}
	var mediaSeq uint64
	for _, event := range events {
		if event.Type == session.EventTypeCompact {
			t.Fatal("model switches committed an unexpected checkpoint")
		}
		if event.Type == session.EventTypeToolResult && event.Tool != nil && event.Tool.Name == "ECHO" && event.Tool.Status == "completed" {
			mediaSeq = event.Seq
		}
	}
	compacted, err := newRuntime().Compact(ctx, CompactRequest{SessionRef: active.SessionRef, AgentSpec: a, Trigger: "manual"})
	if err != nil || !compacted.Compacted {
		t.Fatalf("manual compact: committed=%t error=%v", compacted.Compacted, err)
	}
	coverage, ok := session.CheckpointDataFromEvent(compacted.Event)
	if !ok || mediaSeq == 0 || coverage.SummarizedThroughSeq < mediaSeq {
		t.Fatalf("checkpoint covers through %d, want tool result at %d covered", coverage.SummarizedThroughSeq, mediaSeq)
	}
	after := run(a, "Continue after compact", 1)
	if bytes.HasPrefix(after.prefix, original.prefix) || !bytes.Contains(after.Input, []byte(summary)) ||
		!bytes.Contains(after.prefix, []byte(instructions)) || !bytes.Equal(after.Tools, original.Tools) {
		t.Fatal("committed compact did not replace the old provider prefix under the same instructions and declarations")
	}
	assertNoMedia("after compact", after)
	if calls != 1 {
		t.Fatalf("tool ran %d times, want one dispatch", calls)
	}
}
