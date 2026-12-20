package tuiapp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/internal/controlprompt/appserveradapter"
	"github.com/caelis-labs/caelis/internal/gatewayapptest/localclient"
	"github.com/caelis-labs/caelis/internal/testenv"
	"github.com/caelis-labs/caelis/internal/workspaceidentity"
)

func pickerClick(t *testing.T, m *Model, x, y int) tea.Cmd {
	t.Helper()
	point := tea.Mouse{X: x, Y: y, Button: tea.MouseLeft}
	if _, cmd := m.Update(tea.MouseClickMsg(point)); cmd != nil {
		t.Fatal("click acted before release")
	}
	m.View()
	point.Button = tea.MouseNone
	_, cmd := m.Update(tea.MouseReleaseMsg(point))
	return cmd
}

func completePickerPin(t *testing.T, m *Model, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("pin did not dispatch")
	}
	_, read := m.Update(cmd())
	if read == nil {
		t.Fatal("missing pin readback")
	}
	m.Update(read())
}

func TestProductSessionPickerPinsThroughControl(t *testing.T) {
	ctx := t.Context()
	provider := testenv.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("picker invoked provider")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	// The CLI passes a physical path. On macOS the temporary root can be
	// reached via /var while Control records /private/var.
	workspace, err := workspaceidentity.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	clients, stop, err := localclient.New(ctx, t.TempDir(), workspace, provider.URL, provider.Client())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := stop(); err != nil {
			t.Error(err)
		}
	})
	created, err := clients.Sessions.CreateSession(ctx, appserver.CreateSessionRequest{
		WriteBase: appserver.WriteBase{OperationID: "picker-pin"}, Title: "处理中文会话", WorkspaceKey: "workspace", CWD: workspace,
	})
	if err != nil {
		t.Fatal(err)
	}
	adapter, err := appserveradapter.NewAppServerAdapter(appserveradapter.AppServerAdapterConfig{
		Surface: "cli-tui", WorkspaceKey: "workspace", WorkspaceDir: workspace,
		Sessions: clients.Sessions, Participants: clients.Participants, Status: clients.Status,
		Configuration: clients.Configuration, Agents: clients.Agents, Completion: clients.Completion, Plugins: clients.Plugins,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	m := NewModel(ConfigFromControlService(adapter, nil, Config{Context: ctx, WorkspaceKey: "workspace", Workspace: workspace, NoColor: true, NoAnimation: true}))
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 16})
	openSessionPickerForTest(t, m)
	s := m.sessionPicker
	if s.selectionID() != created.SessionID || s.scope != pickerFirstWorkspace {
		t.Fatalf("launch scope: %+v", s.spaces)
	}
	_, pin := m.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
	completePickerPin(t, m, pin)
	if s.pinCount != 1 || s.spaces[pickerPinned].count != 1 || len(s.rows) != 1 || s.pinError != "" {
		t.Fatalf("pin: %s\n%s", s.pinError, ansi.Strip(m.View().Content))
	}
	m.Update(keyPress("esc"))
	openSessionPickerForTest(t, m)
	s = m.sessionPicker
	m.View()
	pickerClick(t, m, 3, sessionPickerTop+1)
	frame := ansi.Strip(m.View().Content)
	if s.scope != pickerPinned || s.selectionID() != created.SessionID || !strings.Contains(frame, "★   处理中文会话") {
		t.Fatalf("pinned scope:\n%s", frame)
	}
	y := sessionPickerScreenRow(s, 0)
	completePickerPin(t, m, pickerClick(t, m, s.layout.rightX+1, y))
	if s.pinCount != 0 || len(s.rows) != 0 || s.spaces[pickerPinned].count != 0 || !strings.Contains(ansi.Strip(m.View().Content), "No pinned sessions") {
		t.Fatal("clicking the star did not unpin in every scope")
	}
}

func TestSessionPickerNarrowKeyboardAndWorkspaceScroll(t *testing.T) {
	var rows []ResumeCandidate
	for i := range 22 {
		rows = append(rows, ResumeCandidate{SessionID: fmt.Sprintf("id-%02d", i), WorkspaceKey: fmt.Sprint(i), Workspace: fmt.Sprintf("/目录/项目-%02d", i), Title: strings.Repeat("👩‍💻中文", 9)})
	}
	var submitted Submission
	m := newSessionPickerTestModel(t, 36, 9, rows, func(sub Submission) TaskResultMsg { submitted = sub; return TaskResultMsg{} })
	openSessionPickerForTest(t, m)
	s := m.sessionPicker
	frames := []string{m.View().Content}
	for _, key := range []rune{tea.KeyLeft, tea.KeyEnd, tea.KeyUp} {
		m.Update(tea.KeyPressMsg{Code: key})
		frames = append(frames, m.View().Content)
	}
	if !s.left || s.layout.rightWidth != 0 || !strings.Contains(ansi.Strip(frames[3]), "项目-20") || s.scope != 22 {
		t.Fatalf("workspace scroll:\n%s", ansi.Strip(frames[3]))
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	frames = append(frames, m.View().Content)
	if s.left || s.layout.leftWidth != 0 || s.selectionID() != "id-20" || !strings.Contains(ansi.Strip(strings.SplitN(frames[4], "\n", 2)[0]), "项目-20") {
		t.Fatal("Enter on a workspace did not focus its Sessions")
	}
	m.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	m.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
	m.Update(tea.KeyPressMsg{Code: 'n', Text: "n"})
	m.Update(tea.PasteMsg{Content: "👩‍💻"})
	m.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	if s.query != "pn" || submitted.Text != "" || s.pinError != "" {
		t.Fatal("search shortcuts or grapheme editing escaped focus")
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	frames = append(frames, m.View().Content)
	updates := renderFullscreenFramesForTest(t, 36, 9, frames...)
	assertPhysicalFullscreenFrame(t, 36, 9, frames[len(frames)-1], updates)
	m.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'n', Text: "n"})
	if cmd == nil || m.sessionPicker != nil {
		t.Fatal("n did not dispatch from the left pane")
	}
	_ = cmd()
	if submitted.Text != "/new" || submitted.newSessionWorkspace != (session.WorkspaceRef{Key: "20", CWD: "/目录/项目-20"}) {
		t.Fatalf("new workspace: %+v", submitted)
	}
}

func TestSessionPickerMouseFocusTabsAndSearch(t *testing.T) {
	rows := []ResumeCandidate{{SessionID: "a", Title: "甲", Workspace: "/a"}, {SessionID: "b", Title: "乙", Workspace: "/b"}, {SessionID: "c", Title: "丙", Workspace: "/b"}}
	var submitted Submission
	m := newSessionPickerTestModel(t, 90, 14, rows, func(sub Submission) TaskResultMsg { submitted = sub; return TaskResultMsg{} })
	openSessionPickerForTest(t, m)
	s := m.sessionPicker
	m.View()
	m.Update(tea.MouseWheelMsg{X: 3, Y: 3, Button: tea.MouseWheelDown})
	if !s.left || s.scope != pickerPinned || len(s.rows) != 0 {
		t.Fatal("wheel did not navigate left pane")
	}
	m.View()
	pickerClick(t, m, 3, sessionPickerTop+4)
	m.View()
	if s.left || s.selectionID() != "b" {
		t.Fatal("workspace click did not focus matching Sessions")
	}
	pickerClick(t, m, s.layout.rightX+11, sessionPickerTop)
	m.View()
	if !s.all {
		t.Fatal("history tab did not activate")
	}
	m.Update(tea.MouseWheelMsg{X: s.layout.rightX + 3, Y: 5, Button: tea.MouseWheelDown})
	if s.selectionID() != "c" {
		t.Fatal("wheel did not move within history")
	}
	pickerClick(t, m, 75, 0)
	m.Update(tea.KeyPressMsg{Code: '甲', Text: "甲"})
	if !s.editing || s.selectionID() != "a" {
		t.Fatal("header search did not cross workspaces")
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if s.editing || m.sessionPicker == nil || s.selectionID() != "a" {
		t.Fatal("first Enter must move focus to results")
	}
	_, open := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if open == nil {
		t.Fatal("result not opened")
	}
	_ = open()
	if submitted.Text != "/resume a" {
		t.Fatalf("wrong result: %+v", submitted)
	}
}

func TestSessionPickerPinReadbackFencesRefreshAndHeldPress(t *testing.T) {
	rows := []ResumeCandidate{{SessionID: "a", Title: "A"}, {SessionID: "b", Title: "B"}}
	m := newSessionPickerTestModel(t, 84, 14, rows, nil)
	saves := 0
	m.cfg.SetSessionPinned = func(_ context.Context, id string, pin bool) error {
		saves++
		if id != "a" || !pin {
			t.Fatalf("pin %q %v", id, pin)
		}
		rows[0].PinOrder = 3
		return errors.New("lost response")
	}
	openSessionPickerForTest(t, m)
	s := m.sessionPicker
	_, load := m.Update(keyPress("r"))
	stale := load()
	_, set := m.Update(keyPress("p"))
	m.Update(keyPress("down"))
	completePickerPin(t, m, set)
	m.Update(stale)
	if s.selectionID() != "b" || s.pinCount != 1 || s.pinError == "" || saves != 1 {
		t.Fatal("late read or unknown outcome lost selection, pin or warning")
	}
	m.View()
	point := tea.Mouse{X: s.layout.rightX + 1, Y: sessionPickerScreenRow(s, 1), Button: tea.MouseLeft}
	m.Update(tea.MouseClickMsg(point))
	rows[0].PinOrder = 0
	rows[1].UpdatedAt = time.Now()
	_, refresh := m.Update(sessionPickerRefreshMsg{request: s.request, refresh: s.refresh})
	m.Update(refresh())
	m.View()
	point.Button = tea.MouseNone
	if _, cmd := m.Update(tea.MouseReleaseMsg(point)); cmd != nil || saves != 1 || m.sessionPicker == nil {
		t.Fatal("release acted on a different target")
	}
}

func TestSessionPickerEmptyLaunchAndWorkspaceRefresh(t *testing.T) {
	launch := session.WorkspaceRef{Key: "shared", CWD: "/launch/repo"}
	rows := []ResumeCandidate{
		{SessionID: "other", WorkspaceKey: "shared", Workspace: "/other/repo", Title: "other", PinOrder: 12},
		{SessionID: "first", WorkspaceKey: "a", Workspace: "/a", Title: "first", PinOrder: 14},
		{SessionID: "last", WorkspaceKey: "b", Workspace: "/b", Title: "last"},
	}
	var submitted Submission
	m := newSessionPickerTestModel(t, 36, 12, rows, func(sub Submission) TaskResultMsg { submitted = sub; return TaskResultMsg{} })
	m.launchWorkspace = launch
	openSessionPickerForTest(t, m)
	s := m.sessionPicker
	if s.scope != pickerFirstWorkspace || len(s.rows) != 0 || s.spaces[s.scope].ref != launch || s.spaces[s.scope].name == s.spaces[s.scope+1].name {
		t.Fatalf("launch scope mixed two paths sharing a key: %+v", s.spaces)
	}
	m.View()
	pickerClick(t, m, 2, 0)
	if !s.left {
		t.Fatal("narrow header did not switch to workspaces")
	}
	m.Update(keyPress("down"))
	rows[2].UpdatedAt = time.Now()
	_, reload := m.Update(keyPress("r"))
	m.Update(reload())
	if !s.left || s.scope != pickerFirstWorkspace+2 || s.selectionID() != "other" || s.spaces[pickerFirstWorkspace+1].ref.Key != "b" {
		t.Fatalf("refresh moved workspace focus: %+v", s.spaces)
	}
	m.Update(keyPress("home"))
	m.Update(keyPress("down"))
	if s.pinCount != 2 || s.rows[0].SessionID != "first" || s.rows[1].SessionID != "other" {
		t.Fatal("unexpected global pin order")
	}
	rows[0].UpdatedAt = time.Now().Add(time.Hour)
	_, reload = m.Update(keyPress("r"))
	m.Update(reload())
	if s.rows[0].SessionID != "first" || s.rows[1].SessionID != "other" {
		t.Fatal("activity reordered global pins")
	}
	m.Update(keyPress("down"))
	m.Update(keyPress("right"))
	m.View()
	cmd := pickerClick(t, m, 32, 0)
	if cmd == nil {
		t.Fatal("missing narrow New target")
	}
	_ = cmd()
	if submitted.Text != "/new" || submitted.newSessionWorkspace != launch {
		t.Fatalf("wrong empty launch target: %+v", submitted)
	}
}
