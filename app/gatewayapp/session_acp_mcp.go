package gatewayapp

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	acp "github.com/caelis-labs/acp-go-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
	"github.com/caelis-labs/caelis/control/collaboration"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	"github.com/caelis-labs/caelis/internal/workspaceidentity"
)

func validateSessionMCPDeclarations(profile sessionprofile.Profile) error {
	_, err := sessionACPDeclarations(profile.MCPServers, profile.Workspace.CWD)
	return err
}

// sessionACPDeclarations translates only the public, authorized Session list.
func sessionACPDeclarations(servers []sessionprofile.MCPServer, cwd string) ([]acp.McpServer, error) {
	declared := make([]acp.McpServer, 0, len(servers))
	prefixes := []string{mcp.ServerToolNamePrefix(collaboration.MCPServerName)}
	for _, server := range servers {
		if len(server.SourceConsents) != 0 {
			return nil, errorcode.New(errorcode.Unsupported, "MCP source consent requires a native driver")
		}
		prefix := mcp.ServerToolNamePrefix(server.Name)
		for _, existing := range prefixes {
			if strings.HasPrefix(prefix, existing) || strings.HasPrefix(existing, prefix) {
				return nil, errorcode.New(errorcode.InvalidArgument, fmt.Sprintf("Session MCP server %q conflicts with another ACP server name", server.Name))
			}
		}
		prefixes = append(prefixes, prefix)
		switch server.Transport {
		case mcp.TransportStdio:
			workDir, err := workspaceidentity.CanonicalDirectory(server.WorkDir)
			if err != nil {
				return nil, errorcode.Wrap(errorcode.InvalidArgument, fmt.Sprintf("resolve stdio MCP server %q working directory", server.Name), err)
			}
			sessionDir, err := workspaceidentity.CanonicalDirectory(cwd)
			if err != nil || workDir != sessionDir {
				return nil, errorcode.New(errorcode.Unsupported, fmt.Sprintf("stdio MCP server %q must use the Session working directory for ACP", server.Name))
			}
			command := strings.TrimSpace(server.Command)
			if !filepath.IsAbs(command) && strings.ContainsAny(command, `/\`) {
				command = filepath.Join(workDir, command)
			}
			executable, err := exec.LookPath(command)
			if err != nil || !filepath.IsAbs(executable) {
				return nil, errorcode.New(errorcode.InvalidArgument, fmt.Sprintf("stdio MCP server %q has no resolvable absolute executable", server.Name))
			}
			declared = append(declared, acp.McpServer{Stdio: &acp.McpServerStdio{
				Name: server.Name, Command: executable, Args: append([]string{}, server.Args...), Env: []acp.EnvVariable{},
			}})
		case mcp.TransportStreamableHTTP:
			declared = append(declared, acp.McpServer{Http: &acp.McpServerHttpInline{Type: "http", Name: server.Name, Url: server.URL, Headers: []acp.HttpHeader{}}})
		case mcp.TransportSSE:
			declared = append(declared, acp.McpServer{Sse: &acp.McpServerSseInline{Type: "sse", Name: server.Name, Url: server.URL, Headers: []acp.HttpHeader{}}})
		default:
			return nil, errorcode.New(errorcode.Unsupported, fmt.Sprintf("unavailable transport for Session MCP server %q", server.Name))
		}
	}
	return declared, nil
}
