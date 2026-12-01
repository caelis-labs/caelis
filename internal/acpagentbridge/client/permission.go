package client

import (
	"fmt"
	"strings"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/approval"
)

func validatePermissionRequest(req RequestPermissionRequest) error {
	if err := req.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(string(req.SessionId)) == "" {
		return fmt.Errorf("sessionId is required")
	}
	if strings.TrimSpace(string(req.ToolCall.ToolCallId)) == "" {
		return fmt.Errorf("toolCall.toolCallId is required")
	}
	options := make([]approval.Option, 0, len(req.Options))
	for _, option := range req.Options {
		options = append(options, approval.Option{
			ID:   string(option.OptionId),
			Name: option.Name,
			Kind: string(option.Kind),
		})
	}
	return approval.ValidateACPOptions(options)
}

// DenyPermission selects an offered single-use rejection. Without such a
// choice, return a non-granting outcome rather than invent an option ID or
// persisting a rejection the user did not choose.
func DenyPermission(req RequestPermissionRequest) RequestPermissionResponse {
	for _, option := range req.Options {
		if option.Kind == acpsdk.PermissionOptionKindRejectOnce {
			return RequestPermissionResponse{Outcome: acpsdk.NewRequestPermissionOutcomeSelected(option.OptionId)}
		}
	}
	return CancelledPermission()
}

// CancelledPermission ends an ACP permission request without a selection.
func CancelledPermission() RequestPermissionResponse {
	return RequestPermissionResponse{Outcome: acpsdk.NewRequestPermissionOutcomeCancelled()}
}
