package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxHostMetadataBytes = 32 << 10

type outputMetaKey struct{}

// WithJSONOutput requests typed JSON output for MCP tool calls on the returned context.
// The trusted caller selects a namespaced extension key supported by the tool.
func WithJSONOutput(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, outputMetaKey{}, key)
}

func callMeta(ctx context.Context) (mcpsdk.Meta, error) {
	key, _ := ctx.Value(outputMetaKey{}).(string)
	if key == "" {
		return nil, nil
	}
	if !extensionMetaKey(key) {
		return nil, fmt.Errorf("MCP JSON output requires a non-reserved namespaced extension key")
	}
	return mcpsdk.Meta{key: "json"}, nil
}

// Standard protocol data (including SDK-injected serverInfo and progress
// tokens) already has its own owner and is not a durable tool receipt.
func extensionMetaKey(key string) bool {
	prefix, name, found := strings.Cut(key, "/")
	if !found || prefix == "" || name == "" || len(key) > 256 {
		return false
	}
	for label := range strings.SplitSeq(strings.ToLower(prefix), ".") {
		if label == "mcp" || label == "modelcontextprotocol" {
			return false
		}
	}
	return true
}

func hostResultMeta(meta mcpsdk.Meta) map[string]json.RawMessage {
	if len(meta) == 0 {
		return nil
	}
	// Do not allow an optional extension to fail an already-executed call.
	// Allocate deterministically when a server returns more than the budget.
	keys := make([]string, 0, len(meta))
	for key := range meta {
		if extensionMetaKey(key) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	out := make(map[string]json.RawMessage)
	budget := maxHostMetadataBytes - 2 // braces
	for _, key := range keys {
		keyJSON, _ := json.Marshal(key)
		raw, err := json.Marshal(meta[key])
		size := len(keyJSON) + len(raw) + 2 // colon and optional comma
		if err != nil || size > budget {
			continue
		}
		budget -= size
		out[key] = raw
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
