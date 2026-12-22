"""Loopback-only EBO SE eye light test. Run with Python 3.10+ on Windows."""
import argparse
import json
import subprocess
import threading
import time
import webbrowser
from datetime import datetime
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
CLI = ROOT / "local/bin/ebo-cli.exe"
PAGE = ROOT / "web/eye-check.html"
ADDRESS = ("127.0.0.1", 18581)
HOST = "%s:%d" % ADDRESS
ORIGIN = "http://" + HOST
IDLE_SECONDS = 30 * 60


def call(*args):
    result = subprocess.run(
        [str(CLI), "--repo", str(ROOT), *args], capture_output=True, timeout=35,
        creationflags=subprocess.CREATE_NO_WINDOW, check=True,
    )
    reply = json.loads(result.stdout)
    if not reply.get("ok"):
        raise RuntimeError("No acknowledgement from bridge")
    return reply


def read_light():
    # The bridge can return cached entries even after sending a read request.
    # Device reply timestamps have one-second precision.
    for _ in range(2):
        start = int(time.time())
        reply = call("params", "--keys", "display-enable")
        entry = reply["params"]["display-enable"]
        stamp = datetime.fromisoformat(entry["updated_at"])
        if (reply["refreshed"] and entry["value"] in (0, 1)
                and start <= stamp.timestamp() <= time.time()):
            return {"on": bool(entry["value"]), "time": stamp.strftime("%H:%M:%S")}
    raise RuntimeError("No fresh light reading")


def restore():
    for _ in range(2):
        try:
            call("toggle", "eyes", "off")
        except Exception:
            # The robot may have applied the change before losing the reply.
            pass
        try:
            reading = read_light()
            if not reading["on"]:
                return reading
        except Exception:
            continue
    return None


class EyeCheck:
    def __init__(self):
        self.lock = threading.Lock()
        self.state = dict(phase="ready", readings=[None] * 3, version=str(time.time_ns()))

    def snapshot(self):
        with self.lock:
            return self.state.copy()

    def start(self, version):
        with self.lock:
            if self.state["version"] != version or self.state["phase"] == "running":
                return False
            self.state = dict(phase="running", readings=[None] * 3, version=str(time.time_ns()))
            threading.Thread(target=self.run, daemon=False).start()
            return True

    def update(self, phase, *readings):
        with self.lock:
            self.state.update(phase=phase, readings=[*readings] + [None] * (3 - len(readings)))

    def run(self):
        try:
            initial = read_light()
        except Exception:
            self.update("unavailable")
            return
        if initial["on"]:
            self.update("skipped", initial)
            return
        self.update("running", initial)
        lit = None
        try:
            call("toggle", "eyes", "on")
            lit = read_light()
            self.update("running", initial, lit)
            if lit["on"]:
                time.sleep(2)
        except Exception:
            # The write may have succeeded even when the acknowledgement was lost.
            pass
        finally:
            final = restore()
        phase = "success" if lit and lit["on"] else "unconfirmed"
        self.update(phase if final else "restore_failed", initial, lit, final)


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def reply(self, status, body=b"", mime="application/json"):
        self.send_response(status)
        self.send_header("Content-Type", mime + "; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        self.send_header("X-Content-Type-Options", "nosniff")
        self.send_header("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; "
                         "base-uri 'none'; connect-src 'self'; style-src 'unsafe-inline'; "
                         "script-src 'unsafe-inline'; img-src data:")
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.headers.get("Host") != HOST:
            return self.reply(403)
        if self.path == "/":
            self.server.last_use = time.monotonic()
            return self.reply(200, PAGE.read_bytes(), "text/html")
        if self.path == "/state":
            return self.reply(200, json.dumps(self.server.check.snapshot()).encode())
        self.reply(404)

    def do_POST(self):
        if self.headers.get("Host") != HOST or self.headers.get("Origin") != ORIGIN:
            return self.reply(403)
        if self.path != "/test":
            return self.reply(404)
        # The custom header also prevents form posts and replay from stale tabs.
        if not self.server.check.start(self.headers.get("X-Test-Version")):
            return self.reply(409)
        self.server.last_use = time.monotonic()
        self.reply(202)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--no-browser", action="store_true")
    opts = parser.parse_args()
    if not CLI.is_file():
        parser.error("Build the local EBO CLI with scripts/install_skill.ps1 first.")
    with ThreadingHTTPServer(ADDRESS, Handler) as server:
        server.check = EyeCheck()
        server.last_use = time.monotonic()
        server.timeout = 1
        print(ORIGIN + "/", flush=True)
        if not opts.no_browser:
            webbrowser.open(ORIGIN + "/")
        try:
            while time.monotonic() - server.last_use < IDLE_SECONDS:
                server.handle_request()
        except KeyboardInterrupt:
            pass  # Non-daemon worker finishes restoring the light before exit.


if __name__ == "__main__":
    main()
