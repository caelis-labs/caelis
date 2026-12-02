package tuiapp

import (
	"strings"

	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/internal/controlprompt"
)

func (m *Model) acpConfigCommand(command string) (controlprompt.ControllerConfigCommand, bool) {
	root, _, _ := strings.Cut(command, " ")
	config, ok := m.cfg.controllerConfig[root]
	return config, ok
}

func (m *Model) slashArgQueryForInput(raw string) (string, string, bool) {
	command, args, _, ok := controlprompt.ParseSlash(raw)
	config, found := m.acpConfigCommand(command)
	if !ok || !found {
		return slashArgQueryAtEnd([]rune(raw))
	}
	delimited := strings.HasSuffix(raw, " ") || strings.HasSuffix(raw, "\t")
	if args == "" && !delimited {
		return "", "", false
	}
	for _, choice := range config.Option.Options {
		if choice.GroupID == "" {
			continue
		}
		group := controlprompt.ControllerConfigArgument(choice.GroupID)
		if rest, ok := strings.CutPrefix(args, group+" "); ok {
			return command + " " + group, strings.TrimSpace(rest), true
		}
		if delimited && args == group {
			return command + " " + group, "", true
		}
	}
	return command, args, true
}

func acpConfigCandidates(config controlprompt.ControllerConfigCommand, command string) []SlashArgCandidate {
	option := config.Option
	_, group, _ := strings.Cut(command, " ")
	options := option.Options
	if option.Type == "boolean" {
		options = []appserver.PresentationSelectOption{{Value: "false", Name: "Off"}, {Value: "true", Name: "On"}}
	}
	var candidates []SlashArgCandidate
	current := controlprompt.ControllerConfigValue(option.CurrentValue)
	seenGroups := map[string]int{}
	for _, choice := range options {
		groupValue := controlprompt.ControllerConfigArgument(choice.GroupID)
		if group == "" && choice.GroupID != "" {
			index, seen := seenGroups[groupValue]
			if !seen {
				index = len(candidates)
				seenGroups[groupValue] = index
				candidates = append(candidates, SlashArgCandidate{
					Value: groupValue, Display: firstNonEmpty(choice.GroupName, choice.GroupID), acpGroup: true,
				})
			}
			if current == choice.Value {
				candidates[index].Detail = firstNonEmpty(choice.Name, choice.Value) + " ✓"
			}
			continue
		}
		if group != groupValue {
			continue
		}
		label := firstNonEmpty(choice.Name, choice.Value)
		if choice.Value == current {
			label += " ✓"
		}
		candidates = append(candidates, SlashArgCandidate{
			Value: controlprompt.ControllerConfigArgument(choice.Value), Display: label, Detail: choice.Description,
		})
	}
	return candidates
}
