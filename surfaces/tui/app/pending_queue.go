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

func (q *pendingPromptQueue) enqueue(opts pendingPromptEnqueueOptions) {
	if q == nil {
		return
	}
	state := pendingPromptQueued
	if !opts.deferUntilIdle {
		state = pendingPromptDispatchScheduled
	}
	*q = append(*q, pendingPrompt{
		turnID:      opts.turnID,
		localID:     opts.localID,
		operationID: opts.operationID,
		initial:     opts.initial,
		execLine:    strings.TrimSpace(opts.execLine),
		displayLine: opts.displayLine,
		attachments: cloneAttachments(opts.attachments),
		state:       state,
	})
	q.trimToBudget()
}

func (q *pendingPromptQueue) trimToBudget() {
	if q == nil {
		return
	}
	for len(*q) > pendingPromptMaxEntries || pendingPromptQueueBytes(*q) > pendingPromptMaxBytes {
		index := -1
		for i, pending := range *q {
			if pending.state == pendingPromptQueued {
				index = i
				break
			}
		}
		if index < 0 {
			// A gateway outage must not turn dispatched payloads into an
			// unbounded retention exception. Drop the oldest dispatched identity
			// once the bounded queue is exhausted; late echoes are harmlessly
			// treated as already reconciled.
			for i, pending := range *q {
				if pending.state == pendingPromptDispatched || pending.state == pendingPromptUnknown {
					*q = slices.Delete(*q, i, i+1)
					index = i
					break
				}
			}
			if index < 0 {
				break
			}
			continue
		}
		*q = slices.Delete(*q, index, index+1)
	}
}

func pendingPromptQueueBytes(queue pendingPromptQueue) int {
	total := 0
	for _, pending := range queue {
		total += len([]byte(pending.execLine)) + len([]byte(pending.displayLine)) + 64
		for _, attachment := range pending.attachments {
			total += len([]byte(attachment.Name)) + 32
		}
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

func (q *pendingPromptQueue) markDispatched(localID uint64) bool {
	if q == nil || localID == 0 {
		return false
	}
	for i := range *q {
		pending := &(*q)[i]
		if pending.localID != localID || !pending.dispatchScheduled() {
			continue
		}
		pending.state = pendingPromptDispatched
		return true
	}
	return false
}

func (q *pendingPromptQueue) takeScheduled(localID uint64) (pendingPrompt, bool) {
	if q == nil || localID == 0 {
		return pendingPrompt{}, false
	}
	for i, pending := range *q {
		if pending.localID != localID || !pending.dispatchScheduled() {
			continue
		}
		*q = append((*q)[:i], (*q)[i+1:]...)
		return pending, true
	}
	return pendingPrompt{}, false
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

func (q pendingPromptQueue) nextIndex(match func(pendingPrompt) bool) (int, bool) {
	if match == nil {
		return -1, false
	}
	for i, pending := range q {
		if match(pending) {
			return i, true
		}
	}
	return -1, false
}

func (q *pendingPromptQueue) onTurnEnd(canDispatchDeferred bool, clearOnAbort bool) (pendingPrompt, bool) {
	if q == nil {
		return pendingPrompt{}, false
	}
	var next pendingPrompt
	hasNext := false
	if canDispatchDeferred {
		next, hasNext = q.takeNextDeferred()
	}
	if !hasNext && clearOnAbort {
		q.discardQueuedAfterAbort()
	}
	return next, hasNext
}

func (q *pendingPromptQueue) takeNextDeferred() (pendingPrompt, bool) {
	if q == nil || len(*q) == 0 {
		return pendingPrompt{}, false
	}
	i, ok := q.nextIndex(func(p pendingPrompt) bool {
		return p.canDispatchAfterIdle()
	})
	if !ok {
		return pendingPrompt{}, false
	}
	pending := (*q)[i]
	*q = append((*q)[:i], (*q)[i+1:]...)
	return pending, true
}

func (q *pendingPromptQueue) discardQueuedAfterAbort() {
	if q == nil || len(*q) == 0 {
		return
	}
	// Aborting a Turn does not prove that a dispatched write had no
	// effect. Keep its identity for a late echo or a replacement history.
	*q = slices.DeleteFunc(*q, func(p pendingPrompt) bool { return p.state < pendingPromptDispatched || p.operationID == "" })
	for i := range *q {
		if (*q)[i].state == pendingPromptDispatched {
			(*q)[i].state = pendingPromptUnknown
		}
	}
}

func (p pendingPrompt) canDispatchAfterIdle() bool {
	return p.state == pendingPromptQueued
}

func (p pendingPrompt) dispatchScheduled() bool {
	return p.state == pendingPromptDispatchScheduled
}
