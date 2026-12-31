#!/usr/bin/env python3
"""Exercise foreground cancellation through a real PTY and loopback fixture."""
import errno
import http.server
import json
import os
from pathlib import Path
import pty
import select
import signal
import sys
import tempfile
import threading
import time

SENDER = "00000000-0000-4000-8000-000000000001"
RECIPIENT = "00000000-0000-4000-8000-000000000002"
WORKSPACE = "00000000-0000-4000-8000-000000000003"
MESSAGE = "0123456789abcdef0123456789abcdef"
requests = []
waiting = threading.Event()
hold_workspace = threading.Event()


class Fixture(http.server.BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def respond(self, value):
        data = json.dumps(value).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        path = self.path.split("?", 1)[0]
        requests.append(("GET", path))
        if path == "/api/workspaces" and hold_workspace.is_set():
            waiting.set()
            time.sleep(5)
        elif path == "/api/workspaces":
            self.respond([{"id": WORKSPACE, "name": "Fixture", "joined": True}])
        elif path == "/api/endpoints":
            self.respond([{"id": RECIPIENT, "name": "Fixture receiver", "kind": "mobile"}])
        elif path == "/api/auth/session":
            self.respond({"endpoint_name": "Fixture"})
        elif path == "/api/v1/messages/" + MESSAGE:
            waiting.set()
            time.sleep(5)
        else:
            self.send_error(404)

    def do_POST(self):
        requests.append(("POST", self.path.split("?", 1)[0]))
        self.rfile.read(int(self.headers.get("Content-Length", 0)))
        if self.path.startswith("/api/auth/device/start"):
            self.respond({"device_code": "D" * 43, "user_code": "ABCD-EFGH",
                          "verification_uri": origin + "/authorize-device",
                          "expires_in": 60, "interval": 30})
        else:
            self.send_error(400)

    def do_PATCH(self):
        requests.append(("PATCH", self.path))
        self.send_error(400)


def cancel_at(binary, args, env, prompts, control=b"\x03"):
    pid, fd = pty.fork()
    if pid == 0:
        os.execve(binary, [binary, *args], env)
    output = bytearray()
    status = None
    try:
        def read_until(marker):
            deadline = time.monotonic() + 5
            while marker not in output:
                left = deadline - time.monotonic()
                if left <= 0 or not select.select([fd], [], [], left)[0]:
                    raise AssertionError(f"prompt {marker!r} missing: {output!r}")
                chunk = os.read(fd, 4096)
                assert chunk, f"process exited before {marker!r}: {output!r}"
                output.extend(chunk)

        if prompts:
            for marker, reply in prompts:
                read_until(marker)
                if reply is not None:
                    os.write(fd, reply)
        else:
            assert waiting.wait(5), "request did not reach fixture"
        started = time.monotonic()
        os.write(fd, control)
        while time.monotonic() - started < 2:
            if select.select([fd], [], [], 0.05)[0]:
                try:
                    output.extend(os.read(fd, 4096))
                except OSError as exc:
                    if exc.errno != errno.EIO:
                        raise
            done, status = os.waitpid(pid, os.WNOHANG)
            if done:
                elapsed = time.monotonic() - started
                assert elapsed < 2, "cancellation too slow"
                expected = 3 if args[0] == "send" else 1
                assert os.waitstatus_to_exitcode(status) == expected, (status, output)
                print("PASS", " ".join(args[:2]), f"({elapsed:.2f}s)")
                return
            status = None
        raise AssertionError(f"cancellation hung: {output!r}")
    finally:
        if status is None:
            try:
                os.kill(pid, signal.SIGKILL)
                os.waitpid(pid, 0)
            except ProcessLookupError:
                pass
        os.close(fd)


binary = str(Path(sys.argv[1]).resolve())
with tempfile.TemporaryDirectory(prefix="notily-interactive-test-") as temp:
    root = Path(temp)
    server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Fixture)
    origin = f"http://127.0.0.1:{server.server_port}"
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        profile = root / "endpoint.json"
        profile.write_text(json.dumps({"server": origin, "endpoint_id": SENDER, "token": "T" * 43}))
        env = dict(os.environ, HOME=temp, NOTILY_CLI_CONFIG=str(profile), NO_PROXY="127.0.0.1")
        select_prompt = b"Enter recipient numbers separated by commas:"
        default_prompt = b"Save these recipients as the default?"
        cancel_at(binary, ["send", "Fixture"], env, [(select_prompt, None)])
        cancel_at(binary, ["send", "Fixture"], env, [(select_prompt, b"1\n"), (default_prompt, None)])
        cancel_at(binary, ["send", "Fixture"], env, [(select_prompt, None)], b"\x04")
        cancel_at(binary, ["send", "Fixture"], env, [(select_prompt, None)], b"\n")
        cancel_at(binary, ["send", "Fixture"], env, [(select_prompt, b"1\n"), (default_prompt, None)], b"\x04")
        cancel_at(binary, ["name", "edit"], env, [(b"New name", None)])
        cancel_at(binary, ["login", "--force-reauth"], env, [(b"in a browser and authorize", None)])
        defaults = root / f"defaults-{SENDER}.json"
        assert not defaults.exists(), "a canceled prompt saved defaults"
        hold_workspace.set()
        waiting.clear()
        cancel_at(binary, ["send", "Fixture", "--to", RECIPIENT], env, [])
        hold_workspace.clear()
        waiting.clear()
        sent = Path(str(defaults) + ".sent")
        sent.mkdir()
        (sent / (MESSAGE + ".json")).write_text(json.dumps({"id": MESSAGE, "workspace": {"id": WORKSPACE}}))
        cancel_at(binary, ["messages", "retry", MESSAGE, "--to", RECIPIENT], env, [])
        assert not any(method != "GET" and path != "/api/auth/device/start" for method, path in requests), requests
        assert json.loads(profile.read_text())["token"] == "T" * 43, "profile changed"
    finally:
        server.shutdown()
        server.server_close()
