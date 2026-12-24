package taskstream

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/placement"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/control/streamspool"
)

const snapshotTimestampBytes = 8
const snapshotBytes = 512 << 10
const snapshotLifetime = 24 * time.Hour

// Only display text and synthetic turn ordinals cross the persistence boundary.
// Provider metadata, tool payloads, user inputs and raw protocol frames never do.
type displayLine struct {
	Turn int
	Text string
}
type snapshotWrite struct {
	partition *recordingPartition
	activity  string
	payload   []byte
}

type childSnapshots struct {
	worker   context.Context
	cancel   context.CancelFunc
	active   *recordingPartition
	queueMu  sync.Mutex
	queue    []snapshotWrite
	draining bool
	stopped  bool
	done     chan struct{}
	mu       sync.Mutex
	dir      string
	tasks    task.Store
	box      cipher.AEAD
}

// EnableChildSnapshots configures the recorder before the Host accepts work.
// Snapshots are optional and share neither a key nor a format with cursors.
func (r *Recorder) EnableChildSnapshots(dir string, tasks task.Store, secret []byte) error {
	if tasks == nil || len(secret) < 32 {
		return errors.New("invalid display cache configuration")
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("caelis/child-display/v1"))
	block, err := aes.NewCipher(mac.Sum(nil))
	if err != nil {
		return err
	}
	box, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return err
	}
	c := &childSnapshots{dir: dir, tasks: tasks, box: box}
	root, err := c.open()
	if err != nil {
		return err
	}
	defer root.Close()
	c.collect(root, "", 64)
	c.worker, c.cancel = context.WithCancel(context.Background())
	r.snapshots = c
	return nil
}

func (c *childSnapshots) open() (*os.Root, error) {
	if err := os.Mkdir(c.dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	st, err := os.Lstat(c.dir)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return nil, errors.New("child display cache requires a private directory")
	}
	return os.OpenRoot(c.dir)
}
func snapshotPrefix(sessionID, taskID string) string {
	prefix := streamspool.DigestStrings(sessionID).Hex() + "-"
	if taskID != "" {
		prefix += streamspool.DigestStrings(taskID).Hex() + ".view"
	}
	return prefix
}
func snapshotIdentity(e *task.Entry) []byte {
	target := taskHistoryTarget(e)
	child := taskHistoryChildSessionID(e)
	if e.Kind != task.KindSubagent || child == "" || target.Placement.Kind != placement.KindAgent || task.ValidateTarget(target) != nil {
		return nil
	}
	raw, _ := json.Marshal([]any{e.Session, e.TaskID, child, target, descriptorFromEntry(e).ActivityID})
	return raw
}

var snapshotName = regexp.MustCompile(`^[a-f0-9]{64}-[a-f0-9]{64}\.view$`)

func (c *childSnapshots) collect(root *os.Root, prefix string, limit int) {
	files, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	var keep []os.FileInfo
	for _, file := range files {
		name := file.Name()
		if name != "pending" && !snapshotName.MatchString(name) {
			continue
		}
		st, err := file.Info()
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		if name == "pending" || st.ModTime().After(time.Now().Add(time.Minute)) || time.Since(st.ModTime()) > snapshotLifetime || st.Size() > snapshotBytes || (prefix != "" && strings.HasPrefix(name, prefix)) {
			_ = root.Remove(name)
			continue
		}
		keep = append(keep, st)
	}
	sort.Slice(keep, func(i, j int) bool { return keep[i].ModTime().Before(keep[j].ModTime()) })
	for len(keep) > limit {
		_ = root.Remove(keep[0].Name())
		keep = keep[1:]
	}
}
func (c *childSnapshots) forget(sessionID, taskID string) {
	if c == nil {
		return
	}
	// A producer can seal and leave the writer registry before detach.
	invalidate := func(p *recordingPartition) {
		if p != nil && p.sessionID == sessionID && (taskID == "" || p.taskID == taskID) {
			p.discardSnapshot.Store(true)
		}
	}
	c.queueMu.Lock()
	invalidate(c.active)
	for _, job := range c.queue {
		invalidate(job.partition)
	}
	c.queueMu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	root, err := c.open()
	if err != nil {
		return
	}
	defer root.Close()
	c.collect(root, snapshotPrefix(sessionID, taskID), 64)
}

var sensitiveDisplay = regexp.MustCompile(`(?i)password|passwd|secret|token|credential|authorization|bearer|private.key|api.?key|access.?key|cookie|session.?id|密钥|密码|令牌|://|\bsk[-_]|gh[pousr]_|[\x00-\x08\x0b-\x1f\x7f]`)

// Ordinary paths and descriptive Go identifiers can be long. Keep the
// credential checks independent of length, and reject opaque mixed tokens.
var opaqueValue = regexp.MustCompile(`[A-Za-z0-9_+/=-]{20,}`)
var readableName = regexp.MustCompile(`^/?[A-Za-z_-]+(?:/[A-Za-z_-]+)+$|^[a-z]+(?:_[a-z]+){2,}$|^[A-Za-z]*[a-z]{2,}(?:[A-Z][a-z]{2,}){2,}$`)

func sensitiveTurn(text string) bool {
	if sensitiveDisplay.MatchString(text) {
		return true
	}
	for _, value := range opaqueValue.FindAllString(text, -1) {
		if !readableName.MatchString(value) {
			return true
		}
	}
	return false
}

func displayLines(events []*session.Event) []displayLine {
	// Classify the whole Turn before retaining any fragment. A field name and
	// its value may arrive in separate updates, including across tool boundaries.
	type candidate struct {
		line displayLine
		body *strings.Builder
	}
	var candidates []candidate
	turns := map[string]*strings.Builder{}
	turn, last := 0, ""
	for _, e := range events {
		if session.EventTypeOf(e) != session.EventTypeAssistant || e.Tool != nil {
			continue
		}
		if u := session.ProtocolSessionUpdateType(e); u != "" && u != string(session.ProtocolUpdateTypeAgentMessage) {
			continue
		}
		text := session.EventText(e)
		if text == "" {
			continue
		}
		id := ""
		if e.Scope != nil {
			id = e.Scope.TurnID
		}
		if id != last {
			turn++
			last = id
		}
		body := turns[id]
		if body == nil {
			body = &strings.Builder{}
			turns[id] = body
		}
		body.WriteString(text)
		candidates = append(candidates, candidate{displayLine{turn, text}, body})
	}
	unsafe := map[*strings.Builder]bool{}
	for _, body := range turns {
		unsafe[body] = sensitiveTurn(body.String())
	}
	var lines []displayLine
	size := 0
	for _, item := range candidates {
		if unsafe[item.body] {
			continue
		}
		lines = append(lines, item.line)
		size += len(item.line.Text) + 64
		for size > snapshotBytes/2 && len(lines) > 0 {
			size -= len(lines[0].Text) + 64
			lines[0] = displayLine{}
			lines = lines[1:]
		}
	}
	return lines
}

// At most eight queued projections and one in-flight write. A blocked disk
// cannot hold a live writer or the shared compaction lock. A newer checkpoint
// supersedes earlier pending work for that partition.
func (r *Recorder) checkpoint(p *recordingPartition, window *retainedChildOutput) {
	c := r.snapshots
	if c == nil || p.discardSnapshot.Load() {
		return
	}
	lines := displayLines(window.transcript.Events())
	if len(lines) == 0 {
		return
	}
	raw, err := json.Marshal(lines)
	if err != nil || len(raw)+snapshotTimestampBytes+c.box.Overhead() > snapshotBytes {
		return
	}
	job := snapshotWrite{p, window.tail.record.ActivityID, raw}
	c.queueMu.Lock()
	defer c.queueMu.Unlock()
	if c.stopped || p.discardSnapshot.Load() {
		return
	}
	for i, item := range c.queue {
		if item.partition == p {
			c.queue[i] = job
			return
		}
	}
	if len(c.queue) == 8 {
		c.queue[0] = snapshotWrite{}
		c.queue = c.queue[1:]
	}
	c.queue = append(c.queue, job)
	if !c.draining {
		c.draining = true
		c.done = make(chan struct{})
		go c.drain()
	}
}

func (c *childSnapshots) drain() {
	for {
		c.queueMu.Lock()
		c.active = nil
		if len(c.queue) == 0 {
			c.draining = false
			close(c.done)
			c.queueMu.Unlock()
			return
		}
		job := c.queue[0]
		c.active = job.partition
		c.queue[0] = snapshotWrite{}
		c.queue = c.queue[1:]
		c.queueMu.Unlock()
		c.write(job)
	}
}

func (c *childSnapshots) close(ctx context.Context) error {
	if c == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, stop := context.WithTimeout(ctx, taskOutputReleaseTimeout)
	defer stop()
	defer c.cancel()
	c.queueMu.Lock()
	c.stopped = true
	done := c.done
	c.queueMu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (c *childSnapshots) write(job snapshotWrite) {
	p := job.partition
	if p.discardSnapshot.Load() {
		return
	}
	ctx, cancel := context.WithTimeout(c.worker, 2*time.Second)
	defer cancel()
	entry, err := c.tasks.Get(ctx, p.taskID)
	if err != nil || entry == nil || entry.Session.SessionID != p.sessionID || entry.TaskID != p.taskID {
		return
	}
	identity := snapshotIdentity(entry)
	if identity == nil {
		return
	}
	if job.activity != descriptorFromEntry(entry).ActivityID {
		return
	}
	// Bind expiry to the authenticated contents even if the mtime changes.
	plain := binary.BigEndian.AppendUint64(nil, uint64(time.Now().Unix()))
	data := c.box.Seal(nil, nil, append(plain, job.payload...), identity)
	c.mu.Lock()
	defer c.mu.Unlock()
	if p.discardSnapshot.Load() {
		return
	}
	root, err := c.open()
	if err != nil {
		return
	}
	defer root.Close()
	c.collect(root, "", 63)
	f, err := root.OpenFile("pending", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return
	}
	defer func() { _ = root.Remove("pending") }()
	_, err = f.Write(data)
	closeErr := f.Close()
	if err == nil && closeErr == nil && ctx.Err() == nil && !p.discardSnapshot.Load() {
		_ = root.Rename("pending", snapshotPrefix(p.sessionID, p.taskID))
	}
}

func (c *childSnapshots) read(entry *task.Entry) []displayLine {
	if c == nil {
		return nil
	}
	identity := snapshotIdentity(entry)
	if identity == nil {
		return nil
	}
	// Publication uses atomic rename. Readers open one immutable generation
	// without waiting behind another Task's checkpoint or collection.
	root, err := c.open()
	if err != nil {
		return nil
	}
	defer root.Close()
	name := snapshotPrefix(entry.Session.SessionID, entry.TaskID)
	st, err := root.Lstat(name)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > snapshotBytes || st.ModTime().After(time.Now().Add(time.Minute)) || time.Since(st.ModTime()) > snapshotLifetime {
		return nil
	}
	f, err := root.Open(name)
	if err != nil {
		return nil
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(st, opened) || opened.Mode().Perm()&0077 != 0 {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, snapshotBytes+1))
	if err != nil || len(data) > snapshotBytes {
		return nil
	}
	raw, err := c.box.Open(nil, nil, data, identity)
	if err != nil {
		return nil
	}
	if len(raw) < snapshotTimestampBytes {
		return nil
	}
	when := time.Unix(int64(binary.BigEndian.Uint64(raw)), 0)
	if time.Since(when) > snapshotLifetime || when.After(time.Now().Add(time.Minute)) {
		return nil
	}
	var lines []displayLine
	if json.Unmarshal(raw[snapshotTimestampBytes:], &lines) != nil {
		return nil
	}
	return lines
}

func restoreDisplay(ctx context.Context, req task.HistoryRequest, lines []displayLine) error {
	out, ok := req.Reconnect.Spawn.Output.(*boundRecorder)
	if !ok {
		return streamspool.ErrUnavailable
	}
	return out.replaceHistory(ctx, func(_ context.Context, yield func(*session.Event) error) error {
		for _, line := range lines {
			scope := &session.EventScope{TurnID: fmt.Sprintf("display-%d", line.Turn), Participant: session.ParticipantRef{Kind: session.ParticipantKindSubagent, ID: req.Anchor.AgentID, DelegationID: req.Anchor.TaskID, Role: req.Reconnect.Spawn.Role}}
			m := model.NewTextMessage(model.RoleAssistant, line.Text)
			if err := yield(&session.Event{Type: session.EventTypeAssistant, Scope: scope, Message: &m}); err != nil {
				return err
			}
		}
		return nil
	}, true)
}
