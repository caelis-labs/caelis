package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/hook"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/internal/requestmeta"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode/gojaexec"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
)

// Include journal-heavy history alongside model-visible conversation. Time
// from Runtime admission through the first model callback on a warm Store.
func BenchmarkLongSessionPrompt(b *testing.B) {
	ctx := b.Context()
	store := sessionfile.NewStore(sessionfile.Config{RootDir: b.TempDir()})
	active, err := store.StartSession(ctx, session.StartSessionRequest{AppName: "app", UserID: "user"})
	if err != nil {
		b.Fatal(err)
	}
	payload := strings.Repeat("x", 5100)
	for batch := range 13 {
		events := make([]*session.Event, 512)
		for i := range events {
			e := &session.Event{ID: fmt.Sprintf("h-%d-%d", batch, i), Type: session.EventTypeLifecycle, Visibility: session.VisibilityJournal, Lifecycle: &session.EventLifecycle{Status: "observation"}, Meta: map[string]any{"output": payload}}
			if i%32 < 2 {
				role := model.RoleUser
				e.Type = session.EventTypeUser
				if i%2 == 1 {
					role = model.RoleAssistant
					e.Type = session.EventTypeAssistant
				}
				msg := model.NewTextMessage(role, "previous message")
				e.Message, e.Visibility, e.Lifecycle = &msg, session.VisibilityCanonical, nil
			}
			events[i] = e
		}
		if _, err := store.AppendEvents(ctx, session.AppendEventsRequest{SessionRef: active.SessionRef, Events: events}); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := store.LoadSession(ctx, session.LoadSessionRequest{SessionRef: active.SessionRef}); err != nil {
		b.Fatal(err)
	}
	rt, err := New(Config{Sessions: store, AgentFactory: chat.Factory{}})
	if err != nil {
		b.Fatal(err)
	}
	var total time.Duration
	b.ReportAllocs()
	for b.Loop() {
		started := time.Now()
		driver := &mcpScriptModel{steps: func(_ int, _ *model.Request) []model.ToolCall {
			total += time.Since(started)
			return nil
		}}
		run, err := rt.Run(ctx, agent.RunRequest{SessionRef: active.SessionRef, Input: "send prompt", AgentSpec: agent.AgentSpec{Model: driver}})
		if err != nil {
			b.Fatal(err)
		}
		if err := run.Handle.WaitCompletion(ctx); err != nil {
			b.Fatal(err)
		}
		if len(driver.requests) != 1 {
			b.Fatalf("model requests=%d", len(driver.requests))
		}
	}
	b.ReportMetric(float64(total.Microseconds())/1000/float64(b.N), "ms/first-model")
}

// BenchmarkGrowingSessionScript grows one real Store past the decoded cache
// limit. The same summary and live request are kept at each cut. The old
// tools, nested calls and journal are still durable and must remain auditable.
func BenchmarkGrowingSessionScript(b *testing.B) {
	benchmarkGrowingSessionScript(b, 0)
}

// BenchmarkGrowingSessionActiveWindow keeps 1,200 events after each
// checkpoint, including model-visible tool output. Repeated requests should
// not have to decode that source again when the full log outgrows the cache.
func BenchmarkGrowingSessionActiveWindow(b *testing.B) {
	benchmarkGrowingSessionScript(b, 240)
}

func benchmarkGrowingSessionScript(b *testing.B, live int) {
	ctx := b.Context()
	root := b.TempDir()
	files := sessionfile.NewStore(sessionfile.Config{RootDir: root})
	active, err := files.StartSession(ctx, session.StartSessionRequest{AppName: "app", UserID: "fixture"})
	if err != nil {
		b.Fatal(err)
	}
	tasks := sessionfile.NewTaskStore(files)
	rt, err := New(Config{Sessions: files, TaskStore: tasks, Compaction: CompactionConfig{Enabled: true, DefaultContextWindowTokens: 272000}, AgentFactory: chat.Factory{}, Hooks: hook.Set{ToolPolicy: mcpFixturePolicy()}, DefaultPolicyMode: "mcp-test"})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = rt.ReleaseCodeModeEnvironments() })
	source := &runtimeDeferredSource{}
	def := fixtureMCPDefinition("fixture")
	def.InputSchema = map[string]any{"type": "object"}
	binding := mcp.BindingForDefinition(def)
	var effects atomic.Int64
	source.publish(tool.NamedTool{Def: def, Invoke: func(context.Context, tool.Call) (tool.Result, error) {
		effects.Add(1)
		return tool.Result{Content: []tool.ContentBlock{tool.Text("ok")}}, nil
	}})
	var seeded int
	for _, pairs := range []int{64, 1024, 2560} {
		var last *session.Event
		for seeded < pairs {
			var events []*session.Event
			for range min(64, pairs-seeded) {
				seeded++
				// Real scripts leave Task rows as well as log events. Keep
				// their source and handle out of the measured request.
				if err := tasks.Upsert(ctx, &task.Entry{
					TaskID: fmt.Sprintf("fixture-%d", seeded), Handle: fmt.Sprintf("script-%d", 2*seeded), Session: active.SessionRef,
					Kind: task.KindCodeMode, State: task.StateCompleted, Title: codemode.ToolName, CreatedAt: time.Unix(int64(seeded), 0), UpdatedAt: time.Unix(int64(seeded+1), 0),
					Metadata: map[string]any{"code_mode_source": map[string]any{"code": strings.Repeat("x", 4096)}},
				}); err != nil {
					b.Fatal(err)
				}
				events = append(events, historyToolStep(active.SessionID, seeded, binding, "")...)
			}
			appended, err := files.AppendEvents(ctx, session.AppendEventsRequest{SessionRef: active.SessionRef, Events: events})
			if err != nil {
				b.Fatal(err)
			}
			last = appended[len(appended)-1]
		}
		checkpoint := &session.Event{ID: fmt.Sprintf("summary-%d", pairs), Type: session.EventTypeCompact, Text: asyncFixtureSummary, Meta: map[string]any{session.CheckpointMetadataKey: session.CheckpointDataValue(session.CheckpointData{ContractVersion: 1, SummarizedThroughSeq: last.Seq, SummarizedThroughID: last.ID})}}
		if _, err := files.AppendEvent(ctx, session.AppendEventRequest{SessionRef: active.SessionRef, Event: checkpoint}); err != nil {
			b.Fatal(err)
		}
		for start := 0; start < live; start += 60 {
			var events []*session.Event
			for i := start; i < min(start+60, live); i++ {
				id := -(pairs*live + i + 1)
				output := fmt.Sprintf("event %d: %s", i, strings.Repeat("data and 中文 output\n", 48))
				events = append(events, historyToolStep(active.SessionID, id, binding, output)...)
			}
			appended, err := files.AppendEvents(ctx, session.AppendEventsRequest{SessionRef: active.SessionRef, Events: events})
			if err != nil {
				b.Fatal(err)
			}
			last = appended[len(appended)-1]
		}
		// Worker reports exercise the same durable sampling proof as
		// foreground mail arriving after a checkpoint.
		report := fmt.Sprintf("report-%d", pairs)
		protocol := session.NewAgentCommunicationProtocol(session.ProtocolAgentCommunication{Text: report})
		protocol.Update.MessageID = report
		msg := model.NewTextMessage(model.RoleUser, report+session.AgentCommunicationPromptFooter(session.ParentCommunicationActor()))
		if _, err := files.AppendEvent(ctx, session.AppendEventRequest{SessionRef: active.SessionRef, Event: &session.Event{ID: report, Type: session.EventTypeContext, Text: report, Actor: session.ParentCommunicationActor(), Protocol: &protocol, Message: &msg}}); err != nil {
			b.Fatal(err)
		}
		var size int64
		if err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err == nil && strings.HasSuffix(path, ".jsonl") {
				size += info.Size()
			}
			return err
		}); err != nil {
			b.Fatal(err)
		}
		b.Run(fmt.Sprintf("steps=%d", pairs), func(b *testing.B) {
			var proof *model.RequestSource
			var accepted, echo, modelTime, scriptTime time.Duration
			b.ReportAllocs()
			for b.Loop() {
				started := time.Now()
				before := effects.Load()
				var sent, first, second time.Duration
				observer := agent.SourceEventObserverFunc(func(_ context.Context, event agent.SourceEvent) error {
					if event.Canonical != nil && event.Canonical.Type == session.EventTypeUser {
						sent = time.Since(started)
					}
					return nil
				})
				driver := &mcpScriptModel{steps: func(i int, _ *model.Request) []model.ToolCall {
					if i == 0 {
						first = time.Since(started)
						return h1Script("return await docs.read({});")
					}
					second = time.Since(started)
					return nil
				}}
				script := &codemode.Tool{Name: codemode.ToolName, Executor: &gojaexec.Executor{}}
				spec := agent.AgentSpec{ResolveModelRequest: func(context.Context) (agent.ModelRequestSnapshot, error) {
					return agent.ModelRequestSnapshot{Model: driver, DeferredTools: source, Tools: []tool.Tool{script}, Revision: "current", Validate: func(context.Context) (func(), error) { return func() {}, nil }}, nil
				}}
				run, err := rt.Run(ctx, agent.RunRequest{SessionRef: active.SessionRef, Input: "send", AgentSpec: spec, SourceObserver: observer})
				accepted += time.Since(started)
				if err != nil {
					b.Fatal(err)
				}
				if err := run.Handle.WaitCompletion(ctx); err != nil {
					b.Fatal(err)
				}
				if effects.Load() != before+1 || len(driver.requests) != 2 || sent == 0 || first < sent || second < first {
					if n := len(driver.requests); n > 0 {
						messages := driver.requests[n-1].Messages
						if len(messages) > 0 {
							lastReply, _ := json.Marshal(messages[len(messages)-1].ToolResults())
							b.Logf("last synthetic result: %.512s", lastReply)
						}
					}
					b.Fatalf("wrong cut or execution: %d requests %d effects, timing %v,%v,%v", len(driver.requests), effects.Load()-before, sent, first, second)
				}
				if driver.requests[0].Source == nil || driver.requests[1].Source == nil || driver.requests[1].Source.SourcePrefixHash == "" {
					b.Fatal("missing sampling proof")
				}
				if n := len(driver.requests[0].Messages); n < 2*live {
					b.Fatalf("only %d messages for %d visible steps", n, live)
				}
				proof = driver.requests[1].Source
				echo += sent
				modelTime += first
				scriptTime += second - first
			}
			// b.Loop stops the timer before this full audit read.
			all, err := files.LoadSession(ctx, session.LoadSessionRequest{SessionRef: active.SessionRef})
			if err != nil {
				b.Fatal(err)
			}
			main := mainInvocationEvents(all.Events)
			for len(main) > 0 && main[len(main)-1].Seq > proof.SourceThroughSeq {
				main = main[:len(main)-1]
			}
			want, err := requestmeta.Fingerprint(main)
			if err != nil || session.LastEventSeq(main) != proof.SourceThroughSeq || proof.SourcePrefixHash != want {
				b.Fatalf("script sampling proof through %d differs from durable prefix through %d: %v", proof.SourceThroughSeq, session.LastEventSeq(main), err)
			}
			b.ReportMetric(float64(last.Seq), "events")
			b.ReportMetric(float64(size)/(1<<20), "MiB")
			for metric, total := range map[string]time.Duration{"ms/run": accepted, "ms/input": echo, "ms/first-model": modelTime, "ms/script": scriptTime} {
				b.ReportMetric(float64(total.Microseconds())/1000/float64(b.N), metric)
			}
		})
	}
}

func historyToolStep(sessionID string, i int, binding tool.Binding, output string) []*session.Event {
	id := fmt.Sprintf("step-%d", i)
	call := func(nested bool) (*session.Event, *session.Event) {
		input := strings.Repeat("x", 2000)
		name := codemode.ToolName
		key := id
		if nested {
			name = binding.Name
			key += "-child"
		}
		execution := tool.InvocationContext{SessionID: sessionID, TurnID: id, ItemID: key}
		fact := &session.EventTool{ID: key, Name: name, Execution: execution, BatchID: key, Input: map[string]any{"data": input}}
		req := &session.Event{ID: key, Type: session.EventTypeToolCall, Scope: &session.EventScope{TurnID: id}, Tool: fact}
		if nested {
			req.Visibility = session.VisibilityMirror
			req.Scope.Source = "runtime_tool"
			fact.Parent = &session.EventParentTool{Kind: "code_mode", CallID: id, Name: codemode.ToolName}
			fact.Binding = &binding
		} else {
			m := model.MessageFromToolCalls(model.RoleAssistant, []model.ToolCall{{ID: key, Name: name, Args: "{}"}}, "")
			req.Message = &m
		}
		resp := session.CloneEvent(req)
		resp.ID = key + "-result"
		resp.Type = session.EventTypeToolResult
		resp.Tool.Outcome = session.ToolOutcomeSucceeded
		resp.Tool.Result = &tool.Result{Content: []tool.ContentBlock{tool.Text(strings.Repeat("r", 7000))}}
		if !nested {
			data := map[string]any{"ok": true}
			if output != "" {
				data["stdout"] = output
			}
			resp.Message = ptrMessage(model.NewMessage(model.RoleTool, model.NewToolResultJSONPart(key, name, data, false)))
		}
		return req, resp
	}
	main, result := call(false)
	nested, receipt := call(true)
	journal := &session.Event{ID: id + "-journal", Type: session.EventTypeLifecycle, Visibility: session.VisibilityJournal, Lifecycle: &session.EventLifecycle{Status: "observation"}, Meta: map[string]any{"payload": strings.Repeat("j", 5200)}}
	return []*session.Event{main, nested, receipt, result, journal}
}
