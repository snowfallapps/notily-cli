package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

const hooksHelp = `Usage: notily hooks <action>

Set up commands that run automatically when messages arrive.

  edit                    Open hooks.json in your editor, with a template on first use
  open                    Open the hooks directory in the desktop file manager
  path                    Print the full path to hooks.json
  set-concurrency COUNT   Set simultaneous Hook commands (1–32)`

const hooksTemplate = `{
  // Supported events
  // message.received runs only for live messages from allowed senders.
  // Restarting or reconnecting never replays history or retries commands.
  // This version supports one message.received block and one command per block.
  //
  // To enable the example below, remove the // markers from the
  // "message.received" line through its closing brace and replace
  // the example sender ID and handler path with your own.
  //
  // "message.received": {
  //   "allowed_from": ["11111111-1111-4111-8111-111111111111"],
  //   "command": ["/opt/myapp/handler", "{{message.text}}"],
  //   "timeout_seconds": 30,
  //   "concurrency": 3
  // }
  //
  // Configuration fields
  // allowed_from (array of ID strings): Verified device-signed senders allowed to trigger the command.
  // allowed_server_readable_from (array of ID strings): Explicitly trusted API/MCP senders.
  // At least one list is required; unknown or unsigned device messages never trigger the command.
  // command (required, array of strings): Absolute executable path, then one string per argument.
  // timeout_seconds (optional, integer): Time limit in seconds, from 1 to 3600. Default: 30.
  // concurrency (optional, integer): Simultaneous commands, from 1 to 32. Default: 3. Use 1 for ordered execution.
  //
  // Message values in command arguments
  // {{message.text}} is the only supported placeholder. It inserts the compatibility text from the message.
  // For example, sending "oko" passes "oko" as the first argument in the command above.
  // Sending a second message of "Hello world" passes "Hello world" as one argument in a new run.
  // Unicode, spaces, and newlines stay in the same argument. JSON sent as text stays text.
  //
  // Event JSON on stdin (one object per run)
  // type: Event name, always "message.received" for this hook.
  // message_id: Message identifier.
  // from: Sender endpoint ID.
  // to: Recipient endpoint ID.
  // received_at: UTC timestamp when the CLI received the message.
  // text: Compatibility text. An explicit title and body are joined by a newline.
  // title: Structured title when present.
  // content: Structured body when present. May be absent for a title-only message.
  // workspace_id and workspace_name: The Workspace that carried the message.
  // from_name: Sender display name in the Workspace.
  // from_endpoint and to_endpoint: Optional references with id, name, and kind.
  // created_at: UTC timestamp assigned by the sending service.
  // correlation_id: Optional identifier shared by related workflow messages.
  // reply_to: Optional ID of an earlier message being answered.
  // When replying, pass the event message_id with notily send --reply-to.
  // Reuse its correlation_id with --correlation-id when present.
  //
  // {"type":"message.received","message_id":"4f27dba982d5a9738e86b8cc512674d2",
  //  "from":"11111111-1111-4111-8111-111111111111",
  //  "to":"22222222-2222-4222-8222-222222222222",
  //  "received_at":"2026-12-01T10:00:00Z","text":"Hello"}
  // Exit with status 0 for success. Saved edits apply before the next message.
}
`

func hookConfigPath(profilePath string) string {
	return filepath.Join(filepath.Dir(profilePath), "hooks.json")
}

func runHooks(ctx context.Context, profilePath string, args []string) error {
	if len(args) == 0 {
		return commandHelp("hooks")
	}
	if args[0] == "set-concurrency" {
		if len(args) != 2 {
			return errors.New("use notily hooks set-concurrency COUNT (1–32)")
		}
		count, err := strconv.Atoi(args[1])
		if err != nil || count < 1 || count > maxHookConcurrency {
			return fmt.Errorf("concurrency must be an integer from 1 to %d", maxHookConcurrency)
		}
		if err := setHookConcurrency(hookConfigPath(profilePath), count); err != nil {
			return err
		}
		fmt.Printf("Hook concurrency: %d\n", count)
		return nil
	}
	if len(args) != 1 {
		return errors.New("use notily help hooks")
	}
	path, err := filepath.Abs(hookConfigPath(profilePath))
	if err != nil {
		return fmt.Errorf("resolve hooks path: %w", err)
	}
	switch args[0] {
	case "path":
		fmt.Println(path)
	case "edit":
		return editHooks(ctx, path)
	case "open":
		return openHooksDirectory(ctx, filepath.Dir(path))
	default:
		return errors.New("use notily help hooks")
	}
	return nil
}

func editHooks(ctx context.Context, path string) error {
	if err := ensureHooksTemplate(path); err != nil {
		return fmt.Errorf("create hooks template: %w", err)
	}
	var editor string
	for _, name := range []string{"VISUAL", "EDITOR"} {
		editor = strings.TrimSpace(os.Getenv(name))
		if editor != "" {
			break
		}
	}
	if editor == "" {
		editor = "vi"
	}

	var command *exec.Cmd
	if executable, err := exec.LookPath(editor); err == nil {
		command = exec.CommandContext(ctx, executable, path)
	} else {
		// Parse arguments from the user's editor setting and pass the path as a separate argument.
		command = exec.CommandContext(ctx, "/bin/sh", "-c", `exec `+editor+` "$1"`, "notily", path)
	}
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("editor failed for %s: %w", path, err)
	}
	return nil
}

func ensureHooksTemplate(path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".hooks-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.WriteString(hooksTemplate); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Link(file.Name(), path); !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

func openHooksDirectory(ctx context.Context, dir string) error {
	var opener string
	switch runtime.GOOS {
	case "darwin":
		if os.Getenv("SSH_CONNECTION") == "" && os.Getenv("SSH_TTY") == "" {
			opener = "/usr/bin/open"
		}
	case "linux":
		if os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "" {
			opener = "xdg-open"
		}
	}
	const directoryHelp = "Hooks directory: %s\nTo edit hooks in this terminal, run: notily hooks edit"
	if opener == "" {
		fmt.Printf("No desktop session detected. The file manager was not opened.\n"+directoryHelp+"\n", dir)
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create hooks directory: %w", err)
	}
	command := exec.CommandContext(ctx, opener, dir)
	command.Stderr = os.Stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("Could not open the file manager: %w\n"+directoryHelp, err, dir)
	}
	fmt.Printf("Opened hooks directory: %s\n", dir)
	return nil
}
