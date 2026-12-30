package main

import (
	"errors"
	"fmt"
	"strings"
)

const pageOptions = " [--page PAGE] [--limit ROWS]"
const pageHelp = "\nDefault: page 1, 10 rows. Use --limit to request 1–100 rows."

var actionHelp = map[string]string{
	"autostart enable": "autostart enable\nLaunch Notily CLI automatically at system startup.",
	"endpoints list": "endpoints list" + pageOptions +
		"\nList endpoint names, types, IDs, and status. Use a name or ID with --to." + pageHelp,
	"topics list": "topics list" + pageOptions +
		"\nList topic names, IDs, and subscription and default status." + pageHelp,
	"topics subscribe":   "topics subscribe TOPIC\nSubscribe this endpoint to a topic by name or ID. A new name creates the topic.",
	"topics unsubscribe": "topics unsubscribe TOPIC\nUnsubscribe this endpoint from a topic by name or ID.",
	"messages list": "messages list" + pageOptions + " [--direction all|sent|received] [--search TEXT]" +
		"\nList messages stored on this device. Search matches the message ID, title, content, sender, or destination." + pageHelp,
	"messages show":     "messages show MESSAGE_ID [--json]\nLook up the latest delivery results for a message you sent. Use the ID printed by notily send.",
	"messages retry":    "messages retry MESSAGE_ID --to ENDPOINT_ID [--json]\nRetry one failed recipient within 24 hours. The original message must be in this device's sent history. Find the recipient ID with notily messages show MESSAGE_ID.",
	"messages follow":   "messages follow\nStream incoming messages as JSON lines. Press Ctrl+C to stop watching.",
	"messages download": "messages download URL FILE\nSave an attachment from a message URL to a new local file.",
	"messages clear":    "messages clear --yes\nClear sent and received messages and local copies of attachments from this device. --yes confirms the deletion.",
	"logs show": "logs show" + pageOptions +
		"\nList shared activity from the last seven days. Entries omit message content." + pageHelp,
	"logs clear":            "logs clear --yes\nClear shared activity for everyone. --yes confirms the deletion.",
	"defaults set":          "defaults set --to RECIPIENTS | --topic TOPIC\nSave where messages go when no recipient is specified. Use endpoint names or IDs, or a topic name or ID.",
	"name show":             "name show\nPrint this device's display name.",
	"name edit":             "name edit\nEnter a new display name in the terminal. Press Enter on an empty line to keep the current name.",
	"name set":              "name set NAME\nSet this device's display name. Quote names that contain spaces.",
	"hooks edit":            "hooks edit\nOpen hooks.json in your editor. A template is created on first use.",
	"hooks open":            "hooks open\nOpen the hooks directory in the desktop file manager.",
	"hooks path":            "hooks path\nPrint the full path to hooks.json.",
	"hooks set-concurrency": "hooks set-concurrency COUNT\nSet simultaneous Hook commands (1–32) in hooks.json. Default: 3.",
}

func printHelp() {
	fmt.Println(`Usage: notily <command> [arguments]
       notily --version

Quick start
  notily login
  notily endpoints list       Find a recipient name or ID
  notily topics list          Find a topic name or ID
  notily send "Build complete" --to "My iPhone"
  notily defaults set --to "My iPhone"
  notily send "Build complete"
  notily messages follow     Watch incoming messages

Device
  login             Sign in and start receiving messages
  logout            Sign out
  status            Show this device's messaging status
  autostart enable  Launch Notily CLI automatically at system startup

Messaging
  send            Send a message and show the result for each recipient
  messages        List local history, check delivery, follow arrivals, or retry
  endpoints list  List endpoints and their IDs
  topics list     List topics and their IDs
  topics          Subscribe to or unsubscribe from topics
  logs            Show or clear shared activity

Settings
  defaults     Show or change the default send recipients
  name         View or change this device's display name
  encryption   Manage explicit device-key rotation
  hooks        Set up commands to run when messages arrive

Help
  doctor           Print local, sanitized diagnostics for a bug report
  notily help [command [action]]
  notily <command> help
  notily <command> [action] --help`)
}

func commandHelp(command string) error {
	if usage, ok := actionHelp[command]; ok {
		fmt.Println("Usage: notily " + usage)
		return nil
	}
	args := strings.Fields(command)
	if len(args) > 2 {
		return errors.New("use notily help [command [action]]")
	}
	if len(args) == 2 {
		if err := validateCommand(args); err != nil {
			return err
		}
		return fmt.Errorf("use notily help %s for available actions", args[0])
	}
	switch command {
	case "login":
		fmt.Println("Usage: notily login [--server URL] [--name NAME] [--force-reauth]\nSign in and start receiving messages. Run login again to restore receiving on a saved session. Use --force-reauth to replace a valid saved login.")
	case "autostart":
		return commandHelp("autostart enable")
	case "endpoints":
		fmt.Println("Usage: notily endpoints list [--page PAGE] [--limit ROWS]\nList recipient names, IDs, and status. Use another device's name or ID with notily send --to. Default: page 1, 10 rows.")
	case "topics":
		fmt.Println(topicHelp)
	case "defaults":
		fmt.Println(defaultsHelp)
	case "encryption":
		fmt.Println("Usage: notily encryption rotate --yes\n       notily encryption trust-rotation ENDPOINT --yes\nExplicitly rotate device keys or trust a verified rotation chain.")
	case "doctor":
		fmt.Println("Usage: notily doctor\nPrint a sanitized local diagnostic summary. Does not contact the server or upload data.")
	case "status":
		fmt.Println("Usage: notily status\nShow the endpoint ID, server address, and messaging status.")
	case "messages":
		fmt.Println(`Usage:
  notily messages list [--page PAGE] [--limit ROWS] [--direction all|sent|received] [--search TEXT]
  notily messages show MESSAGE_ID [--json]
  notily messages retry MESSAGE_ID --to ENDPOINT_ID [--json]
  notily messages follow
  notily messages download URL FILE
  notily messages clear --yes

Message history is stored only on this device. Lists default to page 1, 10 rows.
Use show to read the latest delivery results from the server. Use retry for one
eligible failed recipient within 24 hours of the original send.
Use follow to stream new incoming messages as JSON lines. Press Ctrl+C to stop
following. The background receiver keeps running.`)
	case "logs":
		fmt.Println("Usage:\n  notily logs show [--page PAGE] [--limit ROWS]\n  notily logs clear --yes\nShared activity is kept for seven days without message content. Default: page 1, 10 rows.")
	case "hooks":
		fmt.Println(hooksHelp)
	case "name":
		fmt.Println(nameHelp)
	case "send":
		fmt.Println(sendHelp)
	case "logout":
		fmt.Println("Usage: notily logout\nRevoke the current session and keep the device binding.")
	case "", "help":
		printHelp()
	default:
		return unknownCommand(command)
	}
	return nil
}
