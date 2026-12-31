package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRequestErrorUsesAvailableDetails(t *testing.T) {
	for _, tc := range []struct {
		name, contentType, body, retryAfter, want string
		status                                    int
	}{
		{"expired session", "application/json", `{"code":"invalid_token"}`, "", "notily login", http.StatusUnauthorized},
		{"attachment limit", "application/json", `{"code":"attachment_too_large","max_bytes":2097152}`, "", "2097152-byte limit", http.StatusRequestEntityTooLarge},
		{"quota wait", "application/json", `{"code":"rate_limited"}`, "12", "try again in 12 seconds", http.StatusTooManyRequests},
		{"ambiguous recipient", "application/json", `{"code":"ambiguous_recipient"}`, "", "multiple Endpoints match the name; use an Endpoint ID from `notily endpoints list` (HTTP 409)", http.StatusConflict},
		{"permission detail", "text/plain; charset=utf-8", "Only the Workspace owner can clear shared logs.\n", "", "Only the Workspace owner can clear shared logs", http.StatusForbidden},
		{"proxy page", "text/html", "<html>proxy response</html>", "", "server is temporarily unavailable", http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			recorder.Header().Set("Content-Type", tc.contentType)
			if tc.retryAfter != "" {
				recorder.Header().Set("Retry-After", tc.retryAfter)
			}
			recorder.WriteHeader(tc.status)
			_, _ = recorder.WriteString(tc.body)
			response := recorder.Result()
			defer response.Body.Close()
			err := readRequestError(response)
			if !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "<html>") {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if tc.status == http.StatusUnauthorized && !errors.Is(err, errUnauthorized) {
				t.Fatalf("expired sessions should preserve the authentication sentinel: %v", err)
			}
		})
	}
}
