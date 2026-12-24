package taskstream

import (
	"context"
	"errors"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/placement"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/control/sessionvisibility"
	"github.com/caelis-labs/caelis/control/streamspool"
)

type committedSessions interface {
	session.PagedReader
	session.EventCheckpointReader
}

// localHistory reads only a model-backed child of the authorized parent at
// one committed cut. An agent placement may name an unrelated remote Session
// with the same ID. It must never be routed here by Session ID alone.
func (s *service) localHistory(ctx context.Context, req task.HistoryRequest) (bool, error) {
	reader, ok := s.sessions.(committedSessions)
	spawn := req.Reconnect.Spawn
	if !ok || req.Reconnect.Target.Placement.Kind != placement.KindModel {
		return false, nil
	}
	ref := spawn.Session.SessionRef
	if ref != spawn.SessionRef || ref.SessionID == req.Anchor.SessionID {
		return true, errorcode.New(errorcode.PermissionDenied, "Parent Session does not match the authorized Task")
	}
	ref.SessionID = req.Anchor.SessionID
	cut, err := reader.EventCheckpoint(ctx, ref)
	if err != nil {
		if errorcode.Is(err, errorcode.NotFound) || errors.Is(err, session.ErrSessionNotFound) {
			return false, nil
		}
		return true, err
	}
	child := cut.Session
	if child.SessionRef != ref || child.CWD != spawn.CWD || !sessionvisibility.IsSpawnedSubagentSession(child) ||
		mapString(child.Metadata, sessionvisibility.MetadataSystemManagedParent) != spawn.SessionRef.SessionID ||
		mapString(child.Metadata, sessionvisibility.MetadataSystemManagedTask) != req.Anchor.TaskID {
		return true, errorcode.New(errorcode.PermissionDenied, "Child Session does not match the authorized Task")
	}
	if auth, ok := s.authorizer.(interface {
		AuthorizeChildHistory(context.Context, session.Session, session.Session, string) error
	}); ok {
		if err := auth.AuthorizeChildHistory(ctx, spawn.Session, child, req.Anchor.TaskID); err != nil {
			return true, err
		}
	}
	out, ok := spawn.Output.(task.StreamingHistoryObserver)
	if !ok {
		return true, errorcode.New(errorcode.Unavailable, "Child display cache is unavailable")
	}
	return true, out.ReplaceTaskHistoryStream(ctx, func(ctx context.Context, yield func(*session.Event) error) error {
		for after := uint64(0); after < cut.ThroughSeq; {
			page, err := reader.EventsPage(ctx, session.EventPageRequest{SessionRef: ref, Visibility: session.EventPageClientReplay, Limit: 128, AfterSeq: after, ThroughSeq: cut.ThroughSeq})
			if err != nil {
				return err
			}
			if page.NextSeq <= after || page.NextSeq > cut.ThroughSeq {
				return errorcode.New(errorcode.Unavailable, "Incomplete child Session history")
			}
			for _, raw := range page.Events {
				if raw == nil || session.IsMirror(raw) || session.ProtocolPermissionOf(raw) != nil {
					continue
				}
				e := session.CloneEvent(raw)
				if e.Scope == nil {
					e.Scope = &session.EventScope{}
				}
				e.Scope.Participant = session.ParticipantRef{Kind: session.ParticipantKindSubagent, Role: spawn.Role, ID: req.Anchor.AgentID, DelegationID: req.Anchor.TaskID}
				e.Scope.ACP = session.ACPRef{SessionID: ref.SessionID}
				if err := yield(e); err != nil {
					return err
				}
			}
			after = page.NextSeq
		}
		return nil
	})
}

// A completed Turn can still have an attached participant accepting new user
// input. Only an explicit Host follower of that binding leases the timeline.
// A finite read, a detached Task and a display snapshot never own this lease.
func (s *service) followAttachedLocal(ctx context.Context, entry *task.Entry) func() {
	if s.retainObservation == nil || s.recorder == nil || taskHistoryTarget(entry).Placement.Kind != placement.KindModel {
		return nil
	}
	if _, ok := s.sessions.(committedSessions); !ok {
		return nil
	}
	parent, err := s.sessions.LoadSession(ctx, session.LoadSessionRequest{SessionRef: entry.Session, Limit: 1})
	if err != nil || parent.Session.SessionRef != session.NormalizeSessionRef(entry.Session) {
		return nil
	}
	for _, b := range parent.Session.Participants {
		if b.Kind == session.ParticipantKindSubagent && b.DelegationID == entry.TaskID && b.SessionID != "" && b.SessionID == taskHistoryChildSessionID(entry) {
			return s.recorder.followLocal(ctx, task.Ref{SessionID: entry.Session.SessionID, TaskID: entry.TaskID})
		}
	}
	return nil
}

func (r *Recorder) hasFollower(ref task.Ref) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.followers[ref] > 0
}

func (r *Recorder) followLocal(ctx context.Context, ref task.Ref) func() {
	r.mu.Lock()
	if r.followers == nil {
		r.followers = make(map[task.Ref]int)
	}
	r.followers[ref]++
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		r.followers[ref]--
		if r.followers[ref] > 0 {
			r.mu.Unlock()
			return
		}
		delete(r.followers, ref)
		key := streamspool.LogicalKey{Namespace: streamspool.NamespaceTask, Digest: streamspool.DigestStrings(ref.SessionID, ref.TaskID)}
		p := r.writers[key]
		if p == nil || !p.followLease || !p.historyOnly {
			r.mu.Unlock()
			return
		}
		delete(r.writers, key)
		r.mu.Unlock()
		_ = r.releasePartition(ctx, key, p)
	}
}
