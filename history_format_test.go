package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestDeliveryFeedbackUsesConfirmedDeliveryCounts(t *testing.T) {
	for _, tc := range []struct {
		name string
		to   []localDelivery
		want string
	}{
		{"all delivered", []localDelivery{{Status: "delivered"}, {Status: "delivered"}}, "✅ 2/2 Delivered"},
		{"partial", []localDelivery{{Status: "delivered"}, {Status: "delivered"}, {Status: "failed"}}, "⚠ 2/3 Delivered · 1 Failed"},
		{"all failed", []localDelivery{{Status: "failed"}, {Status: "failed"}, {Status: "failed"}}, "✗ 0/3 Delivered · 3 Failed"},
		{"awaiting recipient", []localDelivery{{Status: "accepted"}, {Status: "accepted"}}, "· 2 Pending"},
		{"sending", []localDelivery{{Status: "pending"}}, "· Pending"},
		{"mixed pending", []localDelivery{{Status: "pending"}, {Status: "accepted"}}, "· 2 Pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := deliveryFeedback(tc.to, time.Now()); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHistoryTargetLabelsKeepEndpointAndTopicNamesDistinct(t *testing.T) {
	refs := []string{"endpoint-id", "topic:topic-id", "topic-name:builds"}
	labels := []string{"endpoint-id", "topic: topic-id", "topic: builds"}
	result := messageResult{
		To:     []localDelivery{{endpointRef: endpointRef{namedRef: namedRef{ID: "endpoint-id", Name: "builds"}}}},
		Topics: []namedRef{{ID: "topic-id", Name: "alerts"}, {ID: "other-topic-id", Name: "builds"}},
	}
	targets := historyTargetLabels(refs, labels, result)
	if want := []string{"builds", "#alerts", "#builds"}; !slices.Equal(labels, want) {
		t.Fatalf("got %q, want %q", labels, want)
	}
	want := []historyRef{{Kind: "endpoint", ID: "endpoint-id"}, {Kind: "topic", ID: "topic-id"}, {Kind: "topic", ID: "other-topic-id"}}
	if !slices.Equal(targets, want) {
		t.Fatalf("got %+v, want %+v", targets, want)
	}
}

func TestMergeSentReceiptsRespectsConcurrentChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "endpoint.json")
	settings := defaultsPath(path, "sender")
	message := sentMessage{ID: "0123456789abcdef0123456789abcdef", To: []localDelivery{{Status: "delivered"}, {Status: "pending"}}}
	message.To[0].ID = "a"
	message.To[1].ID = "b"
	if err := saveSentMessage(settings, message); err != nil {
		t.Fatal(err)
	}
	stale := message
	stale.To = slices.Clone(message.To)
	stale.To[0].Status = "accepted"
	stale.To[1].Status = "delivered"
	if err := mergeSentReceipts(settings, "sender", &stale, stale.To); err != nil {
		t.Fatal(err)
	}
	if stale.To[0].Status != "delivered" || stale.To[1].Status != "delivered" {
		t.Fatalf("lost a receipt: %+v", stale.To)
	}
	if err := os.RemoveAll(sentDirectory(settings)); err != nil {
		t.Fatal(err)
	}
	if err := mergeSentReceipts(settings, "sender", &message, stale.To); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sentDirectory(settings)); !os.IsNotExist(err) {
		t.Fatalf("cleared history was restored: %v", err)
	}
}

func TestIdempotentSendPreservesNewerReceipts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "endpoint.json")
	settings := defaultsPath(path, "sender")
	inbox := inboxPath(path, "sender")
	latest := sentMessage{ID: "0123456789abcdef0123456789abcdef", To: []localDelivery{{Status: "delivered"}}}
	if err := saveSentMessage(settings, latest); err != nil {
		t.Fatal(err)
	}
	replay := latest
	replay.To = []localDelivery{{Status: "failed"}}
	if err := recordSentMessage(inbox, "", settings, replay, nil); err != nil {
		t.Fatal(err)
	}
	rows, err := collectHistory(inbox, settings)
	if err != nil || len(rows) != 1 || rows[0].sent == nil || len(rows[0].sent.To) != 1 || rows[0].sent.To[0].Status != "delivered" {
		t.Fatalf("replay overwrote a newer delivery: %+v, %v", rows, err)
	}
}
