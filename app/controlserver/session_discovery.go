package controlserver

import (
	"net/http"
	"slices"

	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/sessionprofile"
)

func sessionServerInfo(info appserver.ServerInfo, services appserver.AppServerServices) appserver.ServerInfo {
	info = normalizeServerInfo(info)
	if services.Shell != nil && !slices.Contains(info.Capabilities, appserver.CapabilityShellExecution) {
		info.Capabilities = append(info.Capabilities, appserver.CapabilityShellExecution)
	}
	if workbench, ok := services.Sessions.(appserver.SessionWorkbenchService); ok && workbench.HasSessionWorkbench() && !slices.Contains(info.Capabilities, appserver.CapabilitySessionWorkbench) {
		info.Capabilities = append(info.Capabilities, appserver.CapabilitySessionWorkbench)
	}
	if pins, ok := services.Sessions.(appserver.SessionPinService); ok && pins.HasSessionWorkbench() && !slices.Contains(info.Capabilities, appserver.CapabilitySessionPins) {
		info.Capabilities = append(info.Capabilities, appserver.CapabilitySessionPins)
	}
	if !slices.Contains(info.Capabilities, appserver.CapabilityIdleCommandAdmission) {
		info.Capabilities = append(info.Capabilities, appserver.CapabilityIdleCommandAdmission)
	}
	if !slices.Contains(info.Capabilities, appserver.CapabilitySessionInterrupt) {
		info.Capabilities = append(info.Capabilities, appserver.CapabilitySessionInterrupt)
	}
	if services.Experimental != nil && !slices.Contains(info.Capabilities, appserver.CapabilityExperimental) {
		info.Capabilities = append(info.Capabilities, appserver.CapabilityExperimental)
	}
	if !slices.Contains(info.Capabilities, appserver.CapabilityModelAuthStream) {
		info.Capabilities = append(info.Capabilities, appserver.CapabilityModelAuthStream)
	}
	if services.Configuration != nil && !slices.Contains(info.Capabilities, appserver.CapabilityChatGPTSignIn) {
		info.Capabilities = append(info.Capabilities, appserver.CapabilityChatGPTSignIn)
	}
	if services.Configuration != nil && !slices.Contains(info.Capabilities, appserver.CapabilityDeleteModels) {
		info.Capabilities = append(info.Capabilities, appserver.CapabilityDeleteModels)
	}
	if !slices.Contains(info.Capabilities, appserver.CapabilityExecutionConfiguration) {
		info.Capabilities = append(info.Capabilities, appserver.CapabilityExecutionConfiguration)
	}
	if !slices.Contains(info.Capabilities, appserver.CapabilityApprovalSubjects) {
		info.Capabilities = append(info.Capabilities, appserver.CapabilityApprovalSubjects)
	}
	if !slices.Contains(info.Capabilities, appserver.CapabilityDisplayReplacements) {
		info.Capabilities = append(info.Capabilities, appserver.CapabilityDisplayReplacements)
	}
	if services.SessionProfiles != nil {
		for _, capability := range services.SessionProfiles.Capabilities() {
			found := false
			for _, existing := range info.Capabilities {
				found = found || existing == capability
			}
			if !found {
				info.Capabilities = append(info.Capabilities, capability)
			}
		}
		if services.Terminal != nil && !slices.Contains(info.Capabilities, appserver.CapabilityTerminalObservation) {
			info.Capabilities = append(info.Capabilities, appserver.CapabilityTerminalObservation)
		}
		if services.Terminal != nil && !slices.Contains(info.Capabilities, appserver.CapabilityTerminalWait) {
			info.Capabilities = append(info.Capabilities, appserver.CapabilityTerminalWait)
		}
		if services.Terminal != nil && !slices.Contains(info.Capabilities, appserver.CapabilityTerminalControl) {
			info.Capabilities = append(info.Capabilities, appserver.CapabilityTerminalControl)
		}
	}
	return info
}

func (s *Server) requireSessionScope(w http.ResponseWriter, r *http.Request) (appserver.Principal, sessionprofile.Scope, bool) {
	p, ok := s.requirePrincipal(w, r)
	if !ok {
		return p, sessionprofile.Scope{}, false
	}
	scope, err := appserver.SessionScope(p)
	if err != nil {
		writeJSONResult(w, nil, err)
		return p, scope, false
	}
	return p, scope, true
}
