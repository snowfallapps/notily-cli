package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

type localDelivery struct {
	Encryption string `json:"encryption,omitempty"`
	endpointRef
	Status        string     `json:"status"`
	DeliveryState string     `json:"delivery_state,omitempty"`
	Code          string     `json:"code,omitempty"`
	AcceptedAt    *time.Time `json:"accepted_at,omitempty"`
	DeliveredAt   *time.Time `json:"delivered_at,omitempty"`
	FailedAt      *time.Time `json:"failed_at,omitempty"`
	ReceiptKind   string     `json:"receipt_kind,omitempty"`
	Attempts      []struct {
		At     time.Time `json:"at"`
		Status string    `json:"status"`
		Code   string    `json:"code,omitempty"`
	} `json:"attempts,omitempty"`
	Retryable          bool   `json:"retryable"`
	RetryBlockedReason string `json:"retry_blocked_reason,omitempty"`
}

type sentMessage struct {
	Encryption          string          `json:"encryption,omitempty"`
	EncryptedAttachment *fileDescriptor `json:"_encrypted_attachment,omitempty"`
	E2EE                *encryptedSend  `json:"e2ee,omitempty"`
	ID                  string          `json:"id"`
	Workspace           namedRef        `json:"workspace"`
	From                endpointRef     `json:"from"`
	CreatedAt           time.Time       `json:"created_at"`
	Title               string          `json:"title"`
	Content             string          `json:"content,omitempty"`
	Targets             []string        `json:"targets"`
	TargetRefs          []historyRef    `json:"target_refs,omitempty"`
	To                  []localDelivery `json:"to"`
	Attachment          *messageFileRef `json:"attachment,omitempty"`
}

var dispatchID = regexp.MustCompile("^[0-9a-f]{32}$")

func sentDirectory(settingsPath string) string {
	return settingsPath + ".sent"
}

func saveSentMessage(settingsPath string, message sentMessage) error {
	if !dispatchID.MatchString(message.ID) {
		return errors.New("invalid message ID")
	}
	return saveJSON(filepath.Join(sentDirectory(settingsPath), message.ID+".json"), message)
}

// Save the message and attachment together with respect to messages clear.
func recordSentMessage(inbox, generation, settingsPath string, message sentMessage, file *messageFile) error {
	unlock, err := lockInbox(inbox)
	if err != nil {
		return err
	}
	defer unlock()
	current, err := inboxGeneration(inbox)
	if err != nil || current != generation {
		return err
	}
	if !dispatchID.MatchString(message.ID) {
		return errors.New("invalid message ID")
	}
	// An idempotent replay returns the original response, which can be older
	// than a receipt or manual retry already saved for the same dispatch.
	dir := sentDirectory(settingsPath)
	if _, err := os.Stat(filepath.Join(dir, message.ID+".json")); errors.Is(err, os.ErrNotExist) {
		if err := saveSentMessage(settingsPath, message); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if file != nil && message.Attachment != nil {
		name := message.ID + ".attachment"
		if _, err := os.Stat(filepath.Join(dir, name)); errors.Is(err, os.ErrNotExist) {
			return saveMessageFile(dir, name, file.Data)
		}
		return err
	}
	return nil
}

func deliveryLabel(item localDelivery, createdAt time.Time) string {
	switch {
	case item.Status == "delivered", item.Status == "accepted" && item.Kind == "email":
		return "Delivered"
	case item.Status == "failed":
		return "Failed"
	case time.Since(createdAt) >= 24*time.Hour:
		return "Failed"
	case item.Status == "pending":
		return "Sending"
	default:
		return "Awaiting recipient"
	}
}

type historyRow struct {
	id                        string
	workspaceID, fromID, toID string
	at                        time.Time
	from, to, title, content  string
	sent                      *sentMessage
	attachment                *messageFileRef
	attachmentPath            string
	topics                    []namedRef
}

func deliverySummary(deliveries []localDelivery, at time.Time) string {
	counts := make(map[string]int)
	for _, delivery := range deliveries {
		state := deliveryLabel(delivery, at)
		if state == "Sending" || state == "Awaiting recipient" {
			state = "Pending"
		}
		counts[state]++
	}
	if len(deliveries) > 0 && counts["Failed"] == len(deliveries) {
		return fmt.Sprintf("0/%d Delivered · %d Failed", len(deliveries), counts["Failed"])
	}
	var labels []string
	for _, state := range []string{"Delivered", "Failed", "Pending"} {
		count := counts[state]
		if count == 0 {
			continue
		}
		if state == "Delivered" {
			labels = append(labels, fmt.Sprintf("%d/%d Delivered", count, len(deliveries)))
		} else if len(deliveries) == 1 {
			labels = append(labels, state)
		} else {
			labels = append(labels, fmt.Sprintf("%d %s", count, state))
		}
	}
	if len(labels) == 0 {
		return "Pending"
	}
	return strings.Join(labels, " · ")
}

func deliveryFeedback(deliveries []localDelivery, at time.Time) string {
	var delivered, failed int
	for _, item := range deliveries {
		switch deliveryLabel(item, at) {
		case "Delivered":
			delivered++
		case "Failed":
			failed++
		}
	}
	icon := "·"
	switch {
	case len(deliveries) > 0 && failed == len(deliveries):
		icon = "✗"
	case failed > 0:
		icon = "⚠"
	case len(deliveries) > 0 && delivered == len(deliveries):
		icon = "✅"
	}
	return icon + " " + deliverySummary(deliveries, at)
}

func collectHistory(inbox, settingsPath string) ([]historyRow, error) {
	var rows []historyRow
	corrupt := false
	defer func() {
		if corrupt {
			fmt.Fprintln(os.Stderr, "Some local history records could not be read.")
		}
	}()
	if file, err := os.Open(inbox); err == nil {
		defer file.Close()
		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 0, 8192), 256<<10)
		for scanner.Scan() {
			var item receivedEvent
			if json.Unmarshal(scanner.Bytes(), &item) != nil {
				corrupt = true
				continue
			}
			if item.Type != "message.received" {
				continue
			}
			from, to, title := item.FromName, item.To, item.Title
			if item.FromEndpoint != nil && item.FromEndpoint.Name != "" {
				from = item.FromEndpoint.Name
			} else if from == "" {
				from = item.From
			}
			if item.ToEndpoint != nil && item.ToEndpoint.Name != "" {
				to = item.ToEndpoint.Name
			}
			if title == "" {
				title = item.Text
			}
			at := item.ReceivedAt
			if item.CreatedAt != nil && !item.CreatedAt.IsZero() {
				at = *item.CreatedAt
			}
			rows = append(rows, historyRow{id: item.ID, at: at, workspaceID: item.WorkspaceID, fromID: item.From, toID: item.To,
				from: from, to: to, title: title, content: item.Content, attachment: item.Attachment, attachmentPath: item.AttachmentPath, topics: item.Topics})
		}
		if err := scanner.Err(); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	files, err := filepath.Glob(filepath.Join(sentDirectory(settingsPath), "*.json"))
	if err != nil {
		return nil, err
	}
	for _, path := range files {
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var item sentMessage
		if err := json.Unmarshal(data, &item); err != nil {
			return nil, err
		}
		rows = append(rows, historyRow{id: item.ID, at: item.CreatedAt, workspaceID: item.Workspace.ID, fromID: item.From.ID, from: item.From.Name,
			to: strings.Join(item.Targets, ", "), title: item.Title, content: item.Content, sent: &item, attachment: item.Attachment})
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].at.After(rows[j].at) })
	return rows, nil
}

var errReceiptStale = errors.New("delivery receipts could not be refreshed")

func refreshSentReceipts(ctx context.Context, client profile, settingsPath string, item *sentMessage) error {
	waiting := false
	for _, delivery := range item.To {
		if label := deliveryLabel(delivery, item.CreatedAt); label == "Sending" || label == "Awaiting recipient" {
			waiting = true
			break
		}
	}
	if !waiting || !dispatchID.MatchString(item.ID) {
		return nil
	}
	result, err := fetchMessageResult(ctx, client, item.Workspace.ID, item.ID)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return errReceiptStale
	}
	return mergeSentReceipts(settingsPath, client.ID, item, result.To)
}

// Fetch outside the lock. A concurrent retry or clear may have changed the file.
func mergeSentReceipts(settingsPath, endpointID string, item *sentMessage, updates []localDelivery) error {
	if !dispatchID.MatchString(item.ID) {
		return errors.New("invalid message ID")
	}
	unlock, err := lockInbox(inboxPath(settingsPath, endpointID))
	if err != nil {
		return err
	}
	defer unlock()
	data, err := os.ReadFile(filepath.Join(sentDirectory(settingsPath), item.ID+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var latest sentMessage
	if err := json.Unmarshal(data, &latest); err != nil {
		return err
	}
	byID := make(map[string]localDelivery, len(updates))
	for _, update := range updates {
		byID[update.ID] = update
	}
	changed := false
	for i, current := range latest.To {
		next, ok := byID[current.ID]
		if !ok {
			continue
		}
		// Only a new attempt can supersede a terminal outcome.
		sameAttempt := len(next.Attempts) == len(current.Attempts)
		advanced := current.Status == "pending" && next.Status != "pending" ||
			current.Status == "accepted" && current.Kind != "email" && (next.Status == "delivered" || next.Status == "failed")
		if len(next.Attempts) > len(current.Attempts) || sameAttempt && advanced {
			latest.To[i] = next
			changed = true
		}
	}
	*item = latest
	if !changed {
		return nil
	}
	return saveSentMessage(settingsPath, latest)
}

func terminalText(value string) string {
	return strings.Map(func(ch rune) rune {
		if unicode.IsControl(ch) && ch != '\n' && ch != '\t' {
			return -1
		}
		return ch
	}, value)
}

var historyNameEscapes = strings.NewReplacer(
	"\\", "\\\\", "[", "\\[", "]", "\\]", "\n", "\\n", "\t", "\\t",
)

func bracketHistoryName(name string) string {
	return "[" + historyNameEscapes.Replace(terminalText(name)) + "]"
}

func printHistoryRow(row historyRow, states map[historyRef]historyState, client profile) {
	currentEndpointID := client.ID
	fmt.Printf("Title: %s\n", terminalText(row.title))
	if row.content != "" {
		fmt.Printf("Content: %s\n", terminalText(row.content))
	}
	if row.attachment != nil {
		var downloadURL string
		if row.attachment.URL != "" {
			if link, err := messageAttachmentLink(client.Server, row.attachment.URL); err == nil {
				downloadURL = link.String()
			}
		}
		fmt.Printf("Attachment: %s (%d bytes)", terminalText(row.attachment.Name), row.attachment.Size)
		if row.attachmentPath != "" {
			fmt.Printf(" · %s", strconv.QuoteToGraphic(row.attachmentPath))
		}
		if downloadURL != "" {
			fmt.Printf(" · %s", terminalText(downloadURL))
		}
		fmt.Println()
		if downloadURL != "" {
			fmt.Printf("Download: notily messages download %s %s\n",
				quoteDownloadArgument(downloadURL), quoteDownloadArgument("./"+terminalText(row.attachment.Name)))
		}
	}
	routeName := func(name string, ref historyRef) string {
		name = historyRouteName(name, ref, states)
		if ref.Kind == "endpoint" && ref.ID != "" && ref.ID == currentEndpointID {
			name += " (this device)"
		}
		return bracketHistoryName(name)
	}
	from := routeName(row.from, historyRef{Kind: "endpoint", ID: row.fromID})
	to := routeName(row.to, historyRef{Kind: "endpoint", ID: row.toID})
	if row.sent != nil {
		labels := make([]string, len(row.sent.Targets))
		for i, ref := range sentHistoryRefs(row.sent) {
			labels[i] = routeName(row.sent.Targets[i], ref)
		}
		to = strings.Join(labels, ", ")
	}
	route := from + " → " + to
	if len(row.topics) > 0 {
		topics := make([]string, 0, len(row.topics))
		for _, topic := range row.topics {
			name := topic.Name
			if name == "" {
				name = topic.ID
			}
			name = historyRouteName(name, historyRef{Kind: "topic", ID: topic.ID}, states)
			topics = append(topics, bracketHistoryName(name))
		}
		route += " via " + strings.Join(topics, ", ")
	}
	fmt.Println(route)
	timestamp := row.at.Local().Format("Jan 2, 2006 3:04:05 PM")
	if row.sent != nil {
		fmt.Printf("Sent at %s · %s\n", timestamp, deliveryFeedback(row.sent.To, row.at))
	} else {
		fmt.Printf("Received at %s\n", timestamp)
	}
	if row.id != "" {
		fmt.Printf("Message: %s\n", terminalText(row.id))
	}
	fmt.Println()
}

func quoteDownloadArgument(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func historyTimestamp(at time.Time) string {
	return at.Local().Format("1/2/2006, 3:04:05 PM")
}

func runMessages(ctx context.Context, client profile, profilePath, settingsPath string, args []string) error {
	if len(args) == 0 {
		return commandHelp("messages")
	}
	inbox := inboxPath(profilePath, client.ID)
	var generation string
	// Recover an interrupted clear before reading local history or retry data.
	if args[0] == "list" || args[0] == "show" || args[0] == "retry" {
		var err error
		generation, err = currentInboxGeneration(inbox)
		if err != nil {
			return err
		}
	}
	switch {
	case args[0] == "show" || args[0] == "retry":
		return runMessageResult(ctx, client, settingsPath, args[0], args[1:])
	case args[0] == "download":
		if len(args) != 3 {
			return errors.New("usage: notily messages download URL FILE")
		}
		descriptor, err := findDownloadDescriptor(inboxPath(profilePath, client.ID), settingsPath, client.Server, args[1])
		if err != nil {
			return err
		}
		return downloadWithDescriptor(ctx, client, args[1], args[2], descriptor)
	case args[0] == "list":
		flags := flag.NewFlagSet("messages "+args[0], flag.ContinueOnError)
		direction := flags.String("direction", "all", "all, sent, or received")
		search := flags.String("search", "", "Search message history")
		page := registerListPage(flags)
		if err := parseFlags(flags, args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 || (*direction != "all" && *direction != "sent" && *direction != "received") {
			return errors.New("use `notily messages list --help` for list options")
		}
		if err := page.validate(); err != nil {
			return err
		}
		rows, err := collectHistory(inbox, settingsPath)
		if err != nil {
			return err
		}
		query := strings.ToLower(strings.TrimSpace(*search))
		fmt.Println("Local message history · This device only")
		eligible := make([]historyRow, 0, len(rows))
		for _, row := range rows {
			if (*direction == "sent" && row.sent == nil) || (*direction == "received" && row.sent != nil) {
				continue
			}
			eligible = append(eligible, row)
		}
		// Search must resolve names before filtering or pagination; ordinary
		// listing fetches only the displayed page to keep latency bounded.
		var states map[string]map[historyRef]historyState
		if query != "" {
			states = messageHistoryStates(ctx, client, inbox, generation, settingsPath, eligible)
		}
		matched := 0
		var displayed []historyRow
		for _, row := range eligible {
			if !historyMatches(row, states[row.workspaceID], query) {
				continue
			}
			matched++
			if matched <= page.offset() {
				continue
			}
			if len(displayed) == page.limit {
				break
			}
			displayed = append(displayed, row)
		}
		if len(displayed) == 0 {
			fmt.Printf("No matching messages on page %d.\n", page.number)
			return nil
		}
		if states == nil {
			states = messageHistoryStates(ctx, client, inbox, generation, settingsPath, displayed)
		}
		warnedStale := false
		for index, row := range slices.Backward(displayed) {
			if row.sent != nil {
				if err := refreshSentReceipts(ctx, client, settingsPath, row.sent); err != nil {
					if !errors.Is(err, errReceiptStale) {
						return err
					}
					if !warnedStale {
						fmt.Fprintln(os.Stderr, "Showing cached delivery receipts; current status unavailable.")
						warnedStale = true
					}
				}
			}
			if index < len(displayed)-1 {
				fmt.Println(strings.Repeat("─", 48))
			}
			printHistoryRow(row, states[row.workspaceID], client)
		}
		page.footer(len(displayed), matched > page.offset()+page.limit)
		return nil
	case len(args) == 1 && args[0] == "follow":
		return followIncomingMessages(ctx, inbox)
	case len(args) == 2 && args[0] == "clear" && args[1] == "--yes":
		unlock, err := lockInbox(inbox)
		if err != nil {
			return fmt.Errorf("lock local inbox: %w", err)
		}
		defer unlock()
		if err := clearInbox(inbox); err != nil {
			return err
		}
		fmt.Println("✅ Cleared local message history.")
		return nil
	default:
		return errors.New("use notily help messages for usage")
	}
}

func runWorkspaceLogs(ctx context.Context, client profile, args []string) error {
	if len(args) == 0 {
		return commandHelp("logs")
	}
	flags := flag.NewFlagSet("logs "+args[0], flag.ContinueOnError)
	confirm := flags.Bool("yes", false, "confirm clearing shared logs")
	var page *listPage
	if args[0] == "show" {
		page = registerListPage(flags)
	}
	if err := parseFlags(flags, args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 || (args[0] != "show" && (args[0] != "clear" || !*confirm)) {
		return errors.New("use notily logs show or logs clear --yes")
	}
	if page != nil {
		if err := page.validate(); err != nil {
			return err
		}
	}
	workspaces, err := joinedWorkspaces(ctx, client)
	if err != nil {
		return err
	}
	workspace, err := pickWorkspace(workspaces)
	if err != nil {
		return err
	}
	path := inWorkspace("/api/logs", workspace.ID)
	if page == nil {
		return request(ctx, client, http.MethodDelete, path, nil, nil)
	}
	result, err := fetchLogPage(ctx, client, path, *page)
	if err != nil {
		return err
	}
	if len(result.Items) == 0 {
		fmt.Printf("No shared activity on page %d.\n", page.number)
		return nil
	}
	states := logHistoryStates(ctx, client, workspace.ID, result.Items)
	name := func(kind, id string) string { return logHistoryName(id, states[historyRef{Kind: kind, ID: id}]) }
	fmt.Println("Shared logs · Last 7 days · No message content")
	for _, entry := range result.Items {
		from := strconv.QuoteToGraphic(name("endpoint", entry.SenderID))
		target := strconv.QuoteToGraphic(name(entry.Target.Kind, entry.Target.ID))
		switch entry.Target.Kind {
		case "topic":
			target = "Topic " + target
		}
		var via string
		if len(entry.TopicIDs) > 0 {
			topics := make([]string, 0, len(entry.TopicIDs))
			for _, id := range entry.TopicIDs {
				topics = append(topics, "Topic "+strconv.QuoteToGraphic(name("topic", id)))
			}
			via = " via " + strings.Join(topics, ", ")
		}
		if entry.RetryAttempt > 0 {
			via += fmt.Sprintf(" (retry %d)", entry.RetryAttempt)
		}
		fmt.Print(entry.At.Local().Format(time.DateTime), "  ")
		switch entry.Action {
		case "endpoint_added":
			fmt.Printf("%s was added.\n", from)
		case "endpoint_removed":
			fmt.Printf("%s was removed.\n", from)
		case "endpoint_paused":
			fmt.Printf("%s paused messaging.\n", from)
		case "endpoint_resumed":
			fmt.Printf("%s resumed messaging.\n", from)
		case "endpoint_connected":
			fmt.Printf("%s connected.\n", from)
		case "endpoint_disconnected":
			fmt.Printf("%s disconnected.\n", from)
		case "topic_subscribed":
			fmt.Printf("%s subscribed to %s.\n", from, target)
		case "topic_unsubscribed":
			fmt.Printf("%s unsubscribed from %s.\n", from, target)
		case "message_sent":
			if entry.RetryAttempt > 0 {
				fmt.Printf("%s retried delivery to %s%s.\n", from, target, via)
				break
			}
			verb := "sent"
			if entry.Target.Kind == "topic" {
				verb = "published"
			}
			fmt.Printf("%s %s a message to %s.\n", from, verb, target)
		case "message_delivered":
			fmt.Printf("%s received a message from %s%s.\n", target, from, via)
		case "message_failed":
			fmt.Printf("Delivery from %s to %s%s failed (%s).\n", from, target, via, deliveryReason(entry.Code))
		case "message_accepted":
			fmt.Printf("The delivery service accepted a message from %s to %s%s.\n", from, target, via)
		case "message_rejected":
			fmt.Printf("A send from %s was rejected because messaging is paused for that endpoint.\n", from)
		default:
			fmt.Printf("%s · %s\n", strconv.QuoteToGraphic(entry.Action), from)
		}
	}
	page.footer(len(result.Items), result.HasMore)
	return nil
}

type sharedLogEntry struct {
	At       time.Time `json:"at"`
	Action   string    `json:"action"`
	SenderID string    `json:"sender_id"`
	Target   struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	} `json:"target"`
	Code         string   `json:"code"`
	TopicIDs     []string `json:"topic_ids"`
	RetryAttempt int      `json:"retry_attempt"`
}

func fetchLogPage(ctx context.Context, client profile, path string, page listPage) (pagedItems[sharedLogEntry], error) {
	var result pagedItems[sharedLogEntry]
	var batch struct {
		Items []sharedLogEntry `json:"items"`
		Next  string           `json:"next"`
		Page  int              `json:"page"`
	}
	if err := request(ctx, client, http.MethodGet, page.addQuery(path), nil, &batch); err != nil {
		return result, err
	}
	if batch.Page != page.number {
		return result, errors.New("the running Notily server did not return a numbered log page; restart it with the updated server code")
	}
	return pagedItems[sharedLogEntry]{Items: batch.Items, HasMore: batch.Next != ""}, nil
}

var transportFailures = map[string]string{
	"http_400":            "Webhook rejected the request (HTTP 400)",
	"http_401":            "Webhook authentication failed (HTTP 401)",
	"http_403":            "Webhook denied access (HTTP 403)",
	"http_404":            "Webhook URL not found (HTTP 404)",
	"http_405":            "Webhook does not accept POST requests (HTTP 405)",
	"http_408":            "Webhook request timed out (HTTP 408)",
	"http_410":            "Webhook URL is no longer available (HTTP 410)",
	"http_413":            "Webhook payload is too large (HTTP 413)",
	"http_415":            "Webhook rejected the content type (HTTP 415)",
	"http_422":            "Webhook rejected the payload (HTTP 422)",
	"http_429":            "Webhook rate limit reached (HTTP 429)",
	"http_500":            "Webhook server error (HTTP 500)",
	"http_502":            "Webhook bad gateway (HTTP 502)",
	"http_503":            "Webhook service unavailable (HTTP 503)",
	"http_504":            "Webhook gateway timed out (HTTP 504)",
	"smtp_421":            "Mail server unavailable (SMTP 421)",
	"smtp_450":            "Mailbox temporarily unavailable (SMTP 450)",
	"smtp_451":            "Mail server processing error (SMTP 451)",
	"smtp_452":            "Mail server has insufficient storage (SMTP 452)",
	"smtp_535":            "Mail server authentication failed (SMTP 535)",
	"smtp_550":            "Mail server rejected the message (SMTP 550)",
	"smtp_552":            "Mail server storage or message size limit (SMTP 552)",
	"smtp_553":            "Mail server rejected the recipient address (SMTP 553)",
	"smtp_554":            "Mail server rejected the message (SMTP 554)",
	"dns_failed":          "Could not resolve the receiver hostname (DNS)",
	"connection_refused":  "Receiver refused the network connection",
	"connection_failed":   "Could not connect to the receiver or the connection was interrupted",
	"certificate_failed":  "Receiver TLS certificate verification failed",
	"restricted_address":  "Receiver address is restricted",
	"signing_unavailable": "Webhook signing is unavailable",
	"mailbox_not_found":   "Recipient mailbox does not exist",
	"mailbox_disabled":    "Recipient mailbox is disabled",
	"mailbox_full":        "Recipient mailbox is full",
	"delivery_failed":     "Delivery failed; no specific cause was recorded",
}

func deliveryReason(code string) string {
	if reason, ok := transportFailures[code]; ok {
		return reason
	}
	if raw, ok := strings.CutPrefix(code, "http_"); ok && len(raw) == 3 {
		status, err := strconv.Atoi(raw)
		if err == nil && status >= 100 && status <= 599 && (status < 200 || status >= 300) {
			detail := "returned an unexpected response"
			switch status / 100 {
			case 3:
				detail = "redirected the request"
			case 4:
				detail = "rejected the request"
			case 5:
				detail = "server error"
			}
			return fmt.Sprintf("Webhook %s (HTTP %d)", detail, status)
		}
	}
	if raw, ok := strings.CutPrefix(code, "smtp_"); ok && len(raw) == 3 {
		status, err := strconv.Atoi(raw)
		if err == nil && status >= 400 && status <= 599 {
			temporary := ""
			if status < 500 {
				temporary = "temporarily "
			}
			return fmt.Sprintf("Mail server %srejected the message (SMTP %d)", temporary, status)
		}
	}
	switch code {
	case "empty_destination":
		return "no endpoints are subscribed to this topic"
	case "endpoint_plan_limit":
		return "the Endpoint exceeds its account plan limit"
	case "recipient_paused":
		return "messaging is paused for this recipient"
	case "sender_paused":
		return "messaging is paused on this device"
	case "topic_created":
		return "created without subscribers; add a subscriber before sending"
	case "topic_without_subscribers":
		return "has no subscribers; add a subscriber before sending"
	case "topic_not_found":
		return "no Topic with this ID was found; run `notily topics list`"
	case "invalid_topic_id":
		return "invalid Topic ID"
	case "invalid_topic_name":
		return "use a Topic name between 1 and 80 characters"
	case "message_not_found":
		return "no receipt was found for this device; receipts are kept for 24 hours"
	case "recipient_deleted":
		return "the original Endpoint was deleted"
	case "recipient_unsubscribed":
		return "the Endpoint is no longer subscribed to the original Topic"
	case "topic_deleted":
		return "the original Topic was deleted"
	case "recipient_not_allowed":
		return "the Endpoint does not have permission to receive this message"
	case "delivery_not_retryable":
		return "this delivery cannot be retried"
	case "delivery_outcome_unknown":
		return "delivery outcome is unknown; retrying could create a duplicate"
	case "retry_content_mismatch":
		return "the saved message or attachment differs from the original"
	case "retry_metadata_missing":
		return "the original delivery details are missing; send a new message to try again"
	case "sending_disabled", "workspace_access_required":
		return "this device does not have permission to send on this route"
	case "invalid_workspace":
		return "this device's messaging route is unavailable; check its entry in Endpoints"
	case "invalid_message":
		return "the server rejected the message format"
	case "invalid_text":
		return "enter a valid title or message body"
	case "invalid_recipient":
		return "invalid recipient name or ID"
	case "ambiguous_recipient":
		return "multiple Endpoints match the name; use an Endpoint ID from `notily endpoints list`"
	case "recipient_not_found":
		return "the recipient could not be found"
	case "recipient_unavailable":
		return "the recipient is unavailable; check its status in the Web Console"
	case "offline":
		return "the recipient was offline"
	case "notification_not_configured":
		return "open Notily on the iPhone or enable notifications in Settings for background delivery"
	case "busy":
		return "the recipient was busy"
	case "message_expired":
		return "the mobile delivery window has ended"
	case "delivery_timeout", "timeout":
		return "delivery timed out"
	case "delivery_unavailable":
		return "the recipient's delivery channel is unavailable for this message"
	case "rate_limited":
		return "the delivery limit was reached"
	case "encryption_key_unavailable":
		return "the recipient encryption key is unavailable; open Notily on that device"
	case "encryption_key_changed":
		return "encryption identity changed; verify the device"
	case "encryption_targets_changed":
		return "recipient protection changed; review and send again"
	case "encryption_prepare_expired":
		return "the send preparation expired; send again explicitly"
	case "attachment_storage_failed":
		return "the recipient could not save the attachment"
	case "invalid_attachment":
		return "choose a valid, non-empty attachment file"
	case "attachment_too_large":
		return "the attachment exceeds the size limit for your plan"
	case "attachment_upload_busy":
		return "uploads are busy; try again shortly"
	case "library_storage_limit":
		return "there is not enough space in Library for this attachment"
	case "library_access_denied":
		return "this device does not have access to Library storage"
	case "library_unavailable", "library_upload_failed":
		return "the server could not save the attachment to Library"
	case "invalid_idempotency_key":
		return "the server rejected the idempotency key; check the value passed to --idempotency-key"
	case "idempotency_key_conflict":
		return "this idempotency key was used for a different message; use a new key"
	case "send_outcome_unknown", "request_in_progress":
		return "the server has not confirmed the send yet"
	case "internal_error":
		return "the server could not complete the operation"
	case "":
		return "no further details were provided"
	default:
		return "server error " + strconv.QuoteToGraphic(code)
	}
}
