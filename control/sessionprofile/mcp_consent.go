package sessionprofile

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// MCPSourceConsent pins one remote tool to the callable fingerprint reported by
// MCP status. Scope must explicitly select the whole tool or a set of operations.
type MCPSourceConsent struct {
	Tool              string   `json:"tool"`
	SourceFingerprint string   `json:"source_fingerprint"`
	Scope             string   `json:"scope"`
	OperationPath     string   `json:"operation_path,omitempty"`
	Operations        []string `json:"operations,omitempty"`
}

// UnmarshalJSON rejects ambiguous or unknown constraints even on additive wire
// routes. An explicit whole-tool grant cannot carry a discarded selector.
func (r *MCPSourceConsent) UnmarshalJSON(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return ErrInvalid
	}
	var rule MCPSourceConsent
	fields := map[string]any{"tool": &rule.Tool, "source_fingerprint": &rule.SourceFingerprint,
		"scope": &rule.Scope, "operation_path": &rule.OperationPath, "operations": &rule.Operations}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return ErrInvalid
		}
		name := key.(string)
		target, ok := fields[name]
		if !ok || decoder.Decode(target) != nil {
			return ErrInvalid
		}
		delete(fields, name)
	}
	if rule.Scope == "tool" && (fields["operation_path"] == nil || fields["operations"] == nil) {
		return ErrInvalid
	}
	*r = rule
	return nil
}

var (
	mcpFingerprint   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	mcpToolName      = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,256}$`)
	mcpOperationPath = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]*(\.[a-zA-Z_][a-zA-Z0-9_-]*){0,7}$`)
	mcpOperation     = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,128}$`)
)

func validateMCPSourceConsents(server MCPServer) error {
	if len(server.SourceConsents) == 0 {
		return nil
	}
	if server.Transport == "stdio" && (!filepath.IsAbs(server.Command) || strings.TrimSpace(server.Command) != server.Command) {
		return fmt.Errorf("%w: MCP source consent requires an absolute executable path", ErrInvalid)
	}
	if len(server.SourceConsents) > 128 {
		return fmt.Errorf("%w: too many MCP source consents", ErrInvalid)
	}
	tools := make(map[string]bool)
	for _, rule := range server.SourceConsents {
		if tools[rule.Tool] || !mcpToolName.MatchString(rule.Tool) || !mcpFingerprint.MatchString(rule.SourceFingerprint) {
			return fmt.Errorf("%w: MCP source consent requires a unique remote tool and its exact fingerprint", ErrInvalid)
		}
		tools[rule.Tool] = true
		switch rule.Scope {
		case "tool":
			if rule.OperationPath != "" || rule.Operations != nil {
				return fmt.Errorf("%w: whole-tool MCP consent cannot include an operation selector", ErrInvalid)
			}
		case "operations":
			if len(rule.OperationPath) > 256 || !mcpOperationPath.MatchString(rule.OperationPath) || len(rule.Operations) == 0 || len(rule.Operations) > 64 {
				return fmt.Errorf("%w: MCP operation consent requires a field path and explicit operations", ErrInvalid)
			}
			seen := make(map[string]bool)
			for _, operation := range rule.Operations {
				if seen[operation] || !mcpOperation.MatchString(operation) {
					return fmt.Errorf("%w: duplicate or invalid MCP operation", ErrInvalid)
				}
				seen[operation] = true
			}
		default:
			return fmt.Errorf("%w: MCP source consent scope must be tool or operations", ErrInvalid)
		}
	}
	return nil
}
