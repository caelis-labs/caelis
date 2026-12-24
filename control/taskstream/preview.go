package taskstream

import (
	"strings"
	"time"
	"unicode/utf8"

	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/control/streamspool"
)

// commandPreview is a display projection. It never consumes a Runtime read cursor.
// A trailing newline belongs to the last complete line until more text arrives.
type commandPreview struct {
	lines       [5]string
	line        []byte
	pendingCR   bool
	escape      byte
	escapeBytes int
	frame       Frame
	changed     chan struct{}
	terminal    chan struct{}
	revision    uint64
}

func (p *commandPreview) appendText(text string) {
	for i := 0; i < len(text); i++ {
		c := text[i]
		// Bound unterminated control strings to one line and a finite
		// number of bytes so malformed OSC cannot hide all later output.
		if p.escape != 0 {
			p.escapeBytes++
			if c == '\n' || c == '\r' || p.escapeBytes > 4096 {
				p.escape = 0
			}
		}
		switch p.escape {
		case 1:
			switch c {
			case '[':
				p.escape = 2
			case ']', 'P', '^', '_':
				p.escape = 3
			default:
				p.escape = 0
			}
			continue
		case 2:
			if c >= 0x40 && c <= 0x7e {
				p.escape = 0
			}
			continue
		case 3:
			switch c {
			case 7:
				p.escape = 0
			case 27:
				p.escape = 4
			}
			continue
		case 4:
			if c == '\\' {
				p.escape = 0
			} else {
				p.escape = 3
			}
			continue
		}
		if c == 27 {
			p.escapeBytes = 0
			p.escape = 1
			continue
		}
		if c == '\n' {
			copy(p.lines[:], p.lines[1:])
			p.lines[4] = strings.ToValidUTF8(string(p.line), "�") + "\n"
			p.line = p.line[:0]
			p.pendingCR = false
			continue
		}
		if c == '\r' {
			p.pendingCR = true
			continue
		}
		if c < 32 && c != '\t' {
			continue
		}
		if p.pendingCR {
			p.line = p.line[:0]
			p.pendingCR = false
		}
		if len(p.line) >= 4096 {
			start := 2048
			for start < len(p.line) && !utf8.RuneStart(p.line[start]) {
				start++
			}
			p.line = p.line[:copy(p.line, p.line[start:])]
		}
		p.line = append(p.line, c)
	}
}
func (p *commandPreview) snapshot() Frame {
	f := p.frame
	lines := p.lines[:]
	if len(p.line) > 0 {
		lines = lines[1:]
	}
	line := p.line
	if !f.Closed && len(line) > 0 {
		start := len(line) - 1
		for start > 0 && !utf8.RuneStart(line[start]) {
			start--
		}
		if !utf8.FullRune(line[start:]) {
			line = line[:start]
		}
	}
	f.Text = strings.Join(lines, "") + strings.ToValidUTF8(string(line), "�")
	f.Preview = true
	return f
}

// Called under the partition lock before admitting the exact event.
func (p *commandPreview) observe(id string, e task.OutputEvent) {
	p.appendText(e.Text)
	p.frame = Frame{TerminalID: id, Running: e.Running, State: e.State, UpdatedAt: e.OccurredAt, Closed: e.Closed, ExitCode: e.ExitCode}
	p.revision++
	if e.Closed && p.terminal != nil {
		close(p.terminal)
		p.terminal = nil
	}
	if p.changed != nil {
		close(p.changed)
		p.changed = nil
	}
}

func (r *Recorder) commandPartition(entry *task.Entry) *recordingPartition {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.writers[streamspool.LogicalKey{Namespace: streamspool.NamespaceTask, Digest: streamspool.DigestStrings(entry.Session.SessionID, entry.TaskID)}]
}

// A slow subscriber retains only its current transaction. Its next read takes
// the latest snapshot, including the exit code even if the writer has sealed.
func (s *service) forwardPreview(sub *subscription, entry *task.Entry, p *recordingPartition) {
	var sent uint64
	var next time.Time
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		p.mu.Lock()
		tail := &p.preview
		var wake <-chan struct{}
		revision := tail.revision
		closed := tail.frame.Closed
		ready := revision != sent && (closed || !time.Now().Before(next))
		var frame Frame
		if ready {
			frame = tail.snapshot()
		} else if revision != sent {
			// During coalescing only the terminal can preempt the timer.
			if tail.terminal == nil {
				tail.terminal = make(chan struct{})
			}
			wake = tail.terminal
		} else {
			if tail.changed == nil {
				tail.changed = make(chan struct{})
			}
			wake = tail.changed
		}
		p.mu.Unlock()
		if ready {
			ds, err := replacementDeliveries(entry, []Record{{Sequence: revision, Task: descriptorForFrame(entry, frame), Frame: &frame}})
			if err != nil {
				sub.finish(err)
				return
			}
			for _, d := range ds {
				if !sub.deliver(d) {
					sub.finish(sub.ctx.Err())
					return
				}
			}
			if closed {
				sub.finish(nil)
				return
			}
			sent = revision
			next = time.Now().Add(32 * time.Millisecond)
			continue
		}
		var tick <-chan time.Time
		if sent != revision {
			if timer == nil {
				timer = time.NewTimer(time.Until(next))
			} else {
				timer.Reset(time.Until(next))
			}
			tick = timer.C
		}
		select {
		case <-sub.ctx.Done():
			sub.finish(sub.ctx.Err())
			return
		case <-wake:
		case <-tick:
		case <-p.done:
			p.mu.Lock()
			terminal := p.preview.frame.Closed
			p.mu.Unlock()
			if !terminal {
				s.forwardFallback(sub, entry, streamspool.ErrExpired)
				return
			}
		}
	}
}
