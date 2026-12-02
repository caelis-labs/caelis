package controlprompt

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/agentbinding"
	"github.com/caelis-labs/caelis/control/agents"
	"github.com/caelis-labs/caelis/control/appserver"
)

const agentSlashPrefix = "agent:"
const configSlashPrefix = "config:"

func hostSlash(name string) bool {
	return !agentbinding.IsDirectRun(agentbinding.Handle(name)) && (IsKnown(name) || name == "theme" || name == "btw")
}

func slashName(name string) bool {
	return name != "" && !strings.ContainsFunc(name, func(r rune) bool {
		return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyz0123456789-_:.%+", r)
	})
}

type ControllerConfigCommand struct {
	Name       string
	Option     appserver.PresentationConfigOption
	LegacyMode bool
}

// ControllerConfigCommands maps supported Agent options to unique Slash names.
func ControllerConfigCommands(status AgentStatusSnapshot, host HostAgentSlashes) []ControllerConfigCommand {
	if status.ControllerKind != string(session.ControllerKindACP) {
		return nil
	}
	var commands []ControllerConfigCommand
	mode := false
	for _, option := range status.ControllerConfigOptions {
		name := strings.ToLower(option.ID)
		switch option.Category {
		case "model":
			name = "acp-model"
		case "mode":
			name = "mode"
		case "thought_level", "reasoning_effort":
			name = "effort"
		}
		if name == "model" {
			name = "acp-model"
		}
		mode = mode || name == "mode"
		if option.ID != "" && (option.Type == "select" && len(option.Options) > 0 || option.Type == "boolean") {
			commands = append(commands, ControllerConfigCommand{Name: name, Option: option})
		}
	}
	if legacy := status.ControllerLegacyMode; !mode && legacy != nil && len(legacy.AvailableModes) > 0 {
		option := appserver.PresentationConfigOption{ID: "mode", Name: "Mode", Type: "select", CurrentValue: legacy.CurrentModeID}
		for _, choice := range legacy.AvailableModes {
			option.Options = append(option.Options, appserver.PresentationSelectOption{Value: choice.ID, Name: choice.Name, Description: choice.Description})
		}
		commands = append(commands, ControllerConfigCommand{Name: "mode", Option: option, LegacyMode: true})
	}
	counts := map[string]int{}
	for _, entry := range commands {
		counts[entry.Name]++
	}
	for i, entry := range commands {
		if !slashName(entry.Name) || host.reserves(entry.Name) ||
			strings.Contains(entry.Name, ":") || counts[entry.Name] > 1 {
			commands[i].Name = configSlashPrefix + strings.ToLower(url.QueryEscape(entry.Option.ID))
		}
	}
	return commands
}

func controllerConfigCommand(commands []ControllerConfigCommand, name string) (ControllerConfigCommand, bool) {
	index := slices.IndexFunc(commands, func(entry ControllerConfigCommand) bool { return entry.Name == name })
	if index < 0 {
		return ControllerConfigCommand{}, false
	}
	return commands[index], true
}

// ControllerAgentSlashes maps displayed Slash names to the announced wire names.
func ControllerAgentSlashes(status AgentStatusSnapshot, host HostAgentSlashes) map[string]string {
	if status.ControllerKind != string(session.ControllerKindACP) {
		return nil
	}
	configs := ControllerConfigCommands(status, host)
	out := make(map[string]string, len(status.ControllerCommands))
	for _, remote := range status.ControllerCommands {
		name := strings.ToLower(remote)
		if !slashName(name) {
			if _, _, runName := agents.ParseRunName(name); !runName || agents.NormalizeName(name) != name {
				continue
			}
		}
		_, config := controllerConfigCommand(configs, name)
		if (name != "compact" && host.reserves(name)) || config || strings.HasPrefix(name, configSlashPrefix) || strings.HasPrefix(name, agentSlashPrefix) {
			name = agentSlashPrefix + name
		}
		out[name] = remote
	}
	return out
}

// AppendControllerSlash replaces native compaction with the current Agent's
// declared commands and configuration entries.
func AppendControllerSlash(commands []string, status AgentStatusSnapshot, host HostAgentSlashes) []string {
	if status.ControllerKind != string(session.ControllerKindACP) {
		return commands
	}
	commands = WithoutNames(commands, "compact")
	remotes := ControllerAgentSlashes(status, host)
	for _, name := range status.ControllerCommands {
		bare := strings.ToLower(name)
		if remotes[bare] != name {
			bare = agentSlashPrefix + bare
		}
		if remotes[bare] == name && !slices.Contains(commands, bare) {
			commands = append(commands, bare)
		}
	}
	for _, config := range ControllerConfigCommands(status, host) {
		if !slices.Contains(commands, config.Name) {
			commands = append(commands, config.Name)
		}
	}
	return commands
}

// ControllerConfigValue returns the exact selectable value as command text.
func ControllerConfigValue(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case bool:
		return strconv.FormatBool(v)
	default:
		return ""
	}
}

// ControllerConfigLabel returns the Agent-declared label of the current choice.
func ControllerConfigLabel(option appserver.PresentationConfigOption) string {
	value := ControllerConfigValue(option.CurrentValue)
	for _, choice := range option.Options {
		if choice.Value == value {
			return firstNonEmpty(choice.Name, value)
		}
	}
	if option.Type == "boolean" {
		switch value {
		case "true":
			return "On"
		case "false":
			return "Off"
		}
	}
	return value
}

// ControllerConfigArgument quotes a value when it needs one Slash token.
func ControllerConfigArgument(value string) string {
	if strings.ContainsAny(value, " \t\r\n\"") {
		return strconv.Quote(value)
	}
	return value
}

func configSelection(option appserver.PresentationConfigOption, args string) (string, error) {
	if option.Type == "boolean" && (args == "true" || args == "false") {
		return args, nil
	}
	for _, choice := range option.Options {
		value := ControllerConfigArgument(choice.Value)
		if choice.GroupID == "" && (args == value || args == choice.Value) ||
			choice.GroupID != "" && args == ControllerConfigArgument(choice.GroupID)+" "+value {
			return choice.Value, nil
		}
	}
	return "", fmt.Errorf("%s does not declare value %q", firstNonEmpty(option.Name, option.ID), args)
}

type controllerConfigWriter interface {
	ConfigureControllerOption(context.Context, appserver.SessionControllerModeRequest) (appserver.AgentStatusSnapshot, error)
}

func (r router) configureController(ctx context.Context, status AgentStatusSnapshot, command ControllerConfigCommand, args string) (Result, error) {
	option := command.Option
	if args == "" {
		return r.noticeResult(firstNonEmpty(option.Name, option.ID) + " · " + ControllerConfigLabel(option)), nil
	}
	value, err := configSelection(option, args)
	if err != nil {
		return Result{}, err
	}
	writer, ok := r.service.(controllerConfigWriter)
	if !ok {
		return Result{}, fmt.Errorf("ACP session configuration is unavailable")
	}
	req := appserver.SessionControllerModeRequest{
		WriteBase: appserver.WriteBase{SessionID: status.SessionID, ExpectedControllerEpoch: status.ControllerEpoch},
		ConfigID:  option.ID, Value: value,
	}
	if command.LegacyMode {
		req.Mode, req.ConfigID, req.Value = value, "", ""
	}
	confirmed, err := writer.ConfigureControllerOption(ctx, req)
	if err != nil {
		return Result{}, FriendlyCommandError("configure ACP session", err)
	}
	for _, current := range ControllerConfigCommands(confirmed, HostAgentSlashes{}) {
		if current.Option.ID == option.ID && current.LegacyMode == command.LegacyMode {
			result := r.noticeResult(firstNonEmpty(current.Option.Name, option.ID) + " · " + ControllerConfigLabel(current.Option))
			result.RefreshCommands, result.RefreshStatus = true, true
			return result, nil
		}
	}
	return Result{}, fmt.Errorf("ACP option %q changed before it could be read back", option.ID)
}
