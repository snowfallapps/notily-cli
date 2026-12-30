package main

import (
	"io"
	"os"
	"strings"
	"unicode"

	"golang.org/x/text/width"
)

func printDirectoryTable(rows [][4]string) error {
	var columns [3]int
	for _, row := range rows {
		for column := range columns {
			columns[column] = max(columns[column], terminalWidth(row[column]))
		}
	}
	var out strings.Builder
	for _, row := range rows {
		for column, cell := range row {
			out.WriteString(cell)
			if column < len(columns) {
				out.WriteString(strings.Repeat(" ", columns[column]-terminalWidth(cell)+2))
			}
		}
		out.WriteByte('\n')
	}
	_, err := io.WriteString(os.Stdout, out.String())
	return err
}

func terminalWidth(text string) int {
	var columns int
	for _, r := range text {
		if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		columns++
		switch width.LookupRune(r).Kind() {
		case width.EastAsianWide, width.EastAsianFullwidth:
			columns++
		}
	}
	return columns
}

func statusIndicator(status string) string {
	switch status {
	case "active":
		return "📶 Active"
	case "unavailable":
		return "⚠ Unavailable"
	case "plan_limit":
		return "⚠ Plan limit"
	case "paused":
		return "⏸ Paused"
	default:
		return status
	}
}

func endpointReasonText(item endpointEntry) string {
	switch item.StatusReason {
	case "offline":
		switch item.Kind {
		case "web":
			return "open Notily in the browser"
		case "cli":
			return "reconnect the command-line client"
		default:
			return "open Notily on the device"
		}
	case "notification_not_configured":
		return "open Notily on the iPhone or enable notifications"
	case "token_expired":
		if item.Kind == "mcp" {
			return "regenerate the MCP token in Web Console and update your AI client"
		}
		return "regenerate the API token in Web Console"
	case "token_missing":
		if item.Kind == "mcp" {
			return "generate an MCP token in Web Console and add it to your AI client"
		}
		return "generate an API token in Web Console"
	case "verification_required":
		return "verify the receiver in Web Console"
	case "authentication_failed":
		return "update Webhook credentials"
	case "webhook_not_found":
		return "check the Webhook URL"
	case "method_not_allowed":
		return "configure the receiver to accept POST"
	case "webhook_redirect":
		return "use the final HTTPS Webhook URL"
	case "unsupported_media_type":
		return "configure the receiver to accept JSON"
	case "certificate_failed":
		return "fix the receiver's TLS certificate"
	case "restricted_address":
		return "use an allowed public HTTPS URL"
	case "signing_unavailable":
		return "regenerate the signing secret and update the receiver"
	case "invalid_challenge":
		return "fix the receiver's challenge echo"
	case "mailbox_not_found":
		return "check and verify the email address"
	case "mailbox_disabled":
		return "restore the mailbox or verify another address"
	case "permissions_blocked":
		return "ask the owner to restore messaging access"
	case "paused":
		return "resume messaging in Web Console"
	case "plan_limit":
		return "remove an unused endpoint or upgrade the plan"
	default:
		return "check the receiver in Web Console"
	}
}
