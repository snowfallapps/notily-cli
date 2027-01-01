package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const nameDevice = "10000000-0000-4000-8000-000000000001"
const nameSender = "10000000-0000-4000-8000-000000000002"
const nameTopic = "10000000-0000-4000-8000-000000000003"
const nameDispatch = "0123456789abcdef0123456789abcdef"

func TestMessagesCurrentNamesAndOffline(t *testing.T) {
	profilePath := filepath.Join(t.TempDir(), "profile.json")
	settings := defaultsPath(profilePath, nameDevice)
	inbox := inboxPath(profilePath, nameDevice)
	event := receivedEvent{Type: "message.received", ID: "inbound", From: nameSender, To: nameDevice, FromName: "old sender", ToEndpoint: &endpointRef{namedRef: namedRef{ID: nameDevice, Name: "old device"}}, WorkspaceID: "space", Title: "test body", ReceivedAt: time.Now(), Topics: []namedRef{{ID: nameTopic, Name: "old topic"}}}
	raw, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	if err := os.WriteFile(inbox, raw, 0600); err != nil {
		t.Fatal(err)
	}
	sent := sentMessage{ID: nameDispatch, Workspace: namedRef{ID: "space"}, From: endpointRef{namedRef: namedRef{ID: nameDevice, Name: "old device"}}, Title: "sent body", CreatedAt: time.Now(), Targets: []string{"old sender", "#old topic"}, TargetRefs: []historyRef{{Kind: "endpoint", ID: nameSender}, {Kind: "topic", ID: nameTopic}}, To: []localDelivery{{endpointRef: endpointRef{namedRef: namedRef{ID: nameSender, Name: "old sender"}}, Status: "delivered"}}}
	if err := saveSentMessage(settings, sent); err != nil {
		t.Fatal(err)
	}
	var version atomic.Int32
	version.Store(1)
	var offline atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/messages/"+nameDispatch {
			_ = json.NewEncoder(w).Encode(messageResult{ID: sent.ID, Workspace: sent.Workspace, CreatedAt: sent.CreatedAt, To: sent.To})
			return
		}
		if offline.Load() {
			w.WriteHeader(503)
			return
		}
		prefix := "current"
		if version.Load() == 2 {
			prefix = "renamed"
		}
		switch r.URL.Path {
		case "/api/endpoints/history":
			_ = json.NewEncoder(w).Encode([]historyState{{namedRef: namedRef{ID: nameSender, Name: prefix + " sender"}}, {namedRef: namedRef{ID: nameDevice, Name: prefix + " device"}}})
		case "/api/topics/history":
			_ = json.NewEncoder(w).Encode([]historyState{{namedRef: namedRef{ID: nameTopic, Name: prefix + " topic"}, Deleted: version.Load() == 2}})
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client := profile{ID: nameDevice, Server: server.URL}
	run := func(args ...string) string {
		out, errOut := captureReceiptOutput(t, func() error { return runMessages(context.Background(), client, profilePath, settings, args) })
		if errOut != "" {
			t.Fatalf("unexpected stderr: %s", errOut)
		}
		return out
	}
	first := run("list", "--search", "current topic")
	if !strings.Contains(first, "[current sender]") || !strings.Contains(first, "[#current topic]") || strings.Contains(first, "old sender") || !strings.Contains(first, "sent body") || !strings.Contains(first, "test body") {
		t.Fatalf("current search failed: %s", first)
	}
	version.Store(2)
	second := run("list", "--search", "renamed sender")
	if !strings.Contains(second, "[renamed sender]") || !strings.Contains(second, "[#renamed topic (deleted)]") || strings.Contains(second, "current sender") {
		t.Fatalf("rename failed: %s", second)
	}
	if old := run("list", "--search", "old sender"); !strings.Contains(old, "No matching messages") {
		t.Fatalf("old snapshot found: %s", old)
	}
	if shown := run("show", nameDispatch); !strings.Contains(shown, "renamed sender (") {
		t.Fatalf("receipt display: %s", shown)
	}
	var machine messageResult
	if err := json.Unmarshal([]byte(run("show", "--json", nameDispatch)), &machine); err != nil || machine.To[0].Name != "old sender" {
		t.Fatalf("published JSON receipt changed: %+v / %v", machine, err)
	}
	cache, err := os.ReadFile(historyRefCachePath(settings))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(cache), "renamed sender") != 1 || strings.Count(string(cache), "renamed topic") != 1 || strings.Contains(string(cache), "current sender") || strings.Contains(string(cache), "old sender") {
		t.Fatalf("duplicate cache names: %s", cache)
	}
	original, err := os.ReadFile(inbox)
	if err != nil || string(original) != string(raw) {
		t.Fatalf("raw event modified: %v", err)
	}
	offline.Store(true)
	if last := run("list", "--search", "renamed topic"); !strings.Contains(last, "[#renamed topic (deleted)]") || strings.Contains(last, "old sender") {
		t.Fatalf("offline lost last known reference: %s", last)
	}
	if shown := run("show", nameDispatch); !strings.Contains(shown, "renamed sender (") {
		t.Fatalf("offline directory receipt display: %s", shown)
	}
	run("clear", "--yes")
	if _, err := os.Stat(historyRefCachePath(settings)); !os.IsNotExist(err) {
		t.Fatalf("cache survived clear: %v", err)
	}
}

func TestHistoryNamesDoNotRegressOrCrossScopes(t *testing.T) {
	profilePath := filepath.Join(t.TempDir(), "profile.json")
	settings := defaultsPath(profilePath, nameDevice)
	inbox := inboxPath(profilePath, nameDevice)
	generation, err := currentInboxGeneration(inbox)
	if err != nil {
		t.Fatal(err)
	}
	ref := historyRef{Kind: "endpoint", ID: nameSender}
	entered, release := make(chan struct{}), make(chan struct{})
	var requests atomic.Int32
	var offline atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			w.WriteHeader(503)
			return
		}
		n := requests.Add(1)
		name := "new"
		if n == 1 {
			close(entered)
			<-release
			name = "old"
		}
		if r.URL.Query().Get("workspace") == "another" {
			name = "other workspace"
		}
		_ = json.NewEncoder(w).Encode([]historyState{{namedRef: namedRef{ID: nameSender, Name: name}}})
	}))
	defer server.Close()
	client := profile{ID: nameDevice, Server: server.URL}
	resolve := func(workspace string) string {
		return resolveHistoryStates(context.Background(), client, inbox, generation, settings, map[string][]historyRef{workspace: {ref}})[workspace][ref].Name
	}
	done := make(chan string, 1)
	go func() { done <- resolve("space") }()
	<-entered
	if got := resolve("space"); got != "new" {
		t.Fatalf("new lookup: %q", got)
	}
	close(release)
	if got := <-done; got != "new" {
		t.Fatalf("stale lookup overwrote new: %q", got)
	}
	if got := resolve("another"); got != "other workspace" {
		t.Fatalf("workspace aliases: %q", got)
	}
	offline.Store(true)
	if got := resolve("space"); got != "new" {
		t.Fatalf("offline alias: %q", got)
	}
	if got := resolve("another"); got != "other workspace" {
		t.Fatalf("offline other alias: %q", got)
	}
	otherSettings := defaultsPath(profilePath, nameTopic)
	otherInbox := inboxPath(profilePath, nameTopic)
	other := resolveHistoryStates(context.Background(), profile{ID: nameTopic, Server: server.URL}, otherInbox, "", otherSettings, map[string][]historyRef{"space": {ref}})
	if other["space"][ref].Name != "" {
		t.Fatal("another device received cached names")
	}
	// A command that started before local history was cleared must not recreate it.
	unlock, err := lockInbox(inbox)
	if err != nil {
		t.Fatal(err)
	}
	if err := clearInbox(inbox); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()
	offline.Store(false)
	_ = resolve("space")
	if _, err := os.Stat(historyRefCachePath(settings)); !os.IsNotExist(err) {
		t.Fatalf("stale lookup recreated cleared cache: %v", err)
	}
}

func TestLogHistoryNameRedactsDeliveryAddresses(t *testing.T) {
	for _, name := range []string{"private@example.test", "https://webhook.example.test/private"} {
		state := historyState{namedRef: namedRef{ID: nameSender, Name: name}, Deleted: true}
		got := logHistoryName(nameSender, state)
		if got != nameSender+" (deleted)" || strings.Contains(got, name) {
			t.Fatalf("log exposed address: %s", got)
		}
	}
	if got := logHistoryName(nameSender, historyState{namedRef: namedRef{ID: nameSender, Name: "Current alias"}}); got != "Current alias" {
		t.Fatalf("alias lost: %s", got)
	}
}
