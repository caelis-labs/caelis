package gatewayapp

import (
	"context"
	"errors"
	"slices"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/toolpolicy"
)

func (s *controlCommandBackend) executePolicyRuleCommand(ctx context.Context, action appserver.Action, req appserver.PolicyRuleRequest) (appserver.CommandResult, error) {
	if action != appserver.ActionPolicyRule {
		return appserver.CommandResult{}, configurationRejectedError(errorcode.New(errorcode.InvalidArgument, "policy rule request/action mismatch"))
	}
	if s == nil || s.composition == nil || s.composition.authorities.store == nil {
		return appserver.CommandResult{}, errors.New("policy configuration is unavailable")
	}
	doc, result, err := s.loadConfigurationCommand(ctx, req.ExpectedRevision)
	if err != nil {
		return result, classifyConfigurationPreEffectError(err)
	}
	rules, err := toolpolicy.SetRule(doc.PolicyRules, req.Rule, req.Remove)
	if err != nil {
		return result, configurationRejectedError(errorcode.Wrap(errorcode.InvalidArgument, "invalid policy rule", err))
	}
	if slices.Equal(rules, doc.PolicyRules) {
		return result, nil
	}
	doc.PolicyRules = rules
	saved, err := s.composition.authorities.store.CompareAndSave(ctx, doc)
	result.Revision = configurationErrorRevision(err, saved.ConfigurationRevision)
	if err != nil {
		// Preserve the committed revision for exact RuleID/operation readback.
		// An uncertain write cannot authorize the pending tool invocation.
		return result, classifyConfigurationEffectError(err)
	}
	return result, nil
}
