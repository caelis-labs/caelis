package tuiapp

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/internal/controlprompt"
)

func TestSlashSubmissionEchoOmitsSensitiveArguments(t *testing.T) {
	for _, line := range []string{"/CONNECT openai test-model https://example.invalid secret-value", "/plugin marketplace add https://secret-value@example.invalid"} {
		t.Run(slashCommandName(line), func(t *testing.T) {
			var submitted string
			m := NewModel(Config{NoColor: true, NoAnimation: true, ExecuteLine: func(sub Submission) TaskResultMsg {
				submitted = sub.Text
				return TaskResultMsg{}
			}})
			m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
			_, dispatch := m.submitInteractiveLine(line, line, nil)
			name := "/" + slashCommandName(line)
			if frame := ansi.Strip(m.View().Content); countUserNarrativeBlocksForTest(m, name) != 1 || strings.Contains(frame, "secret-value") {
				t.Fatalf("expected one command-only echo:\n%s", frame)
			}
			_, execute := m.Update(dispatch())
			m.Update(execute())
			if submitted != line {
				t.Fatalf("executed %q, want %q", submitted, line)
			}
		})
	}
}

func TestSlashPromptWaitsForControlEcho(t *testing.T) {
	for _, line := range []string{"/orbit inspect", "/review inspect", "/agent-handle inspect", "/status-like inspect"} {
		t.Run(slashCommandName(line), func(t *testing.T) {
			m := NewModel(Config{Commands: append(DefaultCommands(), "agent-handle"), NoAnimation: true, ExecuteLine: func(Submission) TaskResultMsg {
				return TaskResultMsg{}
			}})
			m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
			_, cmd := m.submitInteractiveLine(line, line, nil)
			if cmd == nil || countUserNarrativeBlocksForTest(m, line) != 0 || strings.Contains(m.buildHintText(), "Running command") {
				t.Fatal("slash prompt must wait for Control before adding a user message")
			}
			const accepted = "inspect [image #1]"
			m.Update(TranscriptEventsMsg{Events: []TranscriptEvent{{
				Kind: TranscriptEventNarrative, Scope: ACPProjectionMain, SourceEventID: "accepted-input",
				NarrativeKind: TranscriptNarrativeUser, Text: accepted, Final: true,
			}}})
			if countUserNarrativeBlocksForTest(m, accepted) != 1 || countUserNarrativeBlocksForTest(m, line) != 0 {
				t.Fatal("expected only the accepted Control echo")
			}
		})
	}
}

func TestCompactSlashEchoFollowsControlRoute(t *testing.T) {
	const line = "/compact"
	for _, tc := range []struct {
		name  string
		agent bool
	}{
		{name: "native command"},
		{name: "ACP prompt", agent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &compactSlashEchoService{}
			if tc.agent {
				service.status = controlprompt.AgentStatusSnapshot{
					ControllerKind: string(session.ControllerKindACP), ControllerCommands: []string{"compact"},
				}
			}
			var m *Model
			sender := &ProgramSender{Send: func(msg tea.Msg) { m.Update(msg) }}
			m = NewModel(ConfigFromControlService(service, sender, Config{
				Commands: DefaultCommands(), Context: t.Context(), NoAnimation: true, PromptRouterFactory: controlprompt.New,
			}))
			m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
			for index, eventID := range []string{"accepted-first", "accepted-second"} {
				_, dispatch := m.submitInteractiveLine(line, line, nil)
				if got := countUserNarrativeBlocksForTest(m, line); got != index {
					t.Fatalf("submission intent added an echo before routing: got %d, want %d", got, index)
				}
				_, execute := m.Update(dispatch())
				result := execute()
				got := countUserNarrativeBlocksForTest(m, line)
				if tc.agent {
					if service.submits != index+1 || service.compacts != 0 || got != index {
						t.Fatalf("ACP route before canonical echo: submits=%d compacts=%d echoes=%d", service.submits, service.compacts, got)
					}
					accepted := TranscriptEvent{Kind: TranscriptEventNarrative, Scope: ACPProjectionMain,
						SourceEventID: eventID, NarrativeKind: TranscriptNarrativeUser, Text: line, Final: true}
					m.Update(TranscriptEventsMsg{Events: []TranscriptEvent{accepted, accepted}})
				} else if service.compacts != index+1 || service.submits != 0 {
					t.Fatalf("native route: submits=%d compacts=%d", service.submits, service.compacts)
				}
				if got := countUserNarrativeBlocksForTest(m, line); got != index+1 {
					t.Fatalf("accepted input echoes = %d, want %d", got, index+1)
				}
				m.Update(result)
				// The ACP fixture supplies the user event directly and has no terminal feed.
				m.stopLiveTurn()
			}
		})
	}
}

type compactSlashEchoService struct {
	interruptBridgeStub
	status   controlprompt.AgentStatusSnapshot
	submits  int
	compacts int
}

func (s *compactSlashEchoService) AgentStatus(context.Context) (controlprompt.AgentStatusSnapshot, error) {
	return s.status, nil
}

func (s *compactSlashEchoService) Submit(context.Context, controlprompt.Submission) (controlprompt.Turn, error) {
	s.submits++
	return nil, nil
}

func (s *compactSlashEchoService) Compact(context.Context) (controlprompt.CompactResult, error) {
	s.compacts++
	return controlprompt.CompactResult{Compacted: true}, nil
}
