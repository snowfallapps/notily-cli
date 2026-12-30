package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"strings"
)

const topicHelp = `Usage:
  notily topics list [--page PAGE] [--limit ROWS]
  notily topics subscribe TOPIC
  notily topics unsubscribe TOPIC

Lists default to page 1, 10 rows. TOPIC accepts a name or ID.
Subscribing by name creates the topic when it is missing.
Subscriptions belong to this Endpoint.`

func runTopic(ctx context.Context, client profile, settingsPath string, args []string) error {
	if len(args) == 0 {
		return commandHelp("topics")
	}
	switch args[0] {
	case "list":
		return runDestinationList(ctx, client, settingsPath, "topic", args[1:])
	case "subscribe", "unsubscribe":
	default:
		return errors.New("use notily help topics")
	}
	flags := flag.NewFlagSet("topics "+args[0], flag.ContinueOnError)
	if err := parseFlags(flags, args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return fmt.Errorf("specify one Topic name or ID after notily topics %s", args[0])
	}
	workspaces, err := joinedWorkspaces(ctx, client)
	if err != nil {
		return err
	}
	workspace, err := pickWorkspace(workspaces)
	if err != nil {
		return err
	}
	name := strings.TrimSpace(flags.Arg(0))
	method, status := http.MethodPut, "Subscribed to"
	if args[0] == "unsubscribe" {
		method, status = http.MethodDelete, "Unsubscribed from"
	}
	path := inWorkspace("/api/topics/subscription", workspace.ID)
	var input any
	if endpointUUID.MatchString(strings.ToLower(name)) {
		path = inWorkspace("/api/topics/"+name+"/subscription", workspace.ID)
	} else {
		input = struct {
			Name string `json:"name"`
		}{Name: name}
	}
	if err := request(ctx, client, method, path, input, nil); err != nil {
		return err
	}
	fmt.Printf("✅ %s %s.\n", status, name)
	return nil
}
