package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"
)

type draftClient struct {
	client       *Client
	peer         *v2.ClientSideConnection
	capabilities *v2.SessionCapabilities
	mu           sync.Mutex
	sessions     map[string]*draftSession
	loginMethods map[string]bool
	cacheBytes   int
	failure      error
}

type draftSession struct {
	active         bool
	stateKnown     bool
	prompt         *draftPromptCall
	replayEnd      func() error
	replayComplete bool
	messages       map[string]*draftMessage
	terminals      map[string]*draftTerminal
	tools          map[string]*draftTool
	narrativeKey   string
	usageSize      uint64
	usageUsed      uint64
	cost           json.RawMessage
	costCacheBytes int
	cacheBytes     int
}

func newDraftClient(client *Client) *draftClient {
	return &draftClient{client: client, sessions: make(map[string]*draftSession)}
}

func (d *draftClient) sessionLocked(id string) *draftSession {
	s := d.sessions[id]
	if s == nil {
		s = &draftSession{stateKnown: true, messages: make(map[string]*draftMessage), terminals: make(map[string]*draftTerminal)}
		d.sessions[id] = s
	}
	return s
}

// ensureSessionLocked is the only externally driven Session allocation path.
// Keep identity limits at admission as well as notification ingress.
func (d *draftClient) ensureSessionLocked(id string) (*draftSession, error) {
	if len(id) > 4096 || strings.TrimSpace(id) == "" {
		return nil, errors.New("acp draft: Session identity exceeds bridge limit")
	}
	if session := d.sessions[id]; session != nil {
		return session, nil
	}
	if len(d.sessions) >= draftMaxSessions {
		return nil, errors.New("acp draft: retained Session limit exceeded")
	}
	baseline := len(id) + 512
	if d.cacheBytes+baseline > draftMaxClientCacheBytes {
		return nil, errors.New("acp draft: retained display cache byte limit exceeded")
	}
	session := d.sessionLocked(id)
	session.cacheBytes = baseline
	d.cacheBytes += baseline
	return session, nil
}

func (d *draftClient) failureCause() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.failure
}

func (d *draftClient) initialize(response v2.InitializeResponse) (InitializeResponse, error) {
	var caps AgentCapabilities
	if capabilities := response.Capabilities.Session; capabilities != nil {
		caps.LoadSession = true
		caps.SessionCapabilities = map[string]json.RawMessage{"resume": json.RawMessage(`{}`), "list": json.RawMessage(`{}`), "close": json.RawMessage(`{}`)}
		if prompt := capabilities.Prompt; prompt != nil {
			caps.PromptCapabilities = acpsdk.PromptCapabilities{Image: prompt.Image != nil, Audio: prompt.Audio != nil, EmbeddedContext: prompt.EmbeddedContext != nil}
		}
		if mcp := capabilities.Mcp; mcp != nil {
			caps.McpCapabilities.Http = mcp.Http != nil
		}
	}
	methods, loginMethods, err := draftAuthMethods(response.AuthMethods)
	if err != nil {
		return InitializeResponse{}, err
	}
	d.mu.Lock()
	d.loginMethods = loginMethods
	d.capabilities = response.Capabilities.Session
	d.mu.Unlock()
	return InitializeResponse{ProtocolVersion: 2, AgentCapabilities: caps, AgentInfo: &Implementation{Name: response.Info.Name, Version: response.Info.Version, Title: stringValue(response.Info.Title)}, AuthMethods: methods}, nil
}

func (d *draftClient) requireSession() error {
	if d.capabilities == nil {
		return errors.New("acp v2: peer did not advertise Session methods")
	}
	return nil
}

func (d *draftClient) configuredMCPServers() ([]v2.McpServer, error) {
	if err := d.requireSession(); err != nil {
		return nil, err
	}
	capability := d.capabilities.Mcp
	for _, server := range d.client.cfg.MCPServers {
		if capability == nil || (server.Stdio != nil && capability.Stdio == nil) || (server.Http != nil && capability.Http == nil) {
			return nil, errors.New("acp v2: peer did not advertise the configured MCP transport")
		}
	}
	return draftMCPServers(d.client.cfg.MCPServers)
}

// draftAuthMethods supplies the existing Host-private authentication owner
// with its maintained descriptor shape, while requests stay standard v2.
func draftAuthMethods(methods []v2.AuthMethod) ([]json.RawMessage, map[string]bool, error) {
	out := make([]json.RawMessage, 0, len(methods))
	loginMethods := make(map[string]bool)
	for _, method := range methods {
		var value any
		switch {
		case method.Agent != nil:
			m := method.Agent
			value = map[string]any{"id": m.MethodId, "name": m.Name, "description": m.Description, "type": "agent"}
			loginMethods[string(m.MethodId)] = true
		case method.Terminal != nil:
			m := method.Terminal
			env := make(map[string]string, len(m.Env))
			for _, variable := range m.Env {
				if _, exists := env[variable.Name]; exists {
					return nil, nil, errors.New("acp draft: duplicate terminal auth environment variable")
				}
				env[variable.Name] = variable.Value
			}
			value = map[string]any{"id": m.MethodId, "name": m.Name, "description": m.Description, "type": "terminal", "args": m.Args, "env": env}
		default:
			value = method
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, raw)
	}
	return out, loginMethods, nil
}

func draftConvert[T any](value any) (T, error) {
	var out T
	raw, err := json.Marshal(value)
	if err != nil {
		return out, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	err = decoder.Decode(&out)
	return out, err
}

// draftMCPServers retains the stable Host-private declaration while emitting
// only the selected draft's standard transports. No unsupported transport is
// silently discarded and no server credentials leave their existing owner.
func draftMCPServers(servers []acpsdk.McpServer) ([]v2.McpServer, error) {
	out := make([]v2.McpServer, 0, len(servers))
	for _, server := range servers {
		if server.Sse != nil {
			return nil, errors.New("acp draft: SSE MCP transport has no standard equivalent in the selected ACP draft")
		}
		raw, err := json.Marshal(server)
		if err != nil {
			return nil, err
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
		if server.Stdio != nil {
			fields["type"] = json.RawMessage(`"stdio"`)
		}
		raw, err = json.Marshal(fields)
		if err != nil {
			return nil, err
		}
		var converted v2.McpServer
		if err := json.Unmarshal(raw, &converted); err != nil {
			return nil, err
		}
		if err := converted.Validate(); err != nil {
			return nil, err
		}
		out = append(out, converted)
	}
	return out, nil
}

func (d *draftClient) newSession(ctx context.Context, cwd string) (NewSessionResponse, error) {
	mcp, err := d.configuredMCPServers()
	if err != nil {
		return NewSessionResponse{}, err
	}
	response, err := d.peer.NewSession(ctx, v2.NewSessionRequest{Cwd: v2.AbsolutePath(cwd), McpServers: mcp})
	if err != nil {
		return NewSessionResponse{}, err
	}
	if strings.TrimSpace(string(response.SessionId)) == "" {
		return NewSessionResponse{}, errors.New("acp draft: empty Session identity")
	}
	if d.client.cfg.MCPGrant != nil {
		if err := d.client.cfg.MCPGrant.Bind(string(response.SessionId)); err != nil {
			return NewSessionResponse{}, err
		}
	}
	return NewSessionResponse{SessionID: string(response.SessionId), ConfigOptions: draftConfigOptions(response.ConfigOptions)}, nil
}

func (d *draftClient) resumeRequest(sessionID, cwd string, replay bool) (v2.ResumeSessionRequest, error) {
	mcp, err := d.configuredMCPServers()
	if err != nil {
		return v2.ResumeSessionRequest{}, err
	}
	request := v2.ResumeSessionRequest{SessionId: v2.SessionId(sessionID), Cwd: v2.AbsolutePath(cwd), McpServers: mcp}
	if replay {
		request.ReplayFrom = &v2.ReplayFrom{Start: &v2.ReplayFromStartInline{Type: "start"}}
	}
	return request, nil
}

func (d *draftClient) resumeSession(ctx context.Context, sessionID, cwd string) (ResumeSessionResponse, error) {
	request, err := d.resumeRequest(sessionID, cwd, false)
	if err != nil {
		return ResumeSessionResponse{}, err
	}
	response, err := d.peer.ResumeSession(ctx, request)
	if err != nil {
		return ResumeSessionResponse{}, err
	}
	if d.client.cfg.MCPGrant != nil {
		if err := d.client.cfg.MCPGrant.Bind(sessionID); err != nil {
			return ResumeSessionResponse{}, err
		}
	}
	return ResumeSessionResponse{ConfigOptions: draftConfigOptions(response.ConfigOptions)}, nil
}

func (d *draftClient) loadSession(ctx context.Context, sessionID, cwd string, replayEnd func(context.Context) error) (LoadSessionResponse, error) {
	request, err := d.resumeRequest(sessionID, cwd, true)
	if err != nil {
		return LoadSessionResponse{}, err
	}
	end := sync.OnceValue(func() error {
		if replayEnd == nil {
			return nil
		}
		return replayEnd(ctx)
	})
	d.mu.Lock()
	session, err := d.ensureSessionLocked(sessionID)
	if err != nil {
		d.mu.Unlock()
		return LoadSessionResponse{}, err
	}
	if session.replayEnd != nil {
		d.mu.Unlock()
		return LoadSessionResponse{}, errors.New("acp draft: Session replay is already in progress")
	}
	session.replayEnd = end
	session.replayComplete = false
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		session.replayEnd = nil
		d.mu.Unlock()
	}()
	response, err := d.peer.ResumeSessionWithResponseHook(ctx, request, func(context.Context, v2.ResumeSessionResponse) error {
		d.mu.Lock()
		complete := session.replayComplete
		d.mu.Unlock()
		if !complete {
			return errors.New("acp v2: resume response arrived before replay_complete")
		}
		return end()
	})
	if err != nil {
		return LoadSessionResponse{}, err
	}
	if d.client.cfg.MCPGrant != nil {
		if err := d.client.cfg.MCPGrant.Bind(sessionID); err != nil {
			return LoadSessionResponse{}, err
		}
	}
	return LoadSessionResponse{ConfigOptions: draftConfigOptions(response.ConfigOptions)}, nil
}

func (d *draftClient) listSessions(ctx context.Context, request acpsdk.ListSessionsRequest) (acpsdk.ListSessionsResponse, error) {
	if err := d.requireSession(); err != nil {
		return acpsdk.ListSessionsResponse{}, err
	}
	converted, err := draftConvert[v2.ListSessionsRequest](request)
	if err != nil {
		return acpsdk.ListSessionsResponse{}, err
	}
	response, err := d.peer.ListSessions(ctx, converted)
	if err != nil {
		return acpsdk.ListSessionsResponse{}, err
	}
	return draftConvert[acpsdk.ListSessionsResponse](response)
}

func (d *draftClient) setConfig(ctx context.Context, sessionID, configID string, value any) (SetSessionConfigOptionResponse, error) {
	if err := d.requireSession(); err != nil {
		return SetSessionConfigOptionResponse{}, err
	}
	switch value.(type) {
	case string, bool:
	default:
		return SetSessionConfigOptionResponse{}, fmt.Errorf("acp client: unsupported config value %T", value)
	}
	request, err := draftConvert[v2.SetSessionConfigOptionRequest](map[string]any{"sessionId": sessionID, "configId": configID, "value": value, "type": func() string {
		if _, ok := value.(bool); ok {
			return "boolean"
		}
		return "id"
	}()})
	if err != nil {
		return SetSessionConfigOptionResponse{}, err
	}
	response, err := d.peer.SetSessionConfigOption(ctx, request)
	if err != nil {
		return SetSessionConfigOptionResponse{}, err
	}
	return SetSessionConfigOptionResponse{ConfigOptions: draftConfigOptions(response.ConfigOptions)}, nil
}

func draftConfigOptions(options []v2.SessionConfigOption) []SessionConfigOption {
	out := make([]SessionConfigOption, 0, len(options))
	for _, option := range options {
		raw, err := json.Marshal(option)
		if err != nil {
			continue
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			continue
		}
		fields["id"] = fields["configId"]
		delete(fields, "configId")
		var choices []map[string]json.RawMessage
		if json.Unmarshal(fields["options"], &choices) == nil {
			grouped := false
			for _, choice := range choices {
				if id := choice["groupId"]; id != nil {
					choice["group"] = id
					delete(choice, "groupId")
					grouped = true
				}
			}
			if grouped {
				normalized, err := json.Marshal(choices)
				if err != nil {
					continue
				}
				fields["options"] = normalized
			}
		}
		raw, err = json.Marshal(fields)
		if err != nil {
			continue
		}
		var normalized SessionConfigOption
		if json.Unmarshal(raw, &normalized) == nil {
			out = append(out, normalized)
		}
	}
	return out
}

func (d *draftClient) authenticate(ctx context.Context, methodID string) error {
	d.mu.Lock()
	allowed := d.loginMethods[methodID]
	d.mu.Unlock()
	if !allowed {
		return errors.New("acp draft: remote authentication method was not advertised")
	}
	request, err := draftConvert[v2.LoginAuthRequest](map[string]any{"methodId": methodID})
	if err != nil {
		return err
	}
	_, err = d.peer.LoginAuth(ctx, request)
	return err
}

func (d *draftClient) RequestPermission(ctx context.Context, request v2.RequestPermissionRequest) (v2.RequestPermissionResponse, error) {
	if d.client.cfg.OnDraftPermissionRequest == nil {
		return v2.RequestPermissionResponse{Outcome: v2.RequestPermissionOutcome{Cancelled: &v2.RequestPermissionOutcomeCancelled{Outcome: "cancelled"}}}, nil
	}
	if stream := d.client.stream; stream != nil && stream.InspectApproval != nil {
		ctx = context.WithValue(ctx, localApprovalReaderKey{}, stream.InspectApproval)
	}
	response, err := d.client.cfg.OnDraftPermissionRequest(ctx, request)
	if err != nil {
		return v2.RequestPermissionResponse{}, acpsdk.NewInternalError(map[string]any{"error": err.Error()})
	}
	if response.Outcome.Selected != nil {
		valid := false
		for _, option := range request.Options {
			if option.OptionId == response.Outcome.Selected.OptionId {
				valid = true
				break
			}
		}
		if !valid {
			return v2.RequestPermissionResponse{}, acpsdk.NewInvalidParams(map[string]any{"error": "permission response did not select an original option"})
		}
	}
	if err := response.Validate(); err != nil {
		return v2.RequestPermissionResponse{}, acpsdk.NewInvalidParams(map[string]any{"error": err.Error()})
	}
	return response, nil
}

func (d *draftClient) fail(err error) {
	d.mu.Lock()
	if d.failure == nil {
		d.failure = err
	}
	for _, session := range d.sessions {
		if session.prompt != nil {
			session.prompt.finishLocked(PromptResponse{}, err)
		}
	}
	d.mu.Unlock()
	_ = d.client.conn.Close()
}

func (d *draftClient) observeState(session *draftSession, state v2.StateUpdate) {
	d.mu.Lock()
	defer d.mu.Unlock()
	session.narrativeKey = ""
	wasActive := session.active
	session.active = state.Running != nil || state.RequiresAction != nil
	session.stateKnown = session.active || state.Idle != nil
	if call := session.prompt; wasActive && state.Idle != nil && call != nil && session.replayEnd == nil {
		call.settleObservedMessages(state.Idle.IdleStateUpdate)
	}
}
