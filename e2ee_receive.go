package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type encryptedFrame struct {
	Envelope       string       `json:"envelope"`
	SenderIdentity e2eeIdentity `json:"sender_identity"`
	Issued         string       `json:"issued_at"`
	Expires        string       `json:"expires_at"`
	RecipientKid   string       `json:"recipient_encryption_kid"`
}
type replayMarker struct {
	Key     string    `json:"key"`
	Digest  string    `json:"digest"`
	Expires time.Time `json:"expires_at"`
}

func replayKey(client profile, e receivedEvent) string {
	hash := sha256.Sum256([]byte(strings.Join([]string{strings.TrimRight(client.Server, "/"), client.ID, e.WorkspaceID, e.From, e.To, e.ID}, "\x00")))
	return hex.EncodeToString(hash[:])
}
func authenticateEvent(ctx context.Context, client profile, path string, p e2eePrivate, m frame, e *receivedEvent) error {
	e.Encryption = m.Encryption
	if m.To != client.ID || !dispatchID.MatchString(m.ID) || !endpointUUID.MatchString(m.WorkspaceID) || !endpointUUID.MatchString(m.From) {
		return errors.New("invalid incoming message context")
	}
	switch m.Encryption {
	case "e2ee":
		if m.E2EE == nil || m.Title != "" || m.Content != "" || m.Text != "" {
			return errors.New("invalid encrypted message transport")
		}
		f := m.E2EE
		if _, err := os.Stat(filepath.Join(e2eeDir(path, client), "identity.pending.json")); err == nil {
			return errors.New("encryption rotation pending")
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		current, err := loadE2EEPrivate(path, client)
		if err != nil {
			return err
		}
		p = current
		identity, err := p.identity(client.ID)
		if err != nil || identity.EncryptionKid != f.RecipientKid {
			return errors.New("recipient encryption key unavailable")
		}
		claims := e2eeClaims{Version: 1, ID: m.ID, Workspace: m.WorkspaceID, From: m.From, To: m.To, Issued: f.Issued, Expires: f.Expires, SenderKid: f.SenderIdentity.SigningKid, RecipientKid: f.RecipientKid, CorrelationID: m.CorrelationID, ReplyTo: m.ReplyTo}
		c, err := openE2EE(p, f.Envelope, f.SenderIdentity, claims, time.Now())
		if err != nil {
			return err
		}
		if err := verifyDirectory(ctx, client, path, m.WorkspaceID, f.SenderIdentity); err != nil {
			return err
		}
		if c.Attachment != nil {
			d := c.Attachment
			if m.Attachment == nil || m.Attachment.Encryption != "e2ee" || m.Attachment.ID != d.FileID || m.Attachment.CipherID != d.CipherID || m.Attachment.Size != d.CiphertextSize || !validFileDescriptor(*d) {
				return errors.New("encrypted attachment metadata mismatch")
			}
			link, err := messageAttachmentLink(client.Server, m.Attachment.URL)
			if err != nil {
				return err
			}
			if strings.HasPrefix(link.Path, "/api/v1/e2ee/files/") && link.Path != "/api/v1/e2ee/files/"+d.FileID+"/download" {
				return errors.New("encrypted attachment address mismatch")
			}
			e.EncryptedAttachment = d
			e.Attachment = &messageFileRef{ID: d.FileID, CipherID: d.CipherID, Encryption: "e2ee", Name: d.Name, Size: d.Size, MediaType: d.MediaType, URL: m.Attachment.URL}
		} else if m.Attachment != nil {
			return errors.New("unsigned attachment")
		}
		e.Title = c.Title
		e.Content = c.Content
		e.Text = c.Title
		if c.Content != "" {
			if e.Text != "" {
				e.Text += "\n"
			}
			e.Text += c.Content
		}
		e.AuthenticatedSource = "device"
		expiry, _ := time.Parse(time.RFC3339, c.Expires)
		digest := sha256.Sum256([]byte(f.Envelope))
		e.Replay = &replayMarker{replayKey(client, *e), hex.EncodeToString(digest[:]), expiry}
	case "server_readable":
		if m.E2EE != nil || m.FromEndpoint == nil || m.FromEndpoint.ID != m.From || m.CreatedAt == nil {
			return errors.New("invalid server-readable message")
		}
		// Only a server-authenticated API/MCP endpoint can be explicitly authorized for Hooks.
		if m.FromEndpoint.Kind == "api" || m.FromEndpoint.Kind == "mcp" {
			e.AuthenticatedSource = "server"
		}
		expiry := m.CreatedAt.Add(24 * time.Hour)
		if !time.Now().Before(expiry) || m.CreatedAt.After(time.Now().Add(time.Minute)) {
			return errors.New("server-readable message expired")
		}
		payload, err := json.Marshal(m)
		if err != nil {
			return err
		}
		digest := sha256.Sum256(payload)
		e.Replay = &replayMarker{replayKey(client, *e), hex.EncodeToString(digest[:]), expiry}
	default:
		return errors.New("message encryption protection unavailable")
	}
	return nil
}

type receiptJournal struct {
	Offset int64         `json:"offset"`
	Event  receivedEvent `json:"event"`
}

func receiptMarkerPath(inbox, key string) string {
	h := sha256.Sum256([]byte(key))
	return filepath.Join(inbox+".replay.d", hex.EncodeToString(h[:])+".json")
}
func existingReceipt(inbox, key string) (*replayMarker, error) {
	raw, err := os.ReadFile(receiptMarkerPath(inbox, key))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m replayMarker
	if json.Unmarshal(raw, &m) != nil || m.Key != key || m.Digest == "" || m.Expires.IsZero() {
		return nil, errors.New("invalid replay protection state")
	}
	return &m, nil
}
func syncParent(path string) error {
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Every inbox lock recovers the single outstanding write before clear, follow
// or receive. The journal stays until both history and replay marker are durable.
// No recovering process schedules a Hook; only the original first receipt can.
func recoverReceipt(path string) error {
	journalPath := path + ".receipt-pending"
	raw, err := os.ReadFile(journalPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var j receiptJournal
	if json.Unmarshal(raw, &j) != nil || j.Offset < 0 || j.Event.Replay == nil || j.Event.Replay.Key == "" || j.Event.Replay.Digest == "" {
		return errors.New("invalid pending message receipt")
	}
	line, err := json.Marshal(j.Event)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	if size < j.Offset || size > j.Offset+int64(len(line)) {
		return errors.New("pending receipt conflicts with local history")
	}
	existing := make([]byte, size-j.Offset)
	if len(existing) > 0 {
		if _, err := file.ReadAt(existing, j.Offset); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if !bytes.Equal(existing, line[:len(existing)]) {
			return errors.New("pending receipt differs from local history")
		}
	}
	if size != j.Offset+int64(len(line)) {
		if err := file.Truncate(j.Offset); err != nil {
			return err
		}
		if _, err := file.WriteAt(line, j.Offset); err != nil {
			return err
		}
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if previous, err := existingReceipt(path, j.Event.Replay.Key); err != nil {
		return err
	} else if previous != nil && previous.Digest != j.Event.Replay.Digest {
		return errors.New("conflicting replay protection state")
	}
	if err := saveJSON(receiptMarkerPath(path, j.Event.Replay.Key), j.Event.Replay); err != nil {
		return err
	}
	if err := os.Remove(journalPath); err != nil {
		return err
	}
	return syncParent(journalPath)
}
func gcReplayMarkers(path string) {
	dir := path + ".replay.d"
	stamp := filepath.Join(dir, ".gc")
	if stampInfo, err := os.Stat(stamp); err == nil && time.Since(stampInfo.ModTime()) < time.Hour {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	now := time.Now()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		file := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		var mark replayMarker
		if json.Unmarshal(data, &mark) == nil && !mark.Expires.IsZero() && !now.Before(mark.Expires) {
			_ = os.Remove(file)
		}
	}
	_ = os.WriteFile(stamp, nil, 0600)
}

// Caller holds the inbox lock. Marker storage is independent of user history.
func recordAuthenticatedEvent(inbox *os.File, e receivedEvent) (bool, error) {
	if e.Replay == nil || !time.Now().Before(e.Replay.Expires) {
		return false, errors.New("active authenticated message required")
	}
	path := inbox.Name()
	if err := recoverReceipt(path); err != nil {
		return false, err
	}
	if previous, err := existingReceipt(path, e.Replay.Key); err != nil {
		return false, err
	} else if previous != nil {
		if previous.Digest != e.Replay.Digest {
			return false, errors.New("conflicting message replay")
		}
		return false, nil
	}
	info, err := inbox.Stat()
	if err != nil {
		return false, err
	}
	if err := saveJSON(path+".receipt-pending", receiptJournal{info.Size(), e}); err != nil {
		return false, err
	}
	if err := recoverReceipt(path); err != nil {
		return false, err
	}
	gcReplayMarkers(path)
	return true, nil
}
