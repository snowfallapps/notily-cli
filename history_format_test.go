package main

import (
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
		{"awaiting recipient", []localDelivery{{Status: "accepted"}, {Status: "accepted"}}, "· 2 Awaiting recipient"},
		{"sending", []localDelivery{{Status: "pending"}}, "· Sending"},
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
