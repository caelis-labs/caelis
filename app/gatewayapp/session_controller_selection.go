package gatewayapp

import (
	"context"
	"crypto/rand"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/placement"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/modelprofile"
	"github.com/caelis-labs/caelis/control/sessionprofile"
)

// initialSessionController freezes an ACP-backed Host default into a dormant
// durable binding. The first Turn activates or resumes the external endpoint;
// provider-backed defaults continue to let Runtime install the kernel owner.
func (s *runtimeComposition) initialSessionController(ctx context.Context) (session.ControllerBinding, error) {
	if s == nil || s.process == nil {
		return session.ControllerBinding{}, nil
	}
	runtimeCfg := s.runtimeProcessSnapshot().runtime
	profileID := modelprofile.NormalizeID(runtimeCfg.ModelProfileID)
	profile, ok := s.cachedModelProfile(profileID)
	if !ok {
		snapshot, err := s.placementSnapshot(ctx)
		if err != nil {
			return session.ControllerBinding{}, err
		}
		profile, ok = modelprofile.Lookup(snapshot.placement.Profiles, profileID)
	}
	if !ok || profile.Kind() != modelprofile.BackendACP {
		return session.ControllerBinding{}, nil
	}
	frozen, err := s.resolveACPController(ctx, profile.ID, runtimeCfg.ModelProfileEffort, runtimeCfg.ModelFastMode)
	if err != nil {
		return session.ControllerBinding{}, err
	}
	return dormantACPControllerBinding(frozen, "default_profile", time.Now()), nil
}

func isACPModelProfile(selector string) bool {
	return strings.HasPrefix(modelprofile.NormalizeID(selector), "acp:")
}

func (s *runtimeComposition) resolveACPController(ctx context.Context, selector, effort string, fast bool) (placement.Placement, error) {
	selected, found, err := s.resolveSessionModelProfile(ctx, selector, effort)
	if err != nil {
		return placement.Placement{}, err
	}
	if !found || selected.Profile.Kind() != modelprofile.BackendACP {
		return placement.Placement{}, errorcode.New(errorcode.InvalidArgument, "ACP model is not configured on this Host")
	}
	if _, standard := selected.Profile.WireSpeed("standard"); fast || standard {
		speed := "standard"
		if fast {
			speed = "fast"
		}
		return selected.Profile.ApplySpeed(selected.Placement, speed)
	}
	return selected.Placement, nil
}

func (s *runtimeComposition) resolveProfileACPController(ctx context.Context, profile sessionprofile.Profile) (placement.Placement, error) {
	if profile.ServiceTier != "" && profile.ServiceTier != "priority" {
		return placement.Placement{}, errorcode.New(errorcode.Unsupported, "unsupported ACP Session service tier")
	}
	return s.resolveACPController(ctx, profile.Model, profile.ReasoningEffort, profile.ServiceTier == "priority")
}

func dormantACPControllerBinding(frozen placement.Placement, source string, now time.Time) session.ControllerBinding {
	frozen = placement.Normalize(frozen)
	return session.ControllerBinding{
		Kind:         session.ControllerKindACP,
		ControllerID: strings.TrimSpace(frozen.Agent),
		AgentName:    strings.TrimSpace(frozen.Agent),
		Label:        strings.TrimSpace(frozen.Agent),
		Placement:    frozen,
		EpochID:      "control-acp-" + strings.ToLower(rand.Text()),
		AttachedAt:   now,
		Source:       strings.TrimSpace(source),
	}
}

func initialKernelControllerBinding(source string) session.ControllerBinding {
	return session.ControllerBinding{
		Kind:         session.ControllerKindKernel,
		ControllerID: "sdk-kernel",
		AgentName:    "local",
		Label:        "SDK Kernel",
		EpochID:      "control-kernel-" + strings.ToLower(rand.Text()),
		AttachedAt:   time.Now(),
		Source:       strings.TrimSpace(source),
	}
}
