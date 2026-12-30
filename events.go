package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

type receivedEvent struct {
	Type           string          `json:"type"`
	ID             string          `json:"message_id"`
	From           string          `json:"from"`
	To             string          `json:"to"`
	Text           string          `json:"text"`
	Title          string          `json:"title,omitempty"`
	Content        string          `json:"content,omitempty"`
	ReceivedAt     time.Time       `json:"received_at"`
	WorkspaceID    string          `json:"workspace_id,omitempty"`
	WorkspaceName  string          `json:"workspace_name,omitempty"`
	FromEndpoint   *endpointRef    `json:"from_endpoint,omitempty"`
	ToEndpoint     *endpointRef    `json:"to_endpoint,omitempty"`
	Topics         []namedRef      `json:"topics,omitempty"`
	FromName       string          `json:"from_name,omitempty"`
	CreatedAt      *time.Time      `json:"created_at,omitempty"`
	CorrelationID  string          `json:"correlation_id,omitempty"`
	ReplyTo        string          `json:"reply_to,omitempty"`
	Attachment     *messageFileRef `json:"attachment,omitempty"`
	AttachmentPath string          `json:"attachment_path,omitempty"`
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
	file, err := os.Open(path)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	if err == nil {
		if _, err := file.Seek(0, io.SeekEnd); err != nil {
			file.Close()
			return err
		}
	}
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

	return followEvents(ctx, file, func(line []byte) error {
		var event struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(line, &event) != nil || event.Type != "message.received" {
			return nil
		}
		_, err := os.Stdout.Write(line)
		return err
	})
}

func followEvents(ctx context.Context, file *os.File, handle func([]byte) error) error {
	reader := bufio.NewReader(file)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	var line []byte
	for {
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
