package tuiapp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
)

const (
	pickerAll = iota
	pickerPinned
	pickerFirstWorkspace
)

type pickerWorkspace struct {
	ref   session.WorkspaceRef
	name  string
	count int
}

type sessionPickerState struct {
	launch              session.WorkspaceRef
	catalog             []ResumeCandidate // Complete authorized directory in update order.
	spaces              []pickerWorkspace
	names               map[session.WorkspaceRef]string
	scope, navOffset    int
	left, all, editing  bool
	query, beforeSearch string

	rows                    []ResumeCandidate // Pins, then the matching unpinned rows.
	pinCount, index, offset int
	layout                  pickerLayout
	pressed                 pickerTarget

	loading, loaded  bool
	err, pinError    string
	request, refresh uint64
	cancel           context.CancelFunc
}

type sessionPickerResultMsg struct {
	request, refresh uint64
	rows             []ResumeCandidate
	err              error
}

type sessionPickerRefreshMsg struct{ request, refresh uint64 }
type sessionPinResultMsg struct{ err error }

func (m *Model) openSessionPicker() tea.Cmd {
	if m.sessionPicker != nil || m.sessionSwitchPending {
		return nil
	}
	m.clearInputOverlays()
	m.sessionPickerSeq++
	state := &sessionPickerState{request: m.sessionPickerSeq, launch: m.launchWorkspace}
	state.setDirectory(nil, "")
	if state.launch != (session.WorkspaceRef{}) {
		state.scope = pickerFirstWorkspace
	}
	m.sessionPicker = state
	return m.loadSessionPicker()
}

func (m *Model) closeSessionPicker() {
	if m.sessionPicker != nil && m.sessionPicker.cancel != nil {
		m.sessionPicker.cancel()
	}
	m.sessionPicker = nil
	if m.viewportDirty {
		m.viewportDirty = false
		m.syncViewportContent()
	}
}

func (m *Model) loadSessionPicker() tea.Cmd {
	state := m.sessionPicker
	if state == nil || state.loading || m.cfg.SessionWorkbench == nil && m.cfg.ListSessions == nil {
		return nil
	}
	state.loading = true
	state.refresh++
	ctx, cancel := context.WithCancel(contextOrBackground(m.cfg.Context))
	state.cancel = cancel
	result := sessionPickerResultMsg{request: state.request, refresh: state.refresh}
	workbench, list := m.cfg.SessionWorkbench, m.cfg.ListSessions
	return func() tea.Msg {
		defer cancel()
		if workbench != nil {
			result.rows, result.err = loadPickerDirectory(ctx, workbench)
		} else {
			result.rows, result.err = list(ctx)
			result.rows = slices.Clone(result.rows)
		}
		return result
	}
}

// Traverse the directory off the UI loop. Only a complete traversal replaces
// the mounted snapshot, so a failed page cannot silently shrink search scope.
func loadPickerDirectory(ctx context.Context, list func(context.Context, appserver.SessionWorkbenchRequest) (appserver.SessionWorkbenchPage, error)) ([]ResumeCandidate, error) {
	for attempt := 0; ; attempt++ {
		var rows []ResumeCandidate
		seen := make(map[string]bool)
		req := appserver.SessionWorkbenchRequest{Limit: 100, UpdatedOrder: true}
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			page, err := list(ctx, req)
			if err != nil {
				// Older Hosts can invalidate a cursor on activity changes.
				if attempt == 0 && req.Cursor != "" && errorcode.Is(err, errorcode.Conflict) {
					break
				}
				return nil, err
			}
			for _, row := range page.Sessions {
				rows = append(rows, ResumeCandidate{
					SessionID: row.SessionID, Workspace: row.CWD, WorkspaceKey: row.WorkspaceKey,
					Title: row.Title, UpdatedAt: row.UpdatedAt, Running: row.Active, Unread: row.Unread, Failed: row.Failed, PinOrder: row.PinOrder,
				})
			}
			if page.NextCursor == "" {
				return rows, nil
			}
			if seen[page.NextCursor] {
				return nil, errors.New("repeated Session directory cursor")
			}
			seen[page.NextCursor] = true
			req.Cursor = page.NextCursor
		}
	}
}

func (m *Model) applySessionPickerResult(msg sessionPickerResultMsg) tea.Cmd {
	state := m.sessionPicker
	if state == nil || state.request != msg.request || state.refresh != msg.refresh {
		return nil
	}
	state.loading, state.cancel = false, nil
	if msg.err != nil {
		state.err = msg.err.Error()
		if errorcode.Is(msg.err, errorcode.PermissionDenied) {
			state.setDirectory(nil, "")
		}
	} else {
		state.err = ""
		selected := state.selectionID()
		if !state.loaded && state.query == "" {
			selected = m.currentSessionID
		}
		state.setDirectory(msg.rows, selected)
		state.loaded = true
	}
	refresh := sessionPickerRefreshMsg{request: msg.request, refresh: state.refresh}
	return tea.Tick(3*time.Second, func(time.Time) tea.Msg { return refresh })
}

func (m *Model) toggleSessionPin() tea.Cmd {
	state := m.sessionPicker
	if state.left || len(state.rows) == 0 || m.sessionPinPending {
		return nil
	}
	set := m.cfg.SetSessionPinned
	if set == nil {
		state.pinError = "Pins unavailable on this Host"
		return nil
	}
	m.sessionPinPending = true
	state.pinError = ""
	row := state.rows[state.index]
	ctx := contextOrBackground(m.cfg.Context)
	return func() tea.Msg {
		request, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return sessionPinResultMsg{err: set(request, row.SessionID, row.PinOrder == 0)}
	}
}

func (m *Model) finishSessionPin(msg sessionPinResultMsg) tea.Cmd {
	m.sessionPinPending = false
	state := m.sessionPicker
	message := ""
	if msg.err != nil {
		message = "Pin not confirmed · r Refresh"
		if errorcode.Is(msg.err, errorcode.Unsupported) {
			message = "Pins unavailable on this Host"
		}
	}
	if state == nil {
		if message != "" {
			return m.showHint(message, hintOptions{priority: HintPriorityHigh, clearOnMessage: true})
		}
		return nil
	}
	state.pinError = message
	// A read begun before this write may arrive later. Fence it and read
	// back the authoritative order, even after a lost response. Never replay.
	if state.cancel != nil {
		state.cancel()
		state.loading = false
	}
	return m.loadSessionPicker()
}

func (row ResumeCandidate) workspaceRef() session.WorkspaceRef {
	return session.WorkspaceRef{Key: row.WorkspaceKey, CWD: row.Workspace}
}

func (s *sessionPickerState) setDirectory(rows []ResumeCandidate, selected string) {
	scope := s.scope
	prior := s.launch
	if scope >= pickerFirstWorkspace {
		prior = s.spaces[scope].ref
	}
	// Local sorting also covers peers with priority-first pagination.
	slices.SortStableFunc(rows, func(a, b ResumeCandidate) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	s.catalog = rows[:0]
	s.spaces = []pickerWorkspace{{name: "All workspaces"}, {name: "Pinned"}}
	byRef := make(map[session.WorkspaceRef]int)
	names := make(map[string]int)
	paths := make(map[string]int)
	add := func(ref session.WorkspaceRef) int {
		if i, ok := byRef[ref]; ok {
			return i
		}
		name := sessionPickerLabel(firstNonEmpty(displayPathBase(ref.CWD), ref.Key, "Workspace"))
		names[name]++
		paths[ref.CWD]++
		i := len(s.spaces)
		s.spaces = append(s.spaces, pickerWorkspace{ref: ref, name: name})
		byRef[ref] = i
		return i
	}
	if s.launch != (session.WorkspaceRef{}) {
		add(s.launch)
	}
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		if row.SessionID == "" || seen[row.SessionID] {
			continue
		}
		seen[row.SessionID] = true
		s.catalog = append(s.catalog, row)
		s.spaces[pickerAll].count++
		if row.PinOrder != 0 {
			s.spaces[pickerPinned].count++
		}
		i := add(row.workspaceRef())
		s.spaces[i].count++
	}
	s.names = make(map[session.WorkspaceRef]string, len(byRef))
	for i := pickerFirstWorkspace; i < len(s.spaces); i++ {
		space := &s.spaces[i]
		if names[space.name] > 1 {
			space.name = sessionPickerLabel(firstNonEmpty(space.ref.CWD, space.ref.Key, space.name))
			if paths[space.ref.CWD] > 1 && space.ref.Key != "" {
				space.name += " · " + sessionPickerLabel(space.ref.Key)
			}
		}
		s.names[space.ref] = space.name
	}
	if scope >= pickerFirstWorkspace {
		var ok bool
		scope, ok = byRef[prior]
		if !ok && s.launch != (session.WorkspaceRef{}) {
			scope = byRef[s.launch]
		}
	}
	s.scope = scope
	s.filter(selected)
}

func (s *sessionPickerState) filter(selected string) {
	term := strings.ToLower(sessionPickerLabel(s.query))
	var pins, rest []ResumeCandidate
	for _, row := range s.catalog {
		switch {
		case term != "":
			if !strings.Contains(strings.ToLower(sessionPickerTitle(row)), term) &&
				!strings.Contains(strings.ToLower(sessionPickerLabel(row.Workspace)), term) &&
				!strings.Contains(strings.ToLower(row.SessionID), term) {
				continue
			}
		case s.scope == pickerPinned:
			if row.PinOrder == 0 {
				continue
			}
		case s.scope >= pickerFirstWorkspace:
			if row.workspaceRef() != s.spaces[s.scope].ref {
				continue
			}
		}
		if row.PinOrder != 0 {
			pins = append(pins, row)
		} else if term != "" || s.all || len(rest) < 8 {
			rest = append(rest, row)
		}
	}
	slices.SortStableFunc(pins, func(a, b ResumeCandidate) int { return cmp.Compare(b.PinOrder, a.PinOrder) })
	s.pinCount = len(pins)
	s.rows = append(pins, rest...)
	s.index = 0
	if len(rest) > 0 {
		s.index = s.pinCount
	}
	for i, row := range s.rows {
		if row.SessionID == selected {
			s.index = i
			break
		}
	}
	s.layout.hits = nil
}

func (s *sessionPickerState) selectionID() string {
	if s.index < len(s.rows) {
		return s.rows[s.index].SessionID
	}
	return ""
}

func sessionPickerAge(updatedAt, now time.Time) string {
	if updatedAt.IsZero() {
		return "—"
	}
	age := now.Sub(updatedAt)
	switch {
	case age < time.Minute:
		return "now"
	case age < time.Hour:
		return fmt.Sprintf("%dm", age/time.Minute)
	case age < 24*time.Hour:
		return fmt.Sprintf("%dh", age/time.Hour)
	default:
		return fmt.Sprintf("%dd", age/(24*time.Hour))
	}
}

func sessionPickerTitle(row ResumeCandidate) string {
	return firstNonEmpty(sessionPickerLabel(firstNonEmpty(row.Title, row.Prompt)), "Untitled session")
}

func sessionPickerLabel(text string) string {
	return strings.Join(strings.Fields(tuikit.SanitizeLogText(text)), " ")
}
