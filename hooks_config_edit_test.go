package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestSetHookConcurrencyCommand(t *testing.T) {
	dir := t.TempDir()
	profile := filepath.Join(dir, "endpoint.json")
	t.Setenv("NOTILY_CLI_CONFIG", profile)
	path := hookConfigPath(profile)
	original := []byte(`{
  // "concurrency": 99, example only
  "message.received": {
    "command": ["/bin/echo", "https://example.test/concurrency", "\"concurrency\": 9"],
    "allowed_from": ["11111111-1111-4111-8111-111111111111"],
    "timeout_seconds": 17,
    "concurrency": 3 // keep comment
  }
}`)
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"hooks", "set-concurrency", "6"}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := bytes.Replace(original, []byte(`"concurrency": 3 // keep comment`), []byte(`"concurrency": 6 // keep comment`), 1)
	if !bytes.Equal(got, want) {
		t.Fatalf("unexpected content: %s", got)
	}
	settings, err := loadHookSettings(path)
	if err != nil || settings.config.Concurrency != 6 || settings.config.TimeoutSeconds != 17 {
		t.Fatalf("unexpected settings: %+v %v", settings, err)
	}
	for _, arg := range []string{"0", "33", "-1", "two"} {
		if err := run(t.Context(), []string{"hooks", "set-concurrency", arg}); err == nil {
			t.Fatalf("accepted %s", arg)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, want) {
		t.Fatal("invalid command changed the file")
	}
}

func TestInsertHookConcurrencyPreservesFormatting(t *testing.T) {
	for _, contents := range []string{
		"{\n  \"message.received\": {\n    // existing comment\n    \"allowed_from\": [\"11111111-1111-4111-8111-111111111111\"],\n    \"command\": [\"/bin/echo\"]\n  }\n}\n",
		`{"message.received":{"allowed_from":["11111111-1111-4111-8111-111111111111"],"command":["/bin/echo"]}}`,
	} {
		updated, err := withHookConcurrency([]byte(contents), 1)
		if err != nil {
			t.Fatal(err)
		}
		settings, err := parseHookSettings("hooks.json", updated)
		if err != nil || settings.config.Concurrency != 1 {
			t.Fatalf("unexpected config: %s, %v", updated, err)
		}
		if bytes.Contains([]byte(contents), []byte("// existing comment")) && !bytes.Contains(updated, []byte("// existing comment\n    \"concurrency\": 1,\n")) {
			t.Fatalf("comment or indent changed: %s", updated)
		}
	}
}

func TestSetHookConcurrencyDoesNotActivateOrCorruptHooks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	if err := setHookConcurrency(path, 3); err == nil {
		t.Fatal("created unconfigured hook")
	}
	for _, contents := range []string{hooksTemplate, `{"message.received":null}`, `{"message.received":{"concurrency":3,"concurrency":4}}`, `{"message.received":{}}`, `{`} {
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := setHookConcurrency(path, 3); err == nil {
			t.Fatal("updated disabled or invalid hook")
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != contents {
			t.Fatal("configuration modified on failure")
		}
	}
}
