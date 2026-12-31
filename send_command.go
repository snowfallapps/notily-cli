package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/term"
)

const (
	maxTitleCharacters   = 200
	maxContentCharacters = 1000
)

const sendHelp = `Usage:
  notily send "TITLE" ["CONTENT"] [options]
  notily send --title TITLE [--content TEXT] [options]

Examples:
  notily defaults set --to "My iPhone"
  notily send "Build complete"
  notily send "Build complete" "Version 1.2.0 is ready."
  notily send "Build complete" --to "My iPhone,Build server" --content "Version 1.2.0 is ready."
  notily send "Build complete" --topic deployments

Without an explicit target, send uses the saved default. Without a default,
an interactive terminal prompts for recipients. Scripts must specify a target.
Send prints the message ID and the result for each recipient.
Use notily endpoints list to find names and IDs for --to, and notily topics list for --topic.
Topics must have subscribers. A new topic is created by name and can receive
messages once it has subscribers.

The first positional argument is the title. The optional body can be the second
argument, --content, or piped stdin. If only a body is supplied, the title defaults to the
sending endpoint name. Use -- before a title starting with a hyphen.

Options:
  --to RECIPIENTS           Endpoint names or IDs, comma-separated or repeated
  --topic NAME_OR_ID      Publish to a topic. Repeat or combine with --to
  --title TITLE             Message title instead of a positional title
  --content TEXT            Message body
  --attach FILE             Attach one local file
  --allow-server-readable[=SCOPE]
                            Approve Email/Webhook delivery. Topics require the displayed scope
  --json                    Print the result as JSON
  --idempotency-key KEY     Reuse the same key when retrying a send
  --correlation-id ID       Associate the message with a workflow
  --reply-to ID             Reference a previous message
  --ttl SECONDS             Mobile delivery lifetime`

type sendRequest struct {
	E2EE                *encryptedSend `json:"e2ee,omitempty"`
	AllowServerReadable bool           `json:"-"`
	ExternalScope       string         `json:"-"`
	Workspace           string         `json:"workspace"`
	To                  []string       `json:"to"`
	Title               string         `json:"title,omitempty"`
	Content             string         `json:"content,omitempty"`
	TTL                 *int           `json:"ttl,omitempty"`
	CorrelationID       string         `json:"correlation_id,omitempty"`
	ReplyTo             string         `json:"reply_to,omitempty"`
}

type sendExit struct {
	code    int
	message string
}

func (e sendExit) Error() string {
	return e.message
}

func runSend(ctx context.Context, client profile, settingsPath string, args []string) error {
	flags := flag.NewFlagSet("send", flag.ContinueOnError)
	title := flags.String("title", "", "message title")
	content := flags.String("content", "", "optional message body")
	key := flags.String("idempotency-key", "", "reuse a send result")
	correlationID := flags.String("correlation-id", "", "workflow correlation ID")
	replyTo := flags.String("reply-to", "", "previous message ID")
	ttl := flags.Int("ttl", 86400, "mobile delivery lifetime in seconds")
	attachmentPath := flags.String("attach", "", "attach a local file")
	jsonOutput := flags.Bool("json", false, "print the result as JSON")
	var allowExternal bool
	var externalScope string
	flags.BoolFunc("allow-server-readable", "approve Email and Webhook delivery", func(value string) error {
		externalScope = ""
		if enabled, err := strconv.ParseBool(value); err == nil {
			allowExternal = enabled
			return nil
		}
		if len(value) != len(digest64(nil)) {
			return errors.New("use the displayed external recipient scope")
		}
		allowExternal = true
		externalScope = value
		return nil
	})
	var targets targetFlags
	targets.register(flags)
	flagArgs, positional := splitSendArguments(flags, args)
	if err := parseFlags(flags, flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	set := make(map[string]bool)
	flags.Visit(func(entry *flag.Flag) { set[entry.Name] = true })
	if set["idempotency-key"] && *key == "" {
		return errors.New("enter a nonempty idempotency key")
	}
	if set["ttl"] && (*ttl < 60 || *ttl > 86400) {
		return errors.New("--ttl must be between 60 and 86400 seconds")
	}
	for _, recipient := range targets.to {
		if strings.HasPrefix(recipient, "topic:") || strings.HasPrefix(recipient, "topic-name:") {
			return fmt.Errorf("%q uses a reserved Topic prefix; use --topic for a Topic or --to with an Endpoint ID", recipient)
		}
	}
	if len(positional) > 0 && set["title"] {
		if set["content"] {
			return fmt.Errorf("unexpected argument %q after specifying --title and --content. Remove it or include it in the quoted --title or --content value", positional[0])
		}
		return fmt.Errorf("unexpected argument %q. Use --content for the message body when you specify --title", positional[0])
	}
	if len(positional) > 2 {
		return fmt.Errorf("unexpected argument %q. Quote the title and content separately if they contain spaces", positional[2])
	}
	if len(positional) > 0 {
		*title = positional[0]
	}
	if len(positional) == 2 {
		if set["content"] {
			return fmt.Errorf("message content was supplied twice. Remove %q or omit --content", positional[1])
		}
		*content = positional[1]
	} else if !set["content"] && !term.IsTerminal(int(os.Stdin.Fd())) {
		data, err := readInput(ctx, func() ([]byte, error) {
			return io.ReadAll(io.LimitReader(os.Stdin, maxContentCharacters*utf8.UTFMax+1))
		})
		if err != nil {
			return fmt.Errorf("read message content: %w", err)
		}
		*content = string(data)
	}
	*title = strings.TrimSpace(*title)
	if *title == "" && strings.TrimSpace(*content) == "" {
		return errors.New("enter a title or message content")
	}
	if utf8.RuneCountInString(*title) > maxTitleCharacters {
		return fmt.Errorf("title must be %d characters or fewer", maxTitleCharacters)
	}
	if utf8.RuneCountInString(*content) > maxContentCharacters {
		return fmt.Errorf("content must be %d characters or fewer", maxContentCharacters)
	}

	settings, err := loadDefaults(settingsPath)
	if err != nil {
		return err
	}
	items, err := listWorkspaceEntries(ctx, client)
	if err != nil {
		return err
	}
	workspace, err := pickWorkspace(joinedWorkspaceRefs(items))
	if err != nil {
		return err
	}
	input := sendRequest{Workspace: workspace.ID, To: targets.to, Title: *title, Content: *content, CorrelationID: *correlationID, ReplyTo: *replyTo}
	targetLabels := append([]string(nil), targets.to...)
	if set["ttl"] {
		input.TTL = ttl
	}
	for _, name := range targets.topics {
		prefix := "topic-name:"
		if endpointUUID.MatchString(strings.ToLower(name)) {
			prefix = "topic:"
		}
		input.To = append(input.To, prefix+name)
		targetLabels = append(targetLabels, "topic: "+name)
	}
	if len(input.To) == 0 {
		target := settings.Destinations[workspace.ID]
		if len(target.Refs) == 0 {
			target, err = chooseRecipients(ctx, client, workspace, settingsPath, settings)
			if err != nil {
				return err
			}
		}
		for _, ref := range target.Refs {
			if target.Kind == "topic" {
				input.To = append(input.To, target.Kind+":"+ref.ID)
				targetLabels = append(targetLabels, target.Kind+": "+ref.Name)
			} else {
				input.To = append(input.To, ref.ID)
				targetLabels = append(targetLabels, ref.Name)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return errInputCanceled
	}
	var file *messageFile
	if set["attach"] {
		file, err = loadMessageFile(ctx, client, workspace.ID, *attachmentPath)
		if err != nil {
			return err
		}
	}
	input.AllowServerReadable = allowExternal
	input.ExternalScope = externalScope
	return sendMessage(ctx, client, input, *key, settingsPath, targetLabels, file, *jsonOutput)
}

func sendMessage(ctx context.Context, client profile, input sendRequest, key, settingsPath string, targetLabels []string, file *messageFile, jsonOutput bool) error {
	inbox := inboxPath(settingsPath, client.ID)
	generation, historyErr := currentInboxGeneration(inbox)
	sealed, err := preparedSendForKey(ctx, client, settingsPath, inbox, generation, key, input, file)
	if err != nil {
		return err
	}
	showProgress("Sending", jsonOutput)
	response, err := postMessage(ctx, client, "/api/v1/messages", sealed, key, nil)
	if err != nil {
		return unconfirmedSendError("send", sealed.E2EE.PrepareID, key, err)
	}
	defer response.Body.Close()
	var result messageResult
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&result); err != nil {
		if response.StatusCode >= 400 && response.StatusCode < 500 {
			return result.responseError(response)
		}
		if response.StatusCode >= 500 {
			err = result.responseError(response)
		}
		return unconfirmedSendError("send", sealed.E2EE.PrepareID, key, err)
	}
	if result.ID == "" || len(result.To) == 0 {
		if jsonOutput {
			if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
				return err
			}
		}
		if result.RecipientIndex != nil && *result.RecipientIndex >= 0 && *result.RecipientIndex < len(input.To) {
			return sendRecipientError(input.To[*result.RecipientIndex], result)
		}
		if len(input.To) == 1 && result.Code == "recipient_not_found" {
			if strings.HasPrefix(input.To[0], "topic:") {
				result.Reason = "topic_not_found"
			}
			return sendRecipientError(input.To[0], result)
		}
		if result.Code == "send_outcome_unknown" || result.Code == "request_in_progress" ||
			result.Code == "" && response.StatusCode < 400 ||
			response.StatusCode >= 500 && (result.Code == "" || result.Code == "internal_error") {
			return unconfirmedSendError("send", result.ID, key, result.responseError(response))
		}
		return fmt.Errorf("send rejected: %w", result.responseError(response))
	}
	if result.ID != sealed.E2EE.PrepareID {
		return unconfirmedSendError("send", sealed.E2EE.PrepareID, key, errors.New("encrypted message receipt ID mismatch"))
	}
	if d := sealed.E2EE.Descriptor; d != nil && result.Attachment != nil {
		result.Attachment.Name = d.Name
		result.Attachment.Size = d.Size
		result.Attachment.MediaType = d.MediaType
	}
	title := input.Title
	if title == "" {
		title = result.From.Name
	}
	targetRefs := historyTargetLabels(input.To, targetLabels, result)
	if historyErr == nil {
		historyErr = recordSentMessage(inbox, generation, settingsPath, sentMessage{
			ID: result.ID, Workspace: result.Workspace, From: result.From, CreatedAt: result.CreatedAt,
			Encryption: result.Encryption, E2EE: sealed.E2EE, EncryptedAttachment: sealed.E2EE.Descriptor, Title: title, Content: input.Content, Targets: targetLabels, TargetRefs: targetRefs, To: result.To, Attachment: result.Attachment,
		}, file)
	}
	if historyErr != nil {
		fmt.Fprintln(os.Stderr, "Message submitted, but local history could not be saved:", historyErr)
	}
	if err := printMessageResult(result, jsonOutput, false); err != nil {
		return err
	}
	failed := 0
	for _, recipient := range result.To {
		if recipient.Status != "accepted" && recipient.Status != "delivered" && recipient.Status != "pending" {
			failed++
		}
	}
	switch {
	case failed == 0 && response.StatusCode == http.StatusAccepted:
		return nil
	case failed == len(result.To):
		return sendExit{2, "all recipients failed"}
	case failed > 0:
		return sendExit{1, "some recipients failed"}
	default:
		return fmt.Errorf("unexpected send result (%d)", response.StatusCode)
	}
}

func showProgress(action string, jsonOutput bool) {
	if !jsonOutput && term.IsTerminal(int(os.Stderr.Fd())) {
		fmt.Fprintf(os.Stderr, "⏳ %s…\n", action)
	}
}

func sendRecipientError(ref string, result messageResult) error {
	prefix, value, qualified := strings.Cut(ref, ":")
	if qualified && (prefix == "topic" || prefix == "topic-name") {
		reason := result.Reason
		if reason == "" {
			reason = result.Code
		}
		return fmt.Errorf("Topic %q: %s", value, deliveryReason(reason))
	}
	switch {
	case result.Reason == "self_recipient":
		return fmt.Errorf("Endpoint %q is this device; choose a different recipient", ref)
	case result.Code == "ambiguous_recipient":
		return fmt.Errorf("multiple Endpoints are named %q; use an Endpoint ID from `notily endpoints list`", ref)
	case result.Code == "recipient_not_found":
		return fmt.Errorf("Endpoint %q was not found; run `notily endpoints list` to check recipients", ref)
	default:
		return fmt.Errorf("Endpoint %q: %s", ref, deliveryReason(result.Code))
	}
}

// Send accepts options on either side of the content argument.
func splitSendArguments(flags *flag.FlagSet, args []string) (options, positional []string) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return options, append(positional, args[i+1:]...)
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			positional = append(positional, arg)
			continue
		}
		options = append(options, arg)
		name, _, joined := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		option := flags.Lookup(name)
		if !joined && option != nil && i+1 < len(args) && args[i+1] != "--" {
			if boolean, ok := option.Value.(interface{ IsBoolFlag() bool }); ok && boolean.IsBoolFlag() {
				continue
			}
			i++
			options = append(options, args[i])
		}
	}
	return options, positional
}

func chooseRecipients(ctx context.Context, client profile, workspace namedRef, settingsPath string, settings sendDefaults) (destination, error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return destination{}, errors.New("choose recipients with --to or run notily defaults set --to RECIPIENTS")
	}
	available, err := listReceivingEndpoints(ctx, client, workspace.ID)
	if err != nil {
		return destination{}, err
	}
	if len(available) == 0 {
		return destination{}, errors.New("no other receiving endpoints; check `notily endpoints list`")
	}
	fmt.Fprintln(os.Stderr, "Recipients:")
	for i, ref := range available {
		fmt.Fprintf(os.Stderr, "  %d  %s (%s)\n", i+1, ref.Name, ref.ID)
	}
	reader := bufio.NewReader(os.Stdin)
	fmt.Fprint(os.Stderr, "Enter recipient numbers separated by commas: ")
	line, err := readPromptLine(ctx, reader)
	if err != nil {
		return destination{}, err
	}
	if strings.TrimSpace(line) == "" {
		return destination{}, errInputCanceled
	}
	target := destination{Kind: "endpoint"}
	seen := make(map[int]bool)
	for _, selection := range strings.Split(strings.TrimSpace(line), ",") {
		number, err := strconv.Atoi(strings.TrimSpace(selection))
		if err != nil || number < 1 || number > len(available) {
			return destination{}, fmt.Errorf("invalid recipient number %q", selection)
		}
		if !seen[number] {
			target.Refs = append(target.Refs, available[number-1])
			seen[number] = true
		}
	}
	fmt.Fprint(os.Stderr, "Save these recipients as the default? [y/N] ")
	answer, err := readPromptLine(ctx, reader)
	if err != nil {
		return destination{}, err
	}
	if err := ctx.Err(); err != nil {
		return destination{}, errInputCanceled
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		settings.Destinations[workspace.ID] = target
		if err := saveJSON(settingsPath, settings); err != nil {
			return destination{}, fmt.Errorf("save sending defaults: %w", err)
		}
	}
	return target, nil
}
