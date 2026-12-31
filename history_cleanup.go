package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func clearDeletedHistory(ctx context.Context, client profile, profilePath string) {
	clearDeletedHistoryWithHealth(ctx, client, profilePath, nil)
}
func clearDeletedHistoryWithHealth(ctx context.Context, client profile, profilePath string, health *localHealth) {
	entries, err := os.ReadDir(filepath.Dir(profilePath))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			health.update("", "", "cleanup_failed")
		}
		return
	}
	var ids []string
	seen := make(map[string]bool)
	for _, entry := range entries {
		name := entry.Name()
		var id string
		switch {
		case strings.HasPrefix(name, "inbox-"):
			plain := strings.TrimSuffix(name, ".attachments")
			if strings.HasSuffix(plain, ".jsonl") {
				id = strings.TrimSuffix(strings.TrimPrefix(plain, "inbox-"), ".jsonl")
			}
		case strings.HasPrefix(name, "defaults-") && strings.HasSuffix(name, ".json.sent"):
			id = strings.TrimSuffix(strings.TrimPrefix(name, "defaults-"), ".json.sent")
		}
		if id != client.ID && endpointUUID.MatchString(id) && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for start := 0; start < len(ids); start += 200 {
		batch := ids[start:min(start+200, len(ids))]
		var deleted []string
		if err := request(ctx, client, http.MethodPost, "/api/account/endpoints/deleted", batch, &deleted); err != nil {
			if ctx.Err() == nil {
				health.update("", "", "cleanup_failed")
			}
			return
		}
		confirmed := make(map[string]bool, len(deleted))
		for _, id := range deleted {
			confirmed[id] = true
		}
		for _, id := range batch {
			if ctx.Err() != nil {
				return
			}
			if confirmed[id] {
				if err := clearEndpointHistory(profilePath, id); err != nil {
					health.update("", "", "cleanup_failed")
				}
			}
		}
	}
}

func clearEndpointHistory(profilePath, id string) error {
	inbox := inboxPath(profilePath, id)
	unlock, err := lockInbox(inbox)
	if err != nil {
		return err
	}
	defer unlock()
	var failures []error
	for _, path := range []string{inbox + ".attachments", inbox + ".replay.d", sentDirectory(defaultsPath(profilePath, id))} {
		if err := os.RemoveAll(path); err != nil {
			failures = append(failures, err)
		}
	}
	for _, path := range []string{inbox + ".receipt-pending", filepath.Join(filepath.Dir(profilePath), "hook-"+id+".offset"), inbox + ".generation", inbox} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
