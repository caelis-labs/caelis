package tuiapp

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/surfaces/internal/promptview"
)

func TestCheckpointBudgetUntilActualUsage(t *testing.T) {
	for _, window := range []int{272000, 258400} {
		m := NewModel(Config{NoColor: true, NoAnimation: true, ModelAlias: "fixture"})
		m.Update(tea.WindowSizeMsg{Width: 150, Height: 34})
		m.mergeStatusUsage(window-1000, window)
		checkpoint := eventstream.Envelope{EventID: "cp", TurnID: "turn", Kind: eventstream.KindSessionUpdate, Scope: eventstream.ScopeSubagent,
			Update: eventstream.ContentChunk{SessionUpdate: eventstream.UpdateCompact, Content: eventstream.TextContent{Type: "text", Text: "fixture"}},
			Meta:   map[string]any{session.CheckpointMetadataKey: session.CheckpointDataValue(session.CheckpointData{Revision: 1, TotalTokens: 23001, ContextWindowTokens: window})}}
		m.handleACPEventEnvelope(checkpoint)
		if !strings.Contains(m.statusContext, "99%") {
			t.Fatalf("child changed parent budget %q", m.statusContext)
		}
		checkpoint.Scope = eventstream.ScopeMain
		m.handleACPEventEnvelope(checkpoint)
		m.mergeStatusUsage(0, window)
		want := "≈" + promptview.FormatContextUsage(23001, window)
		if m.statusContext != want || !strings.Contains(m.View().Content, want) {
			t.Fatalf("footer %q want %q", m.statusContext, want)
		}
		m.applyTranscriptUsage(TranscriptEvent{Scope: ACPProjectionMain, Usage: &session.UsageSnapshot{TotalTokens: 35000}})
		m.handleACPEventEnvelope(checkpoint)
		if got, want := m.statusContext, promptview.FormatContextUsage(35000, window); got != want {
			t.Fatalf("actual footer %q want %q", got, want)
		}
	}
}
