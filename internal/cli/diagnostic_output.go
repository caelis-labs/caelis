package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/app/gatewayapp"
	controlstatus "github.com/caelis-labs/caelis/control/status"
	"github.com/caelis-labs/caelis/internal/controlprompt"
	"github.com/caelis-labs/caelis/internal/productpaths"
	"github.com/caelis-labs/caelis/surfaces/headless"
)

// doctorResult preserves the established CLI output contract while the data
// source remains the canonical Control status snapshot.
type doctorResult struct {
	status        *controlstatus.StatusSnapshot      // Source for human output. JSON retains the existing CLI fields.
	SandboxRepair *controlprompt.SandboxDoctorRepair `json:"sandbox_repair,omitempty"`

	GoVersion                       string                            `json:"go_version,omitempty"`
	GOOS                            string                            `json:"goos,omitempty"`
	GOARCH                          string                            `json:"goarch,omitempty"`
	StoreDir                        string                            `json:"store_dir,omitempty"`
	ConfigPath                      string                            `json:"config_path,omitempty"`
	ConfigDirMode                   string                            `json:"config_dir_mode,omitempty"`
	ConfigFileMode                  string                            `json:"config_file_mode,omitempty"`
	ConfigDirSecure                 bool                              `json:"config_dir_secure,omitempty"`
	ConfigFileSecure                bool                              `json:"config_file_secure,omitempty"`
	ConfigPermissionsSecure         bool                              `json:"config_permissions_secure,omitempty"`
	ServiceState                    string                            `json:"service_state,omitempty"`
	ServiceErrorCode                string                            `json:"service_error_code,omitempty"`
	ServiceError                    string                            `json:"service_error,omitempty"`
	ServiceLogPath                  string                            `json:"service_log_path,omitempty"`
	Repairs                         []doctorRepairResult              `json:"repairs,omitempty"`
	SessionID                       string                            `json:"session_id,omitempty"`
	SessionMode                     string                            `json:"session_mode,omitempty"`
	PolicyProfile                   string                            `json:"policy_profile,omitempty"`
	ActiveModelAlias                string                            `json:"active_model_alias,omitempty"`
	ActiveProvider                  string                            `json:"active_provider,omitempty"`
	ActiveModel                     string                            `json:"active_model,omitempty"`
	MissingAPIKey                   bool                              `json:"missing_api_key,omitempty"`
	TokenSource                     string                            `json:"token_source,omitempty"`
	PersistedPlaintextToken         bool                              `json:"persisted_plaintext_token,omitempty"`
	SandboxRequestedBackend         string                            `json:"sandbox_requested_backend,omitempty"`
	SandboxResolvedBackend          string                            `json:"sandbox_resolved_backend,omitempty"`
	SandboxRoute                    string                            `json:"sandbox_route,omitempty"`
	SandboxFallbackReason           string                            `json:"sandbox_fallback_reason,omitempty"`
	SandboxIsolationIntact          bool                              `json:"sandbox_isolation_intact,omitempty"`
	SandboxInstallHint              string                            `json:"sandbox_install_hint,omitempty"`
	SandboxSetup                    *controlstatus.SandboxSetupStatus `json:"sandbox_setup,omitempty"`
	SandboxSetupRequired            bool                              `json:"sandbox_setup_required,omitempty"`
	SandboxSetupError               string                            `json:"sandbox_setup_error,omitempty"`
	SandboxSetupVersion             int                               `json:"sandbox_setup_version,omitempty"`
	SandboxSetupMarkerCurrent       bool                              `json:"sandbox_setup_marker_current,omitempty"`
	SandboxSetupMarkerReason        string                            `json:"sandbox_setup_marker_reason,omitempty"`
	SandboxSetupRunnerHash          string                            `json:"sandbox_setup_runner_hash,omitempty"`
	SandboxSetupPolicyHash          string                            `json:"sandbox_setup_policy_hash,omitempty"`
	SandboxSetupOfflineUser         string                            `json:"sandbox_setup_offline_user,omitempty"`
	SandboxSetupOnlineUser          string                            `json:"sandbox_setup_online_user,omitempty"`
	SandboxSetupOwnerUser           string                            `json:"sandbox_setup_owner_user,omitempty"`
	SandboxSetupReadRoots           int                               `json:"sandbox_setup_read_roots,omitempty"`
	SandboxSetupWriteRoots          int                               `json:"sandbox_setup_write_roots,omitempty"`
	SandboxSetupDenyRead            int                               `json:"sandbox_setup_deny_read,omitempty"`
	SandboxSetupDenyWrite           int                               `json:"sandbox_setup_deny_write,omitempty"`
	SandboxSecuritySummary          string                            `json:"sandbox_security_summary,omitempty"`
	SandboxGlobalSetupCurrent       bool                              `json:"sandbox_global_setup_current,omitempty"`
	SandboxGlobalSetupRequired      bool                              `json:"sandbox_global_setup_required,omitempty"`
	SandboxGlobalSetupReason        string                            `json:"sandbox_global_setup_reason,omitempty"`
	SandboxWorkspaceSetupCurrent    bool                              `json:"sandbox_workspace_setup_current,omitempty"`
	SandboxWorkspaceSetupRequired   bool                              `json:"sandbox_workspace_setup_required,omitempty"`
	SandboxWorkspaceSetupReason     string                            `json:"sandbox_workspace_setup_reason,omitempty"`
	SandboxWorkspaceSetupRoot       string                            `json:"sandbox_workspace_setup_root,omitempty"`
	SandboxWorkspaceSetupWriteRoots int                               `json:"sandbox_workspace_setup_write_roots,omitempty"`
	SandboxWorkspaceSetupPolicyHash string                            `json:"sandbox_workspace_setup_policy_hash,omitempty"`
	SandboxWorkspaceSetupUpdatedAt  time.Time                         `json:"sandbox_workspace_setup_updated_at,omitempty"`
	StorageDiagnostics              *gatewayapp.StoreDiagnostics      `json:"storage_diagnostics,omitempty"`
	HostExecution                   bool                              `json:"host_execution,omitempty"`
	FullAccessMode                  bool                              `json:"full_access_mode,omitempty"`
	HasActiveTurn                   bool                              `json:"has_active_turn,omitempty"`
	ActiveTurnCount                 int                               `json:"active_turn_count,omitempty"`
	ActiveTurnSessions              []string                          `json:"active_turn_sessions,omitempty"`
	Warnings                        []string                          `json:"warnings,omitempty"`
}

type doctorRepairResult struct {
	Code                     string `json:"code"`
	Status                   string `json:"status"`
	ConflictingWorkspaceKeys int    `json:"conflicting_workspace_keys,omitempty"`
	AffectedSessions         int    `json:"affected_sessions,omitempty"`
	RepairedSessions         int    `json:"repaired_sessions,omitempty"`
	RepairedTasks            int    `json:"repaired_tasks,omitempty"`
}

func doctorResultFromStartupFailure(storeDir string, mode productClientMode, err error) doctorResult {
	result := doctorResult{
		GoVersion:    runtime.Version(),
		GOOS:         runtime.GOOS,
		GOARCH:       runtime.GOARCH,
		ServiceState: "unavailable",
	}
	if mode == productClientModeRemote {
		result.ServiceError = "configured remote Control Host is unavailable"
		return result
	}
	result.StoreDir = filepath.Clean(storeDir)
	result.ConfigPath = filepath.Join(storeDir, "config.json")
	if diagnostics, diagnosticsErr := gatewayapp.InspectStoreDiagnostics(storeDir); diagnosticsErr == nil {
		annotateStartupStorageDiagnostics(&diagnostics, err)
		result.StorageDiagnostics = &diagnostics
	} else {
		result.Warnings = append(result.Warnings, "read-only Store diagnostics unavailable")
	}
	if mode == productClientModeManaged {
		detail := classifyManagedStartupFailure(err)
		result.ServiceErrorCode = detail.code
		result.ServiceError = detail.description
		result.ServiceLogPath = filepath.Join(productpaths.ServiceLogDir(storeDir), localHostLogFilename)
		return result
	}
	if cause := userFacingHostBlocker(err); cause != "" {
		result.ServiceError = cause
	} else {
		result.ServiceError = "configured Control Host is unavailable"
	}
	return result
}

func annotateStartupStorageDiagnostics(diagnostics *gatewayapp.StoreDiagnostics, startupErr error) {
	if diagnostics == nil || startupErr == nil {
		return
	}
	text := strings.ToLower(startupErr.Error())
	if strings.Contains(text, "memory data directory is already owned") {
		diagnostics.Memory.OwnerLockState = "held"
	}
}

type sandboxSetupDiagnostics struct {
	setup               controlstatus.SandboxSetupStatus
	present             bool
	required            bool
	err                 string
	version             int
	markerCurrent       bool
	markerReason        string
	runnerHash          string
	policyHash          string
	offlineUser         string
	onlineUser          string
	ownerUser           string
	readRoots           int
	writeRoots          int
	denyRead            int
	denyWrite           int
	globalCurrent       bool
	globalRequired      bool
	globalReason        string
	workspaceCurrent    bool
	workspaceRequired   bool
	workspaceReason     string
	workspaceRoot       string
	workspaceWriteRoots int
	workspacePolicyHash string
	workspaceUpdatedAt  time.Time
}

func writeDoctorResult(w io.Writer, format outputFormat, result doctorResult) error {
	switch format {
	case outputJSON:
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		return enc.Encode(result)
	default:
		_, err := fmt.Fprintln(w, formatDoctorResult(result))
		return err
	}
}

func doctorResultFromStatus(status controlstatus.StatusSnapshot) doctorResult {
	setup := sandboxSetupDiagnosticsFromStatus(status.SandboxStatus.Setup)
	var setupView *controlstatus.SandboxSetupStatus
	if setup.present {
		setupView = &setup.setup
	}
	policyProfile := strings.TrimSpace(status.Session.PolicyProfile)
	if policyProfile == "" && status.SandboxStatus.FullAccessMode {
		policyProfile = "danger-full-access"
	}
	return doctorResult{
		status:                          &status,
		GoVersion:                       firstNonEmptyString(status.Diagnostics.GoVersion, runtime.Version()),
		GOOS:                            firstNonEmptyString(status.Diagnostics.GOOS, runtime.GOOS),
		GOARCH:                          firstNonEmptyString(status.Diagnostics.GOARCH, runtime.GOARCH),
		StoreDir:                        strings.TrimSpace(status.Session.StoreDir),
		ConfigPath:                      strings.TrimSpace(status.Diagnostics.ConfigPath),
		ConfigDirMode:                   strings.TrimSpace(status.Diagnostics.ConfigDirMode),
		ConfigFileMode:                  strings.TrimSpace(status.Diagnostics.ConfigFileMode),
		ConfigDirSecure:                 status.Diagnostics.ConfigDirSecure,
		ConfigFileSecure:                status.Diagnostics.ConfigFileSecure,
		ConfigPermissionsSecure:         status.Diagnostics.ConfigPermissionsSecure,
		SessionID:                       strings.TrimSpace(status.Session.ID),
		SessionMode:                     strings.TrimSpace(status.Session.SessionMode),
		PolicyProfile:                   policyProfile,
		ActiveModelAlias:                firstNonEmptyString(status.ModelStatus.Alias, status.ModelStatus.Display),
		ActiveProvider:                  strings.TrimSpace(status.ModelStatus.Provider),
		ActiveModel:                     strings.TrimSpace(status.ModelStatus.Name),
		MissingAPIKey:                   status.ModelStatus.MissingAPIKey,
		TokenSource:                     strings.TrimSpace(status.Diagnostics.TokenSource),
		PersistedPlaintextToken:         status.Diagnostics.PersistedPlaintextToken,
		SandboxRequestedBackend:         strings.TrimSpace(status.SandboxStatus.RequestedBackend),
		SandboxResolvedBackend:          strings.TrimSpace(status.SandboxStatus.ResolvedBackend),
		SandboxRoute:                    strings.TrimSpace(status.SandboxStatus.Route),
		SandboxFallbackReason:           strings.TrimSpace(status.SandboxStatus.FallbackReason),
		SandboxIsolationIntact:          status.SandboxStatus.IsolationIntact(),
		SandboxInstallHint:              strings.TrimSpace(status.SandboxStatus.InstallHint),
		SandboxSetup:                    setupView,
		SandboxSetupRequired:            setup.required,
		SandboxSetupError:               setup.err,
		SandboxSetupVersion:             setup.version,
		SandboxSetupMarkerCurrent:       setup.markerCurrent,
		SandboxSetupMarkerReason:        setup.markerReason,
		SandboxSetupRunnerHash:          setup.runnerHash,
		SandboxSetupPolicyHash:          setup.policyHash,
		SandboxSetupOfflineUser:         setup.offlineUser,
		SandboxSetupOnlineUser:          setup.onlineUser,
		SandboxSetupOwnerUser:           setup.ownerUser,
		SandboxSetupReadRoots:           setup.readRoots,
		SandboxSetupWriteRoots:          setup.writeRoots,
		SandboxSetupDenyRead:            setup.denyRead,
		SandboxSetupDenyWrite:           setup.denyWrite,
		SandboxSecuritySummary:          strings.TrimSpace(status.SandboxStatus.SecuritySummary),
		SandboxGlobalSetupCurrent:       setup.globalCurrent,
		SandboxGlobalSetupRequired:      setup.globalRequired,
		SandboxGlobalSetupReason:        setup.globalReason,
		SandboxWorkspaceSetupCurrent:    setup.workspaceCurrent,
		SandboxWorkspaceSetupRequired:   setup.workspaceRequired,
		SandboxWorkspaceSetupReason:     setup.workspaceReason,
		SandboxWorkspaceSetupRoot:       setup.workspaceRoot,
		SandboxWorkspaceSetupWriteRoots: setup.workspaceWriteRoots,
		SandboxWorkspaceSetupPolicyHash: setup.workspacePolicyHash,
		SandboxWorkspaceSetupUpdatedAt:  setup.workspaceUpdatedAt,
		HostExecution:                   status.SandboxStatus.HostExecution,
		FullAccessMode:                  status.SandboxStatus.FullAccessMode,
		HasActiveTurn:                   status.Runtime.Running,
		ActiveTurnCount:                 status.Runtime.ActiveJobs,
		ActiveTurnSessions:              append([]string(nil), status.Runtime.ActiveSessions...),
		Warnings:                        append([]string(nil), status.Diagnostics.Warnings...),
	}
}

// ReportedError signals a nonzero exit after the human-readable diagnostic has been printed.
type ReportedError struct{ Err error }

func (e *ReportedError) Error() string { return e.Err.Error() }
func (e *ReportedError) Unwrap() error { return e.Err }

func formatDoctorResult(report doctorResult) string {
	var lines []string
	if report.status != nil {
		status := *report.status
		status.Diagnostics.Warnings = report.Warnings
		lines = append(lines, headless.FormatDoctorReport(status, report.SandboxRepair))
	} else {
		lines = append(lines, "Doctor · Control Host unavailable", "", report.ServiceError)
		if report.ServiceLogPath != "" {
			lines = append(lines, "Inspect the service log: "+report.ServiceLogPath)
		} else if report.ServiceError != "" {
			lines = append(lines, "Check the configured Control Host address and connection.")
		}
		if storage := report.StorageDiagnostics; storage != nil {
			for _, advice := range storage.RecoveryAdvice {
				if strings.HasPrefix(advice, "inspect ") {
					lines = append(lines, advice)
				}
			}
		}
		lines = append(lines, report.Warnings...)
	}
	for _, repair := range report.Repairs {
		lines = append(lines, fmt.Sprintf("Repair: %s (%s) · %d sessions, %d tasks repaired", repair.Code, repair.Status, repair.RepairedSessions, repair.RepairedTasks))
	}
	return strings.Join(lines, "\n")
}

func sandboxSetupDiagnosticsFromStatus(status controlstatus.SandboxSetupStatus) sandboxSetupDiagnostics {
	setup := controlstatus.CloneSandboxSetupStatus(status)
	global, _ := setup.Check("global")
	workspace, _ := setup.Check("workspace")
	return sandboxSetupDiagnostics{
		setup:               setup,
		present:             setup.Required || strings.TrimSpace(setup.Error) != "" || len(setup.Details) > 0 || len(setup.Counts) > 0 || len(setup.Checks) > 0,
		required:            setup.Required,
		err:                 firstNonEmptyString(setup.Error, global.Error, workspace.Error),
		version:             global.Version,
		markerCurrent:       global.Current,
		markerReason:        strings.TrimSpace(global.Reason),
		runnerHash:          strings.TrimSpace(global.Details["runner_hash"]),
		policyHash:          firstNonEmptyString(global.Details["policy_hash"], workspace.Details["policy_hash"]),
		offlineUser:         strings.TrimSpace(global.Details["offline_user"]),
		onlineUser:          strings.TrimSpace(global.Details["online_user"]),
		ownerUser:           strings.TrimSpace(global.Details["owner_user"]),
		readRoots:           workspace.Counts["read_roots"],
		writeRoots:          workspace.Counts["write_roots"],
		denyRead:            workspace.Counts["deny_read"],
		denyWrite:           workspace.Counts["deny_write"],
		globalCurrent:       global.Current,
		globalRequired:      global.Required,
		globalReason:        strings.TrimSpace(global.Reason),
		workspaceCurrent:    workspace.Current,
		workspaceRequired:   workspace.Required,
		workspaceReason:     strings.TrimSpace(workspace.Reason),
		workspaceRoot:       strings.TrimSpace(workspace.Root),
		workspaceWriteRoots: workspace.Counts["write_roots"],
		workspacePolicyHash: strings.TrimSpace(workspace.Details["policy_hash"]),
		workspaceUpdatedAt:  workspace.UpdatedAt,
	}
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
