package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func clearDeletedHistory(ctx context.Context, client profile, profilePath string) {
	entries, err := os.ReadDir(filepath.Dir(profilePath))
	if err != nil {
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
				clearEndpointHistory(profilePath, id)
			}
		}
	}
}

func clearEndpointHistory(profilePath, id string) {
	inbox := inboxPath(profilePath, id)
	unlock, err := lockInbox(inbox)
	if err != nil {
		return
	}
	defer unlock()
	_ = os.RemoveAll(inbox + ".attachments")
	_ = os.RemoveAll(inbox + ".replay.d")
	_ = os.Remove(inbox + ".receipt-pending")
	_ = os.RemoveAll(sentDirectory(defaultsPath(profilePath, id)))
	_ = os.Remove(filepath.Join(filepath.Dir(profilePath), "hook-"+id+".offset")) // legacy hook checkpoint
	_ = os.Remove(inbox + ".generation")
	_ = os.Remove(inbox)
}
