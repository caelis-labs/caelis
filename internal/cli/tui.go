package cli

import (
	"context"
	"io"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/charmbracelet/x/term"

	tea "charm.land/bubbletea/v2"

	appserver "github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/workspacetrust"
	"github.com/caelis-labs/caelis/internal/controlprompt"
	"github.com/caelis-labs/caelis/internal/controlprompt/appserveradapter"
	"github.com/caelis-labs/caelis/internal/updater"
	"github.com/caelis-labs/caelis/internal/version"
	tuiapp "github.com/caelis-labs/caelis/surfaces/tui/app"
)

const tuiBackgroundUpdateCheckTimeout = 2 * time.Minute

type tuiOptions struct {
	NoAnimation                bool
	DangerouslySkipPermissions bool
}

func runTUI(
	ctx context.Context,
	clients appserver.AppServerClients,
	sessionID string,
	workspaceKey string,
	workspaceDir string,
	storeDir string,
	modelText string,
	options tuiOptions,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
) error {
	proceed, err := ensureTUIWorkspaceTrust(
		ctx,
		clients.Status,
		clients.Configuration,
		workspaceKey,
		workspaceDir,
		func(ctx context.Context, request workspaceTrustPromptRequest) (workspacetrust.Level, bool, error) {
			return runWorkspaceTrustPrompt(ctx, request, options, stdin, stdout)
		},
	)
	if err != nil {
		return err
	}
	if !proceed {
		return nil
	}
	sender := &tuiapp.ProgramSender{}
	typedDriver, err := appserveradapter.NewAppServerAdapter(appserveradapter.AppServerAdapterConfig{
		WorkspaceKey:   strings.TrimSpace(workspaceKey),
		WorkspaceDir:   strings.TrimSpace(workspaceDir),
		Surface:        "cli-tui",
		Sessions:       clients.Sessions,
		Participants:   clients.Participants,
		SubagentInputs: clients.SubagentInputs,
		Status:         clients.Status,
		Configuration:  clients.Configuration,
		Agents:         clients.Agents,
		Completion:     clients.Completion,
		Plugins:        clients.Plugins,
	})
	if err != nil {
		return err
	}
	defer typedDriver.Close()
	programCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	updateRequested := false
	tuiCfg := tuiapp.ConfigFromControlService(typedDriver, sender, tuiapp.Config{
		Context:             programCtx,
		SyncBackground:      directGhostty(stdin, stdout),
		InitialSessionID:    strings.TrimSpace(sessionID),
		InputReceipts:       clients.Operations,
		AppName:             "CAELIS",
		Version:             version.String(),
		Workspace:           workspaceDir,
		WorkspaceKey:        workspaceKey,
		ModelAlias:          modelText,
		ShowWelcomeCard:     true,
		FullAccessMode:      options.DangerouslySkipPermissions,
		Commands:            tuiapp.DefaultCommands(),
		Wizards:             tuiapp.DefaultWizards(),
		PromptRouterFactory: controlprompt.New,
		RenderFPS:           tuiRenderFPS(),
		NoAnimation:         options.NoAnimation,
		SubagentInputs:      clients.SubagentInputs, UIPreferences: clients.UIPreferences,
		Experimental: clients.Experimental, ExperimentalInitialize: clients.Sessions.Initialize,
		TaskStreams: clients.Tasks,
		OnStart: func() {
			startTUIUpdateCheck(programCtx, storeDir, sender)
		},
		OnUpdateRequested: func() {
			updateRequested = true
		},
	})
	model := tuiapp.NewModel(tuiCfg)
	program := tea.NewProgram(model, tuiProgramOptions(stdin, stdout, programCtx, tuiCfg.RenderFPS)...)
	sender.Send = program.Send
	defer sender.Close()
	_, err = program.Run()
	if restore := model.BackgroundRestoreSequence(); restore != "" {
		_, _ = io.WriteString(stdout, restore)
	}
	// Stop background completion, status, and stream work before waiting for
	// ProgramSender forwarders. Defers remain as idempotent safety nets.
	cancel()
	sender.Close()
	if err != nil {
		return err
	}
	if updateRequested {
		return runUpdate(ctx, storeDir, false, stdout, stderr)
	}
	return nil
}

func startTUIUpdateCheck(ctx context.Context, storeDir string, sender *tuiapp.ProgramSender) {
	if sender == nil {
		return
	}
	go func() {
		checkCtx, cancel := context.WithTimeout(ctx, tuiBackgroundUpdateCheckTimeout)
		defer cancel()
		cfg := updateConfig(storeDir)
		result, err := checkUpdateOperation(checkCtx, cfg, updater.CheckOptions{Auto: true})
		if err != nil {
			return
		}
		manager := updater.New(cfg)
		sender.SendMsg(tuiapp.UpdateCheckResultMsg{
			LatestVersion: result.LatestVersion,
			Eligible:      manager.HintEligible(result),
		})
	}()
}

func tuiRenderFPS() int {
	// A 60 Hz cap can cost a second Windows timer tick on consecutive
	// ConPTY keystrokes. Keep the model's submission yield and renderer
	// on the same cap, including an explicit user override.
	fallback := 0
	if runtime.GOOS == "windows" {
		fallback = 120
	}
	return envInt("CAELIS_TUI_RENDER_FPS", fallback)
}

func tuiProgramOptions(stdin io.Reader, stdout io.Writer, ctx context.Context, fps int) []tea.ProgramOption {
	input, filter := terminalPasteInput(stdin)
	options := []tea.ProgramOption{
		tea.WithInput(input),
		tea.WithFilter(filter),
		tea.WithOutput(stdout),
		tea.WithContext(ctx),
	}
	if fps > 0 {
		options = append(options, tea.WithFPS(fps))
	}
	return options
}

// Only coordinate a directly attached Ghostty window. A multiplexer may
// answer color queries itself or share a single background across panes.
func directGhostty(in io.Reader, out io.Writer) bool {
	if os.Getenv("TERM_PROGRAM") != "ghostty" || os.Getenv("TERM") != "xterm-ghostty" || os.Getenv("TMUX") != "" || os.Getenv("STY") != "" || os.Getenv("ZELLIJ") != "" {
		return false
	}
	i, ok := in.(*os.File)
	o, okOut := out.(*os.File)
	if !ok || !okOut || !term.IsTerminal(i.Fd()) || !term.IsTerminal(o.Fd()) {
		return false
	}
	a, err := i.Stat()
	b, other := o.Stat()
	return err == nil && other == nil && os.SameFile(a, b)
}
