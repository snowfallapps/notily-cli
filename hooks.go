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
	"strconv"
	"strings"
	"time"
)

var hookComments = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|//[^\r\n]*`)

type messageHookConfig struct {
	Command        []string `json:"command"`
	AllowedFrom    []string `json:"allowed_from"`
	TimeoutSeconds int      `json:"timeout_seconds"`
}

type hookSettings struct {
	config  messageHookConfig
	allowed map[string]struct{}
}

type messageHook struct {
	settings     *hookSettings
	configPath   string
	configError  string
	source       *os.File
	cursor       string
	offset       int64
	checkpointed bool
}

type hookResult struct {
	Type      string    `json:"type"`
	ID        string    `json:"message_id,omitempty"`
	From      string    `json:"from,omitempty"`
	Error     string    `json:"error,omitempty"`
	HandledAt time.Time `json:"handled_at"`
}

func loadHookSettings(path string) (*hookSettings, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var settings struct {
		MessageReceived *messageHookConfig `json:"message.received"`
	}
	const maxConfigSize = 64 << 10
	contents, err := io.ReadAll(io.LimitReader(file, maxConfigSize+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(contents) > maxConfigSize {
		return nil, fmt.Errorf("%s exceeds the 64 KiB size limit", path)
	}
	contents = hookComments.ReplaceAllFunc(contents, func(token []byte) []byte {
		if token[0] == '/' {
			return nil
		}
		return token
	})
	decoder := json.NewDecoder(bytes.NewReader(contents))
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
	if len(config.AllowedFrom) == 0 {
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
	if config.TimeoutSeconds == 0 {
		config.TimeoutSeconds = 30
	}
	if config.TimeoutSeconds < 1 || config.TimeoutSeconds > 3600 {
		return nil, errors.New("hooks.json: timeout_seconds must be between 1 and 3600")
	}

	return &hookSettings{config: config, allowed: allowed}, nil
}

func openMessageHook(profilePath, endpointID string) (*messageHook, error) {
	source, err := os.Open(inboxPath(profilePath, endpointID))
	if err != nil {
		return nil, err
	}
	cursor := filepath.Join(filepath.Dir(profilePath), "hook-"+endpointID+".offset")
	offset, checkpointed, err := hookOffset(source, cursor)
	if err != nil {
		source.Close()
		return nil, err
	}
	return &messageHook{
		configPath: hookConfigPath(profilePath), source: source, cursor: cursor, offset: offset, checkpointed: checkpointed,
	}, nil
}

func hookOffset(source *os.File, cursor string) (int64, bool, error) {
	info, err := source.Stat()
	if err != nil {
		return 0, false, err
	}
	offset := info.Size()
	data, err := os.ReadFile(cursor)
	checkpointed := err == nil
	switch {
	case checkpointed:
		offset, err = strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
		if err != nil || offset < 0 || offset > info.Size() {
			return 0, false, errors.New("hook checkpoint does not match the local inbox")
		}
	case !errors.Is(err, os.ErrNotExist):
		return 0, false, err
	}
	offset, err = source.Seek(offset, io.SeekStart)
	return offset, checkpointed, err
}

func saveHookOffset(path string, offset int64) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".hook-offset-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := fmt.Fprintln(file, offset); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func (hook *messageHook) run(ctx context.Context, inbox *os.File) error {
	return followEvents(ctx, hook.source, func(line []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var event receivedEvent
		if err := json.Unmarshal(line, &event); err != nil {
			return fmt.Errorf("read hook event: %w", err)
		}
		if event.Type == "message.received" {
			if err := hook.reload(inbox); err != nil {
				return err
			}
			if err := hook.handleMessage(ctx, inbox, event, line); err != nil {
				return err
			}
		}
		next := hook.offset + int64(len(line))
		if hook.checkpointed {
			if err := saveHookOffset(hook.cursor, next); err != nil {
				return fmt.Errorf("save hook checkpoint: %w", err)
			}
		}
		hook.offset = next
		return nil
	})
}

func (hook *messageHook) reload(inbox *os.File) error {
	settings, err := loadHookSettings(hook.configPath)
	if err == nil {
		if settings != nil && !hook.checkpointed {
			if err := saveHookOffset(hook.cursor, hook.offset); err != nil {
				return fmt.Errorf("save hook checkpoint: %w", err)
			}
			hook.checkpointed = true
		}
		hook.settings = settings
		hook.configError = ""
		return nil
	}
	if err.Error() == hook.configError {
		return nil
	}
	hook.configError = err.Error()
	return recordHookResult(inbox, hookResult{
		Type: "hook.failed", Error: "reload hook configuration: " + hook.configError, HandledAt: time.Now().UTC(),
	})
}

func (hook *messageHook) handleMessage(ctx context.Context, inbox *os.File, event receivedEvent, line []byte) error {
	if hook.settings == nil {
		return nil
	}
	if _, allowed := hook.settings.allowed[event.From]; !allowed {
		return nil
	}
	result := hookResult{Type: "hook.succeeded", ID: event.ID, From: event.From}
	if err := hook.settings.execute(ctx, event, line); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		result.Type, result.Error = "hook.failed", err.Error()
	}
	result.HandledAt = time.Now().UTC()
	return recordHookResult(inbox, result)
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
