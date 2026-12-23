package tuiapp

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/experimental"
	"github.com/charmbracelet/x/ansi"
)

type experimentalState struct {
	snapshot experimental.Snapshot
	draft    experimental.Values
	selected int
	busy     bool
	loaded   bool
	err      string
	request  *appserver.ExperimentalRequest
}
type experimentalResultMsg struct {
	state         *experimentalState
	snapshot      experimental.Snapshot
	saving        bool
	knownTerminal bool
	err           error
}

func (m *Model) openExperimental() tea.Cmd {
	m.resetComposerAfterOverlayOpen()
	state := &experimentalState{busy: true}
	m.experimental = state
	client, initialize, id, baseCtx := m.cfg.Experimental, m.cfg.ExperimentalInitialize, m.currentSessionID, m.cfg.Context
	return func() tea.Msg {
		msg := experimentalResultMsg{state: state}
		if client == nil || initialize == nil {
			msg.err = errors.New("this Host does not support experimental features")
			return msg
		}
		ctx, cancel := context.WithTimeout(contextOrBackground(baseCtx), 10*time.Second)
		defer cancel()
		info, err := initialize(ctx)
		if err == nil && !slices.Contains(info.Capabilities, appserver.CapabilityExperimental) {
			err = errors.New("this Host does not advertise experimental-features-v1")
		}
		if err == nil {
			msg.snapshot, err = client.ExperimentalFeatures(ctx, id)
		}
		msg.err = err
		return msg
	}
}

func (m *Model) handleExperimentalKey(msg tea.KeyMsg) tea.Cmd {
	state := m.experimental
	switch msg.String() {
	case "esc", "ctrl+c":
		// Closing never cancels or replays a dispatched write. Its original receipt
		// remains with Control; reopening reads the authoritative configuration.
		m.experimental = nil
		return nil
	}
	if state.busy {
		return nil
	}
	switch msg.String() {
	case "up", "left":
		state.selected = max(0, state.selected-1)
	case "down", "right":
		state.selected = min(max(0, len(state.snapshot.Features)-1), state.selected+1)
	case "space", " ":
		if state.loaded && state.request == nil && len(state.snapshot.Features) > 0 {
			id := state.snapshot.Features[state.selected].ID
			state.draft[id] = !state.draft[id]
		}
	case "enter":
		if !state.loaded {
			return m.openExperimental()
		}
		return m.saveExperimental()
	}
	return nil
}

func (m *Model) saveExperimental() tea.Cmd {
	state := m.experimental
	if state.request == nil {
		values := experimental.Values{}
		for id, value := range state.draft {
			if value != state.snapshot.Desired[id] {
				values[id] = value
			}
		}
		if len(values) == 0 {
			m.experimental = nil
			return nil
		}
		revision, err := strconv.ParseUint(state.snapshot.Revision, 10, 64)
		if err != nil {
			state.err = "Invalid Host configuration revision."
			return nil
		}
		state.request = &appserver.ExperimentalRequest{WriteBase: appserver.WriteBase{OperationID: "experimental-" + rand.Text(), ExpectedRevision: &revision}, Values: values}
	}
	state.busy = true
	state.err = ""
	request, client, id, baseCtx := *state.request, m.cfg.Experimental, m.currentSessionID, m.cfg.Context
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(contextOrBackground(baseCtx), 10*time.Second)
		defer cancel()
		result, err := client.SetExperimentalFeatures(ctx, request)
		msg := experimentalResultMsg{state: state, saving: true, err: err, knownTerminal: result.Outcome == appserver.OutcomeCommitted || result.Outcome == appserver.OutcomeRejected || result.Outcome == appserver.OutcomeConflicted}
		if err == nil && result.Outcome != appserver.OutcomeCommitted {
			msg.err = fmt.Errorf("save is %s; check the original operation before retrying", result.Outcome)
		}
		// Read even after a rejected CAS so a deliberate next save uses fresh truth.
		snapshot, readErr := client.ExperimentalFeatures(ctx, id)
		if readErr == nil {
			msg.snapshot = snapshot
		}
		if msg.err != nil {
			return msg
		}
		if readErr != nil {
			msg.err = readErr
			return msg
		}
		for key, want := range request.Values {
			if snapshot.Desired[key] != want {
				msg.err = errors.New("saved values changed before readback; your selections are retained")
				return msg
			}
		}
		return msg
	}
}

func (m *Model) finishExperimental(msg experimentalResultMsg) tea.Cmd {
	if m.experimental != msg.state {
		return nil
	}
	state := m.experimental
	state.busy = false
	// Operation terminality is independent of the current shared configuration.
	// A later writer or failed readback cannot make a committed receipt unknown.
	if msg.knownTerminal {
		state.request = nil
	}
	if msg.snapshot.Revision != "" {
		state.snapshot = msg.snapshot
	}
	if msg.err != nil {
		state.err = msg.err.Error()
		return nil
	}
	if msg.saving {
		m.experimental = nil
		return m.showHint("Experimental features saved. Applies at the next Runtime activation; no App restart needed.", hintOptions{priority: HintPriorityNormal, clearAfter: copyHintDuration})
	}
	state.loaded = true
	state.draft = maps.Clone(msg.snapshot.Desired)
	state.err = ""
	return nil
}

func (m *Model) renderExperimental() string {
	state := m.experimental
	if state == nil {
		return ""
	}
	panel := m.overlayPanel(92)
	width := panel.inner
	muted := m.theme.HelpHintTextStyle()
	lines := []string{m.theme.TitleStyle().Render(truncateTailDisplay("Experimental features", width)), ""}
	var body []string
	appendText := func(text string) { body = append(body, splitStyledPhysicalLines(ansi.Wrap(text, width, ""))...) }
	appendText(muted.Render("Saved host defaults · Applies on next Runtime activation · No restart"))
	selectedStart, selectedEnd := 0, 0
	if state.loaded {
		if state.snapshot.Effective != nil {
			var names []string
			for _, f := range state.snapshot.Features {
				if state.snapshot.Effective[f.ID] {
					names = append(names, f.Name)
				}
			}
			appendText(muted.Render("Current Runtime: " + firstNonEmpty(strings.Join(names, ", "), "all off") + "."))
		}
		body = append(body, "")
		nameWidth, detailWidth := 0, 0
		for _, f := range state.snapshot.Features {
			nameWidth = max(nameWidth, displayColumns(f.Name))
			detailWidth = max(detailWidth, displayColumns(f.Description))
		}
		for i, f := range state.snapshot.Features {
			start := len(body)
			mark := "[ ] "
			if state.draft[f.ID] {
				mark = "[x] "
			}
			label := m.pickerName(f.Name, mark, i == state.selected)
			if nameWidth+10+detailWidth <= width {
				appendText(padLineToDisplayWidth(label, nameWidth+10) + muted.Render(f.Description))
			} else {
				appendText(label)
				for _, line := range strings.Split(ansi.Wrap(f.Description, max(1, width-6), ""), "\n") {
					appendText("      " + muted.Render(line))
				}
			}
			if i == state.selected {
				selectedStart, selectedEnd = start, len(body)
			}
		}
	}
	hint, action := "↑↓ move   Space toggle   Esc discard and close", "Save"
	if width < 58 {
		hint = "↑↓ move  Space toggle  Esc close"
	}
	if !state.loaded {
		hint, action = "Esc close", "Retry"
	} else if state.request != nil && !state.busy {
		hint, action = "Selections retained   Esc close", "Check original save"
	}
	if state.busy {
		action = ""
		if state.loaded {
			hint = "Saving… Esc closes; saving continues."
		} else {
			hint = "Loading Host settings…"
		}
	}
	tail := []string{""}
	if displayColumns(hint)+displayColumns(action)+5 > width {
		if action == "Save" {
			hint = "Space toggle  Esc close"
		}
		for _, part := range strings.Split(ansi.Wrap(hint, width, ""), "\n") {
			tail = append(tail, muted.Render(part))
		}
		hint = ""
	}
	if action != "" || hint != "" {
		footer, _ := m.overlayAction(width, muted.Render(hint), action, !state.busy, false)
		tail = append(tail, footer)
	}
	if state.err != "" {
		errors := splitStyledPhysicalLines(ansi.Wrap(m.theme.ErrorStyle().Render("Save/read error: "+state.err), width, ""))
		tail = append(append([]string{""}, errors[:min(len(errors), max(1, m.height-2*panel.pad-7))]...), tail...)
	}
	if m.height > 0 {
		count := max(1, m.height-2*panel.pad-len(lines)-len(tail))
		start := min(selectedStart, max(0, selectedEnd-count))
		body = body[start:min(len(body), start+count)]
	}
	return m.panelFrame(panel, append(append(lines, body...), tail...))
}
