package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
)

const maxDiagnosticCount = 999
const (
	healthStarting     = "Starting"
	healthReceiving    = "Receiving"
	healthReconnecting = "Reconnecting"
	healthStopped      = "Stopped"
	healthAuthRequired = "Sign-in required"
	healthFailed       = "Failed"
)

var diagnosticLabels = map[string]string{
	"connection_lost": "Connection lost", "connection_conflict": "Another receiving connection", "server_unavailable": "Server unavailable",
	"registration_failed": "Encryption registration failed", "invalid_frame": "Invalid realtime frame", "message_rejected": "Incoming message rejected",
	"directory_unavailable": "Encryption directory unavailable", "key_storage": "Local encryption keys unavailable", "storage_failed": "Local storage failed",
	"ack_unconfirmed": "Receipt acknowledgement unconfirmed", "hook_worker_failed": "Hook worker stopped", "hook_queue_full": "Hook queue full",
	"hook_config_invalid": "Hook configuration invalid", "hook_handler_failed": "Hook handler failed",
	"cleanup_failed": "Local cleanup failed", "receipt_stale": "Delivery receipts not refreshed", "history_corrupt": "Local history record invalid",
	"attachment_invalid": "Attachment metadata invalid",
}

type healthSnapshot struct {
	Receiver   string         `json:"receiver"`
	HookWorker string         `json:"hook_worker"`
	LastReason string         `json:"last_reason,omitempty"`
	Counts     map[string]int `json:"counts"`
}
type localHealth struct {
	mu     sync.Mutex
	path   string
	state  healthSnapshot
	warned bool
}

func healthPath(profilePath string, client profile) string {
	scope := sha256.Sum256([]byte(client.Server + "\x00" + client.ID))
	return filepath.Join(filepath.Dir(profilePath), ".health-"+hex.EncodeToString(scope[:])+".json")
}
func newLocalHealth(profilePath string, client profile) *localHealth {
	h := &localHealth{path: healthPath(profilePath, client), state: healthSnapshot{Receiver: healthStarting, HookWorker: "Starting", Counts: map[string]int{}}}
	h.persist()
	return h
}
func (h *localHealth) persist() {
	if err := saveJSON(h.path, h.state); err != nil && !h.warned {
		h.warned = true
		fmt.Fprintln(os.Stderr, "Could not save local receiver diagnostics.")
	}
}
func (h *localHealth) update(receiver, hook, reason string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	changed := false
	if receiver != "" && receiver != h.state.Receiver {
		h.state.Receiver = receiver
		changed = true
	}
	if hook != "" && hook != h.state.HookWorker {
		h.state.HookWorker = hook
		changed = true
	}
	if _, ok := diagnosticLabels[reason]; ok {
		if h.state.LastReason != reason {
			h.state.LastReason = reason
			changed = true
		}
		if h.state.Counts[reason] < maxDiagnosticCount {
			h.state.Counts[reason]++
			changed = true
		}
	}
	if changed {
		h.persist()
	}
}
func (h *localHealth) hookAvailable() bool {
	if h == nil {
		return true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.state.HookWorker == "Available"
}
func loadHealth(profilePath string, c profile) (healthSnapshot, error) {
	var h healthSnapshot
	path := healthPath(profilePath, c)
	info, err := os.Lstat(path)
	if err != nil {
		return h, err
	}
	if !info.Mode().IsRegular() || info.Size() > 16384 || info.Mode().Perm() != 0600 {
		return h, errors.New("invalid local diagnostics")
	}
	f, err := os.Open(path)
	if err != nil {
		return h, err
	}
	defer f.Close()
	if err := json.NewDecoder(io.LimitReader(f, 16384)).Decode(&h); err != nil {
		return h, errors.New("invalid local diagnostics")
	}
	switch h.Receiver {
	case healthStarting, healthReceiving, healthReconnecting, healthStopped, healthAuthRequired, healthFailed:
	default:
		return h, errors.New("invalid receiver diagnostic state")
	}
	switch h.HookWorker {
	case "Starting", "Available", "Stopped", "Failed":
	default:
		return h, errors.New("invalid Hook diagnostic state")
	}
	for code, count := range h.Counts {
		if _, ok := diagnosticLabels[code]; !ok || count < 0 || count > maxDiagnosticCount {
			return h, errors.New("invalid diagnostic counter")
		}
	}
	if h.LastReason != "" {
		if _, ok := diagnosticLabels[h.LastReason]; !ok {
			return h, errors.New("invalid diagnostic reason")
		}
	}
	return h, nil
}

type requestStatusError struct {
	status int
	err    error
}

func (e requestStatusError) Error() string { return e.err.Error() }
func (e requestStatusError) Unwrap() error { return e.err }

type receiverFault struct {
	code     string
	terminal bool
	err      error
}

func (e receiverFault) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return diagnosticLabels[e.code]
}
func (e receiverFault) Unwrap() error { return e.err }
func registrationFault(ctx context.Context, err error) receiverFault {
	if errors.Is(err, errUnauthorized) {
		return receiverFault{"registration_failed", true, err}
	}
	if ctx.Err() != nil {
		return receiverFault{"connection_lost", false, ctx.Err()}
	}
	var status requestStatusError
	if errors.As(err, &status) && (status.status == 429 || status.status >= 500) {
		return receiverFault{"server_unavailable", false, err}
	}
	var network net.Error
	if errors.As(err, &network) || errors.Is(err, context.DeadlineExceeded) {
		return receiverFault{"connection_lost", false, err}
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return receiverFault{"key_storage", true, err}
	}
	return receiverFault{"registration_failed", true, err}
}
func presenceFault(err error) receiverFault {
	if errors.Is(err, errUnauthorized) {
		return receiverFault{"registration_failed", true, err}
	}
	var status requestStatusError
	if errors.As(err, &status) {
		if status.status == 409 {
			return receiverFault{"connection_conflict", false, err}
		}
		if status.status >= 500 || status.status == 429 {
			return receiverFault{"server_unavailable", false, err}
		}
	}
	return receiverFault{"connection_lost", false, err}
}
func rejectedMessageReason(err error) string {
	var status requestStatusError
	var network net.Error
	if errors.As(err, &status) || errors.As(err, &network) || errors.Is(err, context.DeadlineExceeded) {
		return "directory_unavailable"
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return "key_storage"
	}
	return "message_rejected"
}
