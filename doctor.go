package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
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
	fmt.Fprintf(&out, "\nReview and paste this summary into a bug report:\n%s\n", doctorIssueURL)
	return out.String()
}
