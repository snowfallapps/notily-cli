package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
)

var commandActions = map[string][]string{
	"login": nil, "status": nil, "logout": nil,
	"autostart": {"enable"},
	"send":      nil, "help": nil, "doctor": nil, "encryption": {"rotate", "trust-rotation"},
	"endpoints": {"list"}, "topics": {"list", "subscribe", "unsubscribe"},
	"messages": {"list", "show", "follow", "download", "retry", "clear"}, "logs": {"show", "clear"},
	"defaults": {"set"},
	"name":     {"show", "edit", "set"}, "hooks": {"edit", "open", "path", "set-concurrency"},
}

func validateCommand(args []string) error {
	actions, ok := commandActions[args[0]]
	if !ok {
		return unknownCommand(args[0])
	}
	if len(actions) == 0 || len(args) < 2 || strings.HasPrefix(args[1], "-") || slices.Contains(actions, args[1]) {
		return nil
	}
	message := fmt.Sprintf("unknown subcommand %q for %s", args[1], args[0])
	if action := spellingSuggestion(args[1], actions); action != "" {
		return fmt.Errorf("%s. Did you mean `notily %s %s`?", message, args[0], action)
	}
	return fmt.Errorf("%s. Run `notily help %s` for usage", message, args[0])
}

func unknownCommand(command string) error {
	commands := make([]string, 0, len(commandActions))
	for name := range commandActions {
		commands = append(commands, name)
	}
	if suggestion := spellingSuggestion(command, commands); suggestion != "" {
		return fmt.Errorf("unknown command %q. Did you mean `notily %s`?", command, suggestion)
	}
	return fmt.Errorf("unknown command %q. Run `notily help` for available commands", command)
}

func parseFlags(flags *flag.FlagSet, args []string) error {
	output := flags.Output()
	flags.SetOutput(io.Discard)
	err := flags.Parse(args)
	flags.SetOutput(output)
	if err == nil {
		return nil
	}
	if errors.Is(err, flag.ErrHelp) {
		_ = commandHelp(flags.Name())
		return err
	}
	if name, unknown := strings.CutPrefix(err.Error(), "flag provided but not defined: -"); unknown {
		var names []string
		flags.VisitAll(func(option *flag.Flag) {
			names = append(names, option.Name)
		})
		if suggestion := spellingSuggestion(name, names); suggestion != "" {
			return fmt.Errorf("unknown option --%s. Did you mean --%s?", name, suggestion)
		}
		return fmt.Errorf("unknown option --%s. Run `notily help %s` for usage", name, flags.Name())
	}
	return err
}

// Suggest a correction only when a single known spelling matches.
func spellingSuggestion(input string, choices []string) string {
	input = strings.ToLower(input)
	if slices.Contains(choices, input) {
		return input
	}
	var suggestion string
	for _, choice := range choices {
		if !oneEditApart(input, choice) {
			continue
		}
		if suggestion != "" {
			return ""
		}
		suggestion = choice
	}
	return suggestion
}

func oneEditApart(a, b string) bool {
	for len(a) > 0 && len(b) > 0 && a[0] == b[0] {
		a, b = a[1:], b[1:]
	}
	switch len(a) - len(b) {
	case 1:
		return a[1:] == b
	case -1:
		return a == b[1:]
	case 0:
		return len(a) > 0 && (a[1:] == b[1:] ||
			len(a) >= 2 && a[0] == b[1] && a[1] == b[0] && a[2:] == b[2:])
	default:
		return false
	}
}
