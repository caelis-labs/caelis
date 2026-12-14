package session

import (
	"context"
	"encoding/json"
	"maps"

	"github.com/caelis-labs/caelis/agent-sdk/internal/toolsearch"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

// DispatchHistory projects approval and binding facts in durable log order.
// Only the original Session may supply these facts.
type DispatchHistory struct {
	grants       map[string]authorizationGrant
	revocations  map[AuthorizationScope]uint64
	bindings     map[string]bindingHistory
	bindingBytes int64
}

// DispatchIndex consumes immutable Session facts. Approval payloads stay in
// the log. Keep only the latest record's identity per request, reusable
// consent, revocations, and the bindings needed by the dispatch boundary.
type DispatchIndex struct {
	DispatchHistory
	approvals     map[string]approvalRevision
	approvalBytes int64
}

type approvalRevision struct {
	eventID  string
	revision uint64
}

// DispatchHistoryReader optionally indexes approval, revocation, tool binding
// and discovery events. It must include journal facts and observe the same
// recovery and identity checks as Reader.Events.
type DispatchHistoryReader interface {
	DispatchHistory(context.Context, SessionRef) (DispatchHistory, error)
}

// ReadDispatchHistory uses the Store index when available. A failed lookup
// must never become an empty set of permissions or tool bindings.
func ReadDispatchHistory(ctx context.Context, r Reader, ref SessionRef) (DispatchHistory, error) {
	if indexed, ok := r.(DispatchHistoryReader); ok {
		return indexed.DispatchHistory(ctx, ref)
	}
	events, err := r.Events(ctx, EventsRequest{SessionRef: ref, IncludeTransient: true})
	if err != nil {
		return DispatchHistory{}, err
	}
	var history DispatchIndex
	for _, e := range events {
		history.Append(e)
	}
	return history.DispatchHistory, nil
}

// Append projects an event in durable log order.
func (h *DispatchIndex) Append(e *Event) {
	if e == nil {
		return
	}
	if f := e.Tool; f != nil {
		switch e.Type {
		case EventTypeToolCall:
			if b := f.Binding; f.Parent != nil && f.Parent.Kind == "code_mode" && b != nil && b.Name == f.Name && b.Identity != "" && b.Version != "" {
				h.record(f.Execution, *b)
			}
		case EventTypeToolResult:
			h.recordDiscovery(e)
		}
	}
	h.addAuthorization(e)
}

// Snapshot returns an isolated view. Never copy every past request into a
// tool dispatch or let a caller read maps while a peer extends the index.
func (h *DispatchIndex) Snapshot() DispatchHistory {
	out := h.DispatchHistory
	out.bindings = maps.Clone(out.bindings)
	out.grants = maps.Clone(out.grants)
	out.revocations = maps.Clone(out.revocations)
	return out
}

// ApprovalEventID identifies the highest revision at the indexed log cut.
func (h *DispatchIndex) ApprovalEventID(requestID string) string {
	return h.approvals[requestID].eventID
}

// Bytes estimates the retained projections for Store cache accounting.
func (h *DispatchIndex) Bytes() int64 {
	return h.bindingBytes + h.approvalBytes + int64(len(h.grants)+len(h.revocations))*256
}

// An accepted child call cannot refresh its own target. Keep the latest
// binding and its predecessor from a different execution, never the script,
// input, output, schema or discovery payload.
type bindingHistory struct{ latest, prior bindingFact }
type bindingFact struct {
	execution tool.InvocationContext
	binding   tool.Binding
}

func (f bindingFact) bytes() int64 {
	return int64(len(f.execution.SessionID) + len(f.execution.TurnID) + len(f.execution.ItemID) + len(f.binding.Name) + len(f.binding.Identity) + len(f.binding.Version))
}

func (h *DispatchHistory) record(execution tool.InvocationContext, b tool.Binding) {
	if h.bindings == nil {
		h.bindings = make(map[string]bindingHistory)
	}
	history, known := h.bindings[b.Name]
	if !known {
		h.bindingBytes += 224
	}
	fact := bindingFact{execution, b}
	if execution != history.latest.execution {
		h.bindingBytes -= history.prior.bytes()
		history.prior = history.latest
	} else {
		h.bindingBytes -= history.latest.bytes()
	}
	history.latest = fact
	h.bindingBytes += fact.bytes()
	h.bindings[b.Name] = history
}

// Bindings returns the most recent accepted binding for each target.
func (h DispatchHistory) Bindings() map[string]tool.Binding {
	out := make(map[string]tool.Binding, len(h.bindings))
	for name, history := range h.bindings {
		out[name] = history.latest.binding
	}
	return out
}

// BindingBefore returns the latest binding excluding the current execution.
func (h DispatchHistory) BindingBefore(name string, execution tool.InvocationContext) (tool.Binding, bool) {
	history, ok := h.bindings[name]
	if !ok {
		return tool.Binding{}, false
	}
	if history.latest.execution == execution {
		return history.prior.binding, history.prior.binding.Identity != ""
	}
	return history.latest.binding, true
}

func (h *DispatchHistory) recordDiscovery(event *Event) {
	fact := event.Tool
	if fact.Name != toolsearch.Name || !fact.Discovery || fact.Outcome != ToolOutcomeSucceeded || fact.Result == nil {
		return
	}
	nested := fact.Parent != nil && fact.Parent.Kind == "code_mode" && event.Scope != nil && event.Scope.Source == "runtime_tool"
	if !IsMainInvocationVisibleEvent(event) && !nested {
		return
	}
	value, ok := fact.Result.Structured()
	if !ok {
		return
	}
	var raw map[string]any
	if json.Unmarshal(value, &raw) != nil {
		return
	}
	for _, entry := range toolsearch.Parse(raw).Tools {
		b := entry.Binding
		if b != nil && entry.Name == b.Name && entry.InputSchema != nil && b.Name != "" && b.Identity != "" && b.Version != "" {
			h.record(fact.Execution, *b)
		}
	}
}
