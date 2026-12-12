package runtime

import (
	"context"
	"fmt"
	"iter"
	"strings"
	"testing"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/hook"
	"github.com/caelis-labs/caelis/agent-sdk/internal/hookrun"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

const (
	requestBenchTurns           = 64
	requestBenchMessagesPerTurn = 5
	requestBenchSession         = "request-benchmark"
	requestBenchTool            = "lookup"
)

var requestBenchSessionView = session.Session{SessionRef: session.SessionRef{SessionID: requestBenchSession}}

type requestBenchCase struct {
	name                string
	image, audio, mixed bool
}

// Common cases use only media the model supports. Projection cases require
// historical media substitution and use the same mixed history as Common/All.
var requestBenchCases = []requestBenchCase{
	{name: "Common/All", image: true, audio: true},
	{name: "Common/ImageOnly", image: true},
	{name: "Common/AudioOnly", audio: true},
	{name: "Common/TextOnly"},
	{name: "Projection/ImageOnly", image: true, mixed: true},
	{name: "Projection/AudioOnly", audio: true, mixed: true},
	{name: "Projection/TextOnly", mixed: true},
}

// BenchmarkChatRequestAssembly measures the Chat loop through its model and
// tool interfaces using in-memory fixtures.
func BenchmarkChatRequestAssembly(b *testing.B) {
	for _, scenario := range requestBenchCases {
		b.Run(scenario.name, func(b *testing.B) {
			chatAgent, llm, events := scenario.setup(b)
			const turn = "current"
			input := model.NewTextMessage(model.RoleUser, "Check two more records.")
			events = append(events, &session.Event{Type: session.EventTypeUser, Scope: &session.EventScope{TurnID: turn}, Message: &input})
			ctx := agent.NewContext(agent.ContextSpec{Context: hookrun.WithRun(b.Context(), hook.Set{}, hook.TurnContext{TurnID: turn}), Session: requestBenchSessionView, Events: events})
			run := func() {
				llm.step = 0
				for _, err := range chatAgent.Run(ctx) {
					if err != nil {
						b.Fatal(err)
					}
				}
				if llm.step != len(requestBenchReplies) {
					b.Fatalf("got %d model requests, want %d", llm.step, len(requestBenchReplies))
				}
			}
			var requests [len(requestBenchReplies)]*model.Request
			llm.capture = &requests
			run()
			llm.capture = nil
			for i, req := range requests {
				if got, want := len(req.Messages), requestBenchTurns*requestBenchMessagesPerTurn+1+2*i; got != want || len(req.Tools) != 1 {
					b.Fatalf("request %d has %d messages and %d tools, want %d messages and one tool", i, got, len(req.Tools), want)
				}
				scenario.checkMedia(b, req)
			}
			b.ReportAllocs()
			for b.Loop() {
				run()
			}
			b.ReportMetric(float64(len(requestBenchReplies)), "requests/op")
		})
	}
}

func BenchmarkSelectCompactionPrefix(b *testing.B) {
	for _, scenario := range requestBenchCases {
		b.Run(scenario.name, func(b *testing.B) {
			chatAgent, _, events := scenario.setup(b)
			ctx := agent.NewContext(agent.ContextSpec{Context: b.Context(), Session: requestBenchSessionView, Events: events})
			llm, template, _, release, err := chatAgent.AssembleCompactionRequest(ctx)
			if err != nil {
				b.Fatal(err)
			}
			if release != nil {
				defer release()
			}
			scenario.checkMedia(b, template)
			// Set the budget to exactly half the replayed turns, so each case
			// searches the same complete batches at the same cut positions.
			half := *template
			half.Messages = template.Messages[:requestBenchTurns/2*requestBenchMessagesPerTurn]
			const reserve, margin = 16, 16
			window := estimateModelRequestTokens(buildCompactionRequest(&half, syncCompactionPrompt)) + reserve + margin
			compactor := codexStyleCompactor{cfg: CompactionConfig{
				DefaultContextWindowTokens: window, ReserveOutputTokens: reserve, SafetyMarginTokens: margin,
				WatermarkRatio: 1, ForceWatermarkRatio: 1,
			}}
			req := compact.Request{Session: requestBenchSessionView, Events: events, Model: llm, InContextRequest: template}
			selected, err := compactor.selectCompactionPrefix(ctx, req, false, 0)
			if err != nil {
				b.Fatal(err)
			}
			if len(selected.Events) != len(events)/2 || len(selected.InContextRequest.Messages) != len(half.Messages) {
				b.Fatalf("selected %d/%d events and %d/%d messages, want half", len(selected.Events), len(events), len(selected.InContextRequest.Messages), len(template.Messages))
			}
			scenario.checkMedia(b, selected.InContextRequest)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := compactor.selectCompactionPrefix(ctx, req, false, 0); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func (c requestBenchCase) setup(b *testing.B) (*chat.Agent, *requestBenchModel, []*session.Event) {
	b.Helper()
	llm := &requestBenchModel{caps: model.Capabilities{ToolCalls: true, ImageInput: c.image, AudioInput: c.audio}}
	lookup := tool.NamedTool{
		Def: tool.Definition{Name: requestBenchTool, Description: "Read a record", InputSchema: map[string]any{"type": "object"}},
		Invoke: func(context.Context, tool.Call) (tool.Result, error) {
			return tool.Result{Content: []tool.ContentBlock{tool.Text("record verified")}}, nil
		},
	}
	chatAgent, err := chat.NewWithTools("benchmark", llm, []tool.Tool{lookup}, "Check the records and identify incomplete work.")
	if err != nil {
		b.Fatal(err)
	}
	var media []model.Part
	if c.image || c.mixed {
		media = append(media, model.NewMediaPart(model.MediaModalityImage, model.MediaSource{Kind: model.MediaSourceInline, Data: runtimeViewImagePNG}, "image/png", "record.png"))
	}
	if c.audio || c.mixed {
		const wav = "UklGRiYAAABXQVZFZm10IBAAAAABAAEAQB8AAIA+AAACABAAZGF0YQIAAAAAAA=="
		media = append(media, model.NewMediaPart(model.MediaModalityAudio, model.MediaSource{Kind: model.MediaSourceInline, Data: wav}, "audio/wav", "record.wav"))
	}
	body := strings.Repeat("The review confirmed the recorded status and found no discrepancies. ", 12)
	events := make([]*session.Event, 0, requestBenchTurns*6)
	for i := range requestBenchTurns {
		turn := fmt.Sprintf("turn-%02d", i)
		batch := turn + "/batch"
		scope := &session.EventScope{TurnID: turn}
		add := func(typ session.EventType, message *model.Message, fact *session.EventTool) {
			seq := len(events) + 1
			events = append(events, &session.Event{ID: fmt.Sprintf("event-%03d", seq), Seq: uint64(seq), SessionID: requestBenchSession, Type: typ, Scope: scope, Message: message, Tool: fact})
		}
		input := model.NewMessage(model.RoleUser, append([]model.Part{model.NewTextPart("Review these records.")}, media...)...)
		add(session.EventTypeUser, &input, nil)
		calls := []model.ToolCall{requestBenchCall(turn+"/a", `{"record":"a"}`), requestBenchCall(turn+"/b", `{"record":"b"}`)}
		proposal := model.MessageFromToolCalls(model.RoleAssistant, calls, "")
		facts := make([]session.EventTool, len(calls))
		for j, call := range calls {
			facts[j] = session.EventTool{ID: call.ID, Name: call.Name, BatchID: batch, Execution: tool.InvocationContext{SessionID: requestBenchSession, TurnID: turn, ItemID: call.ID}}
			var message *model.Message
			if j == 0 {
				message = &proposal
			}
			add(session.EventTypeToolCall, message, &facts[j])
		}
		for j, fact := range facts {
			content := []model.Part{model.NewTextPart(body)}
			if j == 0 {
				content = append(content, media...)
			}
			result := model.NewMessage(model.RoleTool, model.Part{Kind: model.PartKindToolResult, ToolResult: &model.ToolResultPart{ToolUseID: fact.ID, Name: fact.Name, Content: content}})
			fact.Outcome, fact.Status = session.ToolOutcomeSucceeded, "completed"
			add(session.EventTypeToolResult, &result, &fact)
		}
		reply := model.NewTextMessage(model.RoleAssistant, "Both records agree.")
		add(session.EventTypeAssistant, &reply, nil)
	}
	return chatAgent, llm, events
}

func (c requestBenchCase) checkMedia(b *testing.B, req *model.Request) {
	b.Helper()
	for _, parts := range [][]model.Part{req.Messages[0].Parts, req.Messages[2].Parts[0].ToolResult.Content} {
		var image, audio, omitted int
		for _, part := range parts {
			switch {
			case part.Media != nil && part.Media.Modality == model.MediaModalityImage:
				image++
			case part.Media != nil && part.Media.Modality == model.MediaModalityAudio:
				audio++
			case part.Text != nil && strings.HasPrefix(part.Text.Text, "[Historical "):
				omitted++
			}
		}
		if (image == 1) != c.image || (audio == 1) != c.audio || c.mixed && image+audio+omitted != 2 || !c.mixed && omitted != 0 {
			b.Fatalf("fixture media image=%d audio=%d omitted=%d does not match %s", image, audio, omitted, c.name)
		}
	}
}

func requestBenchCall(id, args string) model.ToolCall {
	return model.ToolCall{ID: id, Name: requestBenchTool, Args: args}
}

var requestBenchReplies = [...]model.Message{
	model.MessageFromToolCalls(model.RoleAssistant, []model.ToolCall{requestBenchCall("live-1", `{"record":"c"}`)}, ""),
	model.MessageFromToolCalls(model.RoleAssistant, []model.ToolCall{requestBenchCall("live-2", `{"record":"d"}`)}, ""),
	model.NewTextMessage(model.RoleAssistant, "Both records were verified."),
}

type requestBenchModel struct {
	caps    model.Capabilities
	step    int
	capture *[len(requestBenchReplies)]*model.Request
}

func (*requestBenchModel) Name() string                       { return "request-benchmark" }
func (m *requestBenchModel) Capabilities() model.Capabilities { return m.caps }

func (m *requestBenchModel) Generate(_ context.Context, req *model.Request) iter.Seq2[*model.StreamEvent, error] {
	return func(yield func(*model.StreamEvent, error) bool) {
		if m.capture != nil {
			m.capture[m.step] = req
		}
		message := requestBenchReplies[m.step]
		m.step++
		yield(model.StreamEventFromResponse(&model.Response{Message: message, TurnComplete: true}), nil)
	}
}
