package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

var errTemporaryExecutable = errors.New("the CLI is running from a temporary build")

const startupCanceledMessage = "Automatic startup setup canceled. You can still send and receive messages during this boot. To enable automatic startup later, run `notily autostart enable`."

func enableStartup(ctx context.Context, profilePath string) error {
	profilePath, err := filepath.Abs(profilePath)
	if err != nil {
		return err
	}
	executable, err := exec.LookPath(os.Args[0])
	if err != nil {
		return err
	}
	executable, err = filepath.Abs(executable)
	if err != nil {
		return err
	}
	// A binary created by go run disappears when the command finishes.
	if strings.Contains(executable, "/go-build") {
		return errTemporaryExecutable
	}
	socket, err := presenceSocket(profilePath)
	if err != nil {
		return err
	}
	id := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(socket), ".presence-"), ".sock")
	switch runtime.GOOS {
	case "linux":
		return enableSystemd(ctx, executable, profilePath, "notily-"+id+".service")
	case "darwin":
		return enableLaunchd(ctx, executable, profilePath, fmt.Sprintf("app.notily.cli.%d.%s", os.Getuid(), id))
	default:
		return errors.New("automatic startup is unavailable on this system")
	}
}

func enableSystemd(ctx context.Context, executable, profilePath, name string) error {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	systemctl := func(args ...string) error {
		return runStartupCommand(ctx, false, "systemctl", append([]string{"--user"}, args...)...)
	}
	if err := systemctl("show-environment"); err != nil {
		return errors.New("could not reach the systemd user service manager")
	}
	uid := strconv.Itoa(os.Getuid())
	linger, _ := exec.CommandContext(ctx, "loginctl", "show-user", uid, "--property=Linger", "--value").Output()
	if strings.TrimSpace(string(linger)) != "yes" {
		if err := runStartupCommand(ctx, false, "loginctl", "--no-ask-password", "enable-linger", uid); err != nil {
			if err := runStartupCommand(ctx, true, "loginctl", "enable-linger", uid); err != nil {
				return fmt.Errorf("allow Notily to run when this account is signed out: %w", err)
			}
		}
	}

	dir := filepath.Join(configDir, "systemd", "user")
	path := filepath.Join(dir, name)
	quote := func(value string) string {
		return strconv.Quote(strings.ReplaceAll(value, "%", "%%"))
	}
	content := []byte(fmt.Sprintf(`[Unit]
Description=Notily

[Service]
ExecStart=%s __presence %s --service
Restart=on-failure
RestartSec=5s

[Install]
WantedBy=default.target
`, quote(":"+executable), quote(profilePath)))
	previous, _ := os.ReadFile(path)
	if bytes.Equal(previous, content) && systemctl("is-enabled", "--quiet", name) == nil {
		return nil
	}
	if !bytes.Equal(previous, content) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		file, err := stageStartupConfig(dir, content)
		if err != nil {
			return err
		}
		defer os.Remove(file)
		if err := os.Rename(file, path); err != nil {
			return err
		}
	}
	return systemctl("enable", name)
}

func enableLaunchd(ctx context.Context, executable, profilePath, label string) error {
	account, err := user.Current()
	if err != nil {
		return err
	}
	path := filepath.Join("/Library/LaunchDaemons", label+".plist")
	target := "system/" + label
	content := []byte(fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key><string>%s</string>
    <key>UserName</key><string>%s</string>
    <key>ProgramArguments</key>
    <array>
        <string>%s</string>
        <string>__presence</string>
        <string>%s</string>
        <string>--service</string>
    </array>
    <key>RunAtLoad</key><true/>
    <key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
</dict>
</plist>
`, label, html.EscapeString(account.Username), html.EscapeString(executable), html.EscapeString(profilePath)))
	state, err := exec.CommandContext(ctx, "/bin/launchctl", "print-disabled", "system").Output()
	if err != nil {
		return fmt.Errorf("check automatic startup: %w", err)
	}
	disabled := false
	for _, line := range strings.Split(string(state), "\n") {
		name, value, found := strings.Cut(line, "=>")
		if found && strings.TrimSpace(name) == strconv.Quote(label) {
			value = strings.TrimSpace(value)
			disabled = value == "disabled" || value == "true"
			break
		}
	}
	if disabled {
		if err := runStartupCommand(ctx, true, "/bin/launchctl", "enable", target); err != nil {
			return err
		}
	}
	previous, _ := os.ReadFile(path)
	if bytes.Equal(previous, content) {
		return nil
	}
	return writeLaunchDaemon(ctx, path, content)
}

func writeLaunchDaemon(ctx context.Context, path string, content []byte) error {
	// Write the plist through a pipe so it cannot be replaced on disk while sudo prompts.
	const install = `set -eu
stage=$(/usr/bin/mktemp /Library/LaunchDaemons/.notily.XXXXXXXX)
trap '/bin/rm -f "$stage"' EXIT
/bin/cat > "$stage"
/bin/chmod 0644 "$stage"
/bin/mv -f "$stage" "$1"`
	command := startupCommand(ctx, true, "/bin/sh", "-c", install, "notily", path)
	command.Stdin = bytes.NewReader(content)
	command.Stderr = os.Stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("write the Notily startup service: %w", err)
	}
	return nil
}

func stageStartupConfig(dir string, content []byte) (string, error) {
	file, err := os.CreateTemp(dir, ".notily-service-*")
	if err != nil {
		return "", err
	}
	_, writeErr := file.Write(content)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		_ = os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}

func runStartupCommand(ctx context.Context, elevated bool, name string, args ...string) error {
	command := startupCommand(ctx, elevated, name, args...)
	if elevated {
		command.Stdin = os.Stdin
		command.Stderr = os.Stderr
	}
	if err := command.Run(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func startupCommand(ctx context.Context, elevated bool, name string, args ...string) *exec.Cmd {
	if elevated && os.Geteuid() != 0 {
		args = append([]string{"--", name}, args...)
		if runtime.GOOS == "darwin" {
			args = append([]string{"-p", "Enter the macOS password for %p to launch Notily CLI automatically at startup: "}, args...)
		}
		name = "sudo"
	}
	return exec.CommandContext(ctx, name, args...)
}
