package tuiapp

import (
	"context"
	"maps"
	"os"
	"strings"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/list"
	"charm.land/bubbles/v2/progress"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/control/appserver/taskstream"
	"github.com/caelis-labs/caelis/control/uipreferences"
	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
)

// viewportMouseWheelLines is an intentional global transcript policy: one
// Bubble Tea wheel message moves one logical row, including selection wheels.
const viewportMouseWheelLines = 1

func requestBackgroundColorCmd() tea.Cmd {
	return tea.RequestBackgroundColor
}

func NewModel(cfg Config) *Model {
	return newModelWithTheme(cfg, tuikit.ResolveThemeFromOptions(cfg.NoColor, cfg.ColorProfile))
}

// History builders reuse the active theme: terminal discovery must not run
// inside Update or compete with Bubble Tea's terminal input reader.
func newModelWithTheme(cfg Config, theme tuikit.Theme) *Model {
	cfg.CommandDetails = maps.Clone(cfg.CommandDetails)
	themeEnv := strings.TrimSpace(os.Getenv("CAELIS_THEME"))
	themeName, ok := tuikit.NormalizeThemeName(themeEnv)
	if !ok {
		themeName = "auto"
	}

	delegate := list.NewDefaultDelegate()
	configurePaletteDelegateStyles(&delegate, theme)
	palette := list.New(nil, delegate, 20, 10)
	palette.SetShowHelp(false)
	palette.SetShowStatusBar(false)
	palette.SetFilteringEnabled(true)
	palette.Styles.Title = theme.TitleStyle()
	palette.Styles.PaginationStyle = theme.HelpHintTextStyle()
	palette.Styles.HelpStyle = theme.HelpHintTextStyle()

	ta := newPromptTextarea(theme)

	sp := spinner.New()
	sp.Spinner = spinner.Spinner{
		Frames: runningSpinnerFrames,
		// Faster updates can starve terminal title debouncing (75ms in Ghostty on macOS).
		FPS: 120 * time.Millisecond,
	}
	sp.Style = theme.SpinnerStyle()

	vp := viewport.New(viewport.WithWidth(80), viewport.WithHeight(20))
	vp.MouseWheelEnabled = true
	vp.MouseWheelDelta = viewportMouseWheelLines
	vp.SetHorizontalStep(0)
	vp.KeyMap.Up.SetEnabled(false)
	vp.KeyMap.Down.SetEnabled(false)
	vp.KeyMap.HalfPageUp = key.NewBinding(key.WithKeys("shift+pgup"))
	vp.KeyMap.HalfPageDown = key.NewBinding(key.WithKeys("shift+pgdown"))
	vp.KeyMap.Left.SetEnabled(false)
	vp.KeyMap.Right.SetEnabled(false)
	vp.KeyMap.PageDown = key.NewBinding(key.WithKeys("pgdown"))
	vp.KeyMap.PageUp = key.NewBinding(key.WithKeys("pgup"))

	m := &Model{
		uiPreferences: uiPreferencesState{
			value:        (uipreferences.Preferences{}).WithDefaults(),
			themeFromEnv: themeEnv != "",
		},
		cfg:          cfg,
		theme:        theme,
		themeName:    themeName,
		terminalDark: theme.IsDark,
		noColor:      cfg.NoColor,
		noAnimation:  cfg.NoAnimation,
		colorProfile: theme.Profile,
		keys:         defaultKeyMap(isWSL()),
		spinner:      sp,
		viewport:     vp,
		doc:          NewDocument(),
		Composer: Composer{
			textarea:     ta,
			historyIndex: -1,
		},
		OverlayState: OverlayState{
			launchWorkspace: session.WorkspaceRef{Key: cfg.WorkspaceKey, CWD: cfg.Workspace},
			palette:         palette,
		},
		selectionStart:           textSelectionPoint{line: -1, col: -1},
		selectionEnd:             textSelectionPoint{line: -1, col: -1},
		inputSelectionStart:      textSelectionPoint{line: -1, col: -1},
		inputSelectionEnd:        textSelectionPoint{line: -1, col: -1},
		fixedSelectionArea:       fixedSelectionNone,
		fixedSelectionStart:      textSelectionPoint{line: -1, col: -1},
		fixedSelectionEnd:        textSelectionPoint{line: -1, col: -1},
		inputLatencyWindow:       make([]time.Duration, 0, 128),
		diag:                     newDiagnostics(),
		focused:                  true,
		welcomeCardPending:       cfg.ShowWelcomeCard,
		taskStreamWanted:         map[string]bool{},
		taskStreamTokens:         map[string]uint64{},
		taskStreamCancels:        map[string]context.CancelFunc{},
		taskStreamSubscriptions:  map[string]taskstream.Subscription{},
		taskStreamCursors:        map[string]string{},
		taskStreamHandlesByID:    map[string]string{},
		taskStreamIDsByCallID:    map[string]string{},
		taskStreamCallIDsByID:    map[string]string{},
		taskStreamResolveTokens:  map[string]uint64{},
		taskStreamResolveRetries: map[string]int{},
		taskStreamRetries:        map[string]int{},
		subagentOutputViews:      map[string]*subagentOutputView{},
		subagentRosterTasks:      map[string]taskstream.TaskDescriptor{},
		runningHintTracker:       newRunningHintTracker(),
	}
	m.help = help.New()
	m.applyTheme(theme)
	if cfg.ToggleMode == nil {
		m.keys.Mode.SetEnabled(false)
	}
	if workspace := strings.TrimSpace(m.cfg.Workspace); workspace != "" {
		m.setWorkspaceDisplay(workspace)
	}
	if cfg.FullAccessMode {
		m.statusView.FullAccess = true
	}
	if cfg.InitialPrompt != nil && cfg.InitialPrompt.Response != nil {
		m.activePrompt = newPromptState(*cfg.InitialPrompt)
	}

	m.normalizeStatusViewWorkspace()
	m.setCommands(cfg.Commands)
	m.syncTextareaChrome()
	return m
}

func configurePaletteDelegateStyles(delegate *list.DefaultDelegate, theme tuikit.Theme) {
	if delegate == nil {
		return
	}
	delegate.Styles.NormalTitle = theme.TextStyle().Padding(0, 0, 0, 2)
	delegate.Styles.NormalDesc = theme.HelpHintTextStyle().Padding(0, 0, 0, 2)
	selected := theme.SelectionStyle().
		Border(lipgloss.NormalBorder(), false, false, false, true).
		BorderForeground(theme.PanelBorder).
		Padding(0, 0, 0, 1)
	delegate.Styles.SelectedTitle = selected.Bold(true)
	delegate.Styles.SelectedDesc = selected
	delegate.Styles.DimmedTitle = theme.HelpHintTextStyle().Padding(0, 0, 0, 2)
	delegate.Styles.DimmedDesc = theme.MutedTextStyle().Padding(0, 0, 0, 2)
	delegate.Styles.FilterMatch = lipgloss.NewStyle().Underline(true)
}

func (m *Model) setCommands(commands []string) {
	if m == nil {
		return
	}
	m.cfg.Commands = append([]string(nil), commands...)
	m.cacheCommandCompletionDetails(m.cfg.Commands)
	items := make([]list.Item, 0, len(m.cfg.Commands))
	for _, one := range m.cfg.Commands {
		name := strings.TrimSpace(one)
		if name == "" {
			continue
		}
		items = append(items, commandItem{name: name, description: m.commandCompletionDetail(name)})
	}
	if m.palette.Title == "" {
		m.palette.Title = "Commands"
	}
	m.palette.SetItems(items)
	m.refreshSlashCommands()
}

func (m *Model) Init() tea.Cmd {
	if m.cfg.ShowWelcomeCard && m.welcomeCardPending {
		m.appendWelcomeCard()
		m.welcomeCardPending = false
	}
	for _, line := range m.cfg.InitialLogs {
		if strings.TrimSpace(line) == "" {
			continue
		}
		m.commitInitialLine(line)
	}
	m.hasCommittedLine = m.doc.Len() > 0
	m.syncViewportContent()
	cmds := []tea.Cmd{tickStatusCmd(), m.loadUIPreferences(), m.probeClipboardImage()}
	if m.cfg.InitialSessionID != "" {
		cmds = append(cmds, m.executeLineCmd(Submission{Text: "/resume " + m.cfg.InitialSessionID}))
	}
	if cmd := m.beginStatusRefreshCmd(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if m.cfg.OnStart != nil {
		cmds = append(cmds, func() tea.Msg {
			m.cfg.OnStart()
			return nil
		})
	}
	if cmd := m.requestTerminalBackgroundCmd(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	// Sequence makes Bubble Tea receive the synthetic width report before
	// starting the init batch. It is not a command-completion or initial-render
	// barrier: the commands themselves may start while that report is handled.
	// Bubble Tea's unbuffered message channel still prevents their subsequent
	// Program.Send messages from being received until the report handler has
	// selected the renderer's width method.
	return tea.Sequence(
		forceRendererGraphemeWidthCmd(),
		tea.Batch(cmds...),
	)
}

func (m *Model) appendWelcomeCard() {
	m.doc.Append(newWelcomeBlock(m.cfg.Version, m.cfg.WelcomeNotice))
	m.hasCommittedLine = true
	m.lastCommittedStyle = tuikit.LineStyleDefault
}

func (m *Model) Update(msg tea.Msg) (model tea.Model, command tea.Cmd) {
	defer func() {
		if next, ok := model.(*Model); ok {
			next.checkClipboardTarget()
			next.checkImagePreparations()
			if read := next.scheduleSessionRead(); read != nil {
				command = tea.Batch(command, read)
			}
		}
	}()
	if page, ok := msg.(earlierHistoryMsg); ok {
		return m, m.handleEarlierHistory(page)
	}
	switch scoped := msg.(type) {
	case submissionUndispatchedMsg:
		m.deferUndispatchedPrompt(scoped)
		return m, nil
	case inputReceiptMsg:
		m.observeInputReceipt(scoped.result)
		if scoped.result.Outcome == appserver.OutcomeUnknown {
			return m, m.lookupInputReceipt(scoped.result.OperationID)
		}
		return m, nil
	case localCommandRoutedMsg:
		m.discardCommandPreview(string(scoped))
		return m, nil
	case sessionViewMessage:
		if scoped.generation != m.viewGeneration {
			return m, nil
		}
		msg = scoped.message
	case sessionViewStartMsg:
		if scoped.generation <= m.viewGeneration {
			return m, nil
		}
		m.pendingRenderEvents.reset()
		m.renderDrainTickScheduled = false
		m.viewGeneration = scoped.generation
		m.sessionObservationRecovering = scoped.recovery
		return m, m.beginSessionHistory(scoped)
	}
	if failure, ok := msg.(sessionObservationErrorMsg); ok {
		pendingNavigation := m.sessionObservationRecovering && m.sessionSwitchPending
		m.abortSessionHistory()
		m.sessionSwitchPending = pendingNavigation
		m.sessionObservationRecovering = false
		m.sessionHistoryFailed = true
		m.removeHintsByText(sessionObservationRecoveryHint)
		return m, m.showHint(failure.err.Error(), hintOptions{priority: HintPriorityHigh})
	}
	if _, ok := msg.(sessionObservationRecoveringMsg); ok {
		m.removeHintsByText(sessionHistoryLoadingHint)
		if m.sessionHistory != nil {
			start := m.sessionHistory.start
			m.sessionSwitchPending = (start.automatic || start.recovery) && m.sessionHistory.pendingNavigation
			m.sessionHistory = nil
		}
		m.sessionObservationRecovering = true
		m.removeHintsByText(sessionObservationRecoveryHint)
		return m, m.showHint(sessionObservationRecoveryHint, hintOptions{priority: HintPriorityHigh})
	}
	if refresh, ok := msg.(sessionApprovalRefreshMsg); ok {
		m.refreshSessionApproval(refresh.prompt)
		return m, nil
	}
	if replace, ok := msg.(sessionHistoryReplacementMsg); ok {
		return m, m.beginSessionHistory(sessionViewStartMsg{generation: m.viewGeneration, state: replace.state, replacement: true})
	}
	if m.sessionHistory != nil {
		if position, ok := msg.(sessionHistoryPositionMsg); ok {
			m.sessionHistory.before = position.before
			return m, nil
		}
		if _, ok := msg.(sessionHistoryResetMsg); ok {
			return m, m.beginSessionHistory(m.sessionHistory.start)
		}
		if env, ok := msg.(eventstream.Envelope); ok && eventstream.IsSessionNotice(env) {
			if isMCPStartupNotice(env) {
				if env.SessionID == m.sessionHistory.start.state.SessionID {
					for i, pending := range m.sessionHistory.mcpNotices {
						if pending.Notice == env.Notice {
							if env.OccurredAt.After(pending.OccurredAt) {
								m.sessionHistory.mcpNotices[i] = env
							}
							return m, nil
						}
					}
					// Keep the original timestamp. Attachment must not replay an
					// expired hint or start a timer on the private history builder.
					m.sessionHistory.mcpNotices = append(m.sessionHistory.mcpNotices, env)
				}
				return m, nil
			}
			m.sessionHistory.model.handleACPEventEnvelope(env)
			return m, nil
		}
		if replay, ok := msg.(TranscriptEventsMsg); ok && replay.ReconnectReplay {
			m.sessionHistory.model.handleTranscriptEventsMsg(replay)
			return m, nil
		}
	}
	if status, ok := msg.(StatusRefreshResultMsg); ok && status.viewGeneration != m.viewGeneration {
		return m, nil
	}
	if result, ok := msg.(TaskResultMsg); ok && result.sessionSelection {
		m.sessionSwitchPending = false
		if m.sessionHistory == nil {
			m.removeHintsByText(sessionHistoryLoadingHint)
		}
	}

	if handled, cmd := m.updateSubagentWorkspace(msg); handled {
		return m, cmd
	}
	if handledModel, handledCmd, handled := m.dispatchRenderEvent(msg); handled {
		return handledModel, handledCmd
	}
	m.flushPendingDeferredBatches()

	switch typed := msg.(type) {
	case sessionReadCheckMsg:
		return m, m.acknowledgeRenderedSessionResult(typed)
	case sessionReadResultMsg:
		m.finishSessionRead(typed)
		return m, nil
	case sessionHistoryReadyMsg:
		recovery := m.sessionHistory != nil && m.sessionHistory.start.recovery
		commitCmd := m.commitSessionHistory()
		if !recovery && !m.turnRunning() {
			if pending, ok := m.pendingQueue.nextDeferred(); ok {
				next, cmd := m.submitPendingPromptAsIdle(pending)
				return next, tea.Batch(commitCmd, cmd)
			}
		}
		return m, tea.Batch(commitCmd, m.beginStatusRefreshCmd())
	case sessionPinResultMsg:
		return m, m.finishSessionPin(typed)
	case sessionPickerResultMsg:
		return m, m.applySessionPickerResult(typed)
	case sessionPickerRefreshMsg:
		if m.sessionPicker != nil && m.sessionPicker.request == typed.request && m.sessionPicker.refresh == typed.refresh {
			return m, m.loadSessionPicker()
		}
		return m, nil
	case taskStreamOpenedMsg:
		return m.handleTaskStreamOpened(typed)

	case taskStreamBatchMsg:
		return m.handleTaskStreamBatch(typed)

	case taskStreamClosedMsg:
		return m.handleTaskStreamClosed(typed)

	case taskStreamResolvedMsg:
		return m.handleTaskStreamResolved(typed)

	case taskStreamResolveRetryMsg:
		return m.handleTaskStreamResolveRetry(typed)

	case taskStreamSubscribeRetryMsg:
		return m.handleTaskStreamSubscribeRetry(typed)

	case subagentOutputRenderTickMsg:
		return m.handleSubagentOutputRenderTick(typed)

	case subagentDirectoryOpenedMsg:
		return m, m.handleSubagentDirectoryOpened(typed)
	case participantTaskFocusMsg:
		return m, m.focusParticipantTask(typed)

	case subagentDirectorySnapshotMsg:
		return m, m.handleSubagentDirectorySnapshot(typed)

	case subagentDirectoryClosedMsg:
		return m, m.handleSubagentDirectoryClosed(typed)

	case subagentDirectoryRetryMsg:
		return m, m.handleSubagentDirectoryRetry(typed)

	case tea.WindowSizeMsg:
		m.cancelPaneResize()
		if s := m.wizardOverlay; s != nil {
			s.pressed, s.hovered = "", ""
			s.text.selecting = false
			m.cancelSelectionAutoScroll()
		}
		widthChanged := typed.Width != m.width
		heightChanged := typed.Height != m.height
		if widthChanged {
			// Viewport selections are stored as rendered row/display-column
			// coordinates. A width change can reflow both the Glamour prefix and raw
			// streaming tail, so discard those coordinates before rebuilding the
			// screen instead of applying them to different visible text.
			m.clearSelection()
			// Composer selections use logical line/column coordinates, but a width
			// change can rewrap those lines while a drag is still in progress.
			m.clearInputSelection()
		}
		if widthChanged || heightChanged {
			// Fixed rows and the subagent overlay use screen-relative geometry, so
			// either dimension can move their selected cells.
			m.clearFixedSelection()
			m.clearSubagentOutputSelection()
		}
		m.clearCompletionMouseState()
		m.subagentRosterPressed = false
		if m.subagentOverlay != nil {
			m.subagentOverlay.pressedKey = ""
		}
		if m.subagentOutputOverlay != nil {
			m.subagentOutputOverlay.pressedItem = ""
		}
		m.width = typed.Width
		m.height = typed.Height
		m.welcomeMouse = nil
		m.clearPaneChromeMouse()
		m.refreshPaneLayoutMenu()
		m.reconcileSubagentPaneFocus()
		m.syncTextareaChrome()
		m.help.SetWidth(maxInt(20, m.fixedRowWidth()/2))
		paletteWidth := minInt(maxInt(30, m.fixedRowWidth()-4), maxInt(30, m.width-12))
		m.palette.SetSize(paletteWidth, maxInt(8, minInt(16, m.height-10)))

		vpHeight, _ := m.computeLayout()
		m.viewport.SetWidth(m.viewportContentWidth())
		m.viewport.SetHeight(vpHeight)
		m.syncPaletteAnimationTarget()
		if m.welcomeCardPending {
			m.appendWelcomeCard()
			m.welcomeCardPending = false
		}
		// In the document model, blocks re-render from their data on each
		// syncViewportContent call, so no explicit rerender needed.
		m.syncViewportContent()

		if !m.ready {
			m.ready = true
			m.viewport.GotoBottom()
		}
		return m, m.requestTerminalBackgroundCmd()

	case tea.BackgroundColorMsg:
		if m.backgroundOwned {
			return m, nil
		}
		m.terminalBg = typed.Color
		m.terminalDark = typed.IsDark()
		m.resolveSelectedTheme()
		return m, nil

	case uiPreferencesLoadedMsg:
		return m, m.applyLoadedUIPreferences(typed)

	case uiPreferencesSavedMsg:
		return m, m.finishUIPreferencesSave(typed)

	case experimentalResultMsg:
		return m, m.finishExperimental(typed)

	case themePreviewMsg:
		m.applyThemePreview(typed)
		return m, nil

	case tea.ColorProfileMsg:
		if m.noColor || typed.Profile == colorprofile.Unknown || typed.Profile == m.colorProfile {
			return m, nil
		}
		m.colorProfile = typed.Profile
		m.closeThemePickerForProfileChange()
		m.resolveSelectedTheme()
		return m, nil

	case tea.MouseMsg:
		if _, ok := typed.(tea.MouseWheelMsg); ok {
			now := time.Now()
			m.diag.LastInputAt = now
			m.pendingInputAt = now
		}
		return m.handleMouse(typed)

	case preparedImageMsg:
		return m, m.finishImagePreparation(typed.job)
	case clipboardPasteResult:
		return m, m.finishClipboardPaste(typed)
	case clipboardImageAvailableMsg:
		m.observeClipboardImage(typed)
		return m, nil

	case tea.FocusMsg:
		m.focused = true
		m.nextClipboardProbe = time.Time{}
		return m, tea.Batch(m.requestTerminalBackgroundCmd(), m.probeClipboardImage())

	case tea.BlurMsg:
		m.focused = false
		m.welcomeMouse = nil
		m.clearCompletionMouseState()
		return m, nil

	case completionRefreshMsg:
		return m.handleCompletionRefreshMsg(typed)

	case mentionCompletionResultMsg:
		return m.handleMentionCompletionResultMsg(typed)

	case slashSkillCompletionResultMsg:
		return m.handleSlashSkillCompletionResultMsg(typed)

	case slashArgCompletionResultMsg:
		return m.handleSlashArgCompletionResultMsg(typed)

	case terminalResponsePendingFlushMsg:
		return m.handleTerminalResponsePendingFlush(typed)

	case clearHintMsg:
		m.removeHintByID(typed.id)
		return m, nil

	case clipboardCopyResultMsg:
		return m, m.handleClipboardCopyResult(typed)

	case submissionDispatchMsg:
		return m.handleSubmissionDispatch(typed)

	case ctrlCExpireMsg:
		if m.ctrlCArmSeq == typed.seq && m.lastCtrlCAt.Equal(typed.armedAt) {
			m.ctrlCArmed = false
			m.lastCtrlCAt = time.Time{}
			m.removeHintsByText("press Ctrl+C again to quit")
		}
		return m, nil

	case paletteAnimationMsg:
		if !m.paletteAnimating {
			return m, nil
		}
		if m.noAnimation {
			m.paletteAnimLines = m.paletteAnimationTarget()
			m.paletteAnimating = false
			return m, nil
		}
		target := m.paletteAnimationTarget()
		switch {
		case m.paletteAnimLines < target:
			m.paletteAnimLines += paletteAnimationStep
			if m.paletteAnimLines > target {
				m.paletteAnimLines = target
			}
		case m.paletteAnimLines > target:
			m.paletteAnimLines -= paletteAnimationStep
			if m.paletteAnimLines < target {
				m.paletteAnimLines = target
			}
		}
		if m.paletteAnimLines == target {
			m.paletteAnimating = false
			return m, nil
		}
		return m, m.paletteAnimationCmd()

	case slashArgLoadResultMsg:
		return m, m.handleSlashArgLoadResult(typed)

	case subagentOverlayResultMsg:
		return m, m.handleSubagentOverlayResult(typed)

	case modelAuthProgressMsg:
		m.handleModelAuthProgress(typed)
		return m, nil
	case modelAuthInputRequestMsg:
		m.handleModelAuthInputRequest(typed)
		return m, nil
	case modelAuthInputCancelMsg:
		m.handleModelAuthInputCancel(typed)
		return m, nil
	case acpAuthSelectionRequestMsg:
		m.handleACPAuthSelectionRequest(typed)
		return m, nil
	case acpAuthSelectionCancelMsg:
		m.handleACPAuthSelectionCancel(typed)
		return m, nil
	case acpTerminalAuthRequestMsg:
		return m, m.handleACPTerminalAuthRequest(typed)
	case acpTerminalAuthFinishedMsg:
		m.handleACPTerminalAuthFinished(typed)
		return m, nil

	case spinner.TickMsg:
		m.spinnerTickScheduled = false
		if m.animationIndicatorActive() && !m.noAnimation {
			prevDim := subagentOutputPulseDim(m.spinner.View())
			var cmd tea.Cmd
			m.spinner, cmd = m.spinner.Update(msg)
			if cmd != nil {
				m.spinnerTickScheduled = true
			}
			if prevDim != subagentOutputPulseDim(m.spinner.View()) && m.turnRunning() {
				m.syncViewportContent()
			}
			return m, cmd
		}
		return m, nil

	case tea.PasteStartMsg:
		return m, m.waitForTerminalPaste()
	case terminalPasteWaitMsg:
		if uint64(typed) == m.terminalPasteSeq {
			return m, m.showHint(terminalPasteHint, hintOptions{priority: HintPriorityHigh})
		}
		return m, nil
	case tea.PasteEndMsg:
		m.terminalPasteSeq++
		m.removeHintsByText(terminalPasteHint)
		return m, nil
	case tea.PasteMsg:
		now := time.Now()
		m.diag.LastInputAt = now
		m.pendingInputAt = now
		return m.handlePaste(typed)

	case tea.KeyMsg:
		now := time.Now()
		m.diag.LastInputAt = now
		m.pendingInputAt = now
		return m.handleKey(typed)
	}
	return m, nil
}

func (m *Model) applyTheme(theme tuikit.Theme) {
	if m == nil {
		return
	}
	m.theme = theme
	m.themeCacheKey = themeRenderCacheKey(theme)
	configureHelpStyles(&m.help, theme)
	m.applyPaletteTheme(theme)
	m.applyTextareaStyles(theme)
	for _, view := range m.subagentOutputViews {
		if view != nil && view.pane != nil && view.pane.editorReady {
			applyPromptTextareaStyles(&view.pane.editor, theme)
		}
	}
	m.spinner.Style = theme.SpinnerStyle()
	m.sandboxProgressBar = newSandboxProgressBar(theme)
	m.rethemeHistory()
	m.syncTextareaChrome()
	m.syncViewportContent()
}

func newSandboxProgressBar(theme tuikit.Theme) progress.Model {
	opts := []progress.Option{
		progress.WithoutPercentage(),
		progress.WithWidth(sandboxProgressOverlayWidth),
	}
	if theme.Focus != nil {
		opts = append(opts, progress.WithColors(theme.Focus))
	}
	bar := progress.New(opts...)
	if theme.ScrollbarTrack != nil {
		bar.EmptyColor = theme.ScrollbarTrack
	}
	return bar
}

func (m *Model) requestTerminalBackgroundCmd() tea.Cmd {
	if m == nil || m.noColor || m.backgroundOwned {
		return nil
	}
	m.armTerminalResponseGuard()
	return requestBackgroundColorCmd()
}

func (m *Model) armTerminalResponseGuard() {
	if m == nil {
		return
	}
	m.terminalResponseGuardUntil = time.Now().Add(terminalResponseGuardDuration)
}

func (m *Model) applyPaletteTheme(theme tuikit.Theme) {
	delegate := list.NewDefaultDelegate()
	configurePaletteDelegateStyles(&delegate, theme)
	m.palette.SetDelegate(delegate)

	styles := m.palette.Styles
	styles.Title = theme.TitleStyle()
	styles.PaginationStyle = theme.HelpHintTextStyle()
	styles.HelpStyle = theme.HelpHintTextStyle()
	m.palette.Styles = styles
}

func (m *Model) applyTextareaStyles(theme tuikit.Theme) {
	applyPromptTextareaStyles(&m.textarea, theme)
}

func (m *Model) rethemeHistory() {
	if m == nil {
		return
	}
	m.refreshHistoryTailState()
}

func (m *Model) syncInputFromTextarea() {
	m.input = []rune(m.textarea.Value())
	m.cursor = m.textareaCursorIndex()
	m.adjustTextareaHeight()
}

func (m *Model) syncTextareaFromInput() {
	before := m.textarea.Value()
	after := string(m.input)
	m.textarea.SetValue(after)
	m.inputAttachments = adjustAttachmentOffsetsForTextEdit(m.inputAttachments, before, after)
	m.syncAttachmentSummary()
	m.moveTextareaCursorToIndex(m.cursor)
	m.adjustTextareaHeight()
	m.followComposerCursor()
}

func (m *Model) viewportScrollbarWidth() int {
	if m.mainColumnWidth() < 48 {
		return 0
	}
	return 1
}

func (m *Model) viewportContentWidth() int {
	return m.readableContentWidth()
}

func (m *Model) readableContentWidth() int {
	return maxInt(1, m.mainColumnWidth()-tuikit.GutterNarrative-m.viewportScrollbarWidth())
}

func (m *Model) mainColumnWidth() int { return maxInt(1, m.workspaceLayout().main.width) }
func (m *Model) mainColumnX() int     { return m.workspaceLayout().main.x }

func (m *Model) placeInMainColumn(block string) string {
	if block == "" {
		return ""
	}
	return indentBlock(block, m.mainColumnX())
}

func (m *Model) fixedRowWidth() int {
	return maxInt(20, m.mainColumnWidth())
}

func (m *Model) fixedRowContentWidth() int {
	return maxInt(1, m.fixedRowWidth()-(tuikit.StatusInset*2))
}

func (m *Model) paletteAnimationTarget() int {
	if !m.showPalette {
		return 0
	}
	return m.fullPaletteLineCount()
}

func (m *Model) syncPaletteAnimationTarget() {
	target := m.paletteAnimationTarget()
	if m.paletteAnimating {
		return
	}
	m.paletteAnimLines = target
}
