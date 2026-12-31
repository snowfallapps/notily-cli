package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

type namedRef struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	accountDefault bool
}

type workspaceEntry struct {
	namedRef
	Joined           bool `json:"joined"`
	MessagingPaused  bool `json:"messaging_paused"`
	PlanLocked       bool `json:"plan_locked"`
	IsAccountDefault bool `json:"is_account_default"`
}

type endpointRef struct {
	namedRef
	Kind string `json:"kind"`
}

type endpointEntry struct {
	endpointRef
	Platform           string `json:"platform"`
	Status             string `json:"status"`
	StatusReason       string `json:"status_reason"`
	Online             bool   `json:"online"`
	PlanLocked         bool   `json:"plan_locked"`
	DeliveryStatus     string `json:"delivery_status"`
	NotificationStatus string `json:"notification_status"`
	DeviceOnline       *bool  `json:"device_online"`
	Permissions        *struct {
		CanReceive bool `json:"can_receive"`
		Disabled   bool `json:"disabled"`
	} `json:"workspace_permissions"`
}

type destination struct {
	Kind string     `json:"kind"`
	Refs []namedRef `json:"refs"`
}

type sendDefaults struct {
	Destinations map[string]destination `json:"destinations"`
}

const defaultsHelp = `Usage:
  notily defaults
  notily defaults set [--to RECIPIENTS | --topic TOPIC]

Show or update the default recipients for notily send.
Use notily endpoints list or notily topics list to look up names and IDs.`

func defaultsPath(profilePath, endpointID string) string {
	return filepath.Join(filepath.Dir(profilePath), "defaults-"+endpointID+".json")
}

func loadDefaults(path string) (sendDefaults, error) {
	settings := sendDefaults{Destinations: make(map[string]destination)}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return settings, nil
	}
	if err != nil {
		return settings, err
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return settings, fmt.Errorf("read sending defaults: %w", err)
	}
	if settings.Destinations == nil {
		settings.Destinations = make(map[string]destination)
	}
	for workspaceID, target := range settings.Destinations {
		if target.Kind != "endpoint" && target.Kind != "topic" {
			delete(settings.Destinations, workspaceID)
		}
	}
	return settings, nil
}

func joinedWorkspaces(ctx context.Context, client profile) ([]namedRef, error) {
	items, err := listWorkspaceEntries(ctx, client)
	if err != nil {
		return nil, err
	}
	return joinedWorkspaceRefs(items), nil
}

func listWorkspaceEntries(ctx context.Context, client profile) ([]workspaceEntry, error) {
	var items []workspaceEntry
	err := request(ctx, client, http.MethodGet, "/api/workspaces", nil, &items)
	return items, err
}

func joinedWorkspaceRefs(items []workspaceEntry) []namedRef {
	var joined []namedRef
	for _, item := range items {
		if item.Joined {
			ref := item.namedRef
			ref.accountDefault = item.IsAccountDefault
			joined = append(joined, ref)
		}
	}
	return joined
}

func resolveRef(kind, input string, refs []namedRef) (namedRef, error) {
	input = strings.TrimSpace(input)
	isID := endpointUUID.MatchString(strings.ToLower(input))
	var match namedRef
	for _, ref := range refs {
		if isID && strings.EqualFold(ref.ID, input) {
			return ref, nil
		}
		nameMatches := ref.Name == input || kind != "topic" && strings.EqualFold(ref.Name, input)
		if !isID && nameMatches {
			if match.ID != "" {
				return namedRef{}, fmt.Errorf("multiple %ss named %q; use a ID", kind, input)
			}
			match = ref
		}
	}
	if match.ID == "" {
		return namedRef{}, fmt.Errorf("%s %q is unavailable", kind, input)
	}
	return match, nil
}

func pickWorkspace(workspaces []namedRef) (namedRef, error) {
	for _, workspace := range workspaces {
		if workspace.accountDefault {
			return workspace, nil
		}
	}
	if len(workspaces) == 1 {
		return workspaces[0], nil
	}
	if len(workspaces) == 0 {
		return namedRef{}, errors.New("this device has no messaging access; check its entry in Endpoints")
	}
	return namedRef{}, errors.New("the account has no available default routing scope; check this device in Endpoints")
}

func inWorkspace(path, workspaceID string) string {
	return path + "?" + url.Values{"workspace": {workspaceID}}.Encode()
}

func listEndpointEntries(ctx context.Context, client profile, workspaceID string) ([]endpointEntry, error) {
	var entries []endpointEntry
	err := request(ctx, client, http.MethodGet, inWorkspace("/api/endpoints", workspaceID), nil, &entries)
	return entries, err
}

func (item endpointEntry) canBeRecipient(senderID string) bool {
	return item.ID != senderID && item.Kind != "api" && item.Kind != "mcp" &&
		(item.Permissions == nil || item.Permissions.CanReceive) &&
		(item.DeliveryStatus == "" || item.DeliveryStatus == "verified")
}

func listReceivingEndpoints(ctx context.Context, client profile, workspaceID string) ([]namedRef, error) {
	items, err := listEndpointEntries(ctx, client, workspaceID)
	if err != nil {
		return nil, err
	}
	var refs []namedRef
	for _, item := range items {
		if !item.PlanLocked && item.canBeRecipient(client.ID) && (item.Permissions == nil || !item.Permissions.Disabled) {
			refs = append(refs, item.namedRef)
		}
	}
	return refs, nil
}

type targetFlags struct {
	to     []string
	topics []string
}

func (target *targetFlags) registerTo(flags *flag.FlagSet) {
	flags.Func("to", "recipient names or IDs, repeated or comma-separated", func(value string) error {
		for _, ref := range strings.Split(strings.ReplaceAll(value, "，", ","), ",") {
			ref = strings.TrimSpace(ref)
			if ref == "" {
				return errors.New("recipient names and IDs cannot be empty")
			}
			target.to = append(target.to, ref)
		}
		return nil
	})
}

func (target *targetFlags) register(flags *flag.FlagSet) {
	target.registerTo(flags)
	flags.Func("topic", "topic name or ID", func(value string) error {
		value = strings.TrimSpace(value)
		if value == "" {
			return errors.New("--topic requires a value")
		}
		target.topics = append(target.topics, value)
		return nil
	})
}

func (target targetFlags) parse() (string, []string, error) {
	if len(target.topics) != 0 {
		if len(target.to) != 0 {
			return "", nil, errors.New("choose either --to or --topic")
		}
		if len(target.topics) > 1 {
			return "", nil, errors.New("choose one default topic")
		}
		return "topic", target.topics, nil
	}
	if len(target.to) != 0 {
		return "endpoint", target.to, nil
	}
	return "", nil, nil
}

func resolveDestination(ctx context.Context, client profile, workspaceID, kind string, names []string) (destination, error) {
	var available []namedRef
	var receiving map[string]bool
	if kind == "endpoint" {
		items, err := listEndpointEntries(ctx, client, workspaceID)
		if err != nil {
			return destination{}, err
		}
		receiving = make(map[string]bool, len(items))
		for _, item := range items {
			available = append(available, item.namedRef)
			receiving[item.ID] = !item.PlanLocked && item.canBeRecipient(client.ID)
		}
	} else if err := request(ctx, client, http.MethodGet, inWorkspace("/api/topics", workspaceID), nil, &available); err != nil {
		return destination{}, err
	}
	result := destination{Kind: kind}
	seen := make(map[string]bool)
	for _, name := range names {
		match, err := resolveRef(kind, name, available)
		if err != nil {
			return destination{}, err
		}
		if kind == "endpoint" && !receiving[match.ID] {
			return destination{}, fmt.Errorf("endpoint %q cannot receive messages", match.Name)
		}
		if !seen[match.ID] {
			result.Refs = append(result.Refs, match)
			seen[match.ID] = true
		}
	}
	return result, nil
}

// Read configured IDs against the current directory. Never resolve a saved
// recipient by name: a deleted recipient may have been replaced with another
// endpoint or topic that happens to reuse its name.
func currentDefaultLabels(ctx context.Context, client profile, workspaceID string, target destination) ([]string, error) {
	if len(target.Refs) == 0 {
		return nil, nil
	}
	available := make(map[string]namedRef)
	if target.Kind == "endpoint" {
		items, err := listEndpointEntries(ctx, client, workspaceID)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			available[item.ID] = item.namedRef
		}
	} else {
		var topics []namedRef
		if err := request(ctx, client, http.MethodGet, inWorkspace("/api/topics", workspaceID), nil, &topics); err != nil {
			return nil, err
		}
		for _, topic := range topics {
			available[topic.ID] = topic
		}
	}
	labels := make([]string, 0, len(target.Refs))
	for _, saved := range target.Refs {
		if current, ok := available[saved.ID]; ok {
			labels = append(labels, labelOrUnset(current))
		} else {
			labels = append(labels, labelOrUnset(saved)+" [Unavailable]")
		}
	}
	return labels, nil
}

func printDefaultLabels(labels []string) {
	if len(labels) == 0 {
		fmt.Println("Default recipients: Not set")
		return
	}
	fmt.Printf("Default recipients: %s\n", strings.Join(labels, ", "))
}

func labelOrUnset(ref namedRef) string {
	if ref.ID == "" {
		return "Not set"
	}
	return fmt.Sprintf("%s (%s)", ref.Name, ref.ID)
}

func runDefaults(ctx context.Context, client profile, path string, args []string) error {
	settings, err := loadDefaults(path)
	if err != nil {
		return err
	}
	if len(args) == 0 {
		workspaces, err := joinedWorkspaces(ctx, client)
		if err != nil {
			return err
		}
		workspace, err := pickWorkspace(workspaces)
		if err != nil {
			return err
		}
		labels, err := currentDefaultLabels(ctx, client, workspace.ID, settings.Destinations[workspace.ID])
		if err != nil {
			return err
		}
		printDefaultLabels(labels)
		return nil
	}
	if args[0] != "set" {
		return errors.New("use notily defaults or notily defaults set")
	}
	flags := flag.NewFlagSet("defaults set", flag.ContinueOnError)
	var target targetFlags
	target.register(flags)
	if err := parseFlags(flags, args[1:]); err != nil {
		return err
	}
	kind, values, err := target.parse()
	if err != nil {
		return err
	}
	if flags.NArg() != 0 || kind == "" {
		return errors.New("use notily defaults set with --to or --topic")
	}
	workspaces, err := joinedWorkspaces(ctx, client)
	if err != nil {
		return err
	}
	workspace, err := pickWorkspace(workspaces)
	if err != nil {
		return err
	}
	selected, err := resolveDestination(ctx, client, workspace.ID, kind, values)
	if err != nil {
		return err
	}
	settings.Destinations[workspace.ID] = selected
	if err := saveJSON(path, settings); err != nil {
		return fmt.Errorf("save sending defaults: %w", err)
	}
	labels := make([]string, 0, len(selected.Refs))
	for _, ref := range selected.Refs {
		labels = append(labels, labelOrUnset(ref))
	}
	printDefaultLabels(labels)
	return nil
}

func runDestinationList(ctx context.Context, client profile, settingsPath, kind string, args []string) error {
	flags := flag.NewFlagSet(kind+"s list", flag.ContinueOnError)
	page := registerListPage(flags)
	if err := parseFlags(flags, args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("list does not take positional arguments")
	}
	if err := page.validate(); err != nil {
		return err
	}
	settings, err := loadDefaults(settingsPath)
	if err != nil {
		return err
	}
	workspaces, err := joinedWorkspaces(ctx, client)
	if err != nil {
		return err
	}
	workspace, err := pickWorkspace(workspaces)
	if err != nil {
		return err
	}

	target := settings.Destinations[workspace.ID]
	defaults := make(map[string]bool)
	if target.Kind == kind {
		for _, ref := range target.Refs {
			defaults[ref.ID] = true
		}
	}
	if kind == "endpoint" {
		result, err := fetchDirectoryPage[endpointEntry](ctx, client, inWorkspace("/api/endpoints", workspace.ID), *page)
		if err != nil {
			return err
		}
		if len(result.Items) == 0 {
			fmt.Printf("No endpoints on page %d.\n", page.number)
			return nil
		}
		rows := [][4]string{{"NAME", "TYPE", "ID", "STATUS"}}
		for _, item := range result.Items {
			status := statusIndicator(item.Status)
			if item.Status != "active" && item.StatusReason != "" {
				status += " (" + endpointReasonText(item) + ")"
			}
			if defaults[item.ID] {
				status += ", default"
			}
			if item.ID == client.ID {
				status += ", this device"
			}
			rows = append(rows, [4]string{tableCell(item.Name), endpointType(item), item.ID, status})
		}
		if err := printDirectoryTable(rows); err != nil {
			return err
		}
		page.footer(len(result.Items), result.HasMore)
		return nil
	}
	result, err := fetchDirectoryPage[struct {
		namedRef
		Subscribed bool `json:"subscribed"`
	}](ctx, client, inWorkspace("/api/topics", workspace.ID), *page)
	if err != nil {
		return err
	}
	if len(result.Items) == 0 {
		fmt.Printf("No topics on page %d.\n", page.number)
		return nil
	}
	rows := [][4]string{{"NAME", "ID", "SUBSCRIBED", "DEFAULT"}}
	for _, ref := range result.Items {
		rows = append(rows, [4]string{tableCell(ref.Name), ref.ID, yesNo(ref.Subscribed), yesNo(defaults[ref.ID])})
	}
	if err := printDirectoryTable(rows); err != nil {
		return err
	}
	page.footer(len(result.Items), result.HasMore)
	return nil
}

func tableCell(value string) string {
	return strings.NewReplacer("\n", " ", "\t", " ").Replace(terminalText(value))
}

func endpointType(item endpointEntry) string {
	switch item.Kind {
	case "web":
		return "Web"
	case "cli":
		return "Command line"
	case "mobile":
		if item.Platform != "" {
			return tableCell(item.Platform)
		}
		return "Mobile"
	case "api":
		return "API"
	case "mcp":
		return "MCP"
	case "email":
		return "Email"
	case "webhook":
		return "Webhook"
	default:
		return tableCell(item.Kind)
	}
}

func yesNo(value bool) string {
	if value {
		return "Yes"
	}
	return "No"
}
