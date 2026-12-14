package runtime

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
)

type compactionRequestSnapshot struct {
	dispatch  *model.Request
	startedAt time.Time
	turnID    string
	completed bool
	final     model.Message
	authority *modelRequestAuthority
	release   func()

	model     model.LLM
	request   *model.Request
	updatedAt time.Time
}

const maxCompactionRequestSnapshots = 4

func (r *Runtime) rememberCompactionRequest(ref session.SessionRef, llm model.LLM, req *model.Request) {
	if r == nil || llm == nil || req == nil {
		return
	}
	r.compactionRequestMu.Lock()
	key := compactionSessionKey(ref)
	oldRelease := r.compactionRequests[key].release
	// Both views start at the same immutable dispatch. Completion replaces
	// request with a separate snapshot that also includes the final answer.
	frozen := model.CloneRequest(req)
	r.compactionRequests[key] = compactionRequestSnapshot{
		dispatch: frozen,
		model:    llm, request: frozen, updatedAt: r.now(),
	}
	releases := r.trimCompactionRequestsLocked()
	r.compactionRequestMu.Unlock()
	if oldRelease != nil {
		oldRelease()
	}
	for _, release := range releases {
		release()
	}
}

func (r *Runtime) completeCompactionRequest(ref session.SessionRef, llm model.LLM, req *model.Request, final *model.Response) {
	if final == nil || final.Message.ToolCallCount() > 0 || strings.TrimSpace(final.Message.TextContent()) == "" {
		return
	}
	completed := model.CloneRequest(req)
	completed.Messages = append(completed.Messages, model.CloneMessage(final.Message))
	r.compactionRequestMu.Lock()
	key := compactionSessionKey(ref)
	snapshot := r.compactionRequests[key]
	snapshot.model, snapshot.request, snapshot.updatedAt = llm, completed, r.now()
	snapshot.final = model.CloneMessage(final.Message)
	snapshot.completed = final.Status != model.ResponseStatusFailed && final.Status != model.ResponseStatusCancelled && (final.FinishReason == model.FinishReasonStop || (!final.FinishReasonReported && final.FinishReason == model.FinishReasonUnknown))
	r.compactionRequests[key] = snapshot
	releases := r.trimCompactionRequestsLocked()
	r.compactionRequestMu.Unlock()
	for _, release := range releases {
		release()
	}
}

func (r *Runtime) trimCompactionRequestsLocked() []func() {
	var releases []func()
	for len(r.compactionRequests) > maxCompactionRequestSnapshots {
		oldestKey := ""
		var oldest time.Time
		for key, snapshot := range r.compactionRequests {
			if oldestKey == "" || snapshot.updatedAt.Before(oldest) || (snapshot.updatedAt.Equal(oldest) && key < oldestKey) {
				oldestKey = key
				oldest = snapshot.updatedAt
			}
		}
		if old := r.compactionRequests[oldestKey]; old.release != nil {
			releases = append(releases, old.release)
		}
		delete(r.compactionRequests, oldestKey)
	}
	return releases
}

func (r *Runtime) clearCompactionRequest(ref session.SessionRef) {
	if r == nil {
		return
	}
	r.compactionRequestMu.Lock()
	release := r.compactionRequests[compactionSessionKey(ref)].release
	delete(r.compactionRequests, compactionSessionKey(ref))
	r.compactionRequestMu.Unlock()
	if release != nil {
		release()
	}
}

func compactionSessionKey(ref session.SessionRef) string {
	ref = session.NormalizeSessionRef(ref)
	return strings.Join([]string{ref.AppName, ref.UserID, ref.WorkspaceKey, ref.SessionID}, "\x00")
}

func sameCompactionModel(left, right model.LLM) bool {
	if left == nil || right == nil {
		return false
	}
	leftProvider, leftModel := compactionModelIdentity(left)
	rightProvider, rightModel := compactionModelIdentity(right)
	// A frozen summary may omit media that a new binding could read, even
	// when both bindings use the same provider and model name.
	a, _ := model.CapabilitiesOf(left)
	b, _ := model.CapabilitiesOf(right)
	return leftProvider != "" && leftProvider == rightProvider && leftModel != "" && leftModel == rightModel &&
		a.AudioInput == b.AudioInput && a.ImageInput == b.ImageInput
}

func compactionModelIdentity(llm model.LLM) (string, string) {
	if llm == nil {
		return "", ""
	}
	provider := ""
	if named, ok := llm.(interface{ ProviderName() string }); ok {
		provider = strings.TrimSpace(named.ProviderName())
	}
	return session.StableInvocationIdentity(provider, strings.TrimSpace(llm.Name()))
}

func (tm *taskRuntime) activeSubagentSessionEntries(ctx context.Context, ref session.SessionRef) ([]*taskapi.Entry, error) {
	ref = session.NormalizeSessionRef(ref)
	listed, err := tm.recoveryEntries(ctx, ref)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*taskapi.Entry, len(listed))
	for _, entry := range listed {
		if entry != nil && entry.Kind == taskapi.KindSubagent && compactionSessionRefMatches(entry.Session, ref) {
			byID[entry.TaskID] = taskapi.CloneEntry(entry)
		}
	}
	if tm != nil {
		tm.mu.RLock()
		var subagents []*subagentTask
		for _, subagent := range tm.subagents {
			if subagent != nil && compactionSessionRefMatches(subagent.sessionRef, ref) {
				subagents = append(subagents, subagent)
			}
		}
		tm.mu.RUnlock()
		for _, subagent := range subagents {
			subagent.mu.Lock()
			entry := subagent.entrySnapshot(tm.runtime.now())
			subagent.mu.Unlock()
			if entry != nil && compactionSessionRefMatches(entry.Session, ref) {
				byID[entry.TaskID] = entry
			}
		}
	}
	out := make([]*taskapi.Entry, 0, len(byID))
	for _, entry := range byID {
		if entry != nil && entry.Kind == taskapi.KindSubagent &&
			(entry.Running || entry.State == taskapi.StatePrepared || taskStateRunning(entry.State)) {
			out = append(out, entry)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].Handle < out[j].Handle
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

func compactionSessionRefMatches(left, right session.SessionRef) bool {
	return session.NormalizeSessionRef(left) == session.NormalizeSessionRef(right)
}

// DiscardIdleCompactionSource releases only idle eligibility for this source;
// the normal manual-compaction snapshot remains available.
func (r *Runtime) DiscardIdleCompactionSource(ref session.SessionRef) {
	r.compactionRequestMu.Lock()
	key := compactionSessionKey(ref)
	snapshot := r.compactionRequests[key]
	release := snapshot.release
	snapshot.release = nil
	snapshot.authority = nil
	if snapshot.request != nil {
		r.compactionRequests[key] = snapshot
	}
	r.compactionRequestMu.Unlock()
	if release != nil {
		release()
	}
}

// DiscardIdleCompactionSources releases retained sources after Host drain.
func (r *Runtime) DiscardIdleCompactionSources() {
	r.compactionRequestMu.Lock()
	var releases []func()
	for key, snapshot := range r.compactionRequests {
		if snapshot.release != nil {
			releases = append(releases, snapshot.release)
		}
		snapshot.release = nil
		snapshot.authority = nil
		r.compactionRequests[key] = snapshot
	}
	r.compactionRequestMu.Unlock()
	for _, release := range releases {
		release()
	}
}
