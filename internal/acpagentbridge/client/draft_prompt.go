package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"
)

type draftPromptCall struct {
	owner     *draftClient
	sessionID string
	inner     *acpsdk.PreparedRequest[v2.PromptResponse]
	messageID string
	observed  map[string]*PromptResponse
	done      chan struct{}
	result    PromptResponse
	err       error
	finished  bool
}

func draftPromptBlocks(prompt []json.RawMessage) ([]v2.ContentBlock, error) {
	blocks := make([]v2.ContentBlock, 0, len(prompt))
	for _, raw := range prompt {
		var block v2.ContentBlock
		if err := json.Unmarshal(raw, &block); err != nil {
			return nil, err
		}
		if err := block.Validate(); err != nil {
			return nil, err
		}
		blocks = append(blocks, block)
	}
	return blocks, nil
}

func (d *draftClient) preparePrompt(sessionID string, prompt []json.RawMessage) (*PromptCall, error) {
	if err := d.requireSession(); err != nil {
		return nil, err
	}
	blocks, err := draftPromptBlocks(prompt)
	if err != nil {
		return nil, err
	}
	promptCaps := d.capabilities.Prompt
	for _, block := range blocks {
		if (block.Image != nil && (promptCaps == nil || promptCaps.Image == nil)) ||
			(block.Audio != nil && (promptCaps == nil || promptCaps.Audio == nil)) ||
			(block.Resource != nil && (promptCaps == nil || promptCaps.EmbeddedContext == nil)) {
			return nil, errors.New("acp v2: peer did not advertise support for the prompt content")
		}
	}
	request := v2.PromptRequest{SessionId: v2.SessionId(sessionID), Prompt: blocks}
	call, err := d.peer.PreparePrompt(request)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	session, err := d.ensureSessionLocked(sessionID)
	if err != nil {
		call.Abandon()
		return nil, err
	}
	if session.active || !session.stateKnown || session.prompt != nil {
		call.Abandon()
		return nil, errors.New("acp draft: Session already has foreground work")
	}
	prepared := &draftPromptCall{owner: d, sessionID: sessionID, inner: call, done: make(chan struct{}), observed: make(map[string]*PromptResponse)}
	session.prompt = prepared
	return &PromptCall{draft: prepared}, nil
}

func (c *draftPromptCall) finishLocked(result PromptResponse, err error) {
	if c.finished {
		return
	}
	c.result, c.err, c.finished = result, err, true
	close(c.done)
}

func (c *draftPromptCall) observeAuthRequired(observer func() error) error {
	return c.inner.ObserveResponse(func(_ context.Context, response acpsdk.RPCResponse) error {
		if response.Error == nil || response.Error.Code != ErrorCodeAuthRequired || observer == nil {
			return nil
		}
		return observer()
	})
}

func (c *draftPromptCall) wait(ctx context.Context, accept func() error) (PromptResponse, error) {
	accepted, err := c.inner.Wait(ctx)
	if err != nil {
		if !PromptOutcomeUnknown(err) {
			c.owner.mu.Lock()
			if session := c.owner.sessionLocked(c.sessionID); session.prompt == c {
				session.prompt = nil
			}
			c.owner.mu.Unlock()
			return PromptResponse{}, err
		}
		if failure := c.owner.failureCause(); failure != nil {
			err = errors.Join(err, failure)
		}
		return PromptResponse{}, &draftInsertionOutcomeError{err: err}
	}
	if strings.TrimSpace(string(accepted.MessageId)) == "" {
		return PromptResponse{}, &draftInsertionOutcomeError{err: errors.New("accepted prompt has no message identity")}
	}
	c.owner.mu.Lock()
	c.messageID = string(accepted.MessageId)
	if settled := c.observed[c.messageID]; settled != nil {
		c.finishSettledLocked(*settled)
	}
	c.owner.mu.Unlock()

	var admissionErr error
	if accept != nil {
		admissionErr = accept()
	}
	result, err := c.waitForSettlement(ctx)
	return result, errors.Join(err, admissionErr)
}

func (c *draftPromptCall) waitForSettlement(ctx context.Context) (PromptResponse, error) {
	// Prefer an already known settlement when cancellation or connection loss
	// arrives concurrently. A settled Activity is positive completion evidence.
	select {
	case <-c.done:
		return c.settledResult()
	default:
	}
	select {
	case <-c.done:
		return c.settledResult()
	case <-ctx.Done():
		select {
		case <-c.done:
			return c.settledResult()
		default:
		}
		return PromptResponse{Accepted: true}, &draftInsertionOutcomeError{err: ctx.Err()}
	case <-c.owner.client.conn.Done():
		select {
		case <-c.done:
			return c.settledResult()
		default:
		}
		return PromptResponse{Accepted: true}, &draftInsertionOutcomeError{err: errors.Join(fmt.Errorf("connection lost before Activity settlement: %w", acpsdk.ErrConnectionClosed), c.owner.failureCause())}
	}
}

// The standard receipt identifies the echoed message. Completion is the
// Session's next observed transition to idle after that message, and is
// aggregate foreground state even when the Agent processed multiple inputs.
func (c *draftPromptCall) settleObservedMessages(idle v2.IdleStateUpdate) {
	result := PromptResponse{}
	switch {
	case idle.EndTurn != nil:
		result.StopReason = "end_turn"
	case idle.Cancelled != nil:
		result.StopReason = "cancelled"
	case idle.Error != nil:
		result.StopReason = "error"
	case idle.MaxTokens != nil:
		result.StopReason = "max_tokens"
	case idle.MaxTurnRequests != nil:
		result.StopReason = "max_turn_requests"
	case idle.Refusal != nil:
		result.StopReason = "refusal"
	case idle.Other != nil:
		// The extension payload is untrusted. Distinguish it from idle(None).
		result.StopReason = "unknown"
	}
	for id, settled := range c.observed {
		if settled == nil {
			c.observed[id] = &result
		}
	}
	if settled := c.observed[c.messageID]; settled != nil {
		c.finishSettledLocked(*settled)
	}
}

func (c *draftPromptCall) finishSettledLocked(result PromptResponse) {
	var err error
	if result.StopReason == "error" {
		err = &draftActivityError{}
	}
	c.finishLocked(result, err)
}

func (c *draftPromptCall) settledResult() (PromptResponse, error) {
	c.owner.mu.Lock()
	defer c.owner.mu.Unlock()
	if session := c.owner.sessionLocked(c.sessionID); session.prompt == c {
		session.prompt = nil
	}
	c.result.Accepted = true
	var settled *draftActivityError
	if c.err != nil && !errors.As(c.err, &settled) {
		return c.result, &draftInsertionOutcomeError{err: c.err}
	}
	return c.result, c.err
}

// A state_update idle(error) conclusively ends foreground work, while a lost
// connection leaves that outcome unknown to the owner.
type draftActivityError struct{}

func (*draftActivityError) Error() string { return "acp draft: foreground Activity failed" }

// draftInsertionOutcomeError records uncertainty after dispatch or insertion
// acknowledgement. It cannot be mistaken for a proven rejection by input
// owners that classify transport admission independently of Turn completion.
type draftInsertionOutcomeError struct{ err error }

func (e *draftInsertionOutcomeError) Error() string {
	return "acp draft: input insertion outcome is unknown: " + e.err.Error()
}

func (e *draftInsertionOutcomeError) Unwrap() error { return e.err }

func (c *draftPromptCall) abandon() {
	c.inner.Abandon()
	c.owner.mu.Lock()
	session := c.owner.sessionLocked(c.sessionID)
	if session.prompt == c {
		session.prompt = nil
	}
	c.owner.mu.Unlock()
}
