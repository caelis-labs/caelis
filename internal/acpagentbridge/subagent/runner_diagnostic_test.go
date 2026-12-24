package subagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
	controlagents "github.com/caelis-labs/caelis/control/agents"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/client"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/internal/acpmeta"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/internal/acputil"
	"github.com/caelis-labs/caelis/internal/acptest/jsonrpc"
)

func TestRunnerPromptFailureBeforeFirstUpdateDoesNotPersistRawDiagnostics(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	registry, err := NewRegistry([]AgentConfig{{
		Name:    "helper",
		Command: os.Args[0],
		Args:    []string{"-test.run=TestRunnerPromptFailureHelperProcess", "--"},
		Env: map[string]string{
			"CAELIS_ACP_SUBAGENT_HELPER": "prompt-failure",
		},
	}})
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}
	runner, err := NewRunner(RunnerConfig{Registry: registry})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}
	streams := &recordingStreams{}
	completions := make(chan taskapi.DelegationResult, 1)
	_, _, err = runner.Spawn(ctx, taskapi.SpawnContext{
		ActivityID: "activity-prompt-failure",
		TaskID:     "task-prompt-failure",
		CWD:        t.TempDir(),
		Output:     streams,
		Completion: completionSinkFunc(func(result taskapi.DelegationResult) { completions <- result }),
	}, taskapi.DelegationRequest{Agent: "helper", Prompt: "review"})
	if err != nil {
		t.Fatalf("Spawn() error = %v", err)
	}
	var got taskapi.DelegationResult
	select {
	case got = <-completions:
	case <-ctx.Done():
		t.Fatalf("producer completion was not published: %v", ctx.Err())
	}
	if got.State != taskapi.StateFailed || got.Running {
		t.Fatalf("Result = state %q running %v, want terminal failed", got.State, got.Running)
	}
	if got.Error != "participant prompt failed" {
		t.Fatalf("Error = %q, want stable operation-level summary", got.Error)
	}
	if got.Result != "" {
		t.Fatalf("Result = %q, want no final assistant output", got.Result)
	}
	if got.OutputPreview != "participant prompt failed" {
		t.Fatalf("OutputPreview = %q, want stable operation-level summary", got.OutputPreview)
	}
	for _, secret := range []string{
		"Bearer rpc-super-secret",
		"sk-stderr-super-secret",
		"/Users/private/workspace",
	} {
		for field, value := range map[string]string{
			"Error":         got.Error,
			"OutputPreview": got.OutputPreview,
			"Result":        got.Result,
		} {
			if strings.Contains(value, secret) {
				t.Fatalf("%s leaked %q: %q", field, secret, value)
			}
		}
	}
	if len(streams.frames) != 2 || streams.frames[0].Event == nil ||
		session.ProtocolAgentCommunicationOf(streams.frames[0].Event) == nil || streams.frames[0].Event.Text != "review" ||
		!streams.frames[1].Closed || streams.frames[1].State != string(taskapi.StateFailed) {
		t.Fatalf("stream frames = %#v, want submitted input then terminal failed marker", streams.frames)
	}
}

func TestRunnerInitializeFailureReportsStageWithoutChildStderr(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	registry, err := NewRegistry([]AgentConfig{{
		Name:    "self",
		Command: os.Args[0],
		Args:    []string{"-test.run=TestRunnerPromptFailureHelperProcess", "--"},
		Env: map[string]string{
			"CAELIS_ACP_SUBAGENT_HELPER": "initialize-exit",
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NewRunner(RunnerConfig{Registry: registry})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = runner.Spawn(ctx, taskapi.SpawnContext{
		ActivityID: "activity-initialize-exit",
		TaskID:     "task-initialize-exit",
		CWD:        t.TempDir(),
		Output:     &recordingStreams{},
	}, taskapi.DelegationRequest{Agent: "self", Prompt: "review"})
	if err == nil || !strings.Contains(err.Error(), `initialize spawned ACP child "self"`) {
		t.Fatalf("Spawn() error = %v, want explicit child initialize stage", err)
	}
	if strings.Contains(err.Error(), "startup-secret") {
		t.Fatalf("Spawn() error leaked child stderr: %v", err)
	}
}

func TestRunnerAppliesBuiltInSessionOptionsAfterSessionNewBeforePrompt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	registry, err := NewRegistry([]AgentConfig{{
		Name:    "self",
		Command: os.Args[0],
		Args:    []string{"-test.run=TestRunnerPromptFailureHelperProcess", "--"},
		Env: map[string]string{
			"CAELIS_ACP_SUBAGENT_HELPER": "session-options",
		},
		SessionOptions: controlagents.SessionOptions{
			ModelID: "model-selected",
			ConfigValues: map[string]string{
				"mode":             "manual",
				"reasoning_effort": "high",
			},
			ReasoningEffortConfigID: "reasoning_effort",
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	preparedSession := ""
	runner, err := NewRunner(RunnerConfig{
		Registry: registry,
		SessionPreparer: func(_ context.Context, sessionID string, config AgentConfig) (controlagents.SessionOptions, error) {
			if config.Name != "self" {
				return controlagents.SessionOptions{}, fmt.Errorf("unexpected preparation Agent: %q", config.Name)
			}
			preparedSession = sessionID
			return config.SessionOptions, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	completion := make(chan taskapi.DelegationResult, 1)
	_, initial, err := runner.Spawn(ctx, taskapi.SpawnContext{
		ActivityID: "activity-session-options",
		SessionRef: session.SessionRef{SessionID: "parent-session-options"},
		TaskID:     "task-session-options",
		CWD:        t.TempDir(),
		Output:     &recordingStreams{},
		Completion: completionSinkFunc(func(result taskapi.DelegationResult) { completion <- result }),
	}, taskapi.DelegationRequest{Agent: "self", Prompt: "review"})
	if err != nil {
		t.Fatalf("Spawn() error = %v", err)
	}
	if !initial.Running && initial.State != taskapi.StateCompleted {
		t.Fatalf("Spawn() initial result = %#v, want running or completed", initial)
	}
	if preparedSession != "child-session-options" {
		t.Fatalf("prepared Session = %q, want child-session-options before configuration", preparedSession)
	}
	select {
	case got := <-completion:
		if got.Running || got.State != taskapi.StateCompleted {
			t.Fatalf("completion = %#v, want completed after configured prompt", got)
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for configured child: %v", ctx.Err())
	}
	if err := runner.Quiesce(ctx); err != nil {
		t.Fatalf("Quiesce() error = %v", err)
	}
}

func TestRunnerPromptRecoversConfiguredAuthentication(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	registry, err := NewRegistry([]AgentConfig{{
		Name:    "protected-helper",
		Command: os.Args[0],
		Args:    []string{"-test.run=TestRunnerPromptFailureHelperProcess", "--"},
		Env: map[string]string{
			"CAELIS_ACP_SUBAGENT_HELPER": "prompt-authentication",
		},
		Authentication: controlagents.Authentication{
			MethodID: "agent-login",
			Type:     controlagents.AuthenticationAgent,
		},
	}})
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}
	runner, err := NewRunner(RunnerConfig{Registry: registry})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}
	completions := make(chan taskapi.DelegationResult, 1)
	_, _, err = runner.Spawn(ctx, taskapi.SpawnContext{
		ActivityID: "activity-prompt-authentication",
		TaskID:     "task-prompt-authentication",
		CWD:        t.TempDir(),
		Output:     &recordingStreams{},
		Completion: completionSinkFunc(func(result taskapi.DelegationResult) { completions <- result }),
	}, taskapi.DelegationRequest{Agent: "protected-helper", Prompt: "review"})
	if err != nil {
		t.Fatalf("Spawn() error = %v", err)
	}
	var got taskapi.DelegationResult
	select {
	case got = <-completions:
	case <-ctx.Done():
		t.Fatalf("producer completion was not published: %v", ctx.Err())
	}
	if got.State != taskapi.StateCompleted || got.Running {
		t.Fatalf("Result = state %q running %v, want completed", got.State, got.Running)
	}
	if err := runner.Quiesce(ctx); err != nil {
		t.Fatalf("Quiesce() error = %v", err)
	}
}

func TestRunnerLoadHistoryUsesSessionLoadAndPreservesMultipleTurns(t *testing.T) {
	for _, metadataOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("metadataOnly=%v", metadataOnly), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			registry, err := NewRegistry([]AgentConfig{{
				Name:    "helper",
				Command: os.Args[0],
				Args:    []string{"-test.run=TestRunnerPromptFailureHelperProcess", "--"},
				Env: map[string]string{
					"CAELIS_ACP_SUBAGENT_HELPER": "history-load",
				},
			}})
			if err != nil {
				t.Fatal(err)
			}
			runner, err := NewRunner(RunnerConfig{Registry: registry})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = runner.Quiesce(context.Background()) }()
			sink := &historyStreamTestSink{}
			loaded, err := runner.LoadHistory(ctx, taskapi.HistoryRequest{
				MetadataOnly: metadataOnly,
				Anchor:       taskapi.Anchor{TaskID: "task-history", SessionID: "child-history", AgentID: "agent-history"},
				Reconnect: taskapi.ReconnectRequest{
					Spawn: taskapi.SpawnContext{
						SessionRef: session.SessionRef{SessionID: "parent-history"},
						CWD:        os.TempDir(),
						TaskID:     "task-history",
						Handle:     "helper",
						Output:     sink,
					},
					Target: taskapi.AgentTarget("helper"),
				},
			})
			if err != nil {
				t.Fatalf("LoadHistory() error = %v", err)
			}
			var (
				assistantTexts []string
				assistantTurns []string
				toolUpdate     *session.ProtocolUpdate
			)
			events := loaded.Events
			if metadataOnly {
				if len(events) != 0 {
					t.Fatal("metadata-only load retained complete history")
				}
				events = sink.events
			}
			for _, event := range events {
				if event == nil {
					continue
				}
				if session.EventTypeOf(event) == session.EventTypeAssistant && session.ProtocolSessionUpdateType(event) == string(session.ProtocolUpdateTypeAgentMessage) {
					assistantTexts = append(assistantTexts, session.EventText(event))
					assistantTurns = append(assistantTurns, event.Scope.TurnID)
				}
				if update := session.ProtocolUpdateOf(event); update != nil && update.SessionUpdate == string(session.ProtocolUpdateTypeToolUpdate) {
					toolUpdate = update
				}
			}
			if fmt.Sprint(assistantTexts) != "[first answer second answer]" || fmt.Sprint(assistantTurns) != "[task-history:1 task-history:2]" {
				t.Fatalf("assistant history = texts %v turns %v, want two session/load Turns", assistantTexts, assistantTurns)
			}
			if toolUpdate == nil || toolUpdate.RawOutput["formatted_output"] != "HISTORY_TOOL_OUTPUT\n" || len(session.ProtocolToolCallContentOf(toolUpdate)) != 0 {
				t.Fatalf("sparse standard tool update = %#v, want exact session/load update", toolUpdate)
			}
		})
	}
}

func TestRunnerLoadHistoryPassesExactRelationToBuiltInBridge(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	registry, err := NewRegistry([]AgentConfig{{
		Name:    "self",
		Command: os.Args[0],
		Args:    []string{"-test.run=TestRunnerPromptFailureHelperProcess", "--"},
		Env: map[string]string{
			"CAELIS_ACP_SUBAGENT_HELPER": "history-load-relation",
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NewRunner(RunnerConfig{Registry: registry})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = runner.Quiesce(context.Background()) }()
	_, err = runner.LoadHistory(ctx, taskapi.HistoryRequest{
		Anchor: taskapi.Anchor{TaskID: "task-history", SessionID: "child-history", AgentID: "agent-history"},
		Reconnect: taskapi.ReconnectRequest{
			Spawn: taskapi.SpawnContext{
				SessionRef: session.SessionRef{SessionID: "parent-history"},
				CWD:        os.TempDir(),
				TaskID:     "task-history",
				Handle:     "self",
			},
			Target: taskapi.AgentTarget("self"),
		},
	})
	if err != nil {
		t.Fatalf("LoadHistory(built-in relation) error = %v", err)
	}
}

func TestRunnerLoadHistoryReportsUnsupportedCapability(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	registry, err := NewRegistry([]AgentConfig{{
		Name:    "helper",
		Command: os.Args[0],
		Args:    []string{"-test.run=TestRunnerPromptFailureHelperProcess", "--"},
		Env: map[string]string{
			"CAELIS_ACP_SUBAGENT_HELPER": "history-unsupported",
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NewRunner(RunnerConfig{Registry: registry})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = runner.Quiesce(context.Background()) }()
	_, err = runner.LoadHistory(ctx, taskapi.HistoryRequest{
		Anchor: taskapi.Anchor{TaskID: "task-history", SessionID: "child-history", AgentID: "agent-history"},
		Reconnect: taskapi.ReconnectRequest{
			Spawn: taskapi.SpawnContext{
				SessionRef: session.SessionRef{SessionID: "parent-history"},
				CWD:        os.TempDir(),
				TaskID:     "task-history",
				Handle:     "helper",
			},
			Target: taskapi.AgentTarget("helper"),
		},
	})
	if !errorcode.Is(err, errorcode.Unsupported) {
		t.Fatalf("LoadHistory() error = %v, want unsupported", err)
	}
}

func TestRunnerLoadHistoryRejectsUpdatesFromAnotherSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	registry, err := NewRegistry([]AgentConfig{{
		Name:    "helper",
		Command: os.Args[0],
		Args:    []string{"-test.run=TestRunnerPromptFailureHelperProcess", "--"},
		Env: map[string]string{
			"CAELIS_ACP_SUBAGENT_HELPER": "history-load-mismatch",
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NewRunner(RunnerConfig{Registry: registry})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = runner.Quiesce(context.Background()) }()
	loaded, err := runner.LoadHistory(ctx, taskapi.HistoryRequest{
		Anchor: taskapi.Anchor{TaskID: "task-history", SessionID: "child-history", AgentID: "agent-history"},
		Reconnect: taskapi.ReconnectRequest{
			Spawn: taskapi.SpawnContext{
				SessionRef: session.SessionRef{SessionID: "parent-history"},
				CWD:        os.TempDir(),
				TaskID:     "task-history",
				Handle:     "helper",
			},
			Target: taskapi.AgentTarget("helper"),
		},
	})
	if err == nil || !strings.Contains(err.Error(), `belongs to Session "other-child"`) {
		t.Fatalf("LoadHistory() = %#v, %v; want mismatched provider Session rejected", loaded, err)
	}
	if len(loaded.Events) != 0 {
		t.Fatalf("mismatched Session history escaped rejection: %#v", loaded.Events)
	}
}

func TestLoadedAgentCommunicationPromptRestoresDisplayIdentity(t *testing.T) {
	t.Parallel()

	source := session.ActorRef{
		Kind: session.ActorKindParticipant, ID: "reviewer-1", Role: "delegated", Name: "reviewer",
	}
	got, body, format := loadedAgentCommunicationPrompt(
		"review this change" + session.AgentCommunicationPromptFooter(source),
	)
	if format != loadedMailFooter || got.Name != source.Name || got.ID != "" || body != "review this change" {
		t.Fatalf("loaded Agent communication = (%#v, %q, %v), want sender name and body without inferred routing identity", got, body, format)
	}
	if _, _, format := loadedAgentCommunicationPrompt("ordinary user input"); format != loadedMailNone {
		t.Fatal("ordinary input was interpreted as an Agent communication header")
	}
}

func TestRunnerPromptFailureHelperProcess(t *testing.T) {
	mode := os.Getenv("CAELIS_ACP_SUBAGENT_HELPER")
	switch mode {
	case "prompt-stop", "prompt-failure", "prompt-internal-error", "prompt-authentication", "message-reconnect", "history-load", "history-load-relation", "history-load-mismatch", "history-unsupported", "initialize-exit", "session-options":
	default:
		return
	}
	authenticated := false
	authFailure := os.Getenv("CAELIS_ACP_AUTH_FAILURE")
	authTrace := os.Getenv("CAELIS_ACP_AUTH_TRACE")
	configuredModel := "model-default"
	configuredMode := "auto-review"
	configuredEffort := "low"
	configurationStep := 0
	configurationOptions := func() []client.SessionConfigOption {
		return []client.SessionConfigOption{
			{
				ID: "model", Name: "Model", Type: "select", Category: "model", CurrentValue: configuredModel,
				Options: []client.SessionConfigSelectOption{{Value: "model-default"}, {Value: "model-selected"}},
			},
			{
				ID: "mode", Name: "Approval Mode", Type: "select", Category: "mode", CurrentValue: configuredMode,
				Options: []client.SessionConfigSelectOption{{Value: "auto-review"}, {Value: "manual"}},
			},
			{
				ID: "reasoning_effort", Name: "Reasoning Effort", Type: "select", Category: "thought_level", CurrentValue: configuredEffort,
				Options: []client.SessionConfigSelectOption{{Value: "low"}, {Value: "high"}},
			},
		}
	}
	conn := jsonrpc.New(os.Stdin, os.Stdout)
	err := conn.Serve(context.Background(), func(_ context.Context, msg jsonrpc.Message) (any, *jsonrpc.RPCError) {
		if mode == "prompt-authentication" && authTrace != "" {
			file, err := os.OpenFile(authTrace, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				os.Exit(24)
			}
			_, writeErr := file.WriteString(msg.Method + "\n")
			closeErr := file.Close()
			if writeErr != nil || closeErr != nil {
				os.Exit(25)
			}
		}
		switch msg.Method {
		case client.MethodInitialize:
			if mode == "initialize-exit" {
				fmt.Fprintln(os.Stderr, "OPENAI_API_KEY=startup-secret")
				os.Exit(23)
			}
			response := client.InitializeResponse{ProtocolVersion: 1}
			if mode == "history-load" || mode == "history-load-relation" || mode == "history-load-mismatch" || mode == "prompt-authentication" {
				response.AgentCapabilities.LoadSession = true
			}
			if mode == "prompt-authentication" {
				response.AgentCapabilities.SessionCapabilities = map[string]json.RawMessage{"resume": json.RawMessage(`{}`)}
				response.AuthMethods = []json.RawMessage{
					json.RawMessage(`{"id":"agent-login","name":"Agent login"}`),
				}
			}
			return response, nil
		case client.MethodSessionNew:
			if mode == "session-options" {
				return client.NewSessionResponse{
					SessionID:     "child-session-options",
					ConfigOptions: configurationOptions(),
				}, nil
			}
			return client.NewSessionResponse{SessionID: "child-prompt-failure"}, nil
		case client.MethodSessionSetConfig:
			if mode != "session-options" {
				return nil, &jsonrpc.RPCError{Code: -32601, Message: "method not found"}
			}
			var req client.SetSessionConfigOptionRequest
			if err := json.Unmarshal(msg.Params, &req); err != nil || req.ValueId == nil || req.ValueId.SessionId != "child-session-options" {
				return nil, &jsonrpc.RPCError{Code: -32602, Message: "unexpected session config request"}
			}
			value := string(req.ValueId.Value)
			expected := [][2]string{
				{"model", "model-selected"},
				{"mode", "manual"},
				{"reasoning_effort", "high"},
			}
			if configurationStep >= len(expected) || string(req.ValueId.ConfigId) != expected[configurationStep][0] || value != expected[configurationStep][1] {
				return nil, &jsonrpc.RPCError{Code: -32602, Message: fmt.Sprintf("configuration step %d = %s:%s", configurationStep, req.ValueId.ConfigId, value)}
			}
			switch req.ValueId.ConfigId {
			case "model":
				configuredModel = value
			case "mode":
				configuredMode = value
			case "reasoning_effort":
				configuredEffort = value
			}
			configurationStep++
			return client.SetSessionConfigOptionResponse{ConfigOptions: configurationOptions()}, nil
		case client.MethodSessionResume:
			var req client.ResumeSessionRequest
			if err := json.Unmarshal(msg.Params, &req); err != nil {
				return nil, &jsonrpc.RPCError{Code: -32602, Message: err.Error()}
			}
			if mode == "prompt-authentication" {
				if req.SessionId != "child-prompt-failure" {
					return nil, &jsonrpc.RPCError{Code: -32602, Message: "wrong authentication Session"}
				}
				return client.ResumeSessionResponse{}, nil
			}
			meta := diagnosticRawMeta(req.Meta)
			claim, ok := acputil.ParseSubagentSessionMeta(meta)
			if req.SessionId != "child-reconnect" || req.Cwd != os.TempDir() || !ok ||
				claim.ParentSessionID != "parent-reconnect" || claim.TaskID != "task-reconnect" {
				return nil, &jsonrpc.RPCError{Code: -32602, Message: "unexpected session/resume request"}
			}
			return client.ResumeSessionResponse{}, nil
		case client.MethodSessionLoad:
			if mode == "prompt-authentication" {
				var req client.LoadSessionRequest
				if err := json.Unmarshal(msg.Params, &req); err != nil || req.SessionId != "child-prompt-failure" {
					return nil, &jsonrpc.RPCError{Code: -32602, Message: "wrong authentication Session"}
				}
				return client.LoadSessionResponse{}, nil
			}
			if mode != "history-load" && mode != "history-load-relation" && mode != "history-load-mismatch" {
				return nil, &jsonrpc.RPCError{Code: -32601, Message: "method not found"}
			}
			var req client.LoadSessionRequest
			if err := json.Unmarshal(msg.Params, &req); err != nil {
				return nil, &jsonrpc.RPCError{Code: -32602, Message: err.Error()}
			}
			meta := diagnosticRawMeta(req.Meta)
			claim, ok := acputil.ParseSubagentSessionMeta(meta)
			if req.SessionId != "child-history" || req.Cwd != os.TempDir() || !ok ||
				claim.ParentSessionID != "parent-history" || claim.TaskID != "task-history" {
				return nil, &jsonrpc.RPCError{Code: -32602, Message: "unexpected session/load request"}
			}

			updates := []client.Update{
				client.ContentChunk{SessionUpdate: client.UpdateUserMessage, MessageID: "user-1", Content: jsonrpc.MustMarshalRaw(client.TextContent{Type: "text", Text: "first prompt"})},
				client.ContentChunk{SessionUpdate: client.UpdateAgentMessage, MessageID: "assistant-1", Content: jsonrpc.MustMarshalRaw(client.TextContent{Type: "text", Text: "first answer"})},
				client.ToolCall{SessionUpdate: client.UpdateToolCall, ToolCallID: "command-1", Title: "RUN_COMMAND printf", Kind: "execute", Status: "in_progress"},
				client.ToolCallUpdate{SessionUpdate: client.UpdateToolCallState, ToolCallID: "command-1", Status: stringPtr("completed"), RawOutput: map[string]any{"formatted_output": "HISTORY_TOOL_OUTPUT\n", "exit_code": 0}, Meta: acpmeta.WithTerminalOutput(nil, "command-1", "HISTORY_TOOL_OUTPUT\n")},
				client.ContentChunk{SessionUpdate: client.UpdateUserMessage, MessageID: "user-2", Content: jsonrpc.MustMarshalRaw(client.TextContent{Type: "text", Text: "second prompt"})},
				client.ContentChunk{SessionUpdate: client.UpdateAgentMessage, MessageID: "assistant-2", Content: jsonrpc.MustMarshalRaw(client.TextContent{Type: "text", Text: "second answer"})},
			}
			for _, update := range updates {
				sessionID := string(req.SessionId)
				if mode == "history-load-mismatch" {
					sessionID = "other-child"
				}
				if err := conn.Notify(client.MethodSessionUpdate, client.SessionNotification{
					SessionID: sessionID,
					Update:    jsonrpc.MustMarshalRaw(update),
				}); err != nil {
					return nil, &jsonrpc.RPCError{Code: -32000, Message: err.Error()}
				}
			}
			return client.LoadSessionResponse{}, nil
		case client.MethodAuthenticate:
			var req client.AuthenticateRequest
			if err := json.Unmarshal(msg.Params, &req); err != nil || req.MethodId != "agent-login" {
				return nil, &jsonrpc.RPCError{Code: -32602, Message: "unexpected authenticate request"}
			}
			if authFailure == "authenticate" {
				return nil, &jsonrpc.RPCError{Code: -32603, Message: "private authentication failure"}
			}
			if authFailure == "authenticate-disconnect" {
				os.Exit(0)
			}
			authenticated = true
			return client.AuthenticateResponse{}, nil
		case client.MethodSessionPrompt:
			if mode == "prompt-stop" {
				if err := conn.Notify(client.MethodSessionUpdate, map[string]any{
					"sessionId": "child-prompt-failure",
					"update":    map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "partial"}},
				}); err != nil {
					return nil, &jsonrpc.RPCError{Code: -32603, Message: err.Error()}
				}
				return map[string]string{"stopReason": os.Getenv("CAELIS_TEST_CHILD_STOP")}, nil
			}
			if mode == "session-options" {
				if configurationStep != 3 {
					return nil, &jsonrpc.RPCError{Code: -32602, Message: fmt.Sprintf("prompt before configuration completed at step %d", configurationStep)}
				}
				return client.PromptResponse{StopReason: string(acpsdk.StopReasonEndTurn)}, nil
			}
			if mode == "prompt-authentication" {
				if !authenticated || authFailure == "retry-auth-required" {
					return nil, &jsonrpc.RPCError{Code: client.ErrorCodeAuthRequired, Message: "Authentication required"}
				}
				if authFailure == "retry" {
					return nil, &jsonrpc.RPCError{Code: -32603, Message: "private retry failure"}
				}
				if authFailure == "retry-disconnect" {
					os.Exit(0)
				}
				return client.PromptResponse{StopReason: string(acpsdk.StopReasonEndTurn)}, nil
			}
			fmt.Fprintln(os.Stderr, "OPENAI_API_KEY=sk-stderr-super-secret cwd=/Users/private/workspace")
			code := -32602
			if mode == "prompt-internal-error" {
				code = -32603
			}
			return nil, &jsonrpc.RPCError{
				Code:    code,
				Message: "prompt rejected Authorization: Bearer rpc-super-secret at /Users/private/workspace",
			}
		default:
			return nil, &jsonrpc.RPCError{Code: -32601, Message: "method not found"}
		}
	}, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper Serve() error = %v\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}

type completionSinkFunc func(taskapi.DelegationResult)

func diagnosticRawMeta(raw map[string]json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	result := make(map[string]any, len(raw))
	for key, value := range raw {
		var decoded any
		if json.Unmarshal(value, &decoded) == nil {
			result[key] = decoded
		}
	}
	return result
}

func (sink completionSinkFunc) PublishSubagentCompletion(result taskapi.DelegationResult) {
	sink(result)
}

func TestSubagentPromptFailureDetailIsStable(t *testing.T) {
	if got := subagentPromptFailureDetail(context.DeadlineExceeded); got != "participant prompt timed out" {
		t.Fatalf("deadline detail = %q, want timeout summary", got)
	}
	if got := subagentPromptFailureDetail(errors.New("Authorization: Bearer secret")); got != "participant prompt failed" {
		t.Fatalf("generic detail = %q, want non-sensitive failure summary", got)
	}
}

// The source is consumed synchronously, matching the observer ownership contract.
type historyStreamTestSink struct{ events []*session.Event }

func (*historyStreamTestSink) ObserveTaskOutput(context.Context, taskapi.OutputEvent) error {
	return nil
}
func (s *historyStreamTestSink) ReplaceTaskHistoryStream(ctx context.Context, source taskapi.HistorySource) error {
	return source(ctx, func(event *session.Event) error { s.events = append(s.events, session.CloneEvent(event)); return nil })
}
