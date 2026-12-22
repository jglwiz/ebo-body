#!/usr/bin/env python3
"""Offline unit tests for scripts/ebo_dataset.py."""

from __future__ import annotations

import json
from pathlib import Path
import struct
import sys
import tempfile
import unittest

REPO_ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(REPO_ROOT / "scripts"))

import ebo_dataset as ds  # noqa: E402


def _write_wav(path: Path, samples: int, sample_rate: int = 8000) -> None:
    data_bytes = samples * 2
    header = struct.pack(
        "<4sI4s4sIHHIIHH4sI",
        b"RIFF",
        36 + data_bytes,
        b"WAVE",
        b"fmt ",
        16,
        1,
        1,
        sample_rate,
        sample_rate * 2,
        2,
        16,
        b"data",
        data_bytes,
    )
    path.write_bytes(header + b"\x00" * data_bytes)


def _write_jsonl(path: Path, rows: list[dict]) -> None:
    path.write_text(
        "\n".join(json.dumps(r, ensure_ascii=False) for r in rows) + "\n",
        encoding="utf-8",
    )


class TestEboDataset(unittest.TestCase):
    def test_sliding_lower_envelope_eliminates_keyframe_jitter(self) -> None:
        # 10 frames at 100 ms intervals; base offset = 1_000_000_000 ns
        # Frames 0 and 5 suffer +120 ms and +80 ms Wi-Fi arrival jitter.
        base = 1_000_000_000
        jitters_ms = [120, 2, 0, 3, 1, 80, 0, 2, 1, 0]
        frames = []
        for i, jit in enumerate(jitters_ms):
            pts_90k = i * 9000  # 100 ms per frame
            rx_ns = base + i * 100_000_000 + jit * 1_000_000
            frames.append({
                "frame_idx": i,
                "pts_90k": pts_90k,
                "pts_source": "robot_hw",
                "rx_complete_mono_ns": rx_ns,
            })
        anchors = ds.compute_sliding_anchors(frames, window_ms=2000.0)
        for a in anchors:
            self.assertEqual(a, base)

    def test_align_continuous_actions_interval_mean_watchdog_and_gaps(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            ep = Path(td) / "ep-20261220-test"
            ep.mkdir()
            base = 10_000_000_000  # 10 s monotonic origin

            manifest = {
                "schema_version": "ebo.worldmodel.v1",
                "state": "completed",
                "episode_id": "ep-20261220-test",
                "discarded": False,
                "with_audio": True,
                "initial_telemetry": {
                    "battery": 88,
                    "charge": 0,
                    "voltage_v": 4.02,
                    "current_a": -0.35,
                    "params": {
                        "control-speed": {"value": 25.0},
                        "control-auto_avoidance": {"value": 0.0},
                        "control-fallarrest": {"value": 1.0},
                    },
                },
            }
            (ep / "manifest.json").write_text(json.dumps(manifest), encoding="utf-8")

            # 8 frames spaced 100 ms apart (pts: 0, 100, 200, 300, 500 [1 drop], 600, 1000, 1100 ms)
            pts_ms_seq = [0, 100, 200, 300, 500, 600, 1000, 1100]
            frame_rows = []
            for idx, pms in enumerate(pts_ms_seq):
                jitter_ns = 95_000_000 if idx == 0 else 0  # Frame 0 has +95 ms keyframe jitter
                frame_rows.append({
                    "frame_idx": idx,
                    "pts_90k": pms * 90,
                    "pts_ms": float(pms),
                    "pts_source": "robot_hw",
                    "rx_first_mono_ns": base + pms * 1_000_000,
                    "rx_complete_mono_ns": base + pms * 1_000_000 + jitter_ns,
                    "is_key": idx == 0,
                    "robot_dropped_frames": 1 if idx == 4 else 0,
                    "tutk_dropped_frames": 0,
                    "bytes": 1000,
                })
            _write_jsonl(ep / "frames.jsonl", frame_rows)

            # Continuous control stream on the exact same host monotonic clock:
            # t = +50 ms (halfway between frame 0 & frame 1): motion 1 (ly=0.4, rx=0.0)
            # t = +150 ms (halfway between frame 1 & frame 2): motion 2 (ly=0.4, rx=-0.2)
            # t = +300 ms: keepalive motion 2 (ly=0.4, rx=-0.2) -> expires at +650 ms (350 ms watchdog)
            # t = +1050 ms: explicit stop (ly=0.0, rx=0.0)
            ctrl_rows = [
                {
                    "seq": 1,
                    "tx_mono_ns": base + 50_000_000,
                    "ack_mono_ns": base + 53_000_000,
                    "rtt_ms": 3.0,
                    "acked": True,
                    "source": "web",
                    "action": "drive",
                    "mavlink_msgid": 202,
                    "lx": 0.0,
                    "ly": 0.4,
                    "rx": 0.0,
                    "ry": 0.0,
                    "buttons": 0,
                    "onboard_speed": 25.0,
                },
                {
                    "seq": 2,
                    "tx_mono_ns": base + 150_000_000,
                    "ack_mono_ns": base + 154_000_000,
                    "rtt_ms": 4.0,
                    "acked": True,
                    "source": "web",
                    "action": "drive",
                    "mavlink_msgid": 202,
                    "lx": 0.0,
                    "ly": 0.4,
                    "rx": -0.2,
                    "ry": 0.0,
                    "buttons": 0,
                    "onboard_speed": 30.0,
                },
                {
                    "seq": 3,
                    "tx_mono_ns": base + 300_000_000,
                    "ack_mono_ns": base + 302_000_000,
                    "rtt_ms": 2.0,
                    "acked": True,
                    "source": "web",
                    "action": "drive",
                    "mavlink_msgid": 202,
                    "lx": 0.0,
                    "ly": 0.4,
                    "rx": -0.2,
                    "ry": 0.0,
                    "buttons": 0,
                },
                {
                    "seq": 4,
                    "tx_mono_ns": base + 1_050_000_000,
                    "ack_mono_ns": base + 1_052_000_000,
                    "rtt_ms": 2.0,
                    "acked": True,
                    "source": "web",
                    "action": "stop",
                    "mavlink_msgid": 202,
                    "lx": 0.0,
                    "ly": 0.0,
                    "rx": 0.0,
                    "ry": 0.0,
                    "buttons": 1,
                },
            ]
            _write_jsonl(ep / "controls.jsonl", ctrl_rows)

            tel_rows = [
                {
                    "type": "battery",
                    "mono_ns": base + 250_000_000,
                    "data": {"battery": 87, "charge": 0, "voltage_v": 3.98, "current_a": -0.62},
                },
                {
                    "type": "param",
                    "mono_ns": base + 220_000_000,
                    "data": {"id": "control-auto_avoidance", "type": 11, "value": 1.0},
                },
                {
                    "type": "marker",
                    "mono_ns": base + 180_000_000,
                    "rel_ms": 180.0,
                    "data": {"index": 1, "label": "turn_start", "note": "corner", "source": "web"},
                },
            ]
            _write_jsonl(ep / "telemetry.jsonl", tel_rows)
            _write_wav(ep / "audio.wav", samples=9600)  # 1.2s at 8kHz

            meta, rows = ds.align_episode(ep, lag_ms=0.0, watchdog_ms=350.0)
            self.assertEqual(meta["frames"], 8)
            self.assertEqual(meta["lag_ms"], 0.0)

            # Frame 0 (t=0 ms): before any control -> inactive
            self.assertFalse(rows[0]["action_zoh"]["active"])
            self.assertEqual(rows[0]["t_host_mono_ns"], base)

            # Frame 1 (t=100 ms): command 1 started at +50 ms -> ZOH is ly=0.4, interval mean over [0,100] is ly=0.2
            self.assertAlmostEqual(rows[1]["action_zoh"]["ly"], 0.4, places=5)
            self.assertAlmostEqual(rows[1]["action_mean"]["ly"], 0.2, places=5)
            self.assertEqual(rows[1]["commands_in_interval"], 1)
            self.assertEqual(rows[1]["audio"], {"sample_start": 0, "sample_end": 800})

            # Frame 2 (t=200 ms): switched from rx=0.0 to rx=-0.2 at +150 ms -> mean rx=-0.1, marker attached!
            self.assertAlmostEqual(rows[2]["action_zoh"]["rx"], -0.2, places=5)
            self.assertAlmostEqual(rows[2]["action_mean"]["ly"], 0.4, places=5)
            self.assertAlmostEqual(rows[2]["action_mean"]["rx"], -0.1, places=5)
            self.assertEqual(rows[2]["dynamics"]["onboard_speed"], 30.0)
            self.assertEqual(len(rows[2]["markers"]), 1)
            self.assertEqual(rows[2]["markers"][0]["label"], "turn_start")

            # Frame 3 (t=300 ms): electrical telemetry updated at +250 ms & param updated at +220 ms
            self.assertEqual(rows[3]["telemetry"]["battery"], 87)
            self.assertAlmostEqual(rows[3]["telemetry"]["voltage_v"], 3.98, places=3)
            self.assertTrue(rows[3]["dynamics"]["auto_avoidance"])

            # Frame 4 (t=500 ms): 1 robot drop -> is_gap must be True
            self.assertTrue(rows[4]["is_gap"])
            self.assertEqual(rows[4]["dt_ms"], 200.0)

            # Frame 6 (t=1000 ms): command 3 at +300 ms expired at +650 ms (350 ms watchdog) -> ZOH is 0!
            # Interval [600, 1000] had active command only on [600, 650] = 1/8 of 400 ms -> mean ly = 0.4 / 8 = 0.05
            self.assertFalse(rows[6]["action_zoh"]["active"])
            self.assertEqual(rows[6]["action_zoh"]["ly"], 0.0)
            self.assertAlmostEqual(rows[6]["action_mean"]["ly"], 0.05, places=5)

            # Frame 7 (t=1100 ms): explicit stop at +1050 ms with dual-stick buttons=1 must still be inactive!
            self.assertFalse(rows[7]["action_zoh"]["active"])
            self.assertEqual(rows[7]["action_zoh"]["buttons"], 1)

            # Export .jsonl and check readability
            out_jsonl = Path(td) / "aligned.jsonl"
            ds.export_aligned(out_jsonl, meta, rows)
            loaded = [json.loads(ln) for ln in out_jsonl.read_text(encoding="utf-8").splitlines() if ln.strip()]
            self.assertEqual(len(loaded), 8)

    def test_inspect_detects_missing_and_corrupted_artifacts(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            ep = Path(td) / "ep-bad"
            ep.mkdir()
            (ep / "manifest.json").write_text(
                json.dumps({
                    "schema_version": "ebo.worldmodel.v1",
                    "state": "completed",
                    "episode_id": "ep-bad",
                    "with_audio": True,
                }),
                encoding="utf-8",
            )
            _write_jsonl(ep / "frames.jsonl", [
                {"frame_idx": 0, "pts_90k": 3000, "pts_source": "robot_hw", "rx_complete_mono_ns": 1000, "bytes": 100},
                {"frame_idx": 1, "pts_90k": 2000, "pts_source": "robot_hw", "rx_complete_mono_ns": 2000, "bytes": 100},
            ])
            _write_jsonl(ep / "controls.jsonl", [])
            _write_jsonl(ep / "telemetry.jsonl", [])
            # Corrupt WAV length (header claims 100 samples, actual has 4)
            _write_wav(ep / "audio.wav", samples=100)
            raw = (ep / "audio.wav").read_bytes()
            (ep / "audio.wav").write_bytes(raw[:44 + 8])

            rep = ds.inspect_episode(ep, ffprobe_bin="")
            self.assertFalse(rep["ok"])
            joined = " | ".join(rep["issues"])
            self.assertIn("non-monotonic PTS", joined)
            self.assertIn("missing video.mp4", joined)
            self.assertIn("header data_bytes", joined)

    def test_onset_and_transport_stats_separates_capture_from_arrival(self) -> None:
        base = 5_000_000_000
        # 12 frames spaced 50 ms apart; command burst starts at +100 ms;
        # visual motion begins at frame 7 (+350 ms capture = +250 ms capture onset),
        # but that large motion P-frame has +130 ms Wi-Fi assembly delay -> +380 ms arrival onset.
        frames = []
        frame_host_ns = []
        mads = []
        for i in range(12):
            t_host = base + i * 50_000_000
            is_motion = i >= 7
            asm_ms = 130.0 if i == 7 else (15.0 if i == 0 else 1.0)
            pkts = 32 if i == 7 else (80 if i == 0 else 4)
            frames.append({
                "frame_idx": i,
                "is_key": i == 0,
                "bytes": pkts * 1000,
                "pkt_total": pkts,
                "asm_ms": asm_ms,
                "rx_complete_mono_ns": t_host + int(asm_ms * 1_000_000),
            })
            frame_host_ns.append(t_host)
            mads.append(12.0 if is_motion else 0.1)

        segments = [
            {"t_start": base + 100_000_000, "t_end": base + 450_000_000, "lx": 0.0, "ly": 0.0, "rx": -0.3, "ry": 0.0, "buttons": 1},
            {"t_start": base + 450_000_000, "t_end": base + 550_000_000, "lx": 0.0, "ly": 0.0, "rx": 0.0, "ry": 0.0, "buttons": 1},
        ]
        st = ds._compute_onset_and_transport_stats(frames, segments, frame_host_ns, mads, max_lag_ms=600)
        self.assertEqual(len(st["onset_events"]), 1)
        self.assertAlmostEqual(st["onset_capture_lag_p50_ms"], 250.0, places=1)
        self.assertAlmostEqual(st["onset_arrival_lag_p50_ms"], 380.0, places=1)
        self.assertEqual(st["pframe_large_count"], 1)
        self.assertAlmostEqual(st["pframe_large_asm_p50_ms"], 130.0, places=1)
        self.assertAlmostEqual(st["iframe_asm_p50_ms"], 15.0, places=1)


if __name__ == "__main__":
    unittest.main()
