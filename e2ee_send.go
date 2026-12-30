package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type preparedRecipient struct {
	endpointRef
	RouteVersion int64         `json:"route_version,omitempty"`
	Encryption   string        `json:"encryption"`
	Identity     *e2eeIdentity `json:"identity,omitempty"`
	Code         string        `json:"code,omitempty"`
}
type preparedMessage struct {
	ID             string              `json:"id"`
	Workspace      string              `json:"workspace_id"`
	From           endpointRef         `json:"from"`
	Sender         e2eeIdentity        `json:"sender_identity"`
	Issued         string              `json:"issued_at"`
	Expires        string              `json:"expires_at"`
	PrepareExpires string              `json:"prepare_expires_at"`
	To             []preparedRecipient `json:"to"`
}
type encryptedSend struct {
	Grants     map[string]string `json:"grants,omitempty"`
	FileID     string            `json:"file_id,omitempty"`
	Descriptor *fileDescriptor   `json:"-"`
	PrepareID  string            `json:"prepare_id"`
	Envelopes  map[string]string `json:"envelopes"`
}

func includesTopic(to []string) bool {
	for _, ref := range to {
		if strings.HasPrefix(ref, "topic:") || strings.HasPrefix(ref, "topic-name:") {
			return true
		}
	}
	return false
}

// A fresh Prepare has a different ID even when the approved routes are identical.
func externalScope(prep preparedMessage) string {
	var routes []string
	for _, r := range prep.To {
		if r.Code == "" && r.Encryption == "server_readable" {
			routes = append(routes, fmt.Sprintf("%s %s %d %q", r.ID, r.Kind, r.RouteVersion, r.Name))
		}
	}
	if len(routes) == 0 {
		return ""
	}
	slices.Sort(routes)
	return digest64([]byte(prep.Workspace + "\n" + prep.From.ID + "\n" + strings.Join(routes, "\n")))
}

func prepareEncryptedSend(ctx context.Context, client profile, path string, input sendRequest, external bool, file *messageFile) (sendRequest, error) {
	p, id, err := registerE2EE(ctx, client, path)
	if err != nil {
		return input, err
	}
	var prep preparedMessage
	err = request(ctx, client, "POST", "/api/v1/messages/prepare", map[string]any{"workspace": input.Workspace, "to": input.To, "ttl": input.TTL}, &prep)
	if err != nil {
		return input, err
	}
	if !dispatchID.MatchString(prep.ID) || prep.Workspace != input.Workspace || prep.From.ID != client.ID || !sameIdentity(prep.Sender, id) || len(prep.To) == 0 {
		return input, errors.New("invalid encryption preparation")
	}
	issue, e1 := time.Parse(time.RFC3339, prep.Issued)
	expire, e2 := time.Parse(time.RFC3339, prep.Expires)
	until, e3 := time.Parse(time.RFC3339, prep.PrepareExpires)
	now := time.Now()
	ttl := 86400
	if input.TTL != nil {
		ttl = *input.TTL
	}
	if e1 != nil || e2 != nil || e3 != nil || expire.Sub(issue) != time.Duration(ttl)*time.Second || until.Sub(issue) != time.Duration(min(ttl, 120))*time.Second || !now.Before(until) || issue.After(now.Add(time.Minute)) {
		return input, errors.New("encryption preparation expired")
	}
	output := input
	output.E2EE = &encryptedSend{PrepareID: prep.ID, Envelopes: map[string]string{}}
	output.Title = ""
	output.Content = ""
	seen := map[string]bool{}
	for _, r := range prep.To {
		if !endpointUUID.MatchString(r.ID) || seen[r.ID] {
			return input, errors.New("invalid encryption recipient")
		}
		seen[r.ID] = true
		if r.Code == "" && r.Encryption == "e2ee" {
			if r.Identity == nil || r.Identity.EndpointID != r.ID {
				return input, errors.New("recipient encryption identity unavailable")
			}
			if err := pinIdentity(path, client, prep.Workspace, *r.Identity); err != nil {
				return input, err
			}
		}
		if r.Code == "" && r.Encryption != "e2ee" && r.Encryption != "server_readable" {
			return input, errors.New("recipient encryption protection unavailable")
		}

		if r.Code == "" && r.Encryption == "server_readable" {
			if r.Kind != "email" && r.Kind != "webhook" {
				return input, errors.New("unexpected external delivery")
			}
			fmt.Fprintf(os.Stderr, "Server-readable recipient: %s (%s, %s)\n", terminalText(r.Name), r.Kind, r.ID)
		}
	}
	scope := externalScope(prep)
	if input.ExternalScope != "" && scope == "" {
		return input, errors.New("external recipients changed; review them again before sending")
	}
	requireScope := includesTopic(input.To) || input.ExternalScope != ""
	if scope != "" && (!external || (requireScope && input.ExternalScope != scope)) {
		return input, fmt.Errorf("external recipients can read message contents; confirm with --allow-server-readable=%s", scope)
	}
	output.ExternalScope = scope
	descriptor, devices, err := stageEncryptedFile(ctx, client, prep, file)
	if err != nil {
		return input, err
	}
	if descriptor != nil {
		output.E2EE.FileID = descriptor.FileID
		output.E2EE.Descriptor = descriptor
		output.E2EE.Grants = map[string]string{}
		for _, dev := range devices {
			if err := pinIdentity(path, client, prep.Workspace, dev); err != nil {
				return input, err
			}
			grant := map[string]any{"v": 1, "purpose": "file_grant", "workspace_id": prep.Workspace, "issuer": client.ID, "recipient": dev.EndpointID, "issuer_signing_kid": id.SigningKid, "recipient_encryption_kid": dev.EncryptionKid, "file": descriptor}
			compact, err := sealJOSE(p, id.SigningKid, "notily-e2ee-file-grant+jws", grant, dev)
			if err != nil {
				return input, err
			}
			if _, ok := output.E2EE.Grants[dev.EndpointID]; ok {
				return input, errors.New("duplicate file grant recipient")
			}
			output.E2EE.Grants[dev.EndpointID] = compact
		}
		if output.E2EE.Grants[client.ID] == "" {
			return input, errors.New("sender file grant unavailable")
		}

	}
	for _, r := range prep.To {
		if r.Code != "" {
			continue
		}
		switch r.Encryption {
		case "e2ee":
			if r.Identity == nil || r.Identity.EndpointID != r.ID {
				return input, errors.New("recipient encryption identity unavailable")
			}
			if err := pinIdentity(path, client, prep.Workspace, *r.Identity); err != nil {
				return input, err
			}
			claims := e2eeClaims{Attachment: descriptor, Version: 1, ID: prep.ID, Workspace: prep.Workspace, From: client.ID, To: r.ID, Issued: prep.Issued, Expires: prep.Expires, SenderKid: id.SigningKid, RecipientKid: r.Identity.EncryptionKid, Title: input.Title, Content: input.Content, CorrelationID: input.CorrelationID, ReplyTo: input.ReplyTo}
			envelope, err := sealE2EE(p, claims, *r.Identity)
			if err != nil {
				return input, err
			}
			output.E2EE.Envelopes[r.ID] = envelope
		case "server_readable":
			if r.Kind != "email" && r.Kind != "webhook" {
				return input, errors.New("unexpected external delivery")
			}
			output.Title = input.Title
			output.Content = input.Content
		default:
			return input, errors.New("recipient encryption protection unavailable")
		}
	}
	if scope != "" && descriptor != nil {
		if err := stageExternalCopy(ctx, client, prep, descriptor, file); err != nil {
			return input, err
		}
	}
	return output, nil
}

type preparedReplay struct {
	ExternalScope string          `json:"external_scope,omitempty"`
	Fingerprint   string          `json:"fingerprint"`
	Request       sendRequest     `json:"request"`
	Descriptor    *fileDescriptor `json:"descriptor,omitempty"`
}

func preparedSendForKey(ctx context.Context, client profile, path, inbox, generation, key string, input sendRequest, file *messageFile) (sendRequest, error) {
	if key == "" {
		return prepareEncryptedSend(ctx, client, path, input, input.AllowServerReadable, file)
	}
	fileHash := ""
	fileName := ""
	if file != nil {
		fileHash = digest64(file.Data)
		fileName = file.Name
	}
	raw, err := json.Marshal(struct {
		Input    sendRequest
		FileHash string
		FileName string
	}{input, fileHash, fileName})
	if err != nil {
		return input, err
	}
	fingerprint := digest64(raw)
	dir := e2eeDir(path, client)
	if err := ensureE2EEDirectory(dir); err != nil {
		return input, err
	}
	keyHash := digest64([]byte(key))
	unlockKey, err := lockInbox(filepath.Join(dir, "send-"+keyHash))
	if err != nil {
		return input, err
	}
	defer unlockKey()
	cache := filepath.Join(sentDirectory(path), "prepared", keyHash+".json")
	unlock, err := lockInbox(inbox)
	if err != nil {
		return input, err
	}
	data, err := os.ReadFile(cache)
	unlock()
	if err == nil {
		var saved preparedReplay
		if json.Unmarshal(data, &saved) != nil || saved.Fingerprint != fingerprint || saved.Request.E2EE == nil {
			return input, errors.New("idempotency key belongs to a different request")
		}
		saved.Request.E2EE.Descriptor = saved.Descriptor
		if input.ExternalScope != "" && saved.ExternalScope != input.ExternalScope {
			return input, errors.New("external recipients differ from the original request")
		}
		if saved.ExternalScope != "" || saved.Request.Title != "" || saved.Request.Content != "" {
			if !input.AllowServerReadable || (includesTopic(input.To) && input.ExternalScope == "") {
				return input, errors.New("use the original external recipient authorization to replay this request")
			}
		}
		return saved.Request, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return input, err
	}
	sealed, err := prepareEncryptedSend(ctx, client, path, input, input.AllowServerReadable, file)
	if err != nil {
		return input, err
	}
	unlock, err = lockInbox(inbox)
	if err != nil {
		return input, err
	}
	defer unlock()
	current, err := inboxGeneration(inbox)
	if err != nil {
		return input, err
	}
	if current != generation {
		return input, errors.New("history was cleared during message preparation; send again explicitly")
	}
	replay := preparedReplay{ExternalScope: sealed.ExternalScope, Fingerprint: fingerprint, Request: sealed, Descriptor: sealed.E2EE.Descriptor}
	if err := saveJSON(cache, replay); err != nil {
		return input, err
	}
	return sealed, nil
}
