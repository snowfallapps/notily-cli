package main

import (
	"context"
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
