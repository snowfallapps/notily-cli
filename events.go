package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type receivedEvent struct {
	EncryptedAttachment *fileDescriptor `json:"_encrypted_attachment,omitempty"`
	Encryption          string          `json:"encryption,omitempty"`
	AuthenticatedSource string          `json:"authenticated_source,omitempty"`
	Replay              *replayMarker   `json:"_replay,omitempty"`
	Type                string          `json:"type"`
	ID                  string          `json:"message_id"`
	From                string          `json:"from"`
	To                  string          `json:"to"`
	Text                string          `json:"text"`
	Title               string          `json:"title,omitempty"`
	Content             string          `json:"content,omitempty"`
	ReceivedAt          time.Time       `json:"received_at"`
	WorkspaceID         string          `json:"workspace_id,omitempty"`
	WorkspaceName       string          `json:"workspace_name,omitempty"`
	FromEndpoint        *endpointRef    `json:"from_endpoint,omitempty"`
	ToEndpoint          *endpointRef    `json:"to_endpoint,omitempty"`
	Topics              []namedRef      `json:"topics,omitempty"`
	FromName            string          `json:"from_name,omitempty"`
	CreatedAt           *time.Time      `json:"created_at,omitempty"`
	CorrelationID       string          `json:"correlation_id,omitempty"`
	ReplyTo             string          `json:"reply_to,omitempty"`
	Attachment          *messageFileRef `json:"attachment,omitempty"`
	AttachmentPath      string          `json:"attachment_path,omitempty"`
}

func inboxPath(profilePath, endpointID string) string {
	return filepath.Join(filepath.Dir(profilePath), "inbox-"+endpointID+".jsonl")
}

func printStatus(ctx context.Context, path string, client profile) error {
	id, presenceErr := controlPresence(ctx, path, "status")
	if presenceErr != nil && !errors.Is(presenceErr, errNoPresence) {
		return presenceErr
	}
	state := "unavailable"
	if id == client.ID {
		state = "active"
	}
	lookupCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	workspaces, err := listWorkspaceEntries(lookupCtx, client)
	if err == nil {
		selected, err := pickWorkspace(joinedWorkspaceRefs(workspaces))
		if err == nil {
			for _, item := range workspaces {
				if item.ID != selected.ID {
					continue
				}
				if item.PlanLocked {
					state = "plan_limit"
				} else if item.MessagingPaused {
					state = "paused"
				}
				break
			}
		}
	}
	fmt.Printf("Endpoint ID: %s\nServer: %s\nStatus: %s\n", client.ID, client.Server, statusIndicator(state))
	if state == "plan_limit" {
		fmt.Println("This Endpoint can sign in but cannot send or receive messages on the current account plan.")
	}
	if state == "unavailable" {
		if errors.Is(presenceErr, errNoPresence) {
			fmt.Println("Receiving has stopped on this device. Run `notily login` to start it again.")
		} else {
			fmt.Println("Reconnecting to receive messages.")
		}
	}
	return nil
}

func followIncomingMessages(ctx context.Context, path string) error {
	unlock, err := lockInbox(path)
	if err != nil {
		return err
	}
	generation, err := inboxGeneration(path)
	if err != nil {
		unlock()
		return err
	}
	file, err := os.Open(path)
	if err == nil {
		if _, err := file.Seek(0, io.SeekEnd); err != nil {
			unlock()
			file.Close()
			return err
		}
	}
	unlock()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for errors.Is(err, os.ErrNotExist) {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			file, err = os.Open(path)
		}
	}
	if err != nil {
		return err
	}
	ticker.Stop()
	defer file.Close()

	return followEvents(ctx, file, generation, func(line []byte) error {
		var event receivedEvent
		if json.Unmarshal(line, &event) != nil || event.Type != "message.received" {
			return nil
		}
		event.EncryptedAttachment = nil
		event.Replay = nil
		event.AuthenticatedSource = ""
		return json.NewEncoder(os.Stdout).Encode(event)
	})
}

// Publish the next generation only after truncation. If clear is interrupted,
// the next lock holder completes it before any new message can be appended.
func clearInbox(path string) error {
	if err := saveJSON(path+".clearing", rand.Text()); err != nil {
		return err
	}
	return finishInboxClear(path)
}

func finishInboxClear(path string) error {
	pending := path + ".clearing"
	if _, err := os.Stat(pending); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	// Derive the sent directory from the locked inbox, never from marker data.
	id := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "inbox-"), ".jsonl")
	if id == "" || inboxPath(path, id) != path {
		return errors.New("invalid local inbox path")
	}
	if err := os.RemoveAll(path + ".attachments"); err != nil {
		return fmt.Errorf("clear received attachments: %w", err)
	}
	if err := os.RemoveAll(sentDirectory(defaultsPath(path, id))); err != nil {
		return fmt.Errorf("clear sent history: %w", err)
	}
	// Keep the inode open for the background receiver and followers.
	if err := os.Truncate(path, 0); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(pending, path+".generation")
}

// Take the generation after any interrupted clear has been recovered.
func currentInboxGeneration(path string) (string, error) {
	unlock, err := lockInbox(path)
	if err != nil {
		return "", err
	}
	defer unlock()
	return inboxGeneration(path)
}

func inboxGeneration(path string) (string, error) {
	data, err := os.ReadFile(path + ".generation")
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return string(data), err
}

func followEvents(ctx context.Context, file *os.File, generation string, handle func([]byte) error) error {
	reader := bufio.NewReader(file)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	var line []byte
	for {
		current, err := inboxGeneration(file.Name())
		if err != nil {
			return err
		}
		if current != generation {
			if _, err := file.Seek(0, io.SeekStart); err != nil {
				return err
			}
			generation = current
			reader.Reset(file)
			line = line[:0]
		}
		part, err := reader.ReadBytes('\n')
		line = append(line, part...)
		if err == nil {
			if err := handle(line); err != nil {
				return err
			}
			line = line[:0]
			continue
		}
		if !errors.Is(err, io.EOF) {
			return err
		}
		offset, seekErr := file.Seek(0, io.SeekCurrent)
		info, statErr := file.Stat()
		if seekErr == nil && statErr == nil && info.Size() < offset {
			if _, err := file.Seek(0, io.SeekStart); err != nil {
				return err
			}
			reader.Reset(file)
			line = line[:0]
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
