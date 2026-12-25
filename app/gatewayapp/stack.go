package gatewayapp

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/policy"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
	hostacpendpoint "github.com/caelis-labs/caelis/app/gatewayapp/internal/acpendpoint"
	adapterhostimpl "github.com/caelis-labs/caelis/app/gatewayapp/internal/adapterhost"
	"github.com/caelis-labs/caelis/app/gatewayapp/internal/configstore"
	"github.com/caelis-labs/caelis/app/gatewayapp/internal/sandboxpolicy"
	appserver "github.com/caelis-labs/caelis/control/appserver"
	acptaskstream "github.com/caelis-labs/caelis/control/appserver/taskstream"
	"github.com/caelis-labs/caelis/control/memorybinding"
	"github.com/caelis-labs/caelis/control/modelcatalog"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/modelconfig/chatgptauth"
	"github.com/caelis-labs/caelis/control/modelconfig/credentialstore"
	"github.com/caelis-labs/caelis/control/modelconfig/grokauth"
	"github.com/caelis-labs/caelis/control/modelconfig/providerusage"
	"github.com/caelis-labs/caelis/control/modelprofile"
	"github.com/caelis-labs/caelis/control/plugin"
	controlstatus "github.com/caelis-labs/caelis/control/status"
	"github.com/caelis-labs/caelis/control/streamspool"
	spoolmemory "github.com/caelis-labs/caelis/control/streamspool/memory"
	assembly "github.com/caelis-labs/caelis/internal/controlassembly"
	"github.com/caelis-labs/caelis/internal/hostownership"
	kernelimpl "github.com/caelis-labs/caelis/internal/kernel"
)

type Config struct {
	// BuiltinPackage supplies this Host's fixed plugin. Nil uses the embedded release.
	BuiltinPackage plugin.BuiltinPackage
	// ModelCatalog optionally supplies the shared canonical model catalog store
	// (models.dev sync + cache). Nil constructs one persisted under StoreDir.
	ModelCatalog *modelcatalog.Store
	AppName      string
	UserID       string
	StoreDir     string
	// SandboxHostAuthorityDir optionally injects a writable Host-user authority
	// base for platform sandbox coordination. Production normally uses the
	// platform default; tests and restricted embeddings may provide one.
	SandboxHostAuthorityDir   string
	ControlOperationRetention time.Duration // Zero adopts an existing root policy; a fresh root uses the default.
	WorkspaceKey              string
	WorkspaceCWD              string
	ApprovalMode              string
	PolicyProfile             string
	// DangerouslySkipPermissions enables the process-only Host escape mode. It
	// is never loaded from or saved to AppConfig.
	DangerouslySkipPermissions bool
	// HostOwnership is the process-entry authority for StoreDir. NewLocalStack
	// borrows but never closes it; only a live matching authority permits this
	// Host epoch to replace a durable fence left by a prior Host.
	HostOwnership *hostownership.Authority
	// SessionScopedMCP leaves MCP connections to activated Session Runtimes.
	// A serving Host's process-default Runtime handles Control operations
	// without keeping a lease on any MCP service.
	SessionScopedMCP bool
	ContextWindow    int
	SystemPrompt     string
	Assembly         assembly.ResolvedAssembly
	// SkillDirs selects the regular roots for the Host. Nil uses product defaults.
	SkillDirs []string
	// ModelProfileID selects one Control-owned ModelProfile for this process.
	// Runtime startup is read-only: profiles and provider credentials may only
	// be created or replaced by the /connect owner.
	ModelProfileID     string
	ModelProfileEffort string
	// Model is retained only to reject the former runtime override API with an
	// actionable error. Callers must configure models through /connect and
	// select them with ModelProfileID.
	Model ModelConfig
	// ResolveProviderHTTPClient optionally supplies an embedding-owned transport
	// after Control has resolved the durable model configuration and credential.
	// It does not create or mutate model configuration.
	ResolveProviderHTTPClient func(context.Context, ModelConfig) (*http.Client, error)
	Sandbox                   SandboxConfig
	// LocalShell registers Shell during managed loopback Host composition.
	LocalShell bool
	// ChildControlURL and ChildControlTokenFile let an embedding expose this
	// same Host to built-in ACP child processes. They never construct another
	// Host and the token itself is not placed in argv or environment.
	ChildControlURL       string
	ChildControlTokenFile string
	// Deprecated: Core Memory inputs are accepted but ignored. Selectors are
	// never called. Remove at the next breaking embedding API boundary.
	MemoryBindingRef      memorybinding.BindingRef
	MemoryBindingSelector MemoryBindingSelector
	MemoryLabelSelector   MemoryLabelSelector
}

type ModelConfig = modelconfig.Config
type ProviderEndpointConfig = modelconfig.ProviderEndpointConfig
type ModelChoice = modelconfig.Choice

// SetBuiltInChildControl binds later Session Runtime assembly to the currently
// listening AppServer endpoint. Host bootstrap calls it before client
// admission; it does not mutate an already active Session Runtime.
func (s *Stack) SetBuiltInChildControl(controlURL string, tokenFile string) {
	if s == nil {
		return
	}
	if s.composition.process != nil && s.composition.process.config != nil {
		s.composition.process.config.setChildControl(controlURL, tokenFile)
	}
}

// KernelTurnReader is the read-only live Turn projection required by
// server-side status assembly.
type KernelTurnReader interface {
	ActiveTurns() []kernelimpl.ActiveTurnState
}

// KernelControlPlaneReader is the read-only controller and participant
// projection required by server-side status assembly.
type KernelControlPlaneReader interface {
	ControlPlaneState(context.Context, kernelimpl.ControlPlaneStateRequest) (kernelimpl.ControlPlaneState, error)
}

// DefaultControlOperationRetention is the production replay guarantee for
// proven terminal Control operations.
const DefaultControlOperationRetention = appserver.DefaultOperationTerminalRetention

type Stack struct {
	controlShell              *appserver.ShellService
	identity                  controlHostIdentity
	composition               runtimeComposition
	adapterHost               *adapterhostimpl.Manager
	controlOperationRetention time.Duration
	commandBackend            *controlCommandBackend
	controlClient             appserver.Service
	configurationCommands     appserver.ConfigurationCommandService
	agentCommands             appserver.AgentCommandService
	pluginCommands            appserver.PluginCommandService
	sessionProfiles           *appserver.SessionProfileService
	workbenchDB               *sql.DB
	taskStreams               acptaskstream.Service
	terminalStreams           task.TerminalController
	operations                appserver.DurableOperationStore
	lifecycleCancel           context.CancelFunc
	sessionRuntimes           *sessionRuntimeRegistry
	modelRecovery             *sessionModelRecovery
}

// Sessions returns the Host's process-level Session authority.
func (s *Stack) Sessions() session.ManagedService {
	if runtime := s.runtimeProjection(); runtime != nil {
		return runtime.sessions
	}
	return nil
}

// AppName returns the durable application identity used for new Sessions.
func (s *Stack) AppName() string {
	if runtime := s.runtimeProjection(); runtime != nil {
		return runtime.authorities.appName
	}
	return ""
}

// UserID returns the compatibility Session owner identity bound to this Host.
func (s *Stack) UserID() string {
	if runtime := s.runtimeProjection(); runtime != nil {
		return runtime.authorities.userID
	}
	return ""
}

// Workspace returns the Host's default workspace address.
func (s *Stack) Workspace() session.WorkspaceRef {
	if runtime := s.runtimeProjection(); runtime != nil {
		return runtime.workspace
	}
	return session.WorkspaceRef{}
}

// KernelTurnState returns the current read-only live Turn projection. Turn
// writes remain behind typed AppServer clients.
func (s *runtimeComposition) KernelTurnState() KernelTurnReader {
	if gw := s.currentGateway(); gw != nil {
		return gw
	}
	return nil
}

// KernelControlPlaneState returns the current read-only controller and
// participant projection. Control-plane writes remain behind focused typed
// AppServer clients.
func (s *runtimeComposition) KernelControlPlaneState() KernelControlPlaneReader {
	if gw := s.currentGateway(); gw != nil {
		return gw
	}
	return nil
}

// KernelTerminals returns command control for the currently bound gateway.
func (s *runtimeComposition) KernelTerminals() task.TerminalController {
	if gw := s.currentGateway(); gw != nil {
		return gw.Terminals()
	}
	return nil
}

// ControlClient returns the complete transport-neutral client service.
func (s *Stack) ControlClient() appserver.Service {
	if s == nil {
		return nil
	}
	return s.controlClient
}

// ConfigurationCommands returns the focused Host configuration mutation
// capability backed by the same command executor and durable operation ledger
// as the Session Control client.
func (s *Stack) ConfigurationCommands() appserver.ConfigurationCommandService {
	if s == nil {
		return nil
	}
	return s.configurationCommands
}

// AgentCommands returns the focused Host Agent-binding mutation capability
// backed by the same command executor and durable operation ledger as the
// Session Control client.
func (s *Stack) AgentCommands() appserver.AgentCommandService {
	if s == nil {
		return nil
	}
	return s.agentCommands
}

// PluginCommands returns the focused Host plugin and marketplace mutation
// capability backed by the same command executor and durable operation ledger
// as the Session Control client.
func (s *Stack) PluginCommands() appserver.PluginCommandService {
	if s == nil {
		return nil
	}
	return s.pluginCommands
}

// ControlParticipants returns the focused server-side participant capability
// assembled into embedded and HTTP AppServer clients. It stays separate from
// the Session lifecycle and main-Turn Service.
func (s *Stack) ControlParticipants() appserver.ParticipantService {
	if s == nil {
		return nil
	}
	participants, _ := s.controlClient.(appserver.ParticipantService)
	return participants
}

// TaskStreams returns the Control-owned, Session-authorized Task service shared
// by embedded and HTTP AppServer clients independently of the main Session
// feed.
func (s *Stack) TaskStreams() acptaskstream.Service {
	if s == nil {
		return nil
	}
	return s.taskStreams
}

// ControlTerminalStreams returns the Host's terminal controller for AppServer
// assembly. It routes to the owning Session Runtime and releases the Control
// recorder partition after successful terminal release.
func (s *Stack) ControlTerminalStreams() task.TerminalController {
	if s == nil {
		return nil
	}
	return s.terminalStreams
}

func (s *runtimeComposition) currentGateway() *kernelimpl.Gateway {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.gateway
}

func (s *runtimeComposition) isClosing() bool {
	if s == nil {
		return true
	}
	if s.authorities.lifecycleCtx != nil {
		select {
		case <-s.authorities.lifecycleCtx.Done():
			return true
		default:
		}
	}
	return s.closing.Load()
}

type SessionRuntimeState = controlstatus.SessionRuntimeState

type SandboxStatus struct {
	RequestedBackend         string
	ResolvedBackend          string
	Route                    string
	FallbackReason           string
	InstallHint              string
	Setup                    sandbox.SetupStatus
	SetupRequired            bool
	SetupError               string
	SetupVersion             int
	SetupMarkerCurrent       bool
	SetupMarkerReason        string
	SetupRunnerHash          string
	SetupPolicyHash          string
	SetupOfflineUser         string
	SetupOnlineUser          string
	SetupOwnerUser           string
	SetupReadRoots           int
	SetupWriteRoots          int
	SetupDenyRead            int
	SetupDenyWrite           int
	SecuritySummary          string
	FullAccessMode           bool
	GlobalSetupCurrent       bool
	GlobalSetupRequired      bool
	GlobalSetupReason        string
	WorkspaceSetupCurrent    bool
	WorkspaceSetupRequired   bool
	WorkspaceSetupReason     string
	WorkspaceSetupRoot       string
	WorkspaceSetupWriteRoots int
	WorkspaceSetupPolicyHash string
	WorkspaceSetupUpdatedAt  time.Time
}

func NewLocalStack(cfg Config) (*Stack, error) {
	if modelConfigSupplied(cfg.Model) {
		return nil, fmt.Errorf("gatewayapp: runtime model overrides are unsupported; configure the model with /connect and select its ModelProfile")
	}
	appName := firstNonEmpty(strings.TrimSpace(cfg.AppName), "caelis")
	userID := firstNonEmpty(strings.TrimSpace(cfg.UserID), "local-user")
	workspaceCWD := firstNonEmpty(strings.TrimSpace(cfg.WorkspaceCWD), mustGetwd())
	workspace, err := canonicalWorkspaceRef(
		session.WorkspaceRef{Key: cfg.WorkspaceKey, CWD: workspaceCWD},
		session.WorkspaceRef{},
	)
	if err != nil {
		return nil, err
	}
	storeDir := strings.TrimSpace(cfg.StoreDir)
	if storeDir == "" {
		storeDir = defaultStoreDir()
	}
	if cfg.HostOwnership != nil && !cfg.HostOwnership.Authorizes(storeDir) {
		return nil, fmt.Errorf("gatewayapp: Host ownership does not authorize StoreDir")
	}
	modelCatalog := cfg.ModelCatalog
	ownsModelCatalog := false
	if modelCatalog == nil {
		modelCatalog = modelcatalog.NewStore(modelcatalog.StoreOptions{
			CachePath: modelcatalog.DefaultCachePath(storeDir),
		})
		ownsModelCatalog = true
	}
	catalogOwned := ownsModelCatalog
	defer func() {
		if catalogOwned && modelCatalog != nil {
			_ = modelCatalog.Close()
		}
	}()
	configStore := configstore.NewWithCatalog(storeDir, modelCatalog)
	runtimeDiagnostics := newRuntimeDiagnosticsLogger(storeDir)
	probeNativeSandboxHost(runtimeDiagnostics)
	doc, err := configStore.Load()
	if err != nil {
		return nil, err
	}
	hostedCodexAvailable, err := builtInCodexAdapterAvailable(context.Background())
	if err != nil {
		return nil, fmt.Errorf("gatewayapp: inspect built-in Codex adapter before Store migration: %w", err)
	}
	doc, err = migrateRetiredStoreLayout(context.Background(), configStore, storeDir, doc, hostedCodexAvailable)
	if err != nil {
		return nil, err
	}
	apiKeyCredentials, err := credentialstore.New(storeDir)
	if err != nil {
		return nil, err
	}
	if err := recoverProviderCredentialRetirements(context.Background(), configStore, apiKeyCredentials); err != nil {
		return nil, err
	}
	effectiveApprovalMode := string(approval.NormalizeMode(firstNonEmpty(cfg.ApprovalMode, doc.Runtime.ApprovalMode)))
	effectivePolicyProfile := policy.NormalizeModeName(firstNonEmpty(cfg.PolicyProfile, doc.Runtime.PolicyProfile))
	baseAssembly := assembly.CloneResolvedAssembly(cfg.Assembly)
	fenceOwnerID, err := newStackFenceOwnerID()
	if err != nil {
		return nil, err
	}
	sessionStoreConfig := sessionfile.Config{
		Attachments: true,
		RootDir:     filepath.Join(storeDir, "sessions"),
		Diagnostics: runtimeDiagnostics,
	}
	var sessionStore *sessionfile.Store
	var priorHostFenceCapability session.PriorHostFenceService
	if cfg.HostOwnership != nil {
		sessionStore, priorHostFenceCapability = sessionfile.NewStoreWithPriorHostFences(sessionStoreConfig, func(context.Context) (func(), bool) {
			if cfg.HostOwnership == nil {
				return nil, false
			}
			return cfg.HostOwnership.Pin(storeDir)
		})
	} else {
		sessionStore = sessionfile.NewStore(sessionStoreConfig)
	}
	sessions := sessionStore
	recoveryCtx, recoveryCancel := context.WithTimeout(context.Background(), 5*time.Second)
	recoveryErr := recoverCompactionReceipts(recoveryCtx, sessions, priorHostFenceCapability, fenceOwnerID)
	recoveryCancel()
	if recoveryErr != nil && runtimeDiagnostics != nil {
		runtimeDiagnostics.Warn("prior-host compaction receipt recovery failed", "error", recoveryErr)
	}
	taskStore := sessionfile.NewTaskStore(sessionStore)
	var priorHostFences appserver.PriorHostFenceReplacer
	if cfg.HostOwnership != nil {
		replacer := approvalRecoveryFenceReplacer{fences: priorHostFenceCapability}
		priorHostFences = replacer
	}
	approvalRecovery := appserver.NewApprovalRecoveryGate(appserver.ApprovalRecoveryGateConfig{
		Store: sessions, FenceOwnerID: fenceOwnerID, PriorHostFences: priorHostFences, Diagnostics: runtimeDiagnostics,
	})

	cursorSecret, err := loadOrCreateControlClientCursorSecret(storeDir)
	if err != nil {
		return nil, err
	}
	cursorCodec, err := appserver.NewCursorCodec(appserver.CursorCodecConfig{Secret: cursorSecret})
	if err != nil {
		return nil, err
	}
	var controlSpool streamspool.Store
	liveSpool, spoolErr := spoolmemory.New(context.Background(), spoolmemory.Config{
		// Admit every envelope that fits a replacement page, including media.
		// Retention needs additional room for record and allocation overhead.
		MaxRecordBytes: appserver.MaxFeedReplacementPageBytes,
		MaxStreamBytes: 2 * appserver.MaxFeedReplacementPageBytes,
	})
	if spoolErr != nil {
		runtimeDiagnostics.Warn("Control stream spool unavailable; using authoritative result replay", "error", spoolErr)
	} else {
		controlSpool = liveSpool
	}
	controlFeeds, err := appserver.NewFeedRegistry(appserver.FeedRegistryConfig{
		Reader: sessions, Spool: controlSpool, CursorCodec: cursorCodec,
	})
	if err != nil {
		if controlSpool != nil {
			_ = controlSpool.Close()
		}
		return nil, err
	}
	chatGPTAuth, err := chatgptauth.NewManager(chatgptauth.Options{
		CredentialPath: chatgptauth.DefaultCredentialPath(storeDir),
		Connected: func(ctx context.Context) (bool, error) {
			current, err := configStore.LoadContext(ctx)
			return hasChatGPTEndpoint(current), err
		},
		Warn: func(message string) {
			if runtimeDiagnostics != nil {
				runtimeDiagnostics.Warn(message)
			}
		},
	})
	if err != nil {
		return nil, err
	}
	if err := chatGPTAuth.RecoverRetirement(context.Background()); err != nil && runtimeDiagnostics != nil {
		runtimeDiagnostics.Warn("ChatGPT retirement pending")
	}
	grokAuth, err := grokauth.NewManager(grokauth.Options{
		CredentialPath: grokauth.DefaultCredentialPath(storeDir),
	})
	if err != nil {
		return nil, err
	}
	providerUsage := providerusage.NewRegistry(map[string]providerusage.Reader{
		"xai": grokAuth,
	})
	lookup, err := newModelLookupFromDocumentWithCatalog(doc, cfg.ContextWindow, modelCatalog)
	if err != nil {
		return nil, err
	}
	defaultProfiles := modelprofile.NormalizeConfiguration(doc.ModelProfiles)
	modelProfileID := modelprofile.NormalizeID(cfg.ModelProfileID)
	if modelProfileID == "" {
		modelProfileID = defaultProfiles.DefaultProfileID
	}
	modelProfileEffort := strings.ToLower(strings.TrimSpace(cfg.ModelProfileEffort))
	if modelProfileEffort == "" && modelProfileID == defaultProfiles.DefaultProfileID {
		modelProfileEffort = defaultProfiles.DefaultEffort
	}
	modelFastMode := modelProfileID == defaultProfiles.DefaultProfileID && defaultProfiles.DefaultFastMode
	runtimeModel, err := resolveRuntimeProfile(doc.ModelProfiles, lookup, modelProfileID, modelProfileEffort)
	if err != nil {
		return nil, err
	}
	lookup.resolveHTTPClient = func(ctx context.Context, modelCfg ModelConfig) (*http.Client, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		switch {
		case strings.EqualFold(modelCfg.Provider, "chatgpt") && modelCfg.CredentialRef == modelconfig.ChatGPTOAuthCredentialRef:
			if modelconfig.NormalizeBaseURL(modelCfg.BaseURL) != modelconfig.NormalizeBaseURL(modelconfig.ChatGPTOAuthBaseURL) {
				return nil, fmt.Errorf("gatewayapp: chatgpt OAuth requires the maintained endpoint %s", modelconfig.ChatGPTOAuthBaseURL)
			}
			return chatGPTAuth.AuthenticatedClient(modelCfg.HTTPClient)
		case strings.EqualFold(modelCfg.Provider, "xai") && modelCfg.CredentialRef == modelconfig.GrokOAuthCredentialRef:
			if modelconfig.NormalizeBaseURL(modelCfg.BaseURL) != modelconfig.NormalizeBaseURL(modelconfig.GrokOAuthBaseURL) {
				return nil, fmt.Errorf("gatewayapp: grok OAuth requires the maintained endpoint %s", modelconfig.GrokOAuthBaseURL)
			}
			return grokAuth.AuthenticatedClient(modelCfg.HTTPClient)
		default:
			return nil, fmt.Errorf("gatewayapp: unsupported managed model credential %q for provider %q", modelCfg.CredentialRef, modelCfg.Provider)
		}
	}
	lookup.resolveTransportHTTPClient = cfg.ResolveProviderHTTPClient
	lookup.resolveAPIKey = apiKeyCredentials.Get
	runtimeCfg := stackRuntimeConfig{
		ApprovalMode:               effectiveApprovalMode,
		PolicyProfile:              effectivePolicyProfile,
		DangerouslySkipPermissions: cfg.DangerouslySkipPermissions,
		ContextWindow:              cfg.ContextWindow,
		SystemPrompt:               cfg.SystemPrompt,
		ModelProfileID:             modelProfileID,
		ModelProfileEffort:         modelProfileEffort,
		ModelFastMode:              modelFastMode,
		Model:                      runtimeModel,
		SkillDirs:                  cloneStringSlicePreserveNil(cfg.SkillDirs),
		Plugins:                    clonePluginConfigs(doc.Plugins),
		BaseAssembly:               baseAssembly,
		Assembly:                   assembly.CloneResolvedAssembly(baseAssembly),
	}
	securityPosture := resolveProcessSecurityPosture(runtimeCfg)
	sandboxCfg := sandboxpolicy.MergeConfig(doc.Sandbox, cfg.Sandbox)
	if securityPosture.RequiredSandboxBackend != "" {
		sandboxCfg.RequestedType = string(securityPosture.RequiredSandboxBackend)
	}
	processConfig := newRuntimeProcessConfigSource(sessionRuntimeProcessSnapshot{
		runtime:               runtimeCfg,
		sandboxOverride:       cfg.Sandbox,
		childControlURL:       cfg.ChildControlURL,
		childControlTokenFile: cfg.ChildControlTokenFile,
	})
	sessionModelPins := newSessionModelPinRegistry(apiKeyCredentials.Get, lookup.configs)
	stack := &Stack{
		composition: runtimeComposition{
			passiveServeRoot: cfg.LocalShell,
			authorities: runtimeHostAuthorities{
				imageCache:              model.NewImagePreparationCache(),
				productDefaults:         cfg.BuiltinPackage,
				mcp:                     newHostMCP(configstore.NewWithCatalog(storeDir, modelCatalog), doc, runtimeDiagnostics),
				applicationChildClients: &applicationChildClientFactory{},
				appName:                 appName,
				userID:                  userID,
				store:                   configStore,
				storeDir:                storeDir,
				sandboxHostAuthorityDir: strings.TrimSpace(cfg.SandboxHostAuthorityDir),
				diagnostics:             runtimeDiagnostics,
				guardianScreens:         newGuardianScreenLogger(storeDir),
				configMigration:         configStore.MigrationReport(),
				fenceOwnerID:            fenceOwnerID,
				taskStore:               taskStore,
				streamSpool:             controlSpool,
				controlFeeds:            controlFeeds,
				controlFeedLifecycle:    controlFeeds,
				approvalRecovery:        approvalRecovery,
				chatGPTAuth:             chatGPTAuth,
				grokAuth:                grokAuth,
				apiKeyCredentials:       apiKeyCredentials,
				providerUsage:           providerUsage,
				modelCatalog:            modelCatalog,
				ownsModelCatalog:        ownsModelCatalog,
				sessionModelPins:        sessionModelPins,
			},
			sessions:  sessions,
			workspace: workspace,
			lookup:    lookup,
			process: &runtimeProcessState{
				config:           processConfig,
				sessionScopedMCP: cfg.SessionScopedMCP,
				sandboxPersisted: cloneSandboxConfig(doc.Sandbox),
			},
			sandbox: sandboxCfg,
		},
	}
	// Ownership of modelCatalog transfers to stack.Close() once stack exists.
	catalogOwned = false
	stack.adapterHost, err = newHostedAdapterManager()
	if err != nil {
		_ = stack.Close()
		return nil, err
	}
	stack.composition.authorities.adapterHost = stack.adapterHost
	stack.composition.authorities.acpEndpointResolver, err = hostacpendpoint.New(hostacpendpoint.Config{
		Service:  stack.adapterHost,
		StoreDir: storeDir,
		ControlURL: func() string {
			return processConfig.snapshot().childControlURL
		},
	})
	if err != nil {
		_ = stack.Close()
		return nil, err
	}
	stack.modelRecovery = newSessionModelRecovery(
		stack.composition.authorities.store,
		stack.composition.authorities.sessionModelPins,
		stack.composition.lookup,
	)
	stack.commandBackend, err = newControlCommandBackend(&stack.composition, stack.modelRecovery)
	if err != nil {
		_ = stack.Close()
		return nil, err
	}
	stack.composition.placementCache = newPlacementSnapshotWithCatalog(doc, modelCatalog)
	configStore.AfterSave = stack.composition.invalidateOwnPlacementSnapshot
	controlAssembly, err := assembleHostControlServices(stack, cfg, storeDir, cursorSecret, sessionStore)
	if err != nil {
		_ = stack.Close()
		return nil, err
	}
	if err := activateHostRuntime(stack, controlAssembly); err != nil {
		_ = stack.Close()
		return nil, err
	}
	if cfg.LocalShell {
		stack.controlShell = newControlShell(userID, storeDir, sandboxCfg.HelperPath, cfg.SandboxHostAuthorityDir)
	}
	return stack, nil
}

func modelConfigSupplied(cfg ModelConfig) bool {
	return strings.TrimSpace(cfg.ID) != "" ||
		strings.TrimSpace(cfg.Alias) != "" ||
		strings.TrimSpace(cfg.Provider) != "" ||
		strings.TrimSpace(cfg.ProviderEndpointID) != "" ||
		strings.TrimSpace(cfg.EndpointID) != "" ||
		cfg.API != "" ||
		strings.TrimSpace(cfg.Model) != "" ||
		strings.TrimSpace(cfg.BaseURL) != "" ||
		cfg.HTTPClient != nil ||
		strings.TrimSpace(cfg.Token) != "" ||
		strings.TrimSpace(cfg.CredentialRef) != "" ||
		cfg.PersistToken ||
		cfg.AuthType != "" ||
		strings.TrimSpace(cfg.HeaderKey) != "" ||
		cfg.ContextWindowTokens != 0 ||
		strings.TrimSpace(cfg.ReasoningEffort) != "" ||
		strings.TrimSpace(cfg.DefaultReasoningEffort) != "" ||
		len(cfg.ReasoningLevels) > 0 ||
		strings.TrimSpace(cfg.ReasoningMode) != "" ||
		cfg.MaxOutputTok != 0 ||
		cfg.Timeout != 0 ||
		cfg.StreamFirstEventTimeout != 0
}

// StartApprovalRecovery begins the Control-owned abandoned-approval sweep.
// Interactive Turns wait for recovery of their addressed Session.
func (s *Stack) StartApprovalRecovery(ctx context.Context) {
	if s == nil || s.composition.authorities.approvalRecovery == nil {
		return
	}
	s.composition.authorities.approvalRecovery.Start(ctx)
}

// WaitApprovalRecovery blocks Host readiness until abandoned durable approval
// mirrors have been settled.
func (s *Stack) WaitApprovalRecovery(ctx context.Context) error {
	if s == nil || s.composition.authorities.approvalRecovery == nil {
		return nil
	}
	if err := s.composition.authorities.approvalRecovery.Wait(ctx); err != nil {
		return err
	}
	return nil
}

func newStackFenceOwnerID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("gatewayapp: generate runtime fence owner id: %w", err)
	}
	return "gateway-" + hex.EncodeToString(value[:]), nil
}

// Quiesce permanently closes Control Turn admission and waits for every active
// producer to release its Gateway handle.
func (s *Stack) Quiesce(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if s.lifecycleCancel != nil {
		s.lifecycleCancel()
	}
	if err := s.controlShell.Quiesce(ctx); err != nil {
		return err
	}
	if done := s.composition.authorities.collaborationDone; done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.composition.closing.Store(true)
	if s.sessionRuntimes != nil {
		var errs []error
		drain, err := s.sessionRuntimes.beginQuiesce(ctx)
		if err != nil {
			errs = append(errs, err)
		}
		if gateway := s.composition.currentGateway(); gateway != nil {
			if err := gateway.Quiesce(ctx); err != nil {
				errs = append(errs, fmt.Errorf("default Runtime: %w", err))
			}
		}
		if s.composition.acpControlPlane != nil {
			if err := s.composition.acpControlPlane.Quiesce(ctx); err != nil {
				errs = append(errs, fmt.Errorf("default Runtime child work: %w", err))
			}
		}
		// Session producer completion may depend on cancellation from both its
		// activated Runtime and the process-default Runtime.
		if err := drain.wait(ctx); err != nil {
			errs = append(errs, err)
		}
		if s.adapterHost != nil {
			if err := s.adapterHost.Quiesce(ctx); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
	var errs []error
	if gateway := s.composition.currentGateway(); gateway != nil {
		if err := gateway.Quiesce(ctx); err != nil {
			errs = append(errs, err)
		}
		if s.composition.acpControlPlane != nil {
			if err := s.composition.acpControlPlane.Quiesce(ctx); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if s.adapterHost != nil {
		if err := s.adapterHost.Quiesce(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Stack) Close() error {
	return s.closeWithQuiesceTimeout(5 * time.Second)
}

func (s *Stack) closeWithQuiesceTimeout(timeout time.Duration) error {
	if s == nil {
		return nil
	}
	quiesceCtx, cancelQuiesce := context.WithTimeout(context.Background(), timeout)
	quiesceErr := s.Quiesce(quiesceCtx)
	cancelQuiesce()
	if quiesceErr != nil {
		return fmt.Errorf("gatewayapp: resources retained after incomplete drain: %w", quiesceErr)
	}
	if cache := s.composition.authorities.imageCache; cache != nil {
		cache.Close()
	}
	if s.composition.authorities.ownsModelCatalog && s.composition.authorities.modelCatalog != nil {
		_ = s.composition.authorities.modelCatalog.Close()
		s.composition.authorities.modelCatalog = nil
		s.composition.authorities.ownsModelCatalog = false
	}
	if s.composition.authorities.approvalRecovery != nil {
		s.composition.authorities.approvalRecovery.Close()
	}
	var sessionCloseErr error
	if s.sessionRuntimes != nil {
		sessionCloseErr = s.sessionRuntimes.closeRuntimeResources()
	}
	workspaceResourceErr := s.composition.closeWorkspaceResources()
	s.composition.authorities.mcp.close()
	s.composition.mu.Lock()
	controlOperations := s.operations
	s.operations = nil
	s.composition.mu.Unlock()

	var errs []error
	if s.workbenchDB != nil {
		if err := s.workbenchDB.Close(); err != nil {
			errs = append(errs, err)
		}
		s.workbenchDB = nil
	}
	if store := s.composition.authorities.sessionProfiles; store != nil {
		if err := store.Close(); err != nil {
			errs = append(errs, err)
		}
		s.composition.authorities.sessionProfiles = nil
	}
	if mailboxes := s.composition.authorities.collaboration; mailboxes != nil {
		if err := mailboxes.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if quiesceErr != nil {
		errs = append(errs, fmt.Errorf("quiesce: %w", quiesceErr))
	}
	if workspaceResourceErr != nil {
		errs = append(errs, workspaceResourceErr)
	}
	if sessionCloseErr != nil {
		errs = append(errs, sessionCloseErr)
	}
	if controlOperations != nil {
		if err := controlOperations.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.commandBackend != nil && s.commandBackend.acpPreparations != nil {
		if err := s.commandBackend.acpPreparations.Close(); err != nil {
			errs = append(errs, err)
		}
		s.commandBackend.acpPreparations = nil
	}
	if s.composition.authorities.taskOutputLifecycle != nil {
		if err := s.composition.authorities.taskOutputLifecycle.Close(context.Background()); err != nil {
			errs = append(errs, err)
		}
		s.composition.authorities.taskOutputLifecycle = nil
		s.composition.authorities.taskOutput = nil
	}
	if s.composition.authorities.controlFeedLifecycle != nil {
		if err := s.composition.authorities.controlFeedLifecycle.Close(); err != nil {
			errs = append(errs, err)
		}
		s.composition.authorities.controlFeedLifecycle = nil
		s.composition.authorities.controlFeeds = nil
	}
	if s.composition.authorities.streamSpool != nil {
		if err := s.composition.authorities.streamSpool.Close(); err != nil {
			errs = append(errs, err)
		}
		s.composition.authorities.streamSpool = nil
	}
	if s.adapterHost != nil {
		if err := s.adapterHost.Close(); err != nil {
			errs = append(errs, err)
		}
		s.adapterHost = nil
	}
	if len(errs) > 0 {
		return fmt.Errorf("gatewayapp stack: close failed: %w", errors.Join(errs...))
	}
	return nil
}

func (s *runtimeComposition) closeWorkspaceResources() error {
	if s == nil {
		return nil
	}
	s.workspaceCloseMu.Lock()
	defer s.workspaceCloseMu.Unlock()
	if s.engine != nil {
		if err := s.engine.ReleaseCodeModeEnvironments(); err != nil {
			return err
		}
	}
	s.mu.Lock()
	exec := s.exec
	s.exec = nil
	guardian := s.guardian
	s.guardian = nil
	mcpMgr := s.mcpMgr
	s.mcpMgr = nil
	capabilityClose := s.capabilityClose
	s.capabilityClose = nil
	s.capabilityStatus = nil
	s.capabilityRefresh = nil
	s.capabilityUpdated = nil
	pluginCacheRelease := s.pluginCacheRelease
	s.mu.Unlock()

	var guardianErr error
	if guardian != nil {
		guardianErr = guardian.Close()
	}
	var execErr error
	if exec != nil {
		execErr = exec.Close()
	}
	if capabilityClose != nil {
		capabilityClose()
	}
	var mcpErr error
	if mcpMgr != nil {
		mcpErr = mcpMgr.Close()
	}
	if execErr != nil || mcpErr != nil {
		s.mu.Lock()
		if execErr != nil && s.exec == nil {
			s.exec = exec
		}
		if mcpErr != nil && s.mcpMgr == nil {
			s.mcpMgr = mcpMgr
		}
		s.mu.Unlock()
		return errors.Join(guardianErr, execErr, mcpErr)
	}
	var pluginCacheErr error
	if pluginCacheRelease != nil {
		pluginCacheErr = pluginCacheRelease()
		if pluginCacheErr == nil {
			s.mu.Lock()
			s.pluginCacheRelease = nil
			s.mu.Unlock()
		}
	}
	if pluginCacheErr == nil {
		s.releaseSpawnedSessionModelPins()
	}
	return errors.Join(guardianErr, pluginCacheErr)
}

func (s *runtimeComposition) MCPServersStatus(pluginID string) []mcp.MCPServerInfo {
	s.mu.RLock()
	mgr := s.mcpMgr
	s.mu.RUnlock()
	if mgr == nil {
		return nil
	}
	return mgr.GetServerInfos(pluginID)
}

// ControlOperations exposes receipts from the shared command owner.
func (s *Stack) ControlOperations() appserver.OperationService {
	if s == nil {
		return nil
	}
	service, _ := s.configurationCommands.(appserver.OperationService)
	return service
}
