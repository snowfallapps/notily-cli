package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type messageResult struct {
	Encryption string `json:"encryption,omitempty"`
	replyFailure
	ID             string          `json:"id,omitempty"`
	Workspace      namedRef        `json:"workspace,omitzero"`
	From           endpointRef     `json:"from,omitzero"`
	CreatedAt      time.Time       `json:"created_at,omitzero"`
	Status         string          `json:"status,omitempty"`
	Reason         string          `json:"reason,omitempty"`
	RecipientIndex *int            `json:"recipient_index,omitempty"`
	To             []localDelivery `json:"to,omitempty"`
	Topics         []namedRef      `json:"topics,omitempty"`
	Attachment     *messageFileRef `json:"attachment,omitempty"`
}

func historyTargetLabels(refs, labels []string, result messageResult) []historyRef {
	targets := make([]historyRef, len(refs))
	for i, ref := range refs {
		prefix, value, qualified := strings.Cut(ref, ":")
		if qualified && (prefix == "topic" || prefix == "topic-name") {
			index := slices.IndexFunc(result.Topics, func(topic namedRef) bool {
				return (prefix == "topic" && strings.EqualFold(topic.ID, value)) || (prefix == "topic-name" && topic.Name == value)
			})
			if index >= 0 {
				targets[i] = historyRef{Kind: "topic", ID: result.Topics[index].ID}
			}
			if index >= 0 && result.Topics[index].Name != "" {
				labels[i] = "#" + strings.TrimPrefix(result.Topics[index].Name, "#")
			} else {
				labels[i] = "#" + strings.TrimPrefix(strings.TrimPrefix(labels[i], "topic: "), "#")
			}
			continue
		}
		if target := historyDeliveryRef(result.To, ref); target.ID != "" {
			targets[i] = historyRef{Kind: "endpoint", ID: target.ID}
			if target.Name != "" {
				labels[i] = target.Name
			}
		}
	}
	return targets
}

func printMessageResult(result messageResult, jsonOutput, details bool) error {
	if jsonOutput {
		for index, target := range result.To {
			// Preserve the SMTP transport state in JSON for scripts.
			if target.Kind == "email" && target.Status == "accepted" {
				result.To[index].DeliveryState = "accepted"
				continue
			}
			label := deliveryLabel(target, result.CreatedAt)
			result.To[index].DeliveryState = strings.ReplaceAll(strings.ToLower(label), " ", "_")
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	}
	fmt.Printf("Message: %s\n", result.ID)
	fmt.Println(deliveryFeedback(result.To, result.CreatedAt))
	if protection := protectionLabel(result.Encryption); protection != "" {
		fmt.Println("Protection: " + protection)
	}
	for _, target := range result.To {
		label := deliveryLabel(target, result.CreatedAt)
		name := terminalText(target.Name)
		if protection := protectionLabel(target.Encryption); protection != "" {
			label += " · " + protection
		}
		if details {
			name += " (" + target.ID + ")"
			at := target.DeliveredAt
			if target.Status == "failed" {
				at = target.FailedAt
			} else if target.Status == "accepted" {
				at = target.AcceptedAt
			}
			if at != nil {
				label += " · " + historyTimestamp(*at)
			}
			if target.Retryable {
				label += " · Can retry"
			} else if target.RetryBlockedReason != "" && target.RetryBlockedReason != target.Code {
				label += " · " + deliveryReason(target.RetryBlockedReason)
			}
		}
		if target.Status == "failed" && target.Code != "" {
			fmt.Fprintf(os.Stderr, "%s: %s · %s\n", name, label, deliveryReason(target.Code))
			continue
		}
		fmt.Printf("%s: %s\n", name, label)
	}
	return nil
}

func fetchMessageResult(ctx context.Context, client profile, workspaceID, id string) (messageResult, error) {
	var result messageResult
	path := inWorkspace("/api/v1/messages/"+id, workspaceID)
	response, err := doRequest(ctx, client, http.MethodGet, path, nil, "", 10*time.Second)
	if err != nil {
		return result, fmt.Errorf("could not reach the server to check message %s: %w", id, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return result, fmt.Errorf("could not check message %s: %w", id, readRequestError(response))
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&result); err != nil {
		return result, fmt.Errorf("read message result (%d): %w", response.StatusCode, err)
	}
	if result.ID != id || len(result.To) == 0 {
		return result, fmt.Errorf("the server returned no matching delivery receipt for message %s", id)
	}
	return result, nil
}

func runMessageResult(ctx context.Context, client profile, settingsPath, action string, args []string) error {
	flags := flag.NewFlagSet("messages "+action, flag.ContinueOnError)
	jsonOutput := flags.Bool("json", false, "print the result as JSON")
	var to string
	var targetSet bool
	if action == "retry" {
		flags.Func("to", "failed recipient Endpoint ID", func(value string) error {
			if targetSet {
				return errors.New("retry takes only one --to Endpoint ID")
			}
			targetSet = true
			to = strings.ToLower(strings.TrimSpace(value))
			return nil
		})
	}
	options, positional := splitSendArguments(flags, args)
	if err := parseFlags(flags, options); err != nil {
		return err
	}
	if len(positional) != 1 {
		return errors.New("specify exactly one message ID from the send result")
	}
	id := strings.ToLower(strings.TrimSpace(positional[0]))
	if !dispatchID.MatchString(id) {
		return fmt.Errorf("invalid message ID %q; use the 32-character ID from `notily send`", positional[0])
	}
	if action == "retry" && !endpointUUID.MatchString(to) {
		return fmt.Errorf("use --to with one failed recipient Endpoint ID; find it with `notily messages show %s`", id)
	}
	var original sentMessage
	data, err := os.ReadFile(filepath.Join(sentDirectory(settingsPath), id+".json"))
	if err == nil {
		if err := json.Unmarshal(data, &original); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else if action == "retry" {
		return fmt.Errorf("message %s is not in this device's sent history. Use `notily messages list --direction sent` to find the original", id)
	}
	workspaceID := original.Workspace.ID
	if workspaceID == "" {
		if action == "retry" {
			return errors.New("the original message has no saved delivery route")
		}
		workspaces, err := joinedWorkspaces(ctx, client)
		if err != nil {
			return err
		}
		workspace, err := pickWorkspace(workspaces)
		if err != nil {
			return err
		}
		workspaceID = workspace.ID
	}
	result, err := fetchMessageResult(ctx, client, workspaceID, id)
	if err != nil {
		return err
	}
	if action == "retry" {
		return retryMessage(ctx, client, settingsPath, original, result, to, *jsonOutput)
	}
	if !*jsonOutput {
		refs := make([]historyRef, 0, len(result.To))
		for _, target := range result.To {
			refs = append(refs, historyRef{Kind: "endpoint", ID: target.ID})
		}
		states := fetchHistoryStates(ctx, client, workspaceID, refs)
		for i, ref := range refs {
			result.To[i].Name = historyLabel(result.To[i].Name, states[ref])
		}
	}
	return printMessageResult(result, *jsonOutput, true)
}

func retryMessage(ctx context.Context, client profile, settingsPath string, original sentMessage, result messageResult, to string, jsonOutput bool) error {
	target, err := retryRecipient(result, to)
	if err != nil {
		return err
	}
	var file *messageFile
	if original.Attachment != nil && original.EncryptedAttachment == nil {
		copy, err := os.Open(filepath.Join(sentDirectory(settingsPath), result.ID+".attachment"))
		if err != nil {
			return fmt.Errorf("retry requires the original attachment: %w", err)
		}
		defer copy.Close()
		data, err := io.ReadAll(io.LimitReader(copy, maxAttachmentBytes+1))
		if err != nil {
			return fmt.Errorf("read original attachment: %w", err)
		}
		if len(data) == 0 || len(data) > maxAttachmentBytes || len(data) != original.Attachment.Size {
			return errors.New("the saved attachment differs from the original")
		}
		file = &messageFile{messageFileRef: *original.Attachment, Data: data}
	}
	input := struct {
		Workspace    string `json:"workspace"`
		EndpointID   string `json:"endpoint_id"`
		Title        string `json:"title,omitempty"`
		Content      string `json:"content,omitempty"`
		E2EEEnvelope string `json:"e2ee_envelope,omitempty"`
		Version      int    `json:"version"`
	}{result.Workspace.ID, to, original.Title, original.Content, "", len(target.Attempts)}
	if target.Encryption == "e2ee" {
		if original.E2EE == nil || original.E2EE.Envelopes[to] == "" {
			return errors.New("original encrypted message unavailable; send a new message")
		}
		input.E2EEEnvelope = original.E2EE.Envelopes[to]
		input.Title = ""
		input.Content = ""
		file = nil
	} else if target.Encryption != "server_readable" {
		return errors.New("original delivery protection unknown; send a new message")
	}
	showProgress("Retrying", jsonOutput)
	response, err := postMessage(ctx, client, "/api/v1/messages/"+result.ID+"/retry", input, "", file)
	if err != nil {
		return unconfirmedSendError("retry", result.ID, "", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		err := readRequestError(response)
		if response.StatusCode >= 500 {
			return unconfirmedSendError("retry", result.ID, "", err)
		}
		return fmt.Errorf("retry failed: %w", err)
	}
	var delivery localDelivery
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&delivery); err != nil {
		return unconfirmedSendError("retry", result.ID, "", err)
	}
	if delivery.ID != to {
		return unconfirmedSendError("retry", result.ID, "", nil)
	}
	result.To = []localDelivery{delivery}
	if err := mergeSentReceipts(settingsPath, client.ID, &original, result.To); err != nil {
		fmt.Fprintln(os.Stderr, "Retry finished, but local history could not be updated:", err)
	}
	if err := printMessageResult(result, jsonOutput, true); err != nil {
		return err
	}
	if delivery.Status == "failed" {
		return errors.New("delivery failed")
	}
	return nil
}

func retryRecipient(result messageResult, endpointID string) (localDelivery, error) {
	index := slices.IndexFunc(result.To, func(target localDelivery) bool { return target.ID == endpointID })
	if index < 0 {
		return localDelivery{}, fmt.Errorf("Endpoint %s is not a recipient of this message. Run `notily messages show %s` to see its recipients", endpointID, result.ID)
	}
	target := result.To[index]
	switch label := deliveryLabel(target, result.CreatedAt); label {
	case "Delivered":
		return target, fmt.Errorf("delivery to %q is already %s", terminalText(target.Name), strings.ToLower(label))
	case "Sending", "Awaiting recipient":
		return target, fmt.Errorf("delivery to %q is %s. Run `notily messages show %s` for the latest status", terminalText(target.Name), strings.ToLower(label), result.ID)
	}
	if target.Status != "failed" {
		return target, fmt.Errorf("cannot retry delivery to %q: the receipt window expired", terminalText(target.Name))
	}
	if !target.Retryable {
		reason := target.RetryBlockedReason
		if reason == "" {
			reason = target.Code
		}
		if reason == "" {
			reason = "delivery_not_retryable"
		}
		return target, fmt.Errorf("cannot retry delivery to %q: %s", terminalText(target.Name), deliveryReason(reason))
	}
	return target, nil
}

func protectionLabel(value string) string {
	switch value {
	case "e2ee":
		return "End-to-end encrypted"
	case "mixed":
		return "Mixed protection"
	case "server_readable":
		return "Server-readable"
	default:
		return ""
	}
}
