# Notily CLI

Send and receive notifications from your terminal on macOS and Linux.
Notily connects your scripts, servers and personal devices, so build results,
backup alerts and other automation messages can reach the devices you choose.
The open-source CLI is a client for the hosted [Notily](https://www.notily.app/)
service and works with its Web Console and iOS app on the same account.

[Website](https://www.notily.app/) · [CLI setup guide](https://docs.notily.app/endpoints/cli) · [Command reference](https://docs.notily.app/developer/cli) · [Releases](https://github.com/snowfallapps/notily-cli/releases/latest)

## Install

### macOS with Homebrew

```sh
brew install --cask snowfallapps/tap/notily
notily --version
```

Upgrade with `brew update && brew upgrade --cask snowfallapps/tap/notily`.

### Linux or manual installation

Get the macOS or Linux ZIP for your architecture from
[GitHub Releases](https://github.com/snowfallapps/notily-cli/releases/latest).
See [manual installation](#manual-installation) for checksum verification
and PATH setup.

## Quickstart

Sign in using your Notily account. Open the printed link on a computer or
phone and authorize the displayed endpoint. Sign in through the browser
if prompted; no code needs to be entered manually. Login starts the receiver.

```sh
notily login
notily endpoints list
notily send "Build complete" --to "My iPhone"
notily messages follow
```

Replace `My iPhone` with the name or ID of another registered endpoint on
your account. Sign in on the Web Console or iOS app to add a device first.
`messages follow` streams new incoming messages as JSON Lines; press Ctrl+C
when you want to stop watching.

Use topics to send to subscribed endpoints, review delivery receipts, attach
a file, or configure a local Hook that runs when a trusted message arrives.
Read the [quickstart](https://docs.notily.app/quickstart) and
[CLI command reference](https://docs.notily.app/developer/cli) for examples.

Licensed under the [MIT License](LICENSE). See [Security](SECURITY.md) for
private vulnerability reports.

## Manual installation

Download the ZIP for your operating system and architecture from
[GitHub Releases](https://github.com/snowfallapps/notily-cli/releases/latest),
along with `SHA256SUMS`. Linux builds are available for x86-64 (`linux_amd64`)
and ARM64 (`linux_arm64`); macOS builds are available for Intel (`darwin_amd64`)
and Apple silicon (`darwin_arm64`).

For example, on Linux x86-64 using release 1.0.3, run the following in the
folder containing the downloaded files (use the selected archive name for
other versions and architectures):

```sh
sha256sum --ignore-missing -c SHA256SUMS
```

If the checksum passes:

```sh
unzip notily_1.0.3_linux_amd64.zip
mkdir -p "$HOME/.local/bin"
install -m 755 notily "$HOME/.local/bin/notily"
export PATH="$HOME/.local/bin:$PATH"
notily --version
```

Add `$HOME/.local/bin` to your shell's PATH for future sessions if needed.
On macOS, use `shasum -a 256` on the selected ZIP and compare it with the
matching entry in `SHA256SUMS` before extracting and installing the binary.
No Go or Node.js runtime is needed for the prebuilt CLI.

## Building from source

```sh
make dev ARGS=login
make build
./notily --version
./notily help
```

Use `make dev ARGS=login` to run the current source during development, or
`make build` to update the `./notily` binary. Running `make dev` without `ARGS`
shows command help. Local builds report `notily dev`. The maintainer packaging
and publishing workflow is documented in [Release workflow](docs/release.md).
CLI releases are independent of the hosted service's deployments.

## Usage

Run `notily help` for a quick start and command list. Use `notily topics help`
for a command group, or `notily topics list --help` for one action. You can
also write `notily help topics list`. Help is available before signing in.

Use the Web Console to add or verify integrations and manage endpoint access.
CLI sign-in binds the current device. CLI commands use that device identity
to read recipient choices, send, receive, and configure local behavior.

For standalone Linux builds, set `CGO_ENABLED=0 GOOS=linux` and
`GOARCH=amd64` or `GOARCH=arm64` to match the target machine.

The Mac CLI derives an application-specific binding from the Mac hardware
identifier. Linux derives its binding from the operating system's machine ID.
Reinstalling the CLI and signing in to the same account reuses the Endpoint
ID if the machine identity is unchanged. The CLI sends a derived identifier
to the service and the server binds it only after account authentication.

The default server address is `https://api.notily.app`. To select another
backend, use `login --server URL`. For local development, run
`notily login --server http://127.0.0.1:8080`. Use
`login --name NAME` to override the default endpoint name at first registration.
You can approve a remote device from another computer or phone when the
printed Web URL is reachable from that browser.
The default includes the device type, the CLI client type, and the computer
name, for example `Mac · CLI · Studio`.

Use `notily name show` to view the device name, `notily name edit` to change it
interactively, or `notily name set "Build server"` in a script. The name is
stored with the Endpoint and its ID stays the same. You can also rename
endpoints in the Web Console. Settings commands use the same object-and-action
pattern, such as `notily hooks edit`.

The CLI stores the session token in its user configuration directory with
owner-only permissions. Set `NOTILY_CLI_CONFIG` to use a different profile
file. New sessions last 90 days. Run `notily login` after expiry or
`notily login --force-reauth` to authorize again before expiry. `notily logout`
revokes the session and preserves the device binding.

`login` starts the background receiver for the current boot. On macOS and
Linux with systemd, it then sets up automatic startup if needed, including when
reusing a saved login. Setup may request administrator approval. You can
cancel the prompt with Ctrl+C and keep using Notily for the current boot. Run
`notily autostart enable` again whenever you want to enable it. Keep the binary
at its installed path so the startup service can find it. If you use a temporary
`go run` build, run `notily login` again after reboot to start receiving.
The receiver reconnects using the saved session after a dropped connection.
If the CLI is online when the server routes a message, it receives it normally.
An offline failure stays failed across reconnects. Only an explicit sender
retry can redeliver it.
You can still send while disconnected. Use **Pause messaging** in the Web
Console to pause both sending and receiving.
Find recipients by name or ID. The endpoint list shows the type and status of
each endpoint and marks your CLI as `this device`. Use another endpoint's name
or ID to send directly, or choose a topic to publish to.

```sh
notily endpoints list
notily topics list
notily send "Build complete" --to "My iPhone"
notily send "Build complete" --topic deployments
```

`endpoints list`, `topics list`, `messages list`, and `logs show` default to
page 1 with 10 rows. Use `--page 2 --limit 20` to read rows 21–40.
Message filters apply before paging. `messages follow` keeps streaming new messages.

Save default recipients to send without repeating the routing options:

```sh
notily defaults set --to "Build server,My iPhone"
notily defaults
notily send "Build complete"
notily send "Build complete" "Version 1.2.0 is ready."
notily send "Build complete" --to "My email,Ops webhook"
notily send --title "Build complete" --content "Version 1.2.0 is ready." --to "My iPhone" --topic deployments
```

The CLI prompts for recipients in an interactive terminal when no default is
saved. Scripts must pass `--to` or `--topic`, or configure a default.
Run `notily messages follow` to watch messages arrive in the terminal.

The first positional argument is the title. The second is the optional body.
You can also use `--title` and `--content`, or pipe the body through stdin.
For a content-only message, the title defaults to the sending endpoint name.
Put `--` before a positional title that starts with a hyphen. Pass recipient
names or IDs as a comma-separated list, or repeat `--to`. Repeat `--topic`
for multiple topics by name or ID. Combine the flags in one send to publish
to topics and address endpoints directly. The server deduplicates recipients.

Email and Webhook are receive-only Endpoints. Register and verify them in the
Web Console before using them as recipients. The CLI uses the same `--to`
syntax for these recipients as it does for devices. A Direct send returns a
result for each recipient. Send v1 uses exit codes 0 for all accepted, 1
for a partial failure, 2 for all recipients failed, and 3 for rejection or an
unknown result. Its `--idempotency-key` option lets scripts safely retry the
same send. Use `--correlation-id` and `--reply-to` to associate related sends.

Use `notily topics subscribe NAME_OR_ID` and
`notily topics unsubscribe NAME_OR_ID` to update subscriptions for the
current device. `notily topics list` shows which topics it follows.
Use `notily send --topic NAME_OR_ID` to send to a topic, and
`notily defaults set --topic NAME_OR_ID` to save it as your default destination.

Use `notily send "Build complete" --attach build.log` to send one file.
Received files are stored next to the inbox. `notily messages list` and
incoming JSON events show their paths.

```sh
notily messages list --direction sent
notily messages show MESSAGE_ID --json
notily messages retry MESSAGE_ID --to ENDPOINT_ID
notily messages follow
```

`send`, `messages show MESSAGE_ID`, and `messages retry` support `--json`.
`show` checks the latest delivery results on the server. `retry` redelivers
the local original message to one eligible failed Endpoint within 24 hours.
`follow` streams new incoming messages as JSON Lines.

Human-readable send results use the same delivery counts as the Web Console.
For example, `✅ 2/2 Delivered`, `⚠ 2/3 Delivered · 1 Failed`, or
`✗ 0/3 Delivered · 3 Failed`. `Sending` means dispatch is in progress.
`Awaiting recipient` means delivery is waiting on the receiving endpoint.
`messages list` shows the title, route, local time, and message ID.
Page 1 contains the newest matches. Within each page, the newest message
appears at the bottom, with a divider between messages.
`messages clear --yes` clears local history and its stored attachments.
Followers continue with new messages. Clearing discards queued hook events.
A hook command already running may finish.

Received attachments appear in history with a download URL. Run
`notily messages download URL FILE` to save a file on demand. The CLI uses
the current session to obtain a signed URL and downloads the file from R2.

`notily messages follow` streams new messages as JSON Lines to another local
process. Each `message.received` event contains `message_id`, `from`, `to`, `text`, and
`received_at`. A consumer can use the sender and message ID as an idempotency
key. Delivery is acknowledged after the CLI writes the local event.

### Run a local handler on receipt

Write the handler in any language. Point Notily to an executable and its
arguments in `hooks.json` next to the receiver's `endpoint.json`. That
directory is `~/Library/Application Support/notily` on macOS and
`$XDG_CONFIG_HOME/notily` (or `~/.config/notily`) on Linux.

Run `notily hooks edit` to create an annotated template on first use and open
it in your editor. It uses `$VISUAL`, then `$EDITOR`, then `vi`. For example,
`VISUAL=nano notily hooks edit` uses Nano in the current terminal. The file
supports `//` line comments, and the example stays disabled until you uncomment it.

`notily hooks open` opens the directory in your desktop file manager. In a
terminal-only SSH session, it prints the remote directory and the command for
editing there. `notily hooks path` prints only the absolute path to `hooks.json`.

```json
{
  "message.received": {
    "allowed_from": ["11111111-1111-4111-8111-111111111111"],
    "command": ["/absolute/path/to/your-handler", "{{message.text}}"],
    "timeout_seconds": 30,
    "concurrency": 3
  }
}
```

Use the signing device Endpoint IDs in `allowed_from`. To authorize a trusted API or MCP sender whose contents are server-readable, configure its Endpoint ID separately in `allowed_server_readable_from`. Both lists default to deny. In `command` arguments,
`{{message.text}}` expands to the compatibility text, including any explicit
title. A standalone placeholder passes the text as a single argument. The
full `message.received` JSON event is available on stdin, including the
structured title and body, sender and workspace metadata, and optional
`correlation_id` and `reply_to` fields. If the event has an attachment,
`attachment` contains `name`, `size`, `media_type`, and `url`. A handler can
pass `attachment.url` to `notily messages download` when it needs the file.
The handler's
exit code records success or failure in the event log. With the receiver
online, execution happens in the background. The CLI reads saved hook edits
before processing the next message. Invalid edits are logged and the last
valid settings remain active. Removing the configuration disables the hook.

Hooks run only for new messages on the current connection after the CLI saves
the message and writes its acknowledgement. Disconnecting discards waiting
commands. A command already running may finish. Restarting, reconnecting, and
reading history never replay commands. Only an explicit sender retry can
redeliver a failed message. Deduplicate external actions by `from` and
`message_id`.

The receiver runs up to three commands concurrently by default. Set
`concurrency` to an integer from 1 to 32; use `1` for sequential execution.
Once a hook is configured, run `notily hooks set-concurrency 3` to update that
same field in `hooks.json` without opening an editor.
An edit applies when the dispatcher admits the next command; running commands
keep their existing settings and finish independently. If 32 events are waiting,
it logs a hook failure for the next event and continues receiving messages. Handler exit
failures are logged and never retried automatically. A delivery receipt confirms
message storage independently of the handler result.

Topic subscriptions belong to the signed-in Endpoint. `topics list` marks its
subscribed topics:

```sh
notily topics subscribe deployments
notily topics list
notily topics unsubscribe deployments
```

### Troubleshooting

Run `notily doctor` to view a copyable local diagnostic summary: CLI version,
platform, saved profile state, local receiver status, and saved Hook settings
status, concurrency, and timeout. The command does not contact the server,
send telemetry, upload data, or modify your configuration. It does not print
identity, tokens, message history, paths, or Hook commands. The report also includes the last recorded receiver and Hook worker state, read-only encryption key storage status, and capped local diagnostic counts since the last receiver start. Transient connectivity failures reconnect only for future messages; they do not retry failed sends or replay stored Hooks. Current delivery receipts may be unavailable offline; local history remains readable. A configured profile
does not imply the server has accepted the saved credentials.

If something is wrong, review the output and paste it into a
[bug report](https://github.com/snowfallapps/notily-cli/issues/new?template=bug_report.yml)
along with the steps to reproduce, expected behavior, and actual behavior.
For security vulnerabilities, follow [SECURITY.md](SECURITY.md) instead.

### Message protection

Notily creates independent encryption and signing keys for this authorized device.
Device-to-device messages are encrypted before submission, and signatures are
verified before acknowledgement or Hook execution. First-time device trust is
based on the authenticated directory; unexpected changes to known device keys
stop delivery. Keep local device keys safe: they protect device message text and cannot be recovered from the server. Shared Library attachments are encrypted at rest with service-managed per-file keys; the service can read these file keys, not encrypted device message text.

Email and Webhook recipients require explicit server-readable authorization.
Review the listed external destinations. For a Topic, repeat the command with
the displayed `--allow-server-readable=SCOPE` value. If the external list or
a destination changes, review the new list and use the new value. For direct
delivery, `--allow-server-readable` also works. A message with mixed delivery
protection is not exclusively end-to-end encrypted. API/MCP sends are
server-readable, not device-signed. Retry is explicit, retains the original
encrypted envelope and expiry, and never reruns a previously processed Hook.

Known device key changes are rejected until verified. Use `notily encryption
trust-rotation ENDPOINT --yes` to accept a complete authenticated rotation
chain from the pinned old key. Use `notily encryption rotate --yes` for an
explicit local rotation, The CLI uses the new identity for its next authenticated receipt. Loss of the old key
requires re-enrollment, not silent replacement.
