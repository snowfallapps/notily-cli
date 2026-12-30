package main

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDoctorMissingConfiguration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "endpoint.json")
	report := doctorDiagnostics(context.Background(), path)
	for _, want := range []string{
		"Version:", "Platform:", "Profile: Not configured", "Receiver: Not checked",
		"Saved hook configuration: Not configured", doctorIssueURL,
	} {
		if !strings.Contains(report, want) {
			t.Errorf("missing %q from report: %s", want, report)
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("doctor changed missing configuration: %v, %v", entries, err)
	}
	t.Setenv("NOTILY_CLI_CONFIG", path)
	if err := run(context.Background(), []string{"doctor"}); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), []string{"doctor", "--help"}); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), []string{"doctor", "invalid"}); err == nil {
		t.Fatal("unexpected arguments accepted")
	}
}

func TestDoctorSanitizedDiagnostics(t *testing.T) {
	const endpointID = "12345678-1234-1234-1234-123456789012"
	const senderID = "87654321-4321-4321-4321-210987654321"
	dir, err := os.MkdirTemp("/tmp", "notily-private-path-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "endpoint.json")
	hookPath := hookConfigPath(path)
	rawProfile := fmt.Sprintf(`{"server":"https://private-host.example","endpoint_id":"%s","token":"private-token-123"}`, endpointID)
	rawHook := fmt.Sprintf(`{"message.received":{"command":["/private-command","private-argument"],"allowed_from":["%s"],"timeout_seconds":42}}`, senderID)
	write := func(path, raw string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(path, rawProfile)
	write(hookPath, rawHook)

	assertSanitized := func(report string, wants ...string) {
		t.Helper()
		for _, secret := range []string{endpointID, senderID, "private-host", "private-token", "private-command", "private-argument", "private-path", "private-error", "private-response", "endpoint.json", "hooks.json", "private-history"} {
			if strings.Contains(report, secret) {
				t.Errorf("doctor leaked %q", secret)
			}
		}
		for _, want := range wants {
			if !strings.Contains(report, want) {
				t.Errorf("missing %q from report: %s", want, report)
			}
		}
	}
	write(filepath.Join(dir, "private-history.jsonl"), "private-history")
	assertSanitized(doctorDiagnostics(context.Background(), path), "Profile: Configured", "Receiver: Stopped", "Saved hook configuration: Enabled", "Hook concurrency: 3", "Hook timeout: 42s")

	socket, err := presenceSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, response, expected string
	}{
		{"receiving", endpointID, "Receiver: Receiving"},
		{"not receiving", endpointID + " unavailable", "Receiver: Not receiving"},
		{"unrecognized reply", "private-response", "Receiver: Unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			_ = ln.SetDeadline(time.Now().Add(3 * time.Second))
			done := make(chan error, 1)
			go func() {
				conn, err := ln.AcceptUnix()
				if err != nil {
					done <- err
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(time.Second))
				req, err := bufio.NewReader(conn).ReadString('\n')
				if err == nil && req != "status\n" {
					err = fmt.Errorf("unexpected local control request: %q", req)
				}
				if err == nil {
					_, err = fmt.Fprintln(conn, tc.response)
				}
				done <- err
			}()
			assertSanitized(doctorDiagnostics(context.Background(), path), tc.expected)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
	for file, before := range map[string]string{path: rawProfile, hookPath: rawHook, filepath.Join(dir, "private-history.jsonl"): "private-history"} {
		after, err := os.ReadFile(file)
		if err != nil || string(after) != before {
			t.Fatalf("doctor modified fixture: %v", err)
		}
	}

	write(hookPath, `{"private-error":true}`)
	assertSanitized(doctorDiagnostics(context.Background(), path), "Saved hook configuration: Invalid or unreadable")
	write(hookPath, "{}")
	assertSanitized(doctorDiagnostics(context.Background(), path), "Saved hook configuration: Disabled")
	write(path, `{"private-error":true}`)
	assertSanitized(doctorDiagnostics(context.Background(), path), "Profile: Invalid", "Receiver: Not checked")
}
