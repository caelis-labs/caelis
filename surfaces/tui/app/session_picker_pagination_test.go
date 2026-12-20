package tuiapp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/charmbracelet/x/ansi"
)

func TestSessionWorkbenchCompleteDirectoryAndGlobalSearch(t *testing.T) {
	now := time.Now()
	var directory []appserver.SessionWorkbenchRow
	for i := range 215 {
		directory = append(directory, appserver.SessionWorkbenchRow{
			SessionID: fmt.Sprintf("id-%03d", i), WorkspaceKey: "home", CWD: "/work/message", Title: fmt.Sprintf("消息处理 %03d", i), UpdatedAt: now.Add(-time.Duration(i) * time.Hour),
		})
	}
	directory[0].Active = true
	directory[3].PinOrder = 4
	directory[210].PinOrder = 7
	directory[212].WorkspaceKey, directory[212].CWD = "other", "/work/Other"
	directory[213].WorkspaceKey, directory[213].CWD = "third", "/work/third"
	directory[212].Title = "备份任务"
	directory[214].Unread = true
	// Simulate a priority-first peer and a duplicate on a page boundary.
	directory = append([]appserver.SessionWorkbenchRow{directory[214]}, directory...)
	directory = append(directory, directory[3])
	var cursors []string
	model := NewModel(Config{NoColor: true, NoAnimation: true, Workspace: "/work/message", WorkspaceKey: "home",
		SessionWorkbench: func(_ context.Context, req appserver.SessionWorkbenchRequest) (appserver.SessionWorkbenchPage, error) {
			if req.Limit != 100 || !req.UpdatedOrder {
				t.Fatalf("unexpected page request: %+v", req)
			}
			cursors = append(cursors, req.Cursor)
			switch req.Cursor {
			case "":
				return appserver.SessionWorkbenchPage{Sessions: directory[:100], NextCursor: "a"}, nil
			case "a":
				return appserver.SessionWorkbenchPage{Sessions: directory[100:200], NextCursor: "b"}, nil
			case "b":
				return appserver.SessionWorkbenchPage{Sessions: directory[200:]}, nil
			default:
				t.Fatalf("unexpected cursor %q", req.Cursor)
				return appserver.SessionWorkbenchPage{}, nil
			}
		}})
	model.Update(tea.WindowSizeMsg{Width: 118, Height: 20})
	model.setWorkspaceDisplay("/work/Other")
	openSessionPickerForTest(t, model)
	s := model.sessionPicker
	if !slices.Equal(cursors, []string{"", "a", "b"}) || len(s.catalog) != 215 || len(s.spaces) != 5 || s.scope != 2 ||
		s.spaces[2].name != "message" || s.spaces[3].name != "Other" || s.spaces[4].name != "third" || s.spaces[2].count != 213 {
		t.Fatalf("incomplete directory or wrong launch scope: %v %+v", cursors, s.spaces)
	}
	var ids []string
	for _, row := range s.rows {
		ids = append(ids, row.SessionID)
	}
	if !slices.Equal(ids, []string{"id-210", "id-003", "id-000", "id-001", "id-002", "id-004", "id-005", "id-006", "id-007", "id-008"}) || s.selectionID() != "id-000" {
		t.Fatalf("expected stable pins plus eight distinct recent Sessions, got %v", ids)
	}
	frame := model.View().Content
	t.Logf("recent 118×20\n%s", ansi.Strip(frame))
	if !strings.Contains(ansi.Strip(frame), "Active") || strings.Contains(ansi.Strip(frame), "Details") {
		t.Fatal("wrong Session row layout")
	}
	model.Update(keyPress("tab"))
	model.Update(keyPress("end"))
	if len(s.rows) != 213 || s.selectionID() != "id-214" || !s.rows[s.index].Unread {
		t.Fatal("old unread Session did not stay last in history")
	}
	for _, query := range []string{"备份", "/WORK/ot", "ID-212"} {
		model.Update(keyPress("/"))
		model.Update(tea.PasteMsg{Content: query})
		if !s.editing || len(s.rows) != 1 || s.selectionID() != "id-212" || model.textarea.Value() != "" {
			t.Fatalf("query %q: %+v", query, s.rows)
		}
		model.Update(keyPress("down"))
		if s.editing || s.left || s.selectionID() != "id-212" {
			t.Fatal("Down did not focus the search result")
		}
		model.Update(keyPress("esc"))
		if model.sessionPicker == nil || !s.all || s.query != "" || s.scope != 2 || s.selectionID() != "id-214" {
			t.Fatal("Escape did not restore history selection")
		}
	}
	model.Update(keyPress("tab"))
	model.Update(keyPress("left"))
	model.Update(keyPress("home"))
	model.Update(keyPress("right"))
	global := model.View().Content
	t.Logf("global 118×20\n%s", ansi.Strip(global))
	if s.scope != pickerAll || s.left || !strings.Contains(ansi.Strip(global), "All 215") || !strings.Contains(ansi.Strip(global), "message") {
		t.Fatal("missing global source or count")
	}
	frames := renderFullscreenFramesForTest(t, 118, 20, frame, global)
	assertPhysicalFullscreenFrame(t, 118, 20, global, frames)
}

func TestSessionWorkbenchStaleTraversalAndFailedRefresh(t *testing.T) {
	type page struct {
		cursor, next string
		ids          []string
		err          error
	}
	steps := []page{
		{"", "stale", []string{"discard"}, nil},
		{"stale", "", nil, errorcode.New(errorcode.Conflict, "membership changed")},
		{"", "second", []string{"a", "b"}, nil},
		{"second", "", []string{"c"}, nil},
		{"", "retry", []string{"c"}, nil},
		{"retry", "", nil, errors.New("temporary failure")},
		{"", "last", []string{"c", "d"}, nil},
		{"last", "", []string{"b"}, nil},
		{"", "cycle", nil, nil},
		{"cycle", "cycle", nil, nil},
		{"", "", nil, errorcode.New(errorcode.PermissionDenied, "scope changed")},
	}
	model := NewModel(Config{NoAnimation: true, NoColor: true, SessionWorkbench: func(ctx context.Context, req appserver.SessionWorkbenchRequest) (appserver.SessionWorkbenchPage, error) {
		if len(steps) == 0 || steps[0].cursor != req.Cursor {
			t.Fatalf("unexpected request %q, steps: %+v", req.Cursor, steps)
		}
		step := steps[0]
		steps = steps[1:]
		result := appserver.SessionWorkbenchPage{NextCursor: step.next}
		for _, id := range step.ids {
			result.Sessions = append(result.Sessions, appserver.SessionWorkbenchRow{SessionID: id, Title: "Session " + id})
		}
		return result, step.err
	}})
	model.Update(tea.WindowSizeMsg{Width: 100, Height: 16})
	openSessionPickerForTest(t, model)
	s := model.sessionPicker
	if len(s.rows) != 3 || s.selectionID() != "a" {
		t.Fatalf("stale rows retained: %+v", s.rows)
	}
	_, refresh := model.Update(sessionPickerRefreshMsg{request: s.request, refresh: s.refresh})
	if _, cmd := model.Update(keyPress("r")); cmd != nil {
		t.Fatal("overlapping directory reads")
	}
	model.Update(keyPress("down"))
	model.Update(refresh())
	if s.selectionID() != "b" || len(s.rows) != 3 || !strings.Contains(ansi.Strip(model.View().Content), "Refresh failed") {
		t.Fatal("partial refresh replaced mounted rows or hid the failure")
	}
	for _, want := range []string{"b", "b", ""} {
		_, retry := model.Update(keyPress("r"))
		model.Update(retry())
		if s.selectionID() != want {
			t.Fatalf("selected %q, want %q", s.selectionID(), want)
		}
		if len(steps) == 3 && (s.err != "" || s.index != 2 || len(s.rows) != 3 || s.rows[0].SessionID != "c") {
			t.Fatalf("selection or removed rows were stale: %+v", s.rows)
		}
	}
	if len(steps) != 0 || len(s.catalog) != 0 || len(s.rows) != 0 {
		t.Fatal("revoked access retained visible rows")
	}
}
