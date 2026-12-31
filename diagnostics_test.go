package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func diagnosticsFixture(t *testing.T) (string, profile) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "notily-diagnostic-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	p := filepath.Join(dir, "private-path-canary.json")
	c := profile{Server: "https://private-origin-canary.example", ID: "00000000-0000-4000-8000-000000000001", Token: "private-token-canary"}
	if err := saveProfile(p, c); err != nil {
		t.Fatal(err)
	}
	return p, c
}
func TestReceiverRegistrationFailuresClassified(t *testing.T) {
	for _, tc := range []struct {
		status   int
		terminal bool
		code     string
	}{{503, false, "server_unavailable"}, {429, false, "server_unavailable"}, {401, true, "registration_failed"}, {409, true, "registration_failed"}} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.status) }))
			defer srv.Close()
			path, c := diagnosticsFixture(t)
			c.Server = srv.URL
			var receiving atomic.Bool
			h := newLocalHealth(path, c)
			connected, err := receiveMessages(t.Context(), c, path, nil, &receiving, newLiveHookQueue(), h)
			var failure receiverFault
			if connected || !errors.As(err, &failure) || failure.terminal != tc.terminal || failure.code != tc.code {
				t.Fatalf("unexpected failure classification: %v %v", connected, err)
			}
		})
	}
}
func TestDoctorReportsSanitizedReceiverDiagnostics(t *testing.T) {
	path, c := diagnosticsFixture(t)
	h := newLocalHealth(path, c)
	h.update(healthReceiving, "Available", "")
	h.update("", "Failed", "hook_worker_failed")
	for i := 0; i < maxDiagnosticCount+3; i++ {
		// Avoid 1000 durable filesystem writes in the test: seed the near-boundary count.
		if i == 0 {
			h.mu.Lock()
			h.state.Counts["message_rejected"] = maxDiagnosticCount - 1
			h.mu.Unlock()
		}
		if i > 3 {
			break
		}
		h.update("", "", "message_rejected")
	}
	h.update("", "", "private-reason-canary")
	report := doctorDiagnostics(t.Context(), path)
	for _, want := range []string{"Receiver: Stopped", "Last recorded receiver state: Receiving", "Last recorded Hook worker: Failed", "Hook worker stopped: 1", "Incoming message rejected: 999", "Encryption key storage: Not configured"} {
		if !strings.Contains(report, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, secret := range []string{"private-path-canary", "private-origin-canary", "private-token-canary", "private-reason-canary", c.ID} {
		if strings.Contains(report, secret) {
			t.Fatal("diagnostics leaked sensitive fixture")
		}
	}
	h2 := newLocalHealth(path, c)
	h2.update(healthReconnecting, "Available", "connection_lost")
	snapshot, err := loadHealth(path, c)
	if err != nil || snapshot.Counts["message_rejected"] != 0 || snapshot.Counts["connection_lost"] != 1 {
		t.Fatal("receiver start did not reset counters")
	}
}
func TestDiagnosedHookWorkerStopsWithoutFalseHealth(t *testing.T) {
	path, c := diagnosticsFixture(t)
	h := newLocalHealth(path, c)
	h.update(healthReceiving, "Available", "")
	inbox := inboxPath(path, c.ID)
	f, err := os.OpenFile(inbox, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := os.WriteFile(inbox+".receipt-pending", []byte("corrupt synthetic journal"), 0600); err != nil {
		t.Fatal(err)
	}
	events := make(chan liveHookEvent, 1)
	events <- liveHookEvent{event: receivedEvent{ID: "fixture"}}
	close(events)
	hook := messageHook{configPath: hookConfigPath(path), health: h}
	runDiagnosedHookWorker(t.Context(), f, &hook, events, h)
	state, err := loadHealth(path, c)
	if err != nil || state.Receiver != healthReceiving || state.HookWorker != "Failed" || state.Counts["hook_worker_failed"] != 1 || h.hookAvailable() {
		t.Fatalf("incorrect stopped Hook state: %v", err)
	}
}
func TestReceiveDoesNotAckRejectedOrUnpersistedMessage(t *testing.T) {
	for _, tc := range []struct {
		name             string
		invalid, corrupt bool
		wantAck          bool
		reason           string
	}{{"valid", false, false, true, ""}, {"invalid", true, false, false, "message_rejected"}, {"corrupt_journal", false, true, false, "storage_failed"}} {
		t.Run(tc.name, func(t *testing.T) {
			path, c := diagnosticsFixture(t)
			inbox := inboxPath(path, c.ID)
			f, err := os.OpenFile(inbox, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if tc.corrupt {
				if err := os.WriteFile(inbox+".receipt-pending", []byte("corrupt fixture"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now().UTC()
			sender := "00000000-0000-4000-8000-000000000002"
			frameValue := frame{Type: "message", ID: "00112233445566778899aabbccddeeff", From: sender, To: c.ID, WorkspaceID: "00000000-0000-4000-8000-000000000003", Encryption: "server_readable", Title: "fixture message", CreatedAt: &now, FromEndpoint: &endpointRef{namedRef: namedRef{ID: sender}, Kind: "api"}}
			if tc.invalid {
				frameValue.To = "wrong"
			}
			ack := make(chan bool, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ws, err := websocket.Accept(w, r, nil)
				if err != nil {
					ack <- false
					return
				}
				defer ws.CloseNow()
				ctx, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
				defer cancel()
				if err := wsjson.Write(ctx, ws, frameValue); err != nil {
					ack <- false
					return
				}
				var response frame
				ack <- wsjson.Read(ctx, ws, &response) == nil && response.Type == "ack" && response.ID == frameValue.ID
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer ws.CloseNow()
			h := newLocalHealth(path, c)
			result := receiveWorkspaceMessages(ctx, ws, f, c, path, e2eePrivate{}, newLiveHookQueue(), h)
			if tc.corrupt {
				var fault receiverFault
				if !errors.As(result, &fault) || fault.code != tc.reason || !fault.terminal {
					t.Fatalf("wrong failed persist result %v", result)
				}
			}
			ws.CloseNow()
			if got := <-ack; got != tc.wantAck {
				t.Fatalf("ACK=%v want %v", got, tc.wantAck)
			}
			if tc.invalid {
				snapshot, err := loadHealth(path, c)
				if err != nil || snapshot.Counts[tc.reason] != 1 {
					t.Fatal("invalid message wasn't diagnosed")
				}
			}
		})
	}
}
func TestDoctorRejectsUntrustedDiagnosticContents(t *testing.T) {
	path, c := diagnosticsFixture(t)
	payload := healthSnapshot{Receiver: "private-body-canary", HookWorker: "Available", Counts: map[string]int{"private-value-canary": 1}}
	raw, _ := json.Marshal(payload)
	if err := os.WriteFile(healthPath(path, c), raw, 0600); err != nil {
		t.Fatal(err)
	}
	report := doctorDiagnostics(t.Context(), path)
	if !strings.Contains(report, "Receiver diagnostics: Invalid or unreadable") || strings.Contains(report, "private-body-canary") || strings.Contains(report, "private-value-canary") {
		t.Fatal("doctor exposed unvalidated diagnostic contents")
	}
}
