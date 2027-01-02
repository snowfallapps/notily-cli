package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var hookComments = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|//[^\r\n]*`)

const (
	defaultHookConcurrency = 3
	maxHookConcurrency     = 32
	hookQueueCapacity      = 32
)

type messageHookConfig struct {
	Command                   []string `json:"command"`
	AllowedFrom               []string `json:"allowed_from"`
	AllowedServerReadableFrom []string `json:"allowed_server_readable_from,omitempty"`
	TimeoutSeconds            int      `json:"timeout_seconds"`
	Concurrency               int      `json:"concurrency,omitempty"`
}

type hookSettings struct {
	config                messageHookConfig
	allowed               map[string]struct{}
	allowedServerReadable map[string]struct{}
}

type messageHook struct {
	health      *localHealth
	settings    *hookSettings
	configPath  string
	configError string
}

type hookResult struct {
	Type      string    `json:"type"`
	ID        string    `json:"message_id,omitempty"`
	From      string    `json:"from,omitempty"`
	Error     string    `json:"error,omitempty"`
	HandledAt time.Time `json:"handled_at"`
}

const maxHookConfigSize = 64 << 10

func readHookConfig(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	contents, err := io.ReadAll(io.LimitReader(file, maxHookConfigSize+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(contents) > maxHookConfigSize {
		return nil, fmt.Errorf("%s exceeds the 64 KiB size limit", path)
	}
	return contents, nil
}

// Mask comments with spaces to keep original byte offsets available to editors.
func hookJSON(contents []byte) []byte {
	return hookComments.ReplaceAllFunc(contents, func(token []byte) []byte {
		if token[0] == '/' {
			return bytes.Repeat([]byte{' '}, len(token))
		}
		return token
	})
}

func loadHookSettings(path string) (*hookSettings, error) {
	contents, err := readHookConfig(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return parseHookSettings(path, contents)
}

func parseHookSettings(path string, contents []byte) (*hookSettings, error) {
	if len(contents) > maxHookConfigSize {
		return nil, fmt.Errorf("%s exceeds the 64 KiB size limit", path)
	}
	var settings struct {
		MessageReceived *messageHookConfig `json:"message.received"`
	}
	decoder := json.NewDecoder(bytes.NewReader(hookJSON(contents)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&settings); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s must contain exactly one JSON object", path)
	}
	if settings.MessageReceived == nil {
		return nil, nil
	}

	config := *settings.MessageReceived
	if len(config.Command) == 0 || !filepath.IsAbs(config.Command[0]) {
		return nil, errors.New("hooks.json: message.received.command must start with an absolute executable path")
	}
	for _, arg := range config.Command {
		if strings.ContainsRune(arg, 0) {
			return nil, errors.New("hooks.json: command arguments cannot contain NUL")
		}
	}
	if len(config.AllowedFrom) == 0 && len(config.AllowedServerReadableFrom) == 0 {
		return nil, errors.New("hooks.json: message.received.allowed_from must list trusted sender Endpoint IDs")
	}
	allowed := make(map[string]struct{}, len(config.AllowedFrom))
	for _, id := range config.AllowedFrom {
		id = strings.ToLower(id)
		if !endpointUUID.MatchString(id) {
			return nil, errors.New("hooks.json: invalid Endpoint ID in allowed_from")
		}
		allowed[id] = struct{}{}
	}
	allowedServer := make(map[string]struct{}, len(config.AllowedServerReadableFrom))
	for _, id := range config.AllowedServerReadableFrom {
		id = strings.ToLower(id)
		if !endpointUUID.MatchString(id) {
			return nil, errors.New("hooks.json: invalid Endpoint ID in allowed_server_readable_from")
		}
		allowedServer[id] = struct{}{}
	}
	if config.TimeoutSeconds == 0 {
		config.TimeoutSeconds = 30
	}
	if config.TimeoutSeconds < 1 || config.TimeoutSeconds > 3600 {
		return nil, errors.New("hooks.json: timeout_seconds must be between 1 and 3600")
	}

	if config.Concurrency == 0 {
		config.Concurrency = defaultHookConcurrency
	}
	if config.Concurrency < 1 || config.Concurrency > maxHookConcurrency {
		return nil, fmt.Errorf("hooks.json: concurrency must be between 1 and %d", maxHookConcurrency)
	}

	return &hookSettings{config: config, allowed: allowed, allowedServerReadable: allowedServer}, nil
}

// A hook is driven only by acknowledged live events from this connection.
// No history reader or persistent cursor can re-run a deployment after restart.
type liveHookEvent struct {
	event        receivedEvent
	generation   string
	disconnected <-chan struct{}
	releaseSlot  func()
}

// Count a selected-but-not-started event against the queue as well. The
// concurrency setting can be lowered while commands are running.
type liveHookQueue struct {
	events     chan liveHookEvent
	waiting    chan struct{}
	generation string // used only by the receiving goroutine
}

func newLiveHookQueue() *liveHookQueue {
	return &liveHookQueue{events: make(chan liveHookEvent, hookQueueCapacity), waiting: make(chan struct{}, hookQueueCapacity)}
}

func (q *liveHookQueue) offer(item liveHookEvent) bool {
	if q.generation != item.generation {
		q.discardWaiting()
		q.generation = item.generation
	}
	select {
	case q.waiting <- struct{}{}:
	default:
		return false
	}
	item.releaseSlot = func() { <-q.waiting }
	q.events <- item
	return true
}

// Called only by the receiving goroutine, before the next connection or
// generation can enqueue anything. Old waiting events must not fill the new queue.
func (q *liveHookQueue) discardWaiting() {
	for {
		select {
		case item, ok := <-q.events:
			if !ok {
				return
			}
			item.release()
		default:
			return
		}
	}
}

func (item liveHookEvent) release() {
	if item.releaseSlot != nil {
		item.releaseSlot()
	}
}

// Only the dispatcher reads or replaces hook.settings. Each running command gets
// an immutable settings snapshot, so configuration edits cannot race with it.
func (hook *messageHook) run(ctx context.Context, inbox *os.File, events <-chan liveHookEvent) error {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	completed := make(chan error, maxHookConcurrency)
	active := 0
	limit := defaultHookConcurrency
	var pending *liveHookEvent
	for {
		if ctx.Err() != nil {
			return nil
		}
		if pending != nil && active < limit {
			item := *pending
			settings, err := hook.prepare(inbox, item)
			if err != nil {
				return err
			}
			if hook.settings == nil {
				limit = defaultHookConcurrency
			} else {
				limit = hook.settings.config.Concurrency
			}
			if settings == nil {
				item.release()
				pending = nil
				continue
			}
			if active < limit {
				item.release()
				pending = nil
				active++
				workers.Add(1)
				go func() {
					defer workers.Done()
					completed <- runLiveHookWithHealth(ctx, inbox, item, settings, hook.health)
				}()
				continue
			}
		}
		if events == nil && pending == nil && active == 0 {
			return nil
		}
		var disconnected <-chan struct{}
		if pending != nil {
			disconnected = pending.disconnected
		}
		var ready <-chan liveHookEvent
		if pending == nil && active < limit {
			ready = events
		}
		select {
		case <-ctx.Done():
			return nil
		case <-disconnected:
			pending.release()
			pending = nil
		case err := <-completed:
			active--
			if err != nil && ctx.Err() == nil {
				return err
			}
		case item, ok := <-ready:
			if !ok {
				events = nil
				continue
			}
			pending = &item
		}
	}
}

func (hook *messageHook) prepare(inbox *os.File, item liveHookEvent) (*hookSettings, error) {
	unlock, err := lockInbox(inbox.Name())
	if err != nil {
		return nil, err
	}
	defer unlock()
	select {
	case <-item.disconnected:
		return nil, nil
	default:
	}
	generation, err := inboxGeneration(inbox.Name())
	if err != nil || generation != item.generation {
		return nil, err
	}
	if err := hook.reload(inbox); err != nil {
		return nil, err
	}
	return hook.settings, nil
}

func runLiveHook(ctx context.Context, inbox *os.File, item liveHookEvent, settings *hookSettings) error {
	return runLiveHookWithHealth(ctx, inbox, item, settings, nil)
}
func runLiveHookWithHealth(ctx context.Context, inbox *os.File, item liveHookEvent, settings *hookSettings, health *localHealth) error {
	if ctx.Err() != nil {
		return nil
	}
	// Check again immediately before launching: the inbox or connection can
	// change after the dispatcher admits this work.
	unlock, err := lockInbox(inbox.Name())
	if err != nil {
		return err
	}
	generation, err := inboxGeneration(inbox.Name())
	unlock()
	if err != nil || generation != item.generation || ctx.Err() != nil {
		return err
	}
	select {
	case <-item.disconnected:
		return nil
	default:
	}
	expired := item.event.CreatedAt != nil && time.Since(*item.event.CreatedAt) >= 24*time.Hour
	if item.event.Replay != nil {
		expired = !time.Now().Before(item.event.Replay.Expires)
	}
	if expired {
		return recordLiveHookResult(inbox, item.generation, hookResult{Type: "hook.failed", ID: item.event.ID, From: item.event.From, Error: "message expired", HandledAt: time.Now().UTC()})
	}
	result, err := settings.handleMessage(ctx, item.event)
	if err != nil || result == nil {
		return err
	}
	if result.Type == "hook.failed" {
		health.update("", "", "hook_handler_failed")
	}
	return recordLiveHookResult(inbox, item.generation, *result)
}

func recordLiveHookResult(inbox *os.File, expected string, outcome hookResult) error {
	unlock, err := lockInbox(inbox.Name())
	if err != nil {
		return err
	}
	defer unlock()
	generation, err := inboxGeneration(inbox.Name())
	if err != nil || generation != expected {
		return err
	}
	return recordHookResult(inbox, outcome)
}

func (hook *messageHook) reload(inbox *os.File) error {
	settings, err := loadHookSettings(hook.configPath)
	if err == nil {
		hook.settings = settings
		hook.configError = ""
		return nil
	}
	if err.Error() == hook.configError {
		return nil
	}
	hook.configError = err.Error()
	hook.health.update("", "", "hook_config_invalid")
	return recordHookResult(inbox, hookResult{
		Type: "hook.failed", Error: "reload hook configuration: " + hook.configError, HandledAt: time.Now().UTC(),
	})
}

func (settings *hookSettings) handleMessage(ctx context.Context, event receivedEvent) (*hookResult, error) {
	allowedSet := settings.allowed
	switch event.AuthenticatedSource {
	case "device":
		if event.Encryption != "e2ee" {
			return nil, nil
		}
	case "server":
		if event.Encryption != "server_readable" {
			return nil, nil
		}
		allowedSet = settings.allowedServerReadable
	default:
		return nil, nil
	}
	if _, allowed := allowedSet[event.From]; !allowed {
		return nil, nil
	}
	event.EncryptedAttachment = nil
	event.Replay = nil
	event.AuthenticatedSource = ""
	line, err := json.Marshal(event)
	if err != nil {
		return nil, err
	}
	result := hookResult{Type: "hook.succeeded", ID: event.ID, From: event.From}
	if err := settings.execute(ctx, event, append(line, '\n')); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		result.Type, result.Error = "hook.failed", err.Error()
	}
	result.HandledAt = time.Now().UTC()
	return &result, nil
}

func (settings *hookSettings) execute(ctx context.Context, event receivedEvent, line []byte) error {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(settings.config.TimeoutSeconds)*time.Second)
	defer cancel()

	executable := settings.config.Command[0]
	args := make([]string, len(settings.config.Command)-1)
	for i, arg := range settings.config.Command[1:] {
		args[i] = strings.ReplaceAll(arg, "{{message.text}}", event.Text)
	}
	command := exec.CommandContext(ctx, executable, args...)
	command.Dir = filepath.Dir(executable)
	command.Stdin = bytes.NewReader(line)
	err := command.Run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errors.New("handler timed out")
	}
	return err
}

func recordHookResult(inbox *os.File, outcome hookResult) error {
	if err := json.NewEncoder(inbox).Encode(outcome); err != nil {
		return err
	}
	return inbox.Sync()
}
