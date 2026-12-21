package tuiapp

import (
	"slices"
	"strings"
)

type pendingPromptState uint8

const (
	pendingPromptQueued pendingPromptState = iota
	pendingPromptDispatchScheduled
	pendingPromptDispatched
	pendingPromptAccepted
	pendingPromptUnknown
)

type pendingPrompt struct {
	operationID string
	initial     bool
	turnID      string
	localID     uint64
	execLine    string
	displayLine string
	attachments []Attachment
	state       pendingPromptState
	unconfirmed bool
}

type pendingPromptQueue []pendingPrompt

const (
	pendingPromptMaxEntries = 64
	pendingPromptMaxBytes   = 1 << 20
)

type pendingPromptEnqueueOptions struct {
	turnID         string
	operationID    string
	initial        bool
	localID        uint64
	execLine       string
	displayLine    string
	attachments    []Attachment
	deferUntilIdle bool
}

// enqueue admits new input without evicting existing intents. A deferred
// intent already owns its queue slot, including while its send is scheduled.
func (q *pendingPromptQueue) enqueue(opts pendingPromptEnqueueOptions) bool {
	state := pendingPromptQueued
	if !opts.deferUntilIdle {
		state = pendingPromptDispatchScheduled
	}
	for i, pending := range *q {
		if pending.localID == opts.localID && opts.localID != 0 {
			if !pending.canDispatchAfterIdle() {
				return false
			}
			pending.turnID, pending.initial, pending.state = opts.turnID, opts.initial, state
			(*q)[i] = pending
			return true
		}
	}
	pending := pendingPrompt{
		turnID:      opts.turnID,
		localID:     opts.localID,
		operationID: opts.operationID,
		initial:     opts.initial,
		execLine:    strings.TrimSpace(opts.execLine),
		displayLine: opts.displayLine,
		attachments: opts.attachments,
		state:       state,
	}
	if len(*q) >= pendingPromptMaxEntries || pendingPromptQueueBytes(*q)+pending.bytes() > pendingPromptMaxBytes {
		return false
	}
	pending.attachments = cloneAttachments(pending.attachments)
	*q = append(*q, pending)
	return true
}

func (p pendingPrompt) bytes() int {
	total := len(p.execLine) + len(p.displayLine) + 64
	for _, attachment := range p.attachments {
		total += len(attachment.Name) + 32
	}
	return total
}

func pendingPromptQueueBytes(queue pendingPromptQueue) int {
	total := 0
	for _, pending := range queue {
		total += pending.bytes()
	}
	return total
}

// Only durable input may consume a dispatched intent. Text, attachment
// names, ACK order and the current position in the queue are not identities.
func (q *pendingPromptQueue) matchGatewayEcho(operationID, turnID string) bool {
	if operationID == "" {
		return false
	}
	for i, p := range *q {
		if p.operationID != operationID || p.state < pendingPromptDispatched || (p.turnID != "" && p.turnID != turnID) {
			continue
		}
		*q = slices.Delete(*q, i, i+1)
		return true
	}
	return false
}

func (q *pendingPromptQueue) removeLocalID(localID uint64) (pendingPrompt, bool) {
	if q == nil || localID == 0 {
		return pendingPrompt{}, false
	}
	for i, pending := range *q {
		if pending.localID != localID {
			continue
		}
		*q = append((*q)[:i], (*q)[i+1:]...)
		return pending, true
	}
	return pendingPrompt{}, false
}

func (q pendingPromptQueue) scheduled(localID uint64) *pendingPrompt {
	if localID != 0 {
		for i := range q {
			if q[i].localID == localID && q[i].dispatchScheduled() {
				return &q[i]
			}
		}
	}
	return nil
}

func (q pendingPromptQueue) markDispatched(localID uint64) bool {
	pending := q.scheduled(localID)
	if pending == nil {
		return false
	}
	pending.state = pendingPromptDispatched
	return true
}

func (q pendingPromptQueue) deferScheduled(localID uint64) (pendingPrompt, bool) {
	pending := q.scheduled(localID)
	if pending == nil {
		return pendingPrompt{}, false
	}
	pending.deferUntilIdle()
	return *pending, true
}

func (q pendingPromptQueue) visibleCount() int {
	count := 0
	for _, p := range q {
		if !p.initial && p.state != pendingPromptUnknown {
			count++
		}
	}
	return count
}

func (q *pendingPromptQueue) onTurnEnd(aborted bool) (pendingPrompt, bool) {
	if aborted {
		q.retainAfterAbort()
		return pendingPrompt{}, false
	}
	return q.nextDeferred()
}

func (q pendingPromptQueue) nextDeferred() (pendingPrompt, bool) {
	for _, pending := range q {
		if pending.canDispatchAfterIdle() {
			return pending, true
		}
	}
	return pendingPrompt{}, false
}

func (q *pendingPromptQueue) retainAfterAbort() {
	// Aborting a Turn neither consumes deferred input nor proves that a
	// dispatched write had no effect. An expired dispatch timer cannot send
	// queued input, and a later echo can still reconcile unresolved input.
	*q = slices.DeleteFunc(*q, func(p pendingPrompt) bool { return p.operationID == "" && p.state >= pendingPromptDispatched })
	for i := range *q {
		p := &(*q)[i]
		switch p.state {
		case pendingPromptDispatchScheduled:
			p.deferUntilIdle()
		case pendingPromptDispatched:
			p.state = pendingPromptUnknown
			p.unconfirmed = true
		case pendingPromptAccepted:
			p.unconfirmed = true
		}
	}
}

func (p *pendingPrompt) deferUntilIdle() {
	p.turnID, p.state, p.unconfirmed = "", pendingPromptQueued, false
}

func (p pendingPrompt) canDispatchAfterIdle() bool {
	return p.state == pendingPromptQueued
}

func (p pendingPrompt) dispatchScheduled() bool {
	return p.state == pendingPromptDispatchScheduled
}
