package main

import "testing"

func TestFileMediaType(t *testing.T) {
	for _, value := range []string{"text/plain; charset=utf-8", `application/json; charset="utf-8"`, "image/png"} {
		if !validFileMediaType(value) {
			t.Errorf("valid MIME rejected: %q", value)
		}
	}
	for _, value := range []string{"", "text", "/plain", "text/*", "text/plain; bad", "text/plain\r\nX-Header: bad", "text/plain\t"} {
		if validFileMediaType(value) {
			t.Errorf("invalid MIME accepted: %q", value)
		}
	}
}
