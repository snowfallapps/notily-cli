package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestCurrentDefaultLabelsNeverResolveByName(t *testing.T) {
	for _, kind := range []string{"endpoint", "topic"} {
		t.Run(kind, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/"+kind+"s" || r.URL.Query().Get("workspace") != "scope" {
					t.Errorf("unexpected request: %s", r.URL.String())
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`[{"id":"stable","name":"Renamed"},{"id":"replacement","name":"Deleted name"}]`))
			}))
			defer server.Close()
			target := destination{Kind: kind, Refs: []namedRef{{ID: "stable", Name: "Old name"}, {ID: "deleted", Name: "Deleted name"}}}
			labels, err := currentDefaultLabels(context.Background(), profile{Server: server.URL}, "scope", target)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"Renamed (stable)", "Deleted name (deleted) [Unavailable]"}
			if !slices.Equal(labels, want) {
				t.Fatalf("got %q want %q", labels, want)
			}
		})
	}
}
