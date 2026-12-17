package tuiapp

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

func (s *sessionPickerState) choose(scope int) {
	if scope == s.scope && !s.editing && s.query == "" {
		return
	}
	s.scope = scope
	s.query, s.beforeSearch, s.editing = "", "", false
	s.offset = 0
	s.filter("")
}

func (s *sessionPickerState) setHistory(all bool) {
	if s.query != "" || s.scope == pickerPinned || s.all == all {
		return
	}
	s.all = all
	s.offset = 0
	s.filter(s.selectionID())
}

func (s *sessionPickerState) beginSearch() {
	if !s.editing && s.query == "" {
		s.beforeSearch = s.selectionID()
	}
	s.left, s.editing = false, true
}

func (s *sessionPickerState) search(query string) {
	s.query = query
	s.offset = 0
	s.filter("")
}

func (s *sessionPickerState) endSearch() {
	if s.editing || s.query != "" {
		s.query, s.editing = "", false
		s.filter(s.beforeSearch)
		s.beforeSearch = ""
	}
}

func (s *sessionPickerState) move(next int) {
	if s.left {
		s.choose(clampInt(next, 0, len(s.spaces)-1))
	} else {
		s.index = clampInt(next, 0, max(0, len(s.rows)-1))
	}
}

func (m *Model) selectSessionPicker() tea.Cmd {
	state := m.sessionPicker
	switch id := state.selectionID(); {
	case state.left:
		state.left = false
		return nil
	case id == "" && state.err != "":
		return m.loadSessionPicker()
	case id == "":
		return nil
	case id == m.currentSessionID && !m.sessionHistoryFailed && !m.sessionObservationRecovering:
		m.closeSessionPicker()
		return m.scheduleSessionRead()
	default:
		m.closeSessionPicker()
		return m.executeLineCmd(Submission{Text: "/resume " + id})
	}
}

func (m *Model) newPickerSession() tea.Cmd {
	if m.cfg.executeLineCmd == nil && m.cfg.ExecuteLine == nil {
		return nil
	}
	state := m.sessionPicker
	ref := state.launch
	if state.scope >= pickerFirstWorkspace {
		ref = state.spaces[state.scope].ref
	}
	if !state.left && len(state.rows) > 0 {
		ref = state.rows[state.index].workspaceRef()
	}
	m.closeSessionPicker()
	return m.executeLineCmd(Submission{Text: "/new", newSessionWorkspace: ref})
}

func (m *Model) handleSessionPickerKey(msg tea.KeyMsg) tea.Cmd {
	if _, release := msg.(tea.KeyReleaseMsg); release {
		return nil
	}
	s := m.sessionPicker
	s.pressed = pickerTarget{}
	k := msg.String()
	if k == "ctrl+o" || k == "esc" && !s.editing && s.query == "" {
		m.closeSessionPicker()
		return m.scheduleSessionRead()
	}
	if k == "esc" {
		s.endSearch()
		return nil
	}
	if s.editing {
		switch k {
		case "enter", "down", "right":
			if strings.TrimSpace(s.query) == "" {
				s.endSearch()
			} else {
				s.editing = false
			}
		case "left":
			s.endSearch()
			s.left = true
		case "backspace", "ctrl+h":
			parts := splitGraphemeClusters(s.query)
			if len(parts) > 0 {
				s.search(strings.Join(parts[:len(parts)-1], ""))
			}
		case "ctrl+u":
			s.search("")
		case "up", "tab", "shift+tab", "home", "end", "pgup", "pgdown":
		default:
			if text := msg.Key().Text; text != "" {
				s.search(s.query + text)
			}
		}
		return nil
	}
	index, count := s.index, len(s.rows)
	page := max(1, m.height-sessionPickerTop-sessionPickerBottom-2)
	if s.left {
		index, count = s.scope, len(s.spaces)
	}
	switch k {
	case "left":
		s.endSearch()
		s.left = true
	case "right":
		s.left = false
	case "up":
		s.move(index - 1)
	case "down":
		s.move(index + 1)
	case "pgup":
		s.move(index - page)
	case "pgdown":
		s.move(index + page)
	case "home":
		s.move(0)
	case "end":
		s.move(count - 1)
	case "enter":
		return m.selectSessionPicker()
	case "p", "P":
		return m.toggleSessionPin()
	case "n", "N":
		return m.newPickerSession()
	case "/":
		s.beginSearch()
	case "tab", "shift+tab":
		s.setHistory(!s.all)
	case "r":
		s.pinError = ""
		return m.loadSessionPicker()
	}
	return nil
}

// Targets come from the rendered cells. Bind presses to both action and
// identity: a reordered row or a changed pin must not act on release.
type pickerTarget struct {
	action   string
	id       string
	ref      session.WorkspaceRef
	pinOrder uint64
}

type pickerHit struct {
	pickerTarget
	x, y, width, index int
}

type pickerLayout struct {
	leftX, leftWidth, rightX, rightWidth int
	hits                                 []pickerHit
}

func (l *pickerLayout) add(x, y, width, index int, target pickerTarget) {
	if width > 0 {
		l.hits = append(l.hits, pickerHit{target, x, y, width, index})
	}
}

func (l pickerLayout) hit(x, y int) pickerHit {
	for _, h := range l.hits {
		if h.y == y && x >= h.x && x < h.x+h.width {
			return h
		}
	}
	return pickerHit{}
}

func (m *Model) handleSessionPickerMouse(msg tea.MouseMsg) tea.Cmd {
	s, mouse := m.sessionPicker, msg.Mouse()
	layout := s.layout
	hit := layout.hit(mouse.X, mouse.Y)
	row := hit.action == "open" || hit.action == "pin"
	switch msg.(type) {
	case tea.MouseMotionMsg:
		if row && !s.left && !s.editing {
			s.index = hit.index
		}
	case tea.MouseWheelMsg:
		s.pressed = pickerTarget{}
		if mouse.Y < sessionPickerTop || mouse.Y >= m.height-sessionPickerBottom {
			return nil
		}
		delta := 1
		if mouse.Button == tea.MouseWheelUp {
			delta = -1
		} else if mouse.Button != tea.MouseWheelDown {
			return nil
		}
		switch {
		case mouse.X >= layout.leftX && mouse.X < layout.leftX+layout.leftWidth:
			s.endSearch()
			s.left = true
			s.move(s.scope + delta)
		case mouse.X >= layout.rightX && mouse.X < layout.rightX+layout.rightWidth:
			s.left, s.editing = false, false
			s.move(s.index + delta)
		}
	case tea.MouseClickMsg:
		s.pressed = pickerTarget{}
		if mouse.Button == tea.MouseLeft {
			s.pressed = hit.pickerTarget
			if row {
				s.index = hit.index
			}
		}
	case tea.MouseReleaseMsg:
		pressed := s.pressed
		s.pressed = pickerTarget{}
		if pressed != hit.pickerTarget || mouse.Button != tea.MouseLeft && mouse.Button != tea.MouseNone {
			return nil
		}
		if row {
			s.index, s.left, s.editing = hit.index, false, false
		}
		switch hit.action {
		case "open":
			return m.selectSessionPicker()
		case "pin":
			return m.toggleSessionPin()
		case "scope":
			s.choose(hit.index)
			s.left = false
		case "switch":
			s.endSearch()
			s.left = !s.left
		case "search":
			s.beginSearch()
		case "clear":
			s.endSearch()
		case "all", "recent":
			s.setHistory(hit.action == "all")
			s.left = false
		case "new":
			return m.newPickerSession()
		}
	}
	return nil
}
