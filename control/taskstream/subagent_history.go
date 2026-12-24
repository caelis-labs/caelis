package taskstream

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/control/streamspool"
)

func taskHistoryChildSessionID(entry *task.Entry) string {
	if entry == nil {
		return ""
	}
	return firstString(mapString(entry.Metadata, "session_id"), mapString(entry.Spec, "session_id"))
}

func (s *service) loadProviderSubagentHistory(
	ctx context.Context,
	entry *task.Entry,
	childSessionID string,
) (loaded session.LoadedSession, err error) {
	if s == nil || s.sessions == nil || s.subagentHistory == nil || entry == nil {
		return session.LoadedSession{}, errorcode.New(errorcode.Unavailable, "taskstream: provider-owned subagent history is unavailable")
	}
	// A starting producer can still publish its anchor or complete spool. Once
	// settled, retrying an incomplete replay identity cannot recover history.
	identityError := errorcode.Unavailable
	if !entry.Running && task.IsTerminalState(entry.State) {
		identityError = errorcode.FailedPrecondition
	}
	if strings.TrimSpace(childSessionID) == "" {
		return session.LoadedSession{}, errorcode.New(identityError, "Child history has no recorded Session ID")
	}
	target := taskHistoryTarget(entry)
	if err := task.ValidateTarget(target); err != nil {
		return session.LoadedSession{}, errorcode.Wrap(identityError, "Child history has no valid recorded target", err)
	}
	if entry.Running || !task.IsTerminalState(entry.State) || entry.State == task.StateUnknownOutcome {
		return session.LoadedSession{}, errorcode.New(errorcode.Unavailable, "Child history cannot be reloaded during unresolved execution")
	}
	parent, err := s.sessions.LoadSession(ctx, session.LoadSessionRequest{SessionRef: entry.Session, Limit: 1})
	if err != nil {
		return session.LoadedSession{}, err
	}
	role := session.ParticipantRole(firstString(mapString(entry.Spec, "participant_role"), mapString(entry.Metadata, "participant_role")))
	if role == "" {
		role = session.ParticipantRoleDelegated
	}
	req := task.HistoryRequest{
		MetadataOnly: true,
		Anchor: task.Anchor{
			TaskID: strings.TrimSpace(entry.TaskID), SessionID: strings.TrimSpace(childSessionID),
			AgentID: firstString(mapString(entry.Spec, "agent_id"), mapString(entry.Metadata, "agent_id"), entry.TaskID),
		},
		Reconnect: task.ReconnectRequest{
			Spawn: task.SpawnContext{
				SessionRef: session.NormalizeSessionRef(entry.Session), Session: session.CloneSession(parent.Session),
				CWD: strings.TrimSpace(parent.Session.CWD), TaskID: strings.TrimSpace(entry.TaskID),
				Handle: firstString(entry.Handle, mapString(entry.Spec, "handle"), mapString(entry.Metadata, "handle")),
				Role:   role, ParentCallID: firstString(mapString(entry.Metadata, "parent_call"), mapString(entry.Spec, "parent_call")),
				Mode: mapString(entry.Spec, "mode"), ApprovalMode: mapString(entry.Spec, "approval_mode"),
			},
			Target: target,
		},
	}
	if s.recorder == nil {
		return session.LoadedSession{}, errorcode.New(errorcode.Unavailable, "Task output recorder is unavailable")
	}
	descriptor := descriptorFromEntry(entry)
	req.Reconnect.Spawn.ActivityID = descriptor.ActivityID
	req.Reconnect.Spawn.Output = s.recorder.bindOutput(ctx, task.OutputBinding{SessionID: entry.Session.SessionID, TaskID: entry.TaskID, ActivityID: descriptor.ActivityID, Kind: task.KindSubagent}, true)
	// Only provider success hands the observer to a live connection. Finite
	// sources and failed imports must wake followers without retiring a producer.
	local := false
	live := false
	defer func() {
		if !live {
			err = errors.Join(err, s.recorder.finishHistory(ctx, req.Reconnect.Spawn.Output, local))
		}
	}()
	if handled, err := s.localHistory(ctx, req); handled {
		local = err == nil
		return session.LoadedSession{}, err
	}
	if lines := s.recorder.snapshots.read(entry); len(lines) > 0 {
		return session.LoadedSession{}, restoreDisplay(ctx, req, lines)
	}
	loaded, err = s.subagentHistory.LoadHistory(ctx, req)
	live = err == nil
	return loaded, err
}

func (r *Recorder) finishHistory(ctx context.Context, observer task.OutputObserver, local bool) error {
	o, ok := observer.(*boundRecorder)
	if !ok || !o.ownsHistory {
		return nil
	}
	p := o.partition
	r.mu.Lock()
	if !p.historyOnly {
		r.mu.Unlock()
		return nil
	}
	logical := streamspool.LogicalKey{Namespace: streamspool.NamespaceTask, Digest: streamspool.DigestStrings(p.sessionID, p.taskID)}
	if r.writers[logical] != p {
		r.mu.Unlock()
		return nil
	}
	if local && r.followers[task.Ref{SessionID: p.sessionID, TaskID: p.taskID}] > 0 {
		p.followLease = true
		r.mu.Unlock()
		return nil
	}
	delete(r.writers, logical)
	r.mu.Unlock()
	return r.releasePartition(ctx, logical, p)
}

func taskHistoryTarget(entry *task.Entry) task.Target {
	if entry == nil {
		return task.Target{}
	}
	encoded, err := json.Marshal(entry.Spec["target"])
	if err == nil {
		var target task.Target
		if json.Unmarshal(encoded, &target) == nil && target.Placement.Kind != "" {
			return task.NormalizeTarget(target)
		}
	}
	// Provider Session identity is meaningful only together with the exact
	// placement frozen by the original Spawn. Never resolve a legacy agent name
	// through current configuration and risk loading the Session from another
	// provider endpoint.
	return task.Target{}
}
