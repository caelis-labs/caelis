package tuiapp

import (
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	controltasks "github.com/caelis-labs/caelis/control/appserver/taskstream"
)

func TestACPStartThreadHasOneParticipantLiveAndReplay(t *testing.T) {
	const sessionID = "parent"
	const remoteCall = "call_9511751534586307925"
	const spawnCall = "collaboration-dac719c8-5d6b-40b9-81b7-cb3402e54673"
	start := time.Now()
	meta := map[string]any{"caelis": map[string]any{"display": map[string]any{"collaboration_tool": "StartThread"}}}
	input := map[string]any{"agent": "breeze", "handle": "breeze-verify", "prompt": "ping"}
	toStarted := func(callID, name string, meta map[string]any) eventstream.Envelope {
		return eventstream.Envelope{
			Kind: eventstream.KindSessionUpdate, SessionID: sessionID, Scope: eventstream.ScopeMain,
			TurnID: "turn", OccurredAt: start,
			Update: eventstream.ToolCall{SessionUpdate: eventstream.UpdateToolCall, ToolCallID: callID,
				Kind: "other", Name: &name, Status: "pending", RawInput: input, Meta: meta},
		}
	}
	for _, replay := range []bool{false, true} {
		m := NewModel(Config{NoColor: true, NoAnimation: true})
		m.currentSessionID = sessionID
		m.historyBuilding = replay
		m = applyACPEnvelopeForTest(t, m, toStarted(remoteCall, "mcp_caelis_StartThread", meta))
		if m.subagentRosterCount() != 0 || m.subagentOutputViews[remoteCall] != nil {
			t.Fatal("the ACP MCP request created a participant shell")
		}
		m = applyACPEnvelopeForTest(t, m, toStarted(spawnCall, "StartThread", nil))
		if m.subagentRosterCount() != 1 || m.subagentRosterRunningCount() != 1 {
			t.Fatalf("replay=%v, rows=%+v", replay, m.subagentRosterRows())
		}
		descriptor := controltasks.TaskDescriptor{SessionID: sessionID, TaskID: "774bd6bcb0f2",
			ParticipantID: "774bd6bcb0f2", Handle: "breeze-verify", Kind: task.KindSubagent,
			State: task.StateCompleted, UpdatedAt: start.Add(time.Minute),
			ParentTool: controltasks.ParentTool{ToolName: "StartThread", ToolCallID: spawnCall}}
		m.subagentRosterTasks = subagentRosterTasksByCallID([]controltasks.TaskDescriptor{descriptor})
		m.reconcileSubagentDirectoryViews()
		if !m.openSubagentWorkspace() || m.subagentOutputOverlay.callID != spawnCall ||
			m.subagentRosterCount() != 1 || m.subagentRosterRunningCount() != 0 ||
			m.subagentOutputViews[spawnCall].participantID != descriptor.ParticipantID {
			t.Fatalf("replay=%v, rows=%+v, selected=%+v", replay, m.subagentRosterRows(), m.subagentOutputOverlay)
		}
		other := descriptor
		other.TaskID, other.ParticipantID, other.ParentTool.ToolCallID = "other-task", "other-member", "other-call"
		m.subagentRosterTasks = subagentRosterTasksByCallID([]controltasks.TaskDescriptor{descriptor, other})
		m.reconcileSubagentDirectoryViews()
		if m.subagentRosterCount() != 2 || m.subagentOutputOverlay.callID != spawnCall {
			t.Fatal("two distinct participants with matching labels must retain independent identity and selection")
		}
	}
}

func TestRoutineCollaborationApprovalHiddenInMainAndChildHistory(t *testing.T) {
	for _, scope := range []eventstream.Scope{eventstream.ScopeMain, eventstream.ScopeSubagent} {
		for _, name := range []string{"StartThread", "SendMessage", "ListThreads", "ReadThread", "WaitThread", "ReadMessages"} {
			review := &eventstream.ApprovalReview{ToolCallID: "call", ToolName: "mcp_caelis_" + name, Status: "approved", Text: "approved"}
			env := eventstream.Envelope{Kind: eventstream.KindApprovalReview, Scope: scope, ScopeID: "child", SessionID: "session", ApprovalReview: review}
			if len(ProjectACPEventToTranscriptEvents(env)) != 0 || len(projectResumeReplayEvents([]eventstream.Envelope{env})) != 0 {
				t.Fatalf("%s %s leaked into timeline", scope, name)
			}
			review.Status, review.Text = "denied", "Approval rejected"
			for _, events := range [][]TranscriptEvent{ProjectACPEventToTranscriptEvents(env), projectResumeReplayEvents([]eventstream.Envelope{env})} {
				if len(events) != 1 || !strings.Contains(events[0].ApprovalText, "Approval rejected") {
					t.Fatalf("%s %s lost decision: %+v", scope, name, events)
				}
			}
		}
	}
}
