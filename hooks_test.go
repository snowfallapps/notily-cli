package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMessageHookReloadsWhileRunning(t *testing.T) {
	dir := t.TempDir()
	profilePath := filepath.Join(dir, "endpoint.json")
	const sender = "11111111-1111-4111-8111-111111111111"
	const endpoint = "22222222-2222-4222-8222-222222222222"
	inbox, err := os.OpenFile(inboxPath(profilePath, endpoint), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer inbox.Close()
	configPath := hookConfigPath(profilePath)
	writeConfig := func(output string) {
		t.Helper()
		contents, err := json.Marshal(map[string]messageHookConfig{"message.received": {
			AllowedFrom: []string{sender},
			Command:     []string{"/bin/sh", "-c", `printf '%s\n' "$1" >> "$2"`, "hook-test", "{{message.text}}", output},
		}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(configPath+".tmp", contents, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(configPath+".tmp", configPath); err != nil {
			t.Fatal(err)
		}
	}
	events := make(chan liveHookEvent, 8)
	appendMessage := func(id, text string) {
		t.Helper()
		generation, err := inboxGeneration(inbox.Name())
		if err != nil {
			t.Fatal(err)
		}
		event := receivedEvent{Encryption: "e2ee", AuthenticatedSource: "device", Type: "message.received", ID: id, From: sender, Text: text}
		if err := json.NewEncoder(inbox).Encode(event); err != nil {
			t.Fatal(err)
		}
		events <- liveHookEvent{event: event, generation: generation}
	}
	waitForOutput := func(path, want string) {
		t.Helper()
		for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			data, err := os.ReadFile(path)
			if err == nil && string(data) == want {
				return
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
		}
		t.Fatalf("callback output did not reach %q", want)
	}

	// Interrupted commands and saved history must never be replayed.
	if err := os.WriteFile(filepath.Join(dir, "hook-"+endpoint+".offset"), []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(inbox).Encode(receivedEvent{Encryption: "e2ee", AuthenticatedSource: "device", Type: "message.received", From: sender, Text: "historical"}); err != nil {
		t.Fatal(err)
	}
	hook := messageHook{configPath: configPath}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- hook.run(ctx, inbox, events) }()
	defer func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()

	first := filepath.Join(dir, "first")
	writeConfig(first)
	appendMessage("one", "first message")
	waitForOutput(first, "first message\n")

	second := filepath.Join(dir, "second")
	writeConfig(second)
	appendMessage("two", "updated rule")
	waitForOutput(second, "updated rule\n")

	if err := os.WriteFile(configPath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	appendMessage("three", "last valid rule")
	waitForOutput(second, "updated rule\nlast valid rule\n")

	// Work queued in the previous inbox must be discarded after clear.
	writeConfig(second)
	if err := runMessages(ctx, profile{ID: endpoint}, profilePath, defaultsPath(profilePath, endpoint), []string{"clear", "--yes"}); err != nil {
		t.Fatal(err)
	}
	events <- liveHookEvent{event: receivedEvent{Encryption: "e2ee", AuthenticatedSource: "device", Type: "message.received", ID: "stale", From: sender, Text: "stale"}}
	appendMessage("four", "after clear")
	waitForOutput(second, "updated rule\nlast valid rule\nafter clear\n")
}

func TestDisconnectedHookDropsQueuedCommands(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	events := make(chan liveHookEvent, 1)
	events <- liveHookEvent{event: receivedEvent{Encryption: "e2ee", AuthenticatedSource: "device", Type: "message.received", Text: "deploy stale version"}, disconnected: ctx.Done()}
	cancel()
	close(events)
	dir := t.TempDir()
	hook := messageHook{configPath: filepath.Join(dir, "invalid.json")}
	if err := os.WriteFile(hook.configPath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	inbox, err := os.Create(filepath.Join(dir, "inbox.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer inbox.Close()
	if err := hook.run(t.Context(), inbox, events); err != nil {
		t.Fatal(err)
	}
	if hook.configError != "" {
		t.Fatal("disconnected hook processed a queued message")
	}
	// The same worker must still process a new connection's live event.
	fresh := make(chan liveHookEvent, 1)
	fresh <- liveHookEvent{event: receivedEvent{Encryption: "e2ee", AuthenticatedSource: "device", Type: "message.received", ID: "live"}}
	close(fresh)
	if err := hook.run(t.Context(), inbox, fresh); err != nil || hook.configError == "" {
		t.Fatalf("reconnected hook did not load the live configuration: %v", err)
	}
}

func TestInboxRecoversInterruptedClearBeforeRefill(t *testing.T) {
	for _, stage := range []string{"before truncate", "after truncate", "after publish"} {
		t.Run(stage, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "endpoint.json")
			const endpoint = "22222222-2222-4222-8222-222222222222"
			inbox := inboxPath(path, endpoint)
			sent := sentDirectory(defaultsPath(path, endpoint))
			if err := os.WriteFile(inbox, []byte("{\"type\":\"message.received\"}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, dir := range []string{sent, inbox + ".attachments"} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "old"), []byte("old"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := saveJSON(inbox+".clearing", "next"); err != nil {
				t.Fatal(err)
			}
			if stage != "before truncate" {
				if err := os.Truncate(inbox, 0); err != nil {
					t.Fatal(err)
				}
			}
			if stage == "after publish" {
				for _, dir := range []string{sent, inbox + ".attachments"} {
					if err := os.RemoveAll(dir); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Rename(inbox+".clearing", inbox+".generation"); err != nil {
					t.Fatal(err)
				}
			}

			// The receiver can take the first lock before a stopped hook restarts.
			unlock, err := lockInbox(inbox)
			if err != nil {
				t.Fatal(err)
			}
			file, err := os.OpenFile(inbox, os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				unlock()
				t.Fatal(err)
			}
			_, err = file.WriteString("first new message\n")
			file.Close()
			unlock()
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(inbox)
			if err != nil || string(data) != "first new message\n" {
				t.Fatalf("first event after recovery = %q, %v", data, err)
			}
			for _, dir := range []string{sent, inbox + ".attachments"} {
				if _, err := os.Stat(dir); !os.IsNotExist(err) {
					t.Fatalf("uncleared history %s: %v", dir, err)
				}
			}
		})
	}
}

func TestHookConcurrency(t *testing.T) {
	for _, tc := range []struct {
		name              string
		configured, limit int
	}{{"default", 0, 3}, {"serial", 1, 1}, {"custom", 2, 2}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			const sender = "11111111-1111-4111-8111-111111111111"
			configPath := filepath.Join(dir, "hooks.json")
			data, err := json.Marshal(map[string]messageHookConfig{"message.received": {
				AllowedFrom: []string{sender}, Concurrency: tc.configured,
				Command: []string{"/bin/sh", "-c", `touch "$1/$2.started"; while [ ! -e "$1/$2.release" ]; do sleep 0.02; done`, "hook-test", dir, "{{message.text}}"},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(configPath, data, 0o600); err != nil {
				t.Fatal(err)
			}
			inbox, err := os.OpenFile(filepath.Join(dir, "inbox.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer inbox.Close()
			ctx, cancel := context.WithCancel(t.Context())
			hook := messageHook{configPath: configPath}
			q := newLiveHookQueue()
			finished := make(chan error, 1)
			go func() { finished <- hook.run(ctx, inbox, q.events) }()
			defer func() {
				cancel()
				if err := <-finished; err != nil {
					t.Error(err)
				}
			}()
			ids := []string{"a", "b", "c", "d"}
			for _, id := range ids {
				if !q.offer(liveHookEvent{event: receivedEvent{Encryption: "e2ee", AuthenticatedSource: "device", Type: "message.received", ID: id, From: sender, Text: id}}) {
					t.Fatal("unexpected full queue")
				}
			}
			waitStarted := func(id string) {
				t.Helper()
				for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
					if _, err := os.Stat(filepath.Join(dir, id+".started")); err == nil {
						return
					}
				}
				t.Fatalf("command %s did not start", id)
			}
			for _, id := range ids[:tc.limit] {
				waitStarted(id)
			}
			time.Sleep(100 * time.Millisecond)
			if _, err := os.Stat(filepath.Join(dir, ids[tc.limit]+".started")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("concurrency exceeded: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, "a.release"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			waitStarted(ids[tc.limit])
			for _, id := range ids {
				if err := os.WriteFile(filepath.Join(dir, id+".release"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for _, id := range ids {
				waitStarted(id)
			}
		})
	}
}

func TestHookQueueLimitIncludesSelectedEvent(t *testing.T) {
	q := newLiveHookQueue()
	for range hookQueueCapacity {
		if !q.offer(liveHookEvent{}) {
			t.Fatal("queue rejected a valid event")
		}
	}
	if q.offer(liveHookEvent{}) {
		t.Fatal("queue exceeded capacity")
	}
	selected := <-q.events
	if q.offer(liveHookEvent{}) {
		t.Fatal("selected waiting event did not count toward capacity")
	}
	selected.release()
	if !q.offer(liveHookEvent{}) {
		t.Fatal("released slot was not reusable")
	}
}

func TestHookQueueDropsOldConnectionAndGeneration(t *testing.T) {
	q := newLiveHookQueue()
	for range hookQueueCapacity {
		if !q.offer(liveHookEvent{generation: "old"}) {
			t.Fatal("unexpected full queue")
		}
	}
	q.discardWaiting()
	if len(q.events) != 0 || len(q.waiting) != 0 {
		t.Fatal("old connection filled the queue")
	}
	for range hookQueueCapacity {
		if !q.offer(liveHookEvent{generation: "old"}) {
			t.Fatal("unexpected full queue")
		}
	}
	if !q.offer(liveHookEvent{generation: "new"}) || len(q.events) != 1 || len(q.waiting) != 1 {
		t.Fatal("old generation filled the queue")
	}
	item := <-q.events
	if item.generation != "new" {
		t.Fatal("old generation still waiting")
	}
	item.release()
}

func TestExpiredLiveHookDoesNotExecute(t *testing.T) {
	for _, tc := range []struct {
		name     string
		age, ttl time.Duration
	}{
		{"signed_expiry", 2 * time.Minute, time.Minute},
		{"legacy_expiry", 25 * time.Hour, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			inbox, err := os.OpenFile(filepath.Join(dir, "inbox.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer inbox.Close()
			marker := filepath.Join(dir, "executed")
			const sender = "11111111-1111-4111-8111-111111111111"
			settings := &hookSettings{config: messageHookConfig{Command: []string{"/usr/bin/touch", marker}, TimeoutSeconds: 5}, allowed: map[string]struct{}{sender: {}}}
			created := time.Now().Add(-tc.age)
			var replay *replayMarker
			if tc.ttl != 0 {
				replay = &replayMarker{Expires: created.Add(tc.ttl)}
			}
			item := liveHookEvent{event: receivedEvent{Encryption: "e2ee", AuthenticatedSource: "device", Type: "message.received", ID: "expired", From: sender, CreatedAt: &created, Replay: replay}}
			if err := runLiveHook(t.Context(), inbox, item, settings); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("expired message executed")
			}
			data, err := os.ReadFile(inbox.Name())
			if err != nil {
				t.Fatal(err)
			}
			var result hookResult
			if err := json.Unmarshal(data, &result); err != nil || result.Type != "hook.failed" || result.Error != "message expired" {
				t.Fatalf("wrong result: %+v, %v", result, err)
			}
		})
	}
}
