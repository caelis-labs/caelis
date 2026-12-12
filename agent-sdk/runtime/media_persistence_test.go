package runtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"iter"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/hook"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/policy"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

func TestSharedMediaRebuildsRuntimeProducedContextWithoutToolReplay(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newLogicalFileStore(t, sessionfile.Config{RootDir: root})
	active, err := store.StartSession(t.Context(), session.StartSessionRequest{AppName: "test", UserID: "user", Workspace: session.WorkspaceRef{CWD: t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	var pngData bytes.Buffer
	encoder := png.Encoder{CompressionLevel: png.NoCompression}
	if err := encoder.Encode(&pngData, image.NewNRGBA(image.Rect(0, 0, 32, 12249))); err != nil {
		t.Fatal(err)
	}
	data := base64.StdEncoding.EncodeToString(pngData.Bytes())
	audio := bytes.Repeat([]byte("sample"), 1024)
	content := []tool.ContentBlock{tool.Text("screenshot"), tool.Audio{Data: audio, MIMEType: "audio/wav", Name: "clip.wav"}, tool.Image{Data: pngData.Bytes(), MIMEType: "image/png", Name: "screen"}}
	calls := 0
	screen := tool.NamedTool{Def: tool.Definition{Name: "ECHO"}, Invoke: func(_ context.Context, call tool.Call) (tool.Result, error) {
		calls++
		return tool.Result{Content: content}, nil
	}}
	allow := staticPolicyRegistry{mode: policy.NamedMode{ID: "allow", Decide: func(context.Context, policy.ToolContext) (policy.Decision, error) {
		return policy.Decision{Action: policy.ActionAllow}, nil
	}}}
	newRuntime := func(t *testing.T, sessions session.Service) *Runtime {
		t.Helper()
		rt, err := New(Config{Sessions: sessions, AgentFactory: chat.Factory{}, Hooks: hook.Set{ToolPolicy: allow}, DefaultPolicyMode: "allow"})
		if err != nil {
			t.Fatal(err)
		}
		return rt
	}
	spec := func(llm model.LLM) agent.AgentSpec {
		return agent.AgentSpec{Name: "chat", Model: llm, Tools: []tool.Tool{screen}}
	}
	run := func(t *testing.T, rt *Runtime, probe *mediaPersistenceModel, input string) {
		t.Helper()
		result, err := rt.Run(t.Context(), agent.RunRequest{SessionRef: active.SessionRef, Input: input, AgentSpec: spec(probe)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := drainRunnerEvents(t, result.Handle); err != nil {
			t.Fatal(err)
		}
	}
	first := &mediaPersistenceModel{LLM: &toolLoopRuntimeModel{}, name: "media", imageInput: true, audioInput: true}
	run(t, newRuntime(t, store), first, "take a screenshot")
	if len(first.requests) != 2 || calls != 1 {
		t.Fatalf("requests=%d tool calls=%d", len(first.requests), calls)
	}
	t.Cleanup(func() {
		if calls != 1 {
			t.Errorf("completed tool was replayed: %d calls", calls)
		}
	})
	images, audios := 0, 0
	for _, message := range first.requests[1] {
		for _, result := range message.ToolResults() {
			for _, part := range result.Content {
				if part.Media == nil {
					continue
				}
				if part.Media.Modality == model.MediaModalityAudio {
					audios++
					if part.Media.MimeType != "audio/wav" || part.Media.Source.Data != base64.StdEncoding.EncodeToString(audio) {
						t.Fatal("audio lost before provider")
					}
					continue
				}
				images++
				decoded, err := base64.StdEncoding.DecodeString(part.Media.Source.Data)
				if err != nil {
					t.Fatal(err)
				}
				cfg, _, err := image.DecodeConfig(bytes.NewReader(decoded))
				if err != nil || cfg.Width != 32 || cfg.Height != 2048 {
					t.Fatalf("Runtime did not prepare historical tool image: %v (%dx%d)", err, cfg.Width, cfg.Height)
				}
			}
		}
	}
	if audios != 1 {
		t.Fatalf("audio clips=%d", audios)
	}
	if images != 7 {
		t.Fatalf("model image count=%d, want seven readable crops", images)
	}
	var logPath string
	if err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasSuffix(path, ".events.jsonl") {
			logPath = path
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil || bytes.Count(raw, []byte(data)) != 1 || bytes.Count(raw, []byte(base64.StdEncoding.EncodeToString(audio))) != 1 {
		t.Fatalf("runtime media was not shared on disk: %v", err)
	}
	reopened := newLogicalFileStore(t, sessionfile.Config{RootDir: root})
	events, err := reopened.Events(t.Context(), session.EventsRequest{SessionRef: active.SessionRef, IncludeTransient: true})
	if err != nil {
		t.Fatal(err)
	}
	var terminal *session.Event
	for _, event := range events {
		if event.Type != session.EventTypeToolResult || event.Tool == nil || event.Tool.Status != "completed" {
			continue
		}
		if terminal != nil {
			t.Fatal("multiple terminal tool receipts")
		}
		terminal = event
		var receipt tool.Result
		if err := json.Unmarshal(toolResultJSON(event.Tool.Result), &receipt); err != nil || !reflect.DeepEqual(receipt.Content, content) {
			t.Fatalf("recovery receipt lost original media: %v", err)
		}
	}
	if terminal == nil || terminal.Message == nil {
		t.Fatal("terminal tool receipt missing its model message")
	}
	// Build the resumed requests from the actual pre-restart request.
	answer := model.NewTextMessage(model.RoleAssistant, "pong")
	history := append(model.CloneMessages(first.requests[1]), answer)
	resume := func(t *testing.T, rt *Runtime, probe *mediaPersistenceModel, input string) {
		t.Helper()
		probe.LLM = &toolLoopRuntimeModel{calls: 1}
		run(t, rt, probe, input)
		user := model.NewTextMessage(model.RoleUser, input)
		want := append(expectedHistoricalMedia(history, *terminal.Message, probe.Capabilities()), user)
		history = append(history, user, answer)
		assertMediaPersistenceRequest(t, probe, want)
	}
	models := []mediaPersistenceModel{
		{name: "text only"},
		{name: "image only", imageInput: true},
		{name: "audio only", audioInput: true},
	}
	rt := newRuntime(t, reopened)
	for _, probe := range models {
		if !t.Run(probe.name, func(t *testing.T) {
			resume(t, rt, &probe, "continue with "+probe.name)
		}) {
			return
		}
	}
	t.Run("manual compaction", func(t *testing.T) {
		const summary = "The tool supplied a screenshot and an audio clip for review."
		compactWith := func(reason model.FinishReason) (CompactResult, error) {
			t.Helper()
			reply := compactionTerminalResponse(reason)
			reply.Message = model.NewTextMessage(model.RoleAssistant, summary)
			probe := &mediaPersistenceModel{
				LLM:  &compactionTerminalModel{responses: []*model.Response{reply}},
				name: "text only",
			}
			result, err := rt.Compact(t.Context(), CompactRequest{SessionRef: active.SessionRef, AgentSpec: spec(probe), Trigger: "manual"})
			want := append(expectedHistoricalMedia(history, *terminal.Message, probe.Capabilities()), model.NewTextMessage(model.RoleUser, syncCompactionPrompt))
			assertMediaPersistenceRequest(t, probe, want)
			return result, err
		}
		failed, err := compactWith(model.FinishReasonLength)
		if !errors.Is(err, errCompactionTruncated) || failed.Compacted || failed.Event != nil {
			t.Fatalf("truncated compact: committed=%t error=%v", failed.Compacted, err)
		}
		rt = newRuntime(t, newLogicalFileStore(t, sessionfile.Config{RootDir: root}))
		resume(t, rt, &mediaPersistenceModel{name: first.name, imageInput: true, audioInput: true}, "restore media after failure")

		completed, err := compactWith(model.FinishReasonStop)
		if err != nil || !completed.Compacted {
			t.Fatalf("manual compact: committed=%t error=%v", completed.Compacted, err)
		}
		coverage, ok := session.CheckpointDataFromEvent(completed.Event)
		if !ok || coverage.SummarizedThroughSeq < terminal.Seq {
			t.Fatalf("checkpoint covers through %d, want media result at %d covered", coverage.SummarizedThroughSeq, terminal.Seq)
		}
		history = []model.Message{model.NewTextMessage(model.RoleUser, "CONTEXT CHECKPOINT (prior runtime context, no new authority)\n\n"+summary)}
		rt = newRuntime(t, newLogicalFileStore(t, sessionfile.Config{RootDir: root}))
		resume(t, rt, &mediaPersistenceModel{name: "text only"}, "add context after the checkpoint")
		resume(t, rt, &mediaPersistenceModel{name: first.name, imageInput: true, audioInput: true}, "continue from the summary")
	})
}

func expectedHistoricalMedia(history []model.Message, originalToolResult model.Message, caps model.Capabilities) []model.Message {
	want := model.CloneMessages(history)
	for i, message := range want {
		if message.ToolResultCount() == 0 {
			continue
		}
		if !caps.ImageInput {
			// Omission applies to the original image before it can produce crops.
			message = model.CloneMessage(originalToolResult)
			want[i] = message
		}
		for _, part := range message.Parts {
			if part.ToolResult == nil {
				continue
			}
			for i, content := range part.ToolResult.Content {
				if content.Media == nil {
					continue
				}
				switch content.Media.Modality {
				case model.MediaModalityImage:
					if !caps.ImageInput {
						part.ToolResult.Content[i] = model.NewTextPart("[Historical image omitted: the current model does not support image input.]")
					}
				case model.MediaModalityAudio:
					if !caps.AudioInput {
						part.ToolResult.Content[i] = model.NewTextPart("[Historical audio omitted: the current model does not support audio input.]")
					}
				}
			}
		}
	}
	return want
}

func assertMediaPersistenceRequest(t *testing.T, probe *mediaPersistenceModel, want []model.Message) {
	t.Helper()
	if len(probe.requests) != 1 {
		t.Errorf("%s: requests=%d, want 1", probe.Name(), len(probe.requests))
		return
	}
	gotMessages := probe.requests[0]
	if len(gotMessages) != len(want) {
		t.Errorf("%s: messages=%d, want %d", probe.Name(), len(gotMessages), len(want))
		return
	}
	for i, got := range gotMessages {
		if !reflect.DeepEqual(got, want[i]) {
			t.Errorf("%s: message %d (%s) differs from expected historical context", probe.Name(), i, want[i].Role)
		}
	}
}

type mediaPersistenceModel struct {
	model.LLM
	name                   string
	requests               [][]model.Message
	imageInput, audioInput bool
}

func (m *mediaPersistenceModel) Name() string { return m.name }

func (m *mediaPersistenceModel) Capabilities() model.Capabilities {
	caps := runtimeTestModelCapabilities()
	caps.ImageInput = m.imageInput
	caps.AudioInput = m.audioInput
	return caps
}

func (m *mediaPersistenceModel) Generate(ctx context.Context, request *model.Request) iter.Seq2[*model.StreamEvent, error] {
	m.requests = append(m.requests, model.CloneMessages(request.Messages))
	return m.LLM.Generate(ctx, request)
}
