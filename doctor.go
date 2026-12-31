package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

const doctorIssueURL = "https://github.com/snowfallapps/notily-cli/issues/new?template=bug_report.yml"

func runDoctor(ctx context.Context, profilePath string, args []string) error {
	if len(args) != 0 {
		return errors.New("use notily doctor")
	}
	fmt.Print(doctorDiagnostics(ctx, profilePath))
	return nil
}

// doctorDiagnostics deliberately emits an allowlist of statuses and bounded
// numeric settings. Never format a profile, hook config or underlying error.
func doctorDiagnostics(ctx context.Context, profilePath string) string {
	profileStatus, receiverStatus := "Not configured", "Not checked"
	keyStatus := "Not checked"
	diagnosticStatus := "Not recorded"
	var health healthSnapshot
	switch info, err := os.Stat(profilePath); {
	case errors.Is(err, os.ErrNotExist):
	case err != nil || !info.Mode().IsRegular():
		profileStatus = "Unreadable"
	default:
		client, err := loadProfile(profilePath)
		if err != nil {
			if errors.Is(err, errNotSignedIn) {
				profileStatus = "Invalid"
			} else {
				profileStatus = "Unreadable"
			}
		} else if _, err := serverURL(client.Server); err != nil {
			profileStatus = "Invalid"
		} else {
			profileStatus = "Configured"
			keyStatus = localKeyStatus(profilePath, client)
			if loaded, err := loadHealth(profilePath, client); err == nil {
				health = loaded
				diagnosticStatus = "Recorded"
			} else if !errors.Is(err, os.ErrNotExist) {
				diagnosticStatus = "Invalid or unreadable"
			}
			// This asks only the local Unix control socket. It does not
			// make an API request, start a receiver or check credentials.
			response, err := controlPresence(ctx, profilePath, "status")
			switch {
			case errors.Is(err, errNoPresence):
				receiverStatus = "Stopped"
			case err != nil:
				receiverStatus = "Unavailable"
			case response == client.ID:
				receiverStatus = "Receiving"
			case response == client.ID+" unavailable":
				receiverStatus = "Not receiving"
			default:
				receiverStatus = "Unknown"
			}
		}
	}

	hookStatus := "Not configured"
	var hook *hookSettings
	hookPath := hookConfigPath(profilePath)
	switch info, err := os.Stat(hookPath); {
	case errors.Is(err, os.ErrNotExist):
	case err != nil || !info.Mode().IsRegular():
		hookStatus = "Unreadable"
	default:
		hook, err = loadHookSettings(hookPath)
		switch {
		case err != nil:
			hookStatus = "Invalid or unreadable"
		case hook == nil:
			hookStatus = "Disabled"
		default:
			hookStatus = "Enabled"
		}
	}

	var out strings.Builder
	fmt.Fprintf(&out, "Notily diagnostics\nVersion: %s\nPlatform: %s/%s\nProfile: %s\nReceiver: %s\nSaved hook configuration: %s\n",
		version, runtime.GOOS, runtime.GOARCH, profileStatus, receiverStatus, hookStatus)
	if hook != nil {
		fmt.Fprintf(&out, "Hook concurrency: %d\nHook timeout: %ds\n", hook.config.Concurrency, hook.config.TimeoutSeconds)
	}
	fmt.Fprintf(&out, "Encryption key storage: %s\nReceiver diagnostics: %s\n", keyStatus, diagnosticStatus)
	if diagnosticStatus == "Recorded" {
		fmt.Fprintf(&out, "Last recorded receiver state: %s\nLast recorded Hook worker: %s\n", health.Receiver, health.HookWorker)
		if label := diagnosticLabels[health.LastReason]; label != "" {
			fmt.Fprintf(&out, "Last receiver or Hook diagnostic: %s\n", label)
		}
		codes := make([]string, 0, len(health.Counts))
		for code, count := range health.Counts {
			if count > 0 {
				codes = append(codes, code)
			}
		}
		sort.Strings(codes)
		if len(codes) > 0 {
			out.WriteString("Events since receiver start (max 999 each):\n")
			for _, code := range codes {
				fmt.Fprintf(&out, "  %s: %d\n", diagnosticLabels[code], health.Counts[code])
			}
		}
	}
	fmt.Fprintf(&out, "\nReview and paste this summary into a bug report:\n%s\n", doctorIssueURL)
	return out.String()
}

func localKeyStatus(path string, client profile) string {
	dir := e2eeDir(path, client)
	for _, d := range []string{filepath.Dir(dir), dir} {
		info, err := os.Lstat(d)
		if errors.Is(err, os.ErrNotExist) {
			return "Not configured"
		}
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
			return "Unavailable"
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "identity.pending.json")); err == nil {
		return "Rotation pending"
	} else if !errors.Is(err, os.ErrNotExist) {
		return "Unavailable"
	}
	info, err := os.Lstat(filepath.Join(dir, "identity.json"))
	if errors.Is(err, os.ErrNotExist) {
		return "Not configured"
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return "Unavailable"
	}
	return "Present"
}
