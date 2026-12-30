package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestLoginReusesValidProfile(t *testing.T) {
	const endpointID = "240bbfa4-997d-4264-a93b-10d9d577dcc2"
	token := strings.Repeat("a", 43)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/auth/session" || r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("expected a validation request using the saved bearer session")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"endpoint_id": endpointID, "endpoint_name": "Renamed workstation"})
	}))
	defer server.Close()

	dir, err := os.MkdirTemp("/tmp", "notily-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "endpoint.json")
	want := profile{Server: server.URL, ID: endpointID, Token: token}
	if err := saveProfile(path, want); err != nil {
		t.Fatal(err)
	}
	socket, err := presenceSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	statusRequested := make(chan string, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		command, _ := bufio.NewReader(conn).ReadString('\n')
		statusRequested <- command
		_, _ = fmt.Fprintln(conn, endpointID)
	}()
	if err := login(t.Context(), path, "", "", false, startPresence); err != nil {
		t.Fatal(err)
	}
	select {
	case command := <-statusRequested:
		if command != "status\n" {
			t.Fatalf("expected a presence status check, got %q", command)
		}
	default:
		t.Fatal("login did not check whether the endpoint was online")
	}
	if got, err := loadProfile(path); err != nil || got != want {
		t.Fatal("login did not retain the existing profile")
	}
}

func TestWaitForDeviceAuthorization(t *testing.T) {
	deviceCode := strings.Repeat("a", 43)
	token := strings.Repeat("b", 43)
	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			DeviceCode string `json:"device_code"`
		}
		if r.Method != http.MethodPost || r.URL.Path != "/api/auth/device/redeem" ||
			r.Header.Get("Authorization") != "" ||
			json.NewDecoder(r.Body).Decode(&input) != nil || input.DeviceCode != deviceCode {
			t.Error("expected an anonymous request using the private device code")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if polls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusAccepted)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"endpoint_id": "240bbfa4-997d-4264-a93b-10d9d577dcc2", "token": token, "endpoint_name": "Renamed workstation",
		})
	}))
	defer server.Close()

	current, err := waitForDeviceAuthorization(t.Context(), server.URL, deviceAuthorization{
		DeviceCode: deviceCode, Interval: 1, ExpiresIn: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if current.Token != token || current.Server != server.URL || current.EndpointName != "Renamed workstation" || polls.Load() != 2 {
		t.Fatal("expected the CLI to wait for approval and receive a bearer session")
	}
}

func TestVerificationLinkDoesNotExposeDeviceCredential(t *testing.T) {
	authorization := deviceAuthorization{
		DeviceCode: strings.Repeat("x", 43), UserCode: "ABCD-2345",
		VerificationURI: "https://console.notily.app/authorize-device",
		ExpiresIn:       600, Interval: 5,
	}
	if !authorization.valid() {
		t.Fatal("valid authorization rejected")
	}
	got := authorization.verificationLink()
	if got != "https://console.notily.app/authorize-device#code=ABCD-2345" || strings.Contains(got, authorization.DeviceCode) {
		t.Fatalf("unexpected browser authorization link: %s", got)
	}
	authorization.UserCode = "ABCD&2345"
	if authorization.valid() {
		t.Fatal("invalid user code accepted")
	}
}

func TestWriteLoginIdentity(t *testing.T) {
	var output strings.Builder
	writeLoginIdentity(&output, "Signed in.", "Renamed workstation", "240bbfa4-997d-4264-a93b-10d9d577dcc2")
	want := "✅ Signed in.\nEndpoint name: Renamed workstation\nEndpoint ID:   240bbfa4-997d-4264-a93b-10d9d577dcc2\n"
	if output.String() != want {
		t.Fatalf("unexpected login output: %q", output.String())
	}
}
