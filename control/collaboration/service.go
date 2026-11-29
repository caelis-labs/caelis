// Package collaboration owns Session-scoped discovery, explicit shared messages,
// independent instance read positions, Agent mailboxes, and
// authenticated user input to delegated children. Taking or dispatching Agent
// mail removes it; mail has no acknowledgements, retries, or exactly-once
// guarantee. User input has a separate durable admission ledger and cannot be
// consumed through Agent ReceiveMessages.
// Collaborator prompt slices are Control-owned instruction: they name the
// assigned handle, reserved parent address, role, and reporting behavior.
package collaboration

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

// MaxResponseBytes is the shared HTTP response limit. Mailbox batches reserve
// space for the SendMessage and WaitThread response envelopes.
const MaxResponseBytes = 4 << 20
const mailboxBatchBytes = MaxResponseBytes - (64 << 10)
const lifecycleQueryTimeout = 10 * time.Second

// ErrSessionClosed proves the owning Session permanently stopped accepting mail.
// Backends must not use it for unavailable stores or transient discovery errors.
var ErrSessionClosed = errors.New("collaboration Session is closed")

// Identity is supplied by the Host, never by model arguments.
type Identity struct {
	Session string
	Member  string
}

// Thread describes a participant in the owning work Session.
type Thread struct {
	ParticipantID string `json:"-"`
	Generation    string `json:"-"`
	ID            string `json:"id"`
	SessionID     string `json:"-"`
	Revision      uint64 `json:"revision"`
	Handle        string `json:"handle"`
	Name          string `json:"name,omitempty"`
	State         string `json:"state"`
	CanDeliver    bool   `json:"-"`
}

// Message carries trusted sender identity and ordinary collaboration text.
type Message struct {
	ID      string `json:"id"`
	From    string `json:"from"`
	To      string `json:"to"`
	Text    string `json:"message"`
	ReplyTo string `json:"reply_to,omitempty"`
}

// Backend resolves canonical membership and dispatches through the execution
// owner. It must honor context cancellation and must not wait for the
// recipient's work to complete. Deliver admits the complete ordered, nonempty
// batch for one recipient as one prompt or steering operation. It must not
// split the batch into separate Turns or retry an uncertain dispatch.
// List must exclude members whose input authority was permanently revoked.
// Deliver must recheck sender and recipient authority at Runtime admission,
// including admissions already in flight when membership was revoked.
type Backend interface {
	List(context.Context, string) ([]Thread, error)
	Deliver(context.Context, string, []Message) error
}

// Service owns the persistent pending mailbox and process-bound credentials.
type Service struct {
	attachments      model.AttachmentReader
	attachmentWriter model.AttachmentWriter
	readLocks        [64]sync.Mutex
	mailLocks        [64]sync.Mutex
	db               *sql.DB
	backend          Backend
	mu               sync.Mutex
	credentials      map[string]*Grant
	waiters          map[Identity]map[chan struct{}]struct{}
	now              func() time.Time
}

// Open uses the Host-owned Control database. The Host closes the service only
// after its Run loop and active callers have drained.
func Open(path string, backend Backend) (*Service, error) {
	return OpenWithAttachments(path, backend, nil, nil)
}

// OpenWithAttachments publishes queued user images in the recipient Session's
// attachment store before writing their admission receipt.
func OpenWithAttachments(path string, backend Backend, reader model.AttachmentReader, writer model.AttachmentWriter) (*Service, error) {
	if backend == nil {
		return nil, errors.New("collaboration backend is required")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`PRAGMA busy_timeout=5000; CREATE TABLE IF NOT EXISTS collaboration_mailbox (
	 seq INTEGER PRIMARY KEY AUTOINCREMENT, session TEXT NOT NULL, recipient TEXT NOT NULL, body TEXT NOT NULL
	); CREATE INDEX IF NOT EXISTS collaboration_recipient ON collaboration_mailbox(session, recipient, seq);`)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := prepareMessageStore(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := prepareUserInputStore(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Service{db: db, backend: backend, attachments: reader, attachmentWriter: writer, credentials: map[string]*Grant{}, waiters: map[Identity]map[chan struct{}]struct{}{}, now: time.Now}, nil
}

// Close releases the service's database connection.
func (s *Service) Close() error {
	s.mu.Lock()
	for _, grant := range s.credentials {
		grant.revoked = true
	}
	clear(s.credentials)
	s.mu.Unlock()
	return s.db.Close()
}

func (s *Service) members(ctx context.Context, i Identity) ([]Thread, error) {
	if token, ok := ctx.Value(credentialContextKey{}).(string); ok {
		if _, _, err := s.Authenticate(ctx, token); err != nil {
			return nil, err
		}
	}
	threads, err := s.backend.List(ctx, i.Session)
	if err != nil {
		return nil, err
	}
	for _, t := range threads {
		if t.Handle == i.Member {
			return threads, nil
		}
	}
	return nil, errors.New("participant is no longer attached")
}

// List returns only the caller's Session participants.
func (s *Service) List(ctx context.Context, i Identity) ([]Thread, error) { return s.members(ctx, i) }

// Send appends once. Repeating a call intentionally sends another message.
func (s *Service) Send(ctx context.Context, i Identity, to, text, replyTo string) (Message, error) {
	lock := s.mailLock(i.Session)
	lock.Lock()
	defer lock.Unlock()
	threads, err := s.members(ctx, i)
	if err != nil {
		return Message{}, err
	}
	to = strings.TrimPrefix(to, "@")
	instance, err := readerInstance(threads, i.Member)
	if err != nil {
		return Message{}, err
	}
	if len(text) == 0 || len(text) > 65536 {
		return Message{}, errors.New("message must contain 1 to 65536 bytes")
	}
	if replyTo != "" {
		if parsed, err := uuid.Parse(replyTo); err != nil || parsed.String() != replyTo {
			return Message{}, errors.New("reply_to must be a canonical message UUID")
		}
	}
	if to == i.Member {
		if to == session.AgentCommunicationParentHandle {
			return Message{}, fmt.Errorf("the root Session has no parent Agent. %q is your own handle. Use ListThreads to find another participant", to)
		}
		return Message{}, fmt.Errorf("cannot send a message to your own handle %q. Use ListThreads to find another participant", to)
	}
	found := false
	for _, t := range threads {
		if t.Handle == to {
			found = true
			break
		}
	}
	if !found {
		return Message{}, fmt.Errorf("unknown Session participant %q. Use ListThreads to find a current handle", to)
	}
	m := Message{ID: uuid.NewString(), From: i.Member, To: to, Text: text, ReplyTo: replyTo}
	body, err := json.Marshal(m)
	if err != nil {
		return Message{}, err
	}
	if len(body)+2 > mailboxBatchBytes {
		return Message{}, errors.New("encoded message exceeds mailbox response budget")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err = appendSharedMessage(ctx, tx, i, instance, m, string(body)); err != nil {
		return Message{}, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO collaboration_mailbox(session,recipient,body) VALUES(?,?,?)`, i.Session, to, string(body))
	if err != nil {
		return m, err
	}
	if err = tx.Commit(); err != nil {
		return m, err
	}
	// Membership revocation may race the insert. Keep claims excluded until
	// this immutable sender has been rechecked and any late mail removed.
	current, err := s.members(ctx, i)
	if errors.Is(err, ErrSessionClosed) {
		return m, errors.Join(err, s.purgeClosedSession(context.WithoutCancel(ctx), i.Session))
	}
	if err == nil {
		var now string
		now, err = readerInstance(current, i.Member)
		if err == nil && now != instance {
			err = errors.New("participant instance changed before mail admission")
		}
	}
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), lifecycleQueryTimeout)
		defer cancel()
		_, cleanupErr := s.db.ExecContext(cleanup, `DELETE FROM collaboration_mailbox WHERE session=? AND body=?`, i.Session, string(body))
		return m, errors.Join(err, cleanupErr)
	}
	return m, nil
}

// Receive atomically removes a bounded batch from the caller's mailbox.
// A lost response loses those messages; the service deliberately never retries.
func (s *Service) Receive(ctx context.Context, i Identity) ([]Message, error) {
	lock := s.readerLock(i)
	lock.Lock()
	defer lock.Unlock()
	threads, err := s.members(ctx, i)
	if err != nil {
		return nil, err
	}
	instance, err := readerInstance(threads, i.Member)
	if err != nil {
		return nil, err
	}
	return s.take(ctx, i, 32, instance)
}

func (s *Service) take(ctx context.Context, i Identity, limit int, seenInstance ...string) ([]Message, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT seq,body FROM collaboration_mailbox WHERE session=? AND recipient=? ORDER BY seq LIMIT ?`, i.Session, i.Member, limit)
	if err != nil {
		return nil, err
	}
	out := []Message{}
	var last int64
	encodedBytes := 2
	for rows.Next() {
		var body string
		var seq int64
		if err = rows.Scan(&seq, &body); err != nil {
			break
		}
		var m Message
		if err = json.Unmarshal([]byte(body), &m); err != nil {
			break
		}
		encoded, marshalErr := json.Marshal(m)
		if marshalErr != nil {
			err = marshalErr
			break
		}
		nextBytes := encodedBytes + len(encoded)
		if len(out) > 0 {
			nextBytes++
		}
		if nextBytes > mailboxBatchBytes {
			if len(out) == 0 {
				err = errors.New("stored message exceeds mailbox response budget")
			}
			break
		}
		encodedBytes = nextBytes
		last = seq
		out = append(out, m)
	}
	rowErr := rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	if rowErr != nil {
		return nil, rowErr
	}
	if len(out) > 0 {
		if _, err = tx.ExecContext(ctx, `DELETE FROM collaboration_mailbox WHERE session=? AND recipient=? AND seq<=?`, i.Session, i.Member, last); err != nil {
			return nil, err
		}
	}
	if len(seenInstance) > 0 {
		if err = markMessagesSeen(ctx, tx, i.Session, seenInstance[0], out); err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// Run attempts delivery at safe points identified by the backend. Every
// attempted message is removed before dispatch, including failed dispatches.
// At most one asynchronous attempt runs per recipient; unrelated recipients proceed
// independently. Run joins these attempts before returning.
func (s *Service) Run(ctx context.Context, report func(error)) {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	type completion struct {
		target Identity
		err    error
	}
	finished := make(chan completion)
	active := map[Identity]bool{}
	var workers sync.WaitGroup
	workers.Add(2)
	go func() {
		defer workers.Done()
		s.runUserInputs(ctx, report)
	}()
	go func() {
		defer workers.Done()
		s.runClosedSessionCleanup(ctx, report)
	}()
	defer workers.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case result := <-finished:
			delete(active, result.target)
			if result.err != nil && report != nil {
				report(result.err)
			}
		case <-tick.C:
			targets, err := s.pendingRecipients(ctx)
			if err != nil {
				if report != nil {
					report(err)
				}
				continue
			}
			complete := func(target Identity, err error) {
				select {
				case finished <- completion{target, err}:
				case <-ctx.Done():
				}
			}
			launch := func(target Identity) {
				workers.Go(func() { complete(target, s.deliverRecipient(ctx, target)) })
			}
			for _, group := range s.deliveryGroups(targets) {
				pending := make([]Identity, 0, len(group))
				for _, target := range group {
					if !active[target] {
						active[target] = true
						pending = append(pending, target)
					}
				}
				if len(pending) == 0 {
					continue
				}
				if len(pending) == 1 {
					launch(pending[0])
					continue
				}
				// One discovery snapshot per Session/tick only filters candidates.
				// Each attempt still rechecks its own current recipient at claim.
				workers.Go(func() {
					candidates, err := s.deliveryCandidates(ctx, pending)
					for _, target := range pending {
						if err != nil || !candidates[target.Member] {
							complete(target, err)
							continue
						}
						launch(target)
					}
				})
			}
		}
	}
}

func (s *Service) pendingRecipients(ctx context.Context) ([]Identity, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT session,recipient FROM collaboration_mailbox`)
	if err != nil {
		return nil, err
	}
	var targets []Identity
	for rows.Next() {
		var i Identity
		if err = rows.Scan(&i.Session, &i.Member); err != nil {
			break
		}
		targets = append(targets, i)
	}
	rowErr := rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	if rowErr != nil {
		return nil, rowErr
	}
	return targets, nil
}

// claimRecipient holds mailbox and read locks only while consuming local mail.
// Never hold it across remote admission: the recipient may need to finish a
// ReceiveMessages/SendMessage tool before reaching the input boundary.
func (s *Service) claimRecipient(ctx context.Context, i Identity) ([]Message, string, error) {
	mailLock := s.mailLock(i.Session)
	mailLock.Lock()
	defer mailLock.Unlock()
	lock := s.readerLock(i)
	lock.Lock()
	defer lock.Unlock()
	var threads []Thread
	var err error
	if backend, ok := s.backend.(RecipientBackend); ok {
		threads, err = backend.Recipient(ctx, i)
	} else {
		threads, err = s.backend.List(ctx, i.Session)
	}
	if errors.Is(err, ErrSessionClosed) {
		return nil, "", s.purgeClosedSession(ctx, i.Session)
	}
	if err != nil {
		return nil, "", err
	}
	for _, t := range threads {
		if t.Handle != i.Member || !t.CanDeliver {
			continue
		}
		instance, err := readerInstance(threads, i.Member)
		if err != nil {
			return nil, "", err
		}
		// Suppress shared-log duplicates atomically with dispatch ownership.
		// Explicit cursor replay remains available during an uncertain delivery.
		messages, err := s.take(ctx, i, -1, instance)
		return messages, instance, err
	}
	return nil, "", nil
}

func (s *Service) deliverRecipient(ctx context.Context, i Identity) error {
	messages, instance, err := s.claimRecipient(ctx, i)
	if err != nil || len(messages) == 0 {
		return err
	}
	// Admission may wait for a model/tool boundary. Its lifetime belongs to
	// the service, not a short polling deadline. Never retry an ambiguous send.
	if err := s.backend.Deliver(ctx, i.Session, messages); err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), lifecycleQueryTimeout)
		defer cancel()
		return errors.Join(fmt.Errorf("deliver %d messages (removed; remote outcome may be unknown): %w", len(messages), err), s.unmarkDelivery(cleanup, i, instance, messages))
	}
	s.notifyDelivery(i)
	return nil
}

func (s *Service) registerDeliveryWait(i Identity) chan struct{} {
	wake := make(chan struct{})
	s.mu.Lock()
	if s.waiters[i] == nil {
		s.waiters[i] = map[chan struct{}]struct{}{}
	}
	s.waiters[i][wake] = struct{}{}
	s.mu.Unlock()
	return wake
}

func (s *Service) unregisterDeliveryWait(i Identity, wake chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	waiters := s.waiters[i]
	delete(waiters, wake)
	if len(waiters) == 0 {
		delete(s.waiters, i)
	}
}

// notifyDelivery wakes only waits that overlap a successful Runtime admission.
// The admitted input remains owned by Runtime and is consumed at its next safe
// point; it must not be copied back into the mailbox or returned by WaitThread.
func (s *Service) notifyDelivery(i Identity) {
	s.mu.Lock()
	waiters := s.waiters[i]
	delete(s.waiters, i)
	for wake := range waiters {
		close(wake)
	}
	s.mu.Unlock()
}
