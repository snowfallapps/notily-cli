package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type jsonValueSpan struct{ start, end int }

// Locate only a direct member of a JSON object, never a commented example,
// nested value, or quoted command argument. Input is comment-masked JSON.
func hookFieldSpan(data []byte, field string) (jsonValueSpan, bool, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return jsonValueSpan{}, false, errors.New("hooks.json must contain a JSON object")
	}
	var span jsonValueSpan
	found := false
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return span, false, err
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return span, false, err
		}
		if !strings.EqualFold(key.(string), field) {
			continue
		}
		if found {
			return span, false, fmt.Errorf("hooks.json contains duplicate %s fields", field)
		}
		end := int(decoder.InputOffset())
		span = jsonValueSpan{end - len(raw), end}
		found = true
	}
	return span, found, nil
}

func withHookConcurrency(contents []byte, count int) ([]byte, error) {
	if count < 1 || count > maxHookConcurrency {
		return nil, fmt.Errorf("concurrency must be an integer from 1 to %d", maxHookConcurrency)
	}
	masked := hookJSON(contents)
	if !json.Valid(masked) {
		return nil, errors.New("Invalid hooks.json. Run notily hooks edit to fix it first.")
	}
	hook, found, err := hookFieldSpan(masked, "message.received")
	if err != nil {
		return nil, err
	}
	if !found || bytes.Equal(masked[hook.start:hook.end], []byte("null")) {
		return nil, errors.New("Configure message.received first with notily hooks edit")
	}
	field, found, err := hookFieldSpan(masked[hook.start:hook.end], "concurrency")
	if err != nil {
		return nil, err
	}
	value := strconv.Itoa(count)
	if found {
		start, end := hook.start+field.start, hook.start+field.end
		return bytes.Join([][]byte{contents[:start], []byte(value), contents[end:]}, nil), nil
	}
	// Insert before the first real field, preserving comments, indentation and
	// line endings. The existing command and allowed senders are never changed.
	pos := hook.start + 1
	for pos < hook.end && strings.ContainsRune(" \t\r\n", rune(masked[pos])) {
		pos++
	}
	if pos >= hook.end || masked[pos] == '}' {
		return nil, errors.New("Configure message.received first with notily hooks edit")
	}
	separator := ", "
	if nl := bytes.LastIndexByte(contents[:pos], '\n'); nl >= hook.start {
		indent := contents[nl+1 : pos]
		if len(bytes.TrimSpace(indent)) == 0 {
			lineEnding := "\n"
			if nl > 0 && contents[nl-1] == '\r' {
				lineEnding = "\r\n"
			}
			separator = "," + lineEnding + string(indent)
		}
	}
	return bytes.Join([][]byte{contents[:pos], []byte(`"concurrency": ` + value + separator), contents[pos:]}, nil), nil
}

func setHookConcurrency(path string, count int) error {
	resolved, err := filepath.EvalSymlinks(path)
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("Configure message.received first with notily hooks edit")
	}
	if err != nil {
		return err
	}
	original, err := readHookConfig(resolved)
	if err != nil {
		return err
	}
	updated, err := withHookConcurrency(original, count)
	if err != nil {
		return err
	}
	settings, err := parseHookSettings(path, updated)
	if err != nil {
		return err
	}
	if settings == nil || settings.config.Concurrency != count {
		return errors.New("Could not update Hook concurrency")
	}
	if bytes.Equal(original, updated) {
		return nil
	}
	file, err := os.CreateTemp(filepath.Dir(resolved), ".hooks-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(updated); err != nil {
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
	latest, err := readHookConfig(resolved)
	if err != nil {
		return err
	}
	if !bytes.Equal(original, latest) {
		return errors.New("hooks.json changed while editing. Run the command again.")
	}
	return os.Rename(file.Name(), resolved)
}
