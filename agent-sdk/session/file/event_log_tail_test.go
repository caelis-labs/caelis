package file

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

func TestEventLogTailAcrossBlockBoundaries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	block := eventLogReadBufferSize
	for _, size := range []int{0, 1, block - 1, block, block + 1, 3*block + 17} {
		for _, suffix := range []string{"", "partial", strings.Repeat("z", block+3)} {
			large := strings.Repeat("x", size)
			raw := "first\n\n " + large + "\r\n \t\nlast\n" + suffix
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			var got []string
			err := walkEventLogTail(t.Context(), path, func(raw []byte) (bool, error) {
				got = append(got, string(raw))
				return false, nil
			})
			want := []string{"last", "first"}
			if large != "" {
				want = []string{"last", large, "first"}
			}
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("size %d, partial bytes %d: got %d records, err = %v", size, len(suffix), len(got), err)
			}
		}
	}
	for _, raw := range []string{"", "partial", "\n\n", strings.Repeat("x", block*2)} {
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := walkEventLogTail(t.Context(), path, func([]byte) (bool, error) {
			return false, errors.New("visited an incomplete or blank record")
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEventLogTailStopsAtVisitorCut(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	value := bytes.Repeat([]byte("abc"), eventLogReadBufferSize)
	if err := os.WriteFile(path, []byte("older\n"+string(value)+"\ntorn"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, visitorErr := range []error{nil, errors.New("unreadable event")} {
		visited := 0
		err := walkEventLogTail(t.Context(), path, func(raw []byte) (bool, error) {
			visited++
			if !bytes.Equal(raw, value) {
				t.Fatal("wrong tail")
			}
			return true, visitorErr
		})
		if !errors.Is(err, visitorErr) || visited != 1 {
			t.Fatalf("visitor count %d, err = %v", visited, err)
		}
	}
}

func BenchmarkFileEventCheckpoint(b *testing.B) {
	for _, size := range []int{128, 2 << 20} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			store := newLogicalTestStore(b, Config{RootDir: b.TempDir()})
			active, err := store.StartSession(b.Context(), session.StartSessionRequest{AppName: "test", UserID: "owner"})
			if err != nil {
				b.Fatal(err)
			}
			message := model.NewTextMessage(model.RoleAssistant, strings.Repeat("x", size))
			_, err = store.AppendEvents(b.Context(), session.AppendEventsRequest{SessionRef: active.SessionRef, Events: []*session.Event{
				{Type: session.EventTypeAssistant, Message: &message},
				{Type: session.EventTypeLifecycle, Visibility: session.VisibilityJournal, Lifecycle: &session.EventLifecycle{Status: "prepared"}},
			}})
			if err != nil {
				b.Fatal(err)
			}
			for b.Loop() {
				cut, err := store.EventCheckpoint(b.Context(), active.SessionRef)
				if err != nil || cut.ThroughSeq != 2 || cut.LastClientReplayEvent == nil || cut.LastClientReplayEvent.Seq != 1 {
					b.Fatalf("checkpoint through %d: %v", cut.ThroughSeq, err)
				}
			}
		})
	}
}
