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
	profile := filepath.Join(dir, "endpoint.json")
	const sender = "11111111-1111-4111-8111-111111111111"
	const endpoint = "22222222-2222-4222-8222-222222222222"
	inbox, err := os.OpenFile(inboxPath(profile, endpoint), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer inbox.Close()
	configPath := hookConfigPath(profile)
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
	appendMessage := func(id, text string) {
		t.Helper()
		if err := json.NewEncoder(inbox).Encode(receivedEvent{Type: "message.received", ID: id, From: sender, Text: text}); err != nil {
			t.Fatal(err)
		}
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

	appendMessage("old", "historical")
	hook, err := openMessageHook(profile, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer hook.source.Close()
	if err := hook.reload(inbox); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- hook.run(ctx, inbox) }()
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
}
