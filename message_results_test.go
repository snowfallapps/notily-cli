package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRetryRecipientUsesOriginalDeliveryState(t *testing.T) {
	for _, test := range []struct {
		name, status, blocked, wantError string
		retryable                        bool
	}{
		{name: "delivered", status: "delivered", wantError: "already delivered"},
		{name: "accepted email", status: "accepted", wantError: "already delivered"},
		{name: "sending", status: "pending", wantError: "is sending"},
		{name: "deleted", status: "failed", blocked: "recipient_deleted", wantError: "was deleted"},
		{name: "unsubscribed", status: "failed", blocked: "recipient_unsubscribed", wantError: "no longer subscribed"},
		{name: "failed and retryable", status: "failed", retryable: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			target := localDelivery{endpointRef: endpointRef{namedRef: namedRef{ID: "original", Name: "Mail"}, Kind: "email"},
				Status: test.status, RetryBlockedReason: test.blocked, Retryable: test.retryable}
			result := messageResult{ID: "message", CreatedAt: time.Now(), To: []localDelivery{target}}
			if _, err := retryRecipient(result, "other"); err == nil || !strings.Contains(err.Error(), "not a recipient") {
				t.Fatalf("wrong recipient: %v", err)
			}
			got, err := retryRecipient(result, target.ID)
			if test.wantError == "" {
				if err != nil || got.ID != target.ID {
					t.Fatalf("retryable recipient: %v, %v", got, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("got %v, want %q", err, test.wantError)
			}
		})
	}
}

func TestRetryRejectsMultipleToFlagsBeforeReadingHistory(t *testing.T) {
	err := runMessageResult(context.Background(), profile{}, "", "retry", []string{
		"01234567890123456789012345678901", "--to", "first", "--to", "second",
	})
	if err == nil || !strings.Contains(err.Error(), "only one --to") {
		t.Fatalf("got %v, want duplicate recipient error", err)
	}
}

func TestSpecificDeliveryReasons(t *testing.T) {
	for code, reason := range map[string]string{
		"http_503":           "Webhook service unavailable (HTTP 503)",
		"http_401":           "Webhook authentication failed (HTTP 401)",
		"connection_refused": "Receiver refused the network connection",
		"smtp_550":           "Mail server rejected the message (SMTP 550)",
		"delivery_failed":    "Delivery failed; no specific cause was recorded",
	} {
		if got := deliveryReason(code); got != reason {
			t.Errorf("%s: got %q, want %q", code, got, reason)
		}
	}
}

func captureReceiptOutput(t *testing.T, run func() error) (string, string) {
	t.Helper()
	dir := t.TempDir()
	out, err := os.Create(filepath.Join(dir, "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	errs, err := os.Create(filepath.Join(dir, "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer errs.Close()
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = out, errs
	defer func() { os.Stdout, os.Stderr = oldOut, oldErr }()
	if err := run(); err != nil {
		t.Fatal(err)
	}
	stdout, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := os.ReadFile(errs.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(stdout), string(stderr)
}

func TestMessageReceiptHidesRoutineProtectionButKeepsJSON(t *testing.T) {
	result := messageResult{ID: "message", Encryption: "mixed", CreatedAt: time.Now(),
		To: []localDelivery{
			{Encryption: "e2ee", endpointRef: endpointRef{namedRef: namedRef{ID: "device", Name: "My iPhone"}, Kind: "mobile"}, Status: "accepted"},
			{Encryption: "server_readable", endpointRef: endpointRef{namedRef: namedRef{ID: "mail", Name: "Email"}, Kind: "email"}, Status: "failed", Code: "smtp_550", Retryable: true},
		},
	}
	for _, details := range []bool{false, true} {
		stdout, stderr := captureReceiptOutput(t, func() error {
			return printMessageResult(result, false, details)
		})
		wantOut := "Message: message\n⚠ 1 Failed · 1 Pending\nMy iPhone: Awaiting recipient\n"
		wantErr := "Email: Failed · Mail server rejected the message (SMTP 550)\n"
		if details {
			wantOut = strings.Replace(wantOut, "My iPhone:", "My iPhone (device):", 1)
			wantErr = "Email (mail): Failed · Can retry · Mail server rejected the message (SMTP 550)\n"
		}
		if stdout != wantOut || stderr != wantErr {
			t.Fatalf("details %t: stdout=%q stderr=%q, want %q / %q", details, stdout, stderr, wantOut, wantErr)
		}
	}
	stdout, stderr := captureReceiptOutput(t, func() error {
		return printMessageResult(result, true, true)
	})
	var got messageResult
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatal(err)
	}
	if stderr != "" || got.Encryption != "mixed" || len(got.To) != 2 || got.To[0].Encryption != "e2ee" || got.To[1].Encryption != "server_readable" || got.To[0].DeliveryState != "awaiting_recipient" || got.To[1].DeliveryState != "failed" {
		t.Fatalf("machine receipt lost fields: %+v / %q", got, stderr)
	}
}

func TestHistoryReceiptOnlyShowsMessageAndDelivery(t *testing.T) {
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.Local)
	row := historyRow{id: "message", title: "Hello", content: "World", from: "Sender", to: "Recipient", at: at}
	received, stderr := captureReceiptOutput(t, func() error {
		printHistoryRow(row, nil, profile{})
		return nil
	})
	want := "Title: Hello\nContent: World\n[Sender] → [Recipient]\nReceived at Jan 1, 2026 12:00:00 PM\nMessage: message\n\n"
	if received != want || stderr != "" {
		t.Fatalf("history: %q / %q", received, stderr)
	}
	row.sent = &sentMessage{Encryption: "e2ee", Targets: []string{"Recipient"}, To: []localDelivery{{Status: "delivered", Encryption: "e2ee"}}}
	sent, stderr := captureReceiptOutput(t, func() error {
		printHistoryRow(row, nil, profile{})
		return nil
	})
	want = strings.Replace(want, "Received at Jan 1, 2026 12:00:00 PM", "Sent at Jan 1, 2026 12:00:00 PM · ✅ 1/1 Delivered", 1)
	if sent != want || stderr != "" {
		t.Fatalf("history: %q / %q", sent, stderr)
	}
}
