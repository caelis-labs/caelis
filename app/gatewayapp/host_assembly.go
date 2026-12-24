package gatewayapp

import (
	"context"
	"path/filepath"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	appserver "github.com/caelis-labs/caelis/control/appserver"
	acptaskstream "github.com/caelis-labs/caelis/control/appserver/taskstream"
	"github.com/caelis-labs/caelis/control/collaboration"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	controltaskstream "github.com/caelis-labs/caelis/control/taskstream"
	"github.com/caelis-labs/caelis/internal/workspaceidentity"
)

// hostControlAssembly holds the focused late-binding points produced while
// constructing Host Control services. It is consumed exactly once by Runtime
// activation and is not retained as another process authority.
type hostControlAssembly struct {
	runtimeStateReader *controlRuntimeStateReader
	participantHandles *participantHandleReader
	taskDirectory      *controltaskstream.DirectoryIndex
	subagentHistory    *subagentHistoryService
}

func assembleHostControlServices(stack *Stack, cfg Config, storeDir string, cursorSecret []byte, events appserver.SessionWorkbenchEvents) (hostControlAssembly, error) {
	taskOutput := controltaskstream.NewRecorder(
		stack.composition.authorities.streamSpool,
		stack.composition.authorities.diagnostics,
	)
	if err := taskOutput.EnableChildSnapshots(filepath.Join(controlStoreRoot(storeDir), "child-display-v1"), stack.composition.authorities.taskStore, cursorSecret); err != nil && stack.composition.authorities.diagnostics != nil {
		stack.composition.authorities.diagnostics.Warn("Child display snapshots unavailable", "error", err)
	}
	stack.composition.authorities.taskOutput = taskOutput
	stack.composition.authorities.taskOutputLifecycle = taskOutput
	runtimeStateReader, err := newControlRuntimeStateReader(&stack.composition)
	if err != nil {
		return hostControlAssembly{}, err
	}
	participantHandles, err := newParticipantHandleReader(&stack.composition)
	if err != nil {
		return hostControlAssembly{}, err
	}
	controlState, err := appserver.NewStateService(appserver.StateServiceConfig{
		Sessions: stack.composition.sessions, Runtime: runtimeStateReader, Feeds: stack.composition.authorities.controlFeeds,
		PrepareReconnect:  stack.commandBackend.prepareControlClientReconnect,
		RetainObservation: stack.commandBackend.retainControlClientObservation,
	})
	if err != nil {
		return hostControlAssembly{}, err
	}
	controlOperations, err := appserver.NewSQLiteOperationStoreWithConfig(
		controlStoreDatabasePath(storeDir),
		appserver.OperationRetentionConfig{TerminalRetention: cfg.ControlOperationRetention},
	)
	if err != nil {
		return hostControlAssembly{}, err
	}
	acpPreparations, err := newACPPreparationStore(storeDir)
	if err != nil {
		_ = controlOperations.Close()
		return hostControlAssembly{}, err
	}
	currentConfig, err := stack.composition.authorities.store.LoadContext(context.Background())
	if err != nil {
		_ = acpPreparations.Close()
		_ = controlOperations.Close()
		return hostControlAssembly{}, err
	}
	if err := reclaimRetiredACPAgentStore(context.Background(), storeDir, currentConfig, acpPreparations); err != nil {
		_ = acpPreparations.Close()
		_ = controlOperations.Close()
		return hostControlAssembly{}, err
	}
	stack.operations = controlOperations
	stack.commandBackend.acpPreparations = acpPreparations
	if err := controlOperations.Initialize(context.Background()); err != nil {
		return hostControlAssembly{}, err
	}
	effectiveOperationRetention, err := controlOperations.EffectiveTerminalRetention(context.Background())
	if err != nil {
		return hostControlAssembly{}, err
	}
	stack.controlOperationRetention = effectiveOperationRetention
	stack.identity, err = openControlHostIdentity(context.Background(), controlStoreDatabasePath(storeDir))
	if err != nil {
		return hostControlAssembly{}, err
	}
	stack.composition.authorities.sessionProfiles, err = sessionprofile.Open(controlStoreDatabasePath(storeDir))
	if err != nil {
		return hostControlAssembly{}, err
	}
	workbenchDB, _, err := openControlStoreDatabase(storeDir)
	if err != nil {
		return hostControlAssembly{}, err
	}
	stack.workbenchDB = workbenchDB
	workbench, err := appserver.NewSessionWorkbenchStore(context.Background(), workbenchDB, events)
	if err != nil {
		return hostControlAssembly{}, err
	}
	if err := workbench.RecoverPending(context.Background()); err != nil {
		return hostControlAssembly{}, err
	}
	stack.composition.authorities.sessionWorkbench = workbench

	sessionAuthorizer := appserver.SessionAuthorizer{Sessions: stack.composition.sessions, SessionProfiles: stack.composition.authorities.sessionProfiles}
	controlCommands, err := appserver.NewCommandService(appserver.CommandServiceConfig{
		Authorizer:  appserver.ProductCommandAuthorizer{Sessions: sessionAuthorizer},
		Operations:  controlOperations,
		Backend:     stack.commandBackend,
		Diagnostics: stack.composition.authorities.diagnostics,
	})
	if err != nil {
		return hostControlAssembly{}, err
	}
	controlClient, err := appserver.NewClient(appserver.ClientConfig{
		Commands: controlCommands, State: controlState, Feeds: stack.composition.authorities.controlFeeds,
		Authorizer:                sessionAuthorizer,
		ParticipantHandles:        participantHandles,
		Sessions:                  stack.composition.sessions,
		SessionActivity:           runtimeStateReader,
		ActiveSessions:            runtimeStateReader,
		SessionWorkbench:          stack.composition.authorities.sessionWorkbench,
		ResolveWorkspaceDirectory: workspaceidentity.CanonicalDirectory,
	})
	if err != nil {
		return hostControlAssembly{}, err
	}
	stack.controlClient = controlClient
	stack.configurationCommands = controlCommands
	stack.composition.authorities.policyRuleCommands = controlCommands
	stack.agentCommands = controlCommands
	stack.pluginCommands = controlCommands
	stack.sessionProfiles, err = appserver.NewSessionProfileService(appserver.SessionProfileServiceConfig{
		Store: stack.composition.authorities.sessionProfiles, Commands: controlCommands, Sessions: controlClient,
		ValidateProfile:        stack.composition.validateApplicationProfile,
		ModelImageInput:        stack.composition.applicationModelImageInput,
		MCPStatus:              stack.applicationMCPStatus,
		ConfigurationCommitted: stack.applicationConfigurationCommitted,
		ReviewerState:          stack.composition.applicationReviewerState,
		NativeExecution:        validateApplicationExecutionPlatform("workspace-write") == nil,
		NativeProfileChildren:  true,
		NativePlugins:          true,
		MCPSourceConsent:       true,
		NativeSessions:         stack.composition.sessions,
	})
	if err != nil {
		return hostControlAssembly{}, err
	}

	taskDirectory := controltaskstream.NewDirectoryIndex()
	stack.composition.taskCommitted = taskDirectory.Notify
	subagentHistory := &subagentHistoryService{}
	controlTaskStreams, err := controltaskstream.New(controltaskstream.Config{
		Tasks:             stack.composition.authorities.taskStore,
		Spool:             stack.composition.authorities.streamSpool,
		Recorder:          taskOutput,
		Sessions:          stack.composition.sessions,
		Directory:         taskDirectory,
		SubagentHistory:   subagentHistory,
		RetainObservation: subagentHistory.retainObservation,
		Authorizer:        taskStreamAuthorizer{inner: sessionAuthorizer},
		Secret:            cursorSecret,
	})
	if err != nil {
		return hostControlAssembly{}, err
	}
	attachmentReader, _ := stack.composition.sessions.(model.AttachmentReader)
	stack.taskStreams = acptaskstream.NewWithAttachments(controlTaskStreams, attachmentReader)
	return hostControlAssembly{
		runtimeStateReader: runtimeStateReader,
		participantHandles: participantHandles,
		taskDirectory:      taskDirectory,
		subagentHistory:    subagentHistory,
	}, nil
}

func activateHostRuntime(stack *Stack, assembly hostControlAssembly) error {
	stack.composition.authorities.lifecycleCtx, stack.lifecycleCancel = context.WithCancel(context.Background())
	inputRouter := &hostedChildInputRouter{}
	attachmentReader, _ := stack.composition.sessions.(model.AttachmentReader)
	attachmentWriter, _ := stack.composition.sessions.(model.AttachmentWriter)
	mailboxes, mailErr := collaboration.OpenWithAttachments(filepath.Join(stack.composition.authorities.storeDir, "control", "control.sqlite"), &collaborationBackend{sessions: stack.composition.sessions, profiles: stack.composition.authorities.sessionProfiles, tasks: stack.composition.authorities.taskStore, router: inputRouter}, attachmentReader, attachmentWriter)
	if mailErr != nil {
		stack.lifecycleCancel()
		return mailErr
	}
	stack.composition.authorities.collaboration = mailboxes
	if err := stack.composition.buildInitialGatewayRuntime(context.Background()); err != nil {
		stack.lifecycleCancel()
		_ = mailboxes.Close()
		return err
	}
	stack.composition.recoverPendingSandbox()
	stack.composition.authorities.hostedChildInput = inputRouter.route
	assemblyDeps, err := newSessionRuntimeAssemblyDeps(stack)
	if err != nil {
		_ = stack.Close()
		return err
	}
	runtimeAssembler, err := newWorkspaceConfigAssembler(assemblyDeps)
	if err != nil {
		_ = stack.Close()
		return err
	}
	sessionRuntimes, err := newSessionRuntimeRegistry(sessionRuntimeRegistryConfig{
		Sessions:         stack.composition.sessions,
		Tasks:            stack.composition.authorities.taskStore,
		LifecycleContext: stack.composition.authorities.lifecycleCtx,
		DefaultWorkspace: stack.composition.workspace,
		ModelRecovery:    stack.modelRecovery,
		Assembler:        runtimeAssembler,
		TaskCommitted:    assembly.taskDirectory.Notify,
	})
	if err != nil {
		_ = stack.Close()
		return err
	}
	stack.sessionRuntimes = sessionRuntimes
	for _, bind := range []func(*sessionRuntimeRegistry) error{
		stack.commandBackend.bindSessionRuntimes,
		assembly.runtimeStateReader.bindRegistry,
		assembly.participantHandles.bindRegistry,
	} {
		if err := bind(sessionRuntimes); err != nil {
			_ = stack.Close()
			return err
		}
	}
	assembly.subagentHistory.registry = sessionRuntimes
	if err := inputRouter.bind(sessionRuntimes); err != nil {
		_ = stack.Close()
		return err
	}
	stack.terminalStreams = &hostTaskStreamService{
		registry: sessionRuntimes, lifecycle: stack.composition.authorities.taskOutputLifecycle,
	}
	done := make(chan struct{})
	stack.composition.authorities.collaborationDone = done
	go func() {
		defer close(done)
		mailboxes.Run(stack.composition.authorities.lifecycleCtx, func(err error) {
			if logger := stack.composition.authorities.diagnostics; logger != nil {
				logger.Warn("collaboration delivery failed", "error", err)
			}
		})
	}()
	return nil
}
