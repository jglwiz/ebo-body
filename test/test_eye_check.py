"""Offline checks only. No bridge or EBO required."""
import http.client
import sys
import threading
import unittest
from pathlib import Path
from unittest.mock import call, patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "scripts"))
import eye_check as web

OFF = {"on": False, "time": "12:00:00"}
ON = {"on": True, "time": "12:00:01"}


class EyeCheckTests(unittest.TestCase):
    def run_case(self, readings, commands=None):
        check = web.EyeCheck()
        with (patch.object(web, "read_light", side_effect=readings),
              patch.object(web, "call", side_effect=commands) as cli,
              patch.object(web.time, "sleep") as wait):
            check.run()
        return check.snapshot(), cli.call_args_list, wait.call_args_list

    def test_normal(self):
        state, commands, delays = self.run_case([OFF, ON, OFF])
        self.assertEqual(state["phase"], "success")
        self.assertEqual(state["readings"], [OFF, ON, OFF])
        self.assertEqual(commands, [call("toggle", "eyes", "on"), call("toggle", "eyes", "off")])
        self.assertEqual(delays, [call(2)])

    def test_no_write_when_already_on_or_unknown(self):
        for initial, phase in [(ON, "skipped"), (TimeoutError(), "unavailable")]:
            state, commands, _ = self.run_case([initial])
            self.assertEqual((state["phase"], commands), (phase, []))

    def test_lost_ack_still_restores(self):
        state, commands, _ = self.run_case([OFF, OFF], [TimeoutError(), TimeoutError()])
        self.assertEqual(state["phase"], "unconfirmed")
        self.assertEqual(commands[-1], call("toggle", "eyes", "off"))
        self.assertEqual(state["readings"], [OFF, None, OFF])

    def test_restore_retry_and_failure(self):
        for last, phase in [(OFF, "success"), (ON, "restore_failed"), (TimeoutError(), "restore_failed")]:
            state, commands, _ = self.run_case([OFF, ON, TimeoutError(), last])
            self.assertEqual(state["phase"], phase)
            self.assertEqual(commands[1:], [call("toggle", "eyes", "off")] * 2)

    def test_stale_cached_value_is_rejected(self):
        old = {"value": 0, "updated_at": "2020-01-01T00:00:00+08:00"}
        reply = {"refreshed": True, "params": {"display-enable": old}}
        with patch.object(web, "call", return_value=reply), self.assertRaises(RuntimeError):
            web.read_light()

    def test_only_one_same_origin_request_can_start(self):
        with web.ThreadingHTTPServer(("127.0.0.1", 0), web.Handler) as server:
            server.check = web.EyeCheck()
            version = server.check.snapshot()["version"]
            thread = threading.Thread(target=server.serve_forever)
            thread.start()
            def post(origin=web.ORIGIN, token=version, host=web.HOST, path="/test"):
                conn = http.client.HTTPConnection(*server.server_address, timeout=3)
                try:
                    conn.request("POST", path, headers={
                        "Origin": origin, "Host": host, "X-Test-Version": token})
                    return conn.getresponse().status
                finally:
                    conn.close()
            try:
                with patch.object(server.check, "run") as worker:
                    self.assertEqual(post(origin="https://example.org"), 403)
                    self.assertEqual(post(host="example.org"), 403)
                    self.assertEqual(post(token=""), 409)
                    self.assertEqual(post(path="/move"), 404)
                    self.assertEqual(post(), 202)
                    self.assertEqual(post(token=server.check.snapshot()["version"]), 409)
                    server.check.update("success", OFF, ON, OFF)
                    self.assertEqual(post(), 409)
                    worker.assert_called_once()
            finally:
                server.shutdown()
                thread.join()


if __name__ == "__main__":
    unittest.main()
