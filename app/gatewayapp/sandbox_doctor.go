package gatewayapp

import (
	"context"
	"errors"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	"github.com/caelis-labs/caelis/control/workspacetrust"
)

func (s *controlCommandBackend) executeSandboxDoctor(ctx context.Context, principal appserver.Principal, req appserver.SandboxRequest) (appserver.CommandResult, error) {
	doc, err := s.composition.authorities.store.LoadForUpdate(ctx, req.ExpectedRevision)
	result := configurationCommandResult(doc.ConfigurationRevision)
	if err != nil {
		return result, classifyConfigurationPreEffectError(err)
	}
	target, err := s.sandboxDoctorTarget(ctx, principal, doc, req)
	if err != nil {
		return result, configurationRejectedError(err)
	}
	repairer, ok := target.Runtime.(sandbox.VerifiedRepairRuntime)
	if !ok || sandbox.CanonicalBackend(sandbox.SelectionStatus(target.Runtime).ResolvedBackend) != sandbox.BackendWindows {
		err := errorcode.New(errorcode.FailedPrecondition, "gatewayapp: addressed workspace has no Windows sandbox to repair")
		return result, configurationRejectedError(errors.Join(err, target.Close()))
	}
	if err := ctx.Err(); err != nil {
		return result, configurationRejectedError(errors.Join(err, target.Close()))
	}
	proof, repairErr := repairer.RepairAndVerify(ctx)
	if repairErr == nil {
		result.SandboxRepair = &proof
	}
	return result, classifyConfigurationEffectError(errors.Join(repairErr, target.Close()))
}

type sandboxDoctorTarget struct {
	Runtime sandbox.Runtime
	Close   func() error
}

func (s *controlCommandBackend) sandboxDoctorTarget(ctx context.Context, principal appserver.Principal, doc AppConfig, req appserver.SandboxRequest) (sandboxDoctorTarget, error) {
	if req.RepairSessionID == "" {
		if req.RepairWorkspace == nil {
			return sandboxDoctorTarget{}, errorcode.New(errorcode.InvalidArgument, "gatewayapp: sandbox repair requires an address")
		}
		target, err := s.selectSandboxLifecycleTarget(doc, req.RepairWorkspace)
		return sandboxDoctorTarget{Runtime: target.Runtime, Close: target.Close}, err
	}
	service := ControlRuntimeService{registry: s.runtimeRegistry(), sessions: s.composition.sessions, sessionProfiles: s.composition.authorities.sessionProfiles}
	lease, err := service.Acquire(ctx, principal, appserver.ActionSessionInspect, req.RepairSessionID, false)
	if err != nil {
		return sandboxDoctorTarget{}, err
	}
	closeLease := func() error { return lease.Close(context.Background()) }
	workspace := lease.Workspace()
	if !s.canRepairSandboxWorkspace(doc, workspace) {
		err := errorcode.New(errorcode.PermissionDenied, "gatewayapp: sandbox repair requires a trusted workspace")
		return sandboxDoctorTarget{}, errors.Join(err, closeLease())
	}
	lease.runtime.mu.RLock()
	exec := lease.runtime.exec
	lease.runtime.mu.RUnlock()
	if exec == nil {
		binding, err := s.composition.authorities.sessionProfiles.BindingForActiveSession(ctx, lease.session)
		if err != nil && !errors.Is(err, sessionprofile.ErrNotFound) {
			return sandboxDoctorTarget{}, errors.Join(err, closeLease())
		}
		if err == nil && binding.Profile.Execution == "workspace-write" {
			runtime, err := newApplicationExecutionRuntime(workspace.CWD, s.composition.authorities.storeDir,
				s.composition.authorities.sandboxHostAuthorityDir, binding.Profile, lease.session.ExecutionConfig)
			if err != nil {
				return sandboxDoctorTarget{}, errors.Join(err, closeLease())
			}
			return sandboxDoctorTarget{Runtime: runtime.Runtime, Close: func() error {
				return errors.Join(runtime.Close(), closeLease())
			}}, nil
		}
	}
	return sandboxDoctorTarget{Runtime: nativeSandboxRuntime(exec), Close: closeLease}, nil
}

func nativeSandboxRuntime(exec sandbox.Runtime) sandbox.Runtime {
	if application, ok := exec.(*applicationExecutionRuntime); ok {
		return application.Runtime
	}
	return exec
}

func (s *runtimeComposition) recoverPendingSandbox() {
	s.mu.RLock()
	exec := s.exec
	s.mu.RUnlock()
	if recoverer, ok := nativeSandboxRuntime(exec).(sandbox.PendingRecoveryRuntime); ok {
		recoverer.RecoverPending(s.authorities.lifecycleCtx)
	}
}

func (s *controlCommandBackend) canRepairSandboxWorkspace(doc AppConfig, workspace session.WorkspaceRef) bool {
	return sameWorkspaceCWD(workspace.CWD, s.composition.workspace.CWD) ||
		workspacetrust.Lookup(doc.WorkspaceTrust, workspace.CWD) == workspacetrust.Trusted
}
