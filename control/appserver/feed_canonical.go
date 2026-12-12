package appserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/control/appserver/projection"
	"github.com/caelis-labs/caelis/control/streamspool"
)

const canonicalFollowInterval = 25 * time.Millisecond

func (s *feedSubscription) replaceAndFollowCanonical() error {
	if s == nil || s.broker == nil || s.broker.reader == nil {
		return streamspool.ErrUnavailable
	}
	if err := s.broker.Prime(s.ctx); err != nil {
		return err
	}
	checkpoint, err := s.broker.eventCheckpoint(s.ctx)
	if err != nil {
		return err
	}
	through := eventstream.DurableFeedPosition{}
	if position := checkpointBoundaryPosition(s.broker.ref, checkpoint.LastClientReplayEvent); position != nil && position.Durable != nil {
		through = *position.Durable
	} else {
		s.broker.acceptMu.Lock()
		through = s.broker.latestDurable
		s.broker.acceptMu.Unlock()
	}
	s.history = feedHistoryWindow{}
	// A committed journal tail can extend beyond the last client projection.
	// Follow from the projection so no concurrent commit is skipped.
	s.syncCursor, err = s.broker.codec.Encode(s.broker.ref.SessionID, eventstream.FeedPosition{Durable: &through})
	if err != nil {
		return err
	}
	if err := s.deliverCanonicalReplacement(through); err != nil {
		return err
	}
	return s.followCanonical()
}

// deliverCanonicalReplacement commits only after the entire bounded source
// range has been consumed. Its pages carry provenance but no resume cursor.
func (s *feedSubscription) deliverCanonicalReplacement(through eventstream.DurableFeedPosition) error {
	raw := fmt.Sprintf("%s:%d:%d:%d:%d:%s", s.broker.ref.SessionID, s.start, through.Seq,
		through.ProjectionIndex, s.history.after, s.lastCursor)
	digest := sha256.Sum256([]byte(raw))
	id := hex.EncodeToString(digest[:])
	if !s.deliver(FeedDelivery{Kind: FeedDeliveryReplaceBegin, Source: FeedSourceReplacement, SnapshotID: id}) {
		return s.ctx.Err()
	}
	pages := newFeedReplacementPageBuilder(id)
	add := func(envelope eventstream.Envelope) error {
		if compareDurablePosition(*envelope.Position.Durable, through) > 0 {
			return nil
		}
		envelope.Cursor = ""
		envelope, _, err := s.materializeAttachment(envelope)
		if err != nil {
			return err
		}
		flushed, ok, err := pages.add(envelope)
		if err != nil {
			return err
		}
		if ok && !s.deliver(flushed) {
			return s.ctx.Err()
		}
		return nil
	}
	for after := s.history.after; after < through.Seq; {
		next, err := s.readCanonicalPage(after, through.Seq, add)
		if err != nil {
			return err
		}
		after = next
	}
	if page, ok := pages.flush(); ok && !s.deliver(page) {
		return s.ctx.Err()
	}
	if !s.deliver(FeedDelivery{Kind: FeedDeliveryReplaceEnd, Source: FeedSourceReplacement, SnapshotID: id, Page: pages.nextPage()}) {
		return s.ctx.Err()
	}
	if !s.deliver(FeedDelivery{Kind: FeedDeliverySync, Source: FeedSourceExact, NextCursor: s.syncCursor, HistoryBefore: s.history.before}) {
		return s.ctx.Err()
	}
	s.lastDurable, s.synced = through, true
	return nil
}

// A bounded read must prove progress before a consumer can commit an index
// or replacement. An unbounded follower may simply have reached the live edge.
func (b *FeedBroker) replayPage(ctx context.Context, after, through uint64) (session.EventPage, error) {
	if b.reader == nil {
		return session.EventPage{}, streamspool.ErrUnavailable
	}
	page, err := b.reader.EventsPage(ctx, session.EventPageRequest{
		SessionRef: b.ref, AfterSeq: after, ThroughSeq: through, Visibility: session.EventPageClientReplay,
	})
	if err == nil && through > after && page.NextSeq <= after {
		return session.EventPage{}, fmt.Errorf("controlclient: canonical Session replay stalled after %d through %d", after, through)
	}
	return page, err
}

// readCanonicalPage projects complete historical messages. Producer-side gap
// filling separately reconciles live fragments in publishCanonicalCatchup.
// A page can consume journal records without producing any client envelopes.
func (s *feedSubscription) readCanonicalPage(after, through uint64, visit func(eventstream.Envelope) error) (uint64, error) {
	page, err := s.broker.replayPage(s.ctx, after, through)
	if err != nil {
		return after, err
	}
	for _, event := range page.Events {
		if event == nil || suppressHistoricalChildStreamMirror(event) {
			continue
		}
		base := projection.EnvelopeBaseFromSessionEvent(s.broker.ref, event, projection.SessionEventTransport{})
		for _, envelope := range projection.ProjectSessionEventEnvelope(base, event) {
			if envelope.Position == nil || envelope.Position.Durable == nil {
				continue
			}
			if err := visit(envelope); err != nil {
				return after, err
			}
		}
	}
	return page.NextSeq, nil
}

func (s *feedSubscription) appendCanonical(envelope eventstream.Envelope) error {
	position := *envelope.Position.Durable
	if compareDurablePosition(position, s.lastDurable) <= 0 {
		return nil
	}
	cursor, err := s.broker.codec.Encode(s.broker.ref.SessionID, *envelope.Position)
	if err != nil {
		return err
	}
	envelope.Cursor = cursor
	envelope, _, err = s.materializeAttachment(envelope)
	if err != nil {
		return err
	}
	if !s.deliver(FeedDelivery{
		Kind: FeedDeliveryAppendPage, Source: FeedSourceExact,
		Events: []eventstream.Envelope{eventstream.CloneEnvelope(envelope)}, NextCursor: cursor,
	}) {
		return s.ctx.Err()
	}
	s.lastDurable = position
	return nil
}

// followCanonical is the availability fallback for a disabled or lost spool.
// It polls the authoritative store without retaining a payload queue. Reread
// the boundary event because a single event can have several projections.
func (s *feedSubscription) followCanonical() error {
	ticker := time.NewTicker(canonicalFollowInterval)
	defer ticker.Stop()
	pageAfter := s.lastDurable.Seq
	if pageAfter > 0 {
		pageAfter--
	}
	var pendingTerminal *eventstream.Envelope
	var pendingThrough eventstream.DurableFeedPosition
	for {
		next, err := s.readCanonicalPage(pageAfter, 0, s.appendCanonical)
		if err != nil {
			return err
		}
		if next > pageAfter {
			pageAfter = next
			continue
		}
		if pendingTerminal != nil {
			if compareDurablePosition(s.lastDurable, pendingThrough) < 0 {
				return errors.New("controlclient: canonical Session feed did not reach the accepted durable watermark before terminal")
			}
			if !s.deliverFallbackTerminal(*pendingTerminal) {
				return s.ctx.Err()
			}
			pendingTerminal = nil
		}
		sealed, complete := s.broker.canonicalSealState(s.lastDurable)
		if complete {
			select {
			case terminal := <-s.terminals:
				if !s.deliverFallbackTerminal(terminal) {
					return s.ctx.Err()
				}
			default:
			}
			return nil
		}
		sealedCh := s.broker.sealedCh
		if sealed {
			sealedCh = nil // The closed channel must not spin while waiting for the final watermark.
		}
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case terminal := <-s.terminals:
			pendingTerminal = &terminal
			pendingThrough = s.canonicalWatermark()
		case <-sealedCh:
		case <-ticker.C:
		}
	}
}

// canonicalWatermark captures the accepted durable cut that a pending terminal
// must follow. Later unrelated publications do not move this terminal's cut.
func (s *feedSubscription) canonicalWatermark() eventstream.DurableFeedPosition {
	if s == nil || s.broker == nil {
		return eventstream.DurableFeedPosition{}
	}
	s.broker.acceptMu.Lock()
	through := s.broker.latestDurable
	s.broker.acceptMu.Unlock()
	return through
}

func (b *FeedBroker) canonicalSealState(after eventstream.DurableFeedPosition) (sealed, complete bool) {
	if b == nil {
		return true, true
	}
	b.acceptMu.Lock()
	sealed = b.sealed || b.closed
	through := b.latestDurable
	b.acceptMu.Unlock()
	return sealed, sealed && compareDurablePosition(after, through) >= 0
}
