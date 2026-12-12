package assembly

import (
	"context"
	"fmt"
	"slices"
	"strings"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	assembly "github.com/caelis-labs/caelis/internal/controlassembly"
)

// SelectionStore is the Session authority for assembly-backed choices.
type SelectionStore interface {
	session.StateStore
	Session(context.Context, session.SessionRef) (session.Session, error)
}

// ProviderConfig binds declared modes and configuration to one Session store.
type ProviderConfig struct {
	Assembly assembly.ResolvedAssembly
	Sessions SelectionStore
	AppName  string
	UserID   string
}

// ModeProvider is a declared set of Session modes backed by a single store.
type ModeProvider interface {
	SessionModes(context.Context, session.Session) (*acpsdk.SessionModeState, error)
	SetSessionMode(context.Context, acpsdk.SetSessionModeRequest) (acpsdk.SetSessionModeResponse, error)
}

// ConfigProvider reads and selects options from the same declaration.
type ConfigProvider interface {
	SessionConfigOptions(context.Context, session.Session) ([]acpsdk.SessionConfigOption, error)
	SetSessionConfigOption(context.Context, acpsdk.SetSessionConfigOptionRequest) (acpsdk.SetSessionConfigOptionResponse, error)
}

// Providers leaves undeclared capabilities nil. Product presentation accepts
// only the read methods. Direct-runtime conformance also uses the setters.
type Providers struct {
	Modes  ModeProvider
	Config ConfigProvider
}

// ProvidersFromAssembly exposes only capabilities backed by declarations and
// a Session store. Product writes go through AppServer. The direct-runtime ACP
// fixture uses the writers below against the same revisioned Session state.
func ProvidersFromAssembly(cfg ProviderConfig) Providers {
	if cfg.Sessions == nil {
		return Providers{}
	}
	store := selections{cfg.Sessions, strings.TrimSpace(cfg.AppName), strings.TrimSpace(cfg.UserID)}
	var providers Providers
	if modes := newModeProvider(cfg.Assembly.Modes, store); modes != nil {
		providers.Modes = modes
	}
	if configs := newConfigProvider(cfg.Assembly.Configs, store); configs != nil {
		providers.Config = configs
	}
	return providers
}

type selections struct {
	sessions SelectionStore
	appName  string
	userID   string
}

func (s selections) ref(ref session.SessionRef) session.SessionRef {
	ref = session.NormalizeSessionRef(ref)
	if ref.AppName == "" {
		ref.AppName = s.appName
	}
	if ref.UserID == "" {
		ref.UserID = s.userID
	}
	return ref
}

func (s selections) state(ctx context.Context, ref session.SessionRef) (map[string]any, error) {
	if strings.TrimSpace(ref.SessionID) == "" {
		return nil, nil
	}
	return s.sessions.SnapshotState(ctx, s.ref(ref))
}

func (s selections) update(ctx context.Context, id string, apply func(map[string]any) map[string]any) (session.Session, error) {
	active, err := s.sessions.Session(ctx, s.ref(session.SessionRef{SessionID: id}))
	if err != nil {
		return session.Session{}, err
	}
	return s.sessions.UpdateState(ctx, session.UpdateStateRequest{
		SessionRef:       active.SessionRef,
		ExpectedRevision: &active.Revision,
		MutationGuard:    session.ControlMutationGuard(session.ControlMutationPurposeConfiguration),
		Update: func(state map[string]any) (map[string]any, error) {
			return apply(state), nil
		},
	})
}

type modeProvider struct {
	selections
	available []acpsdk.SessionMode
	defaultID string
}

func newModeProvider(modes []assembly.ModeConfig, store selections) *modeProvider {
	available := make([]acpsdk.SessionMode, 0, len(modes))
	for _, one := range modes {
		id := strings.TrimSpace(one.ID)
		if id == "" {
			continue
		}
		mode := acpsdk.SessionMode{
			Id:   acpsdk.SessionModeId(id),
			Name: strings.TrimSpace(one.Name),
		}
		if description := strings.TrimSpace(one.Description); description != "" {
			mode.Description = &description
		}
		if mode.Name == "" {
			mode.Name = id
		}
		available = append(available, mode)
	}
	if len(available) == 0 {
		return nil
	}
	return &modeProvider{selections: store, available: available, defaultID: assembly.DefaultModeID(modes)}
}

func (p *modeProvider) SessionModes(ctx context.Context, active session.Session) (*acpsdk.SessionModeState, error) {
	state, err := p.state(ctx, active.SessionRef)
	if err != nil {
		return nil, err
	}
	currentID := assembly.CurrentModeID(state)
	if currentID == "" {
		currentID = p.defaultID
	}
	return &acpsdk.SessionModeState{
		AvailableModes: slices.Clone(p.available),
		CurrentModeId:  acpsdk.SessionModeId(currentID),
	}, nil
}

func (p *modeProvider) SetSessionMode(ctx context.Context, req acpsdk.SetSessionModeRequest) (acpsdk.SetSessionModeResponse, error) {
	sessionID := strings.TrimSpace(string(req.SessionId))
	modeID := strings.TrimSpace(string(req.ModeId))
	if sessionID == "" {
		return acpsdk.SetSessionModeResponse{}, fmt.Errorf("internal/acpagentbridge/assembly: session id is required")
	}
	if modeID == "" {
		return acpsdk.SetSessionModeResponse{}, fmt.Errorf("internal/acpagentbridge/assembly: mode id is required")
	}
	if !slices.ContainsFunc(p.available, func(mode acpsdk.SessionMode) bool { return string(mode.Id) == modeID }) {
		return acpsdk.SetSessionModeResponse{}, fmt.Errorf("internal/acpagentbridge/assembly: mode %q not found", modeID)
	}
	_, err := p.update(ctx, sessionID, func(state map[string]any) map[string]any {
		return assembly.SetCurrentModeID(state, modeID)
	})
	return acpsdk.SetSessionModeResponse{}, err
}

type configProvider struct {
	selections
	configs []assembly.ConfigOption
}

func newConfigProvider(configs []assembly.ConfigOption, store selections) *configProvider {
	out := make([]assembly.ConfigOption, 0, len(configs))
	for _, one := range configs {
		id := strings.TrimSpace(one.ID)
		if id == "" {
			continue
		}
		cfg := assembly.CloneConfigOption(one)
		cfg.ID = id
		cfg.Name = strings.TrimSpace(cfg.Name)
		cfg.Description = strings.TrimSpace(cfg.Description)
		cfg.Category = strings.TrimSpace(cfg.Category)
		cfg.DefaultValue = strings.TrimSpace(cfg.DefaultValue)
		for i, option := range cfg.Options {
			cfg.Options[i].Value = strings.TrimSpace(option.Value)
			cfg.Options[i].Name = strings.TrimSpace(option.Name)
			cfg.Options[i].Description = strings.TrimSpace(option.Description)
			if cfg.Options[i].Name == "" {
				cfg.Options[i].Name = cfg.Options[i].Value
			}
		}
		if len(cfg.Options) == 0 {
			continue
		}
		if cfg.Name == "" {
			cfg.Name = cfg.ID
		}
		out = append(out, cfg)
	}
	if len(out) == 0 {
		return nil
	}
	return &configProvider{selections: store, configs: out}
}

func (p *configProvider) SessionConfigOptions(ctx context.Context, active session.Session) ([]acpsdk.SessionConfigOption, error) {
	state, err := p.state(ctx, active.SessionRef)
	if err != nil {
		return nil, err
	}
	selected := assembly.CurrentConfigValues(state)
	out := make([]acpsdk.SessionConfigOption, 0, len(p.configs))
	for _, one := range p.configs {
		current, _ := one.SelectedOption(selected[one.ID])
		options := make(acpsdk.SessionConfigSelectOptionsUngrouped, 0, len(one.Options))
		for _, option := range one.Options {
			mapped := acpsdk.SessionConfigSelectOption{Value: acpsdk.SessionConfigValueId(option.Value), Name: option.Name}
			if description := strings.TrimSpace(option.Description); description != "" {
				mapped.Description = &description
			}
			options = append(options, mapped)
		}
		selectOption := acpsdk.SessionConfigOptionSelect{
			Type: "select", Id: acpsdk.SessionConfigId(one.ID), Name: one.Name,
			CurrentValue: acpsdk.SessionConfigValueId(current.Value),
			Options:      acpsdk.SessionConfigSelectOptions{Ungrouped: &options},
		}
		if description := strings.TrimSpace(one.Description); description != "" {
			selectOption.Description = &description
		}
		if category := strings.TrimSpace(one.Category); category != "" {
			typed := acpsdk.SessionConfigOptionCategory(category)
			selectOption.Category = &typed
		}
		out = append(out, acpsdk.SessionConfigOption{Select: &selectOption})
	}
	return out, nil
}

func (p *configProvider) SetSessionConfigOption(ctx context.Context, req acpsdk.SetSessionConfigOptionRequest) (acpsdk.SetSessionConfigOptionResponse, error) {
	if req.ValueId == nil {
		return acpsdk.SetSessionConfigOptionResponse{}, fmt.Errorf("internal/acpagentbridge/assembly: config value must be a string selection")
	}
	sessionID := strings.TrimSpace(string(req.ValueId.SessionId))
	configID := strings.TrimSpace(string(req.ValueId.ConfigId))
	if sessionID == "" {
		return acpsdk.SetSessionConfigOptionResponse{}, fmt.Errorf("internal/acpagentbridge/assembly: session id is required")
	}
	if configID == "" {
		return acpsdk.SetSessionConfigOptionResponse{}, fmt.Errorf("internal/acpagentbridge/assembly: config id is required")
	}
	index := slices.IndexFunc(p.configs, func(cfg assembly.ConfigOption) bool { return cfg.ID == configID })
	if index < 0 {
		return acpsdk.SetSessionConfigOptionResponse{}, fmt.Errorf("internal/acpagentbridge/assembly: config %q not found", configID)
	}
	value := strings.TrimSpace(string(req.ValueId.Value))
	if _, ok := p.configs[index].LookupOption(value); !ok {
		return acpsdk.SetSessionConfigOptionResponse{}, fmt.Errorf("internal/acpagentbridge/assembly: invalid value %q for config %q", value, configID)
	}
	updated, err := p.update(ctx, sessionID, func(state map[string]any) map[string]any {
		return assembly.SetCurrentConfigValue(state, configID, value)
	})
	if err != nil {
		return acpsdk.SetSessionConfigOptionResponse{}, err
	}
	options, err := p.SessionConfigOptions(ctx, updated)
	return acpsdk.SetSessionConfigOptionResponse{ConfigOptions: options}, err
}
