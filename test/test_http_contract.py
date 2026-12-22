"""
Unified HTTP API contract tests for both backends (windows-native and wsl).
Uses Python standard library only. Reads Basic Auth credentials from
config/bridge_access.json without printing secrets.

Usage:
    python test/test_http_contract.py
    python test/test_http_contract.py --expect-backend windows-native --with-reconnect
    python test/test_http_contract.py --expect-backend wsl
"""
import argparse
import base64
import json
import os
import sys
import time
import unittest
import urllib.error
import urllib.request
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
BASE_URL = os.environ.get("EBO_BRIDGE_URL", "http://127.0.0.1:18580").rstrip("/")
ACCESS_JSON = Path(os.environ.get("EBO_ACCESS_JSON", str(REPO_ROOT / "config" / "bridge_access.json")))
EXPECT_BACKEND = None
WITH_RECONNECT = False


def load_auth_header():
    if not ACCESS_JSON.exists():
        return {}, False
    acc = json.loads(ACCESS_JSON.read_text(encoding="utf-8"))
    u, p = acc.get("web_user", ""), acc.get("web_pass", "")
    if not u:
        return {}, False
    tok = base64.b64encode(f"{u}:{p}".encode("utf-8")).decode("ascii")
    return {"Authorization": "Basic " + tok}, True


def http_call(path, method="GET", body=None, auth=True, timeout=12):
    headers = {}
    if auth:
        h, _ = load_auth_header()
        headers.update(h)
    data = None
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(BASE_URL + path, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            return r.status, dict(r.headers), r.read()
    except urllib.error.HTTPError as e:
        return e.code, dict(e.headers), e.read()


class BridgeContractTest(unittest.TestCase):
    def test_01_unauth_rejected_when_auth_enabled(self):
        _, has_auth = load_auth_header()
        if not has_auth:
            self.skipTest("web auth disabled in bridge_access.json")
        status, _, _ = http_call("/info", auth=False)
        self.assertEqual(status, 401)

    def test_02_sleep_svg_unauth_ok(self):
        status, headers, body = http_call("/sleep.svg", auth=False)
        self.assertEqual(status, 200)
        self.assertIn(b"<svg", body.lower())

    def test_03_web_panel_html(self):
        status, _, body = http_call("/")
        self.assertEqual(status, 200)
        self.assertIn(b"RTCPeerConnection", body)
        self.assertIn(b"joy", body)

    def test_04_info_schema_and_connected(self):
        # Allow a few seconds for initial connection & telemetry after fresh startup
        info = None
        for _ in range(12):
            status, _, raw = http_call("/info")
            self.assertEqual(status, 200)
            info = json.loads(raw.decode("utf-8"))
            if info.get("connected") and info.get("frames_received", 0) > 0:
                break
            time.sleep(1.0)

        required_keys = {
            "backend", "name", "connected", "connection_mode", "robot_ip",
            "paused", "awake", "codec", "frames_received", "audio",
            "battery", "charge", "uptime_sec", "rtsp",
        }
        missing = required_keys - set(info.keys())
        self.assertFalse(missing, f"Missing /info keys: {missing}")
        self.assertIn(info["backend"], ("windows-native", "wsl-native", "linux-native", "wsl"))
        if EXPECT_BACKEND:
            self.assertEqual(info["backend"], EXPECT_BACKEND)
        self.assertTrue(info["connected"], f"Bridge not connected: {info}")
        self.assertGreater(info["frames_received"], 0)
        self.assertEqual(info["codec"], "hevc")
        self.assertTrue(str(info["rtsp"]).startswith("rtsp://"))

    def test_05_snapshot_jpeg_valid(self):
        status, headers, raw = http_call("/snapshot.jpg")
        self.assertEqual(status, 200, f"snapshot failed: {raw[:200]!r}")
        self.assertGreater(len(raw), 3000)
        self.assertEqual(raw[:3], b"\xff\xd8\xff", "Response is not a valid JPEG")

    def test_06_stop_and_invalid_action(self):
        status, _, raw = http_call("/stop", method="POST")
        self.assertEqual(status, 200)
        self.assertTrue(json.loads(raw.decode("utf-8")).get("ok"))

        status, _, raw = http_call("/action/nonexistent_action_xyz", method="POST")
        self.assertEqual(status, 200)
        self.assertFalse(json.loads(raw.decode("utf-8")).get("ok"))

    def test_07_harmless_toggle_eyes(self):
        s1, _, r1 = http_call("/action/eyes_off", method="POST")
        self.assertEqual(s1, 200)
        self.assertTrue(json.loads(r1.decode("utf-8")).get("ok"))
        time.sleep(0.3)
        s2, _, r2 = http_call("/action/eyes_on", method="POST")
        self.assertEqual(s2, 200)
        self.assertTrue(json.loads(r2.decode("utf-8")).get("ok"))

    def test_08_release_and_reconnect_cycle(self):
        if not WITH_RECONNECT:
            self.skipTest("Pass --with-reconnect to exercise release/reconnect cycle")
        s1, _, r1 = http_call("/connection/stop", method="POST")
        self.assertEqual(s1, 200)
        self.assertTrue(json.loads(r1.decode("utf-8")).get("paused"))
        time.sleep(0.5)

        s2, _, r2 = http_call("/connection/start", method="POST")
        self.assertEqual(s2, 200)
        self.assertFalse(json.loads(r2.decode("utf-8")).get("paused"))

        reconnected = False
        for _ in range(15):
            _, _, raw = http_call("/info")
            info = json.loads(raw.decode("utf-8"))
            if info.get("connected") and info.get("awake"):
                reconnected = True
                break
            time.sleep(0.5)
        self.assertTrue(reconnected, "Bridge did not reconnect and resume frames within 7.5s")

        s3, _, jpg = http_call("/snapshot.jpg")
        self.assertEqual(s3, 200)
        self.assertEqual(jpg[:3], b"\xff\xd8\xff")

    def test_09_native_telemetry_params_quality_and_record_status(self):
        _, _, raw = http_call("/info")
        info = json.loads(raw.decode("utf-8"))
        if info.get("backend") == "wsl":
            self.skipTest("extended telemetry/quality/recording endpoints are pure-Go backend only")

        s, _, b = http_call("/telemetry")
        self.assertEqual(s, 200)
        tel_resp = json.loads(b.decode("utf-8"))
        self.assertTrue(tel_resp.get("ok"))
        tel = tel_resp.get("telemetry", {})
        self.assertIn("voltage_v", tel)
        self.assertIn("imu_supported", tel)
        self.assertFalse(tel["imu_supported"])

        s, _, b = http_call("/params?refresh=1")
        self.assertEqual(s, 200)
        pr = json.loads(b.decode("utf-8"))
        self.assertTrue(pr.get("ok"))
        self.assertIn("control-auto_avoidance", pr.get("params", {}))

        s, _, b = http_call("/quality?refresh=1")
        self.assertEqual(s, 200)
        qr = json.loads(b.decode("utf-8"))
        self.assertTrue(qr.get("ok"))
        self.assertTrue(qr.get("quality", {}).get("known"))

        s, _, b = http_call("/record/status")
        self.assertEqual(s, 200)
        rr = json.loads(b.decode("utf-8"))
        self.assertTrue(rr.get("ok"))
        self.assertFalse(rr.get("recording", {}).get("active"))


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", default=BASE_URL)
    ap.add_argument("--expect-backend", choices=["windows-native", "wsl-native", "linux-native", "wsl"], default=None)
    ap.add_argument("--with-reconnect", action="store_true")
    args, remaining = ap.parse_known_args()
    BASE_URL = args.url.rstrip("/")
    EXPECT_BACKEND = args.expect_backend
    WITH_RECONNECT = args.with_reconnect
    unittest.main(argv=[sys.argv[0]] + remaining, verbosity=2)
