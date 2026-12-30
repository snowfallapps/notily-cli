package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestClearDeletedHistoryOnlyRemovesConfirmedOldEndpoint(t *testing.T) {
	const current = "00000000-0000-0000-0000-000000000001"
	const deleted = "00000000-0000-0000-0000-000000000002"
	const retained = "00000000-0000-0000-0000-000000000003"
	path := filepath.Join(t.TempDir(), "endpoint.json")
	for _, id := range []string{current, deleted, retained} {
		inbox := inboxPath(path, id)
		if err := os.WriteFile(inbox, []byte("history"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{inbox + ".attachments", sentDirectory(defaultsPath(path, id))} {
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ids []string
		if r.Method != http.MethodPost || r.URL.Path != "/api/account/endpoints/deleted" ||
			json.NewDecoder(r.Body).Decode(&ids) != nil || !slices.Equal(ids, []string{deleted, retained}) {
			t.Errorf("unexpected verification request for IDs %v", ids)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode([]string{deleted, current})
	}))
	defer server.Close()
	clearDeletedHistory(t.Context(), profile{Server: server.URL, ID: current}, path)
	for _, id := range []string{current, deleted, retained} {
		inbox := inboxPath(path, id)
		for _, artifact := range []string{inbox, inbox + ".attachments", sentDirectory(defaultsPath(path, id))} {
			_, err := os.Stat(artifact)
			if id == deleted && !errors.Is(err, os.ErrNotExist) || id != deleted && err != nil {
				t.Errorf("unexpected local history state for %s: %v", artifact, err)
			}
		}
	}
}
