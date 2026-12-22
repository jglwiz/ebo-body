#!/usr/bin/env python3
"""Offline verification, frame-level alignment, and latency diagnostics for EBO world-model episodes.

Supports schema `ebo.worldmodel.v1` episode directories produced by `ebo-win-bridge`:
  ep-YYYYMMDD-HHMMSS[-tag]/
    manifest.json
    video.mp4        (pure-video fragmented HEVC MP4)
    audio.wav        (optional lossless 8 kHz mono 16-bit PCM WAV)
    frames.jsonl     (per-frame robot hardware PTS + host monotonic rx timestamps)
    controls.jsonl   (every wire-level RDT control packet with TX/ACK monotonic timestamps)
    telemetry.jsonl  (unthrottled battery/status/param/marker/audio_sync events)

Design principle:
  Raw recordings preserve unshifted causal timestamps. By default, `align` uses
  `--lag-ms 0` so downstream world models learn physical actuation latency directly.
  Use `measure-lag` only as an offline diagnostic tool.
"""

from __future__ import annotations

import argparse
from bisect import bisect_right
from collections import deque
import csv
import io
import json
import math
import os
from pathlib import Path
import shutil
import statistics
import struct
import subprocess
import sys
from typing import Any


NS_PER_MS = 1_000_000.0
TICKS_PER_MS = 90.0
AUDIO_SAMPLE_RATE = 8000
MOTOR_MSG_ID = 202
MOTOR_ACTIONS = {
    "drive",
    "move",
    "trajectory",
    "stop",
    "auto_stop",
    "brake",
    "watchdog_brake",
    "undock_forward",
    "undock_brake",
    "motor",
}


def find_ffmpeg_pair() -> tuple[str | None, str | None]:
    """Locate ffmpeg and ffprobe without reading any credential files."""
    ffmpeg = os.environ.get("EBO_FFMPEG_BIN") or shutil.which("ffmpeg")
    ffprobe = os.environ.get("EBO_FFPROBE_BIN") or shutil.which("ffprobe")

    search_dirs: list[Path] = []
    if ffmpeg:
        search_dirs.append(Path(ffmpeg).parent)
    if ffprobe:
        search_dirs.append(Path(ffprobe).parent)
    conda_prefix = os.environ.get("CONDA_PREFIX")
    if conda_prefix:
        search_dirs.append(Path(conda_prefix) / "Library" / "bin")
        search_dirs.append(Path(conda_prefix) / "bin")
    exe_dir = Path(sys.executable).resolve().parent
    search_dirs.extend([
        exe_dir / "Library" / "bin",
        exe_dir,
        Path.home() / "miniconda3" / "Library" / "bin",
        Path(r"C:\ffmpeg\bin"),
    ])

    exe_suffix = ".exe" if os.name == "nt" else ""
    for d in search_dirs:
        if not ffmpeg:
            cand = d / f"ffmpeg{exe_suffix}"
            if cand.is_file():
                ffmpeg = str(cand)
        if not ffprobe:
            cand = d / f"ffprobe{exe_suffix}"
            if cand.is_file():
                ffprobe = str(cand)
    return ffmpeg, ffprobe


def _read_jsonl(path: Path) -> tuple[list[dict[str, Any]], list[str]]:
    rows: list[dict[str, Any]] = []
    errors: list[str] = []
    if not path.is_file():
        return rows, [f"missing {path.name}"]
    with path.open("r", encoding="utf-8") as f:
        for lineno, line in enumerate(f, start=1):
            s = line.strip()
            if not s:
                continue
            try:
                obj = json.loads(s)
            except json.JSONDecodeError as exc:
                errors.append(f"invalid JSON in {path.name}:{lineno}: {exc}")
                break
            if isinstance(obj, dict):
                rows.append(obj)
            else:
                errors.append(f"non-object JSON row in {path.name}:{lineno}")
                break
    return rows, errors


def _percentile(values: list[float], q: float) -> float:
    if not values:
        return 0.0
    xs = sorted(values)
    idx = int(round(q * (len(xs) - 1)))
    idx = max(0, min(len(xs) - 1, idx))
    return round(xs[idx], 3)


def discover_episodes(target: Path) -> list[Path]:
    """Return a sorted list of episode directories from either a single episode or root dir."""
    if (target / "manifest.json").is_file():
        return [target]
    if not target.is_dir():
        return []
    found = [
        p for p in sorted(target.iterdir())
        if p.is_dir() and (p / "manifest.json").is_file()
    ]
    return found


def _inspect_wav(audio_path: Path) -> tuple[dict[str, Any], list[str]]:
    issues: list[str] = []
    info: dict[str, Any] = {}
    if not audio_path.is_file():
        return info, ["missing audio.wav"]
    raw = audio_path.read_bytes()
    if len(raw) < 44 or raw[0:4] != b"RIFF" or raw[8:12] != b"WAVE":
        return info, ["invalid audio.wav RIFF/WAVE header"]
    channels, sample_rate, _byte_rate, _block_align, bits_per_sample = struct.unpack_from(
        "<HHIIH", raw, 22
    )
    data_chunk_size = struct.unpack_from("<I", raw, 40)[0]
    actual_data_bytes = len(raw) - 44
    bytes_per_sample = max(1, (bits_per_sample // 8) * max(1, channels))
    samples = actual_data_bytes // bytes_per_sample
    duration_sec = round(samples / max(1, sample_rate), 3)
    info = {
        "sample_rate_hz": sample_rate,
        "channels": channels,
        "bits_per_sample": bits_per_sample,
        "samples": samples,
        "duration_sec": duration_sec,
        "header_data_bytes": data_chunk_size,
        "actual_data_bytes": actual_data_bytes,
    }
    if data_chunk_size != actual_data_bytes:
        issues.append(
            f"audio.wav header data_bytes={data_chunk_size} != actual={actual_data_bytes}"
        )
    if sample_rate != AUDIO_SAMPLE_RATE or channels != 1 or bits_per_sample != 16:
        issues.append(
            f"unexpected audio.wav format: {sample_rate}Hz ch={channels} bits={bits_per_sample}"
        )
    return info, issues


def _ffprobe_packets(video_path: Path, ffprobe_bin: str) -> tuple[list[tuple[int, int]], str | None]:
    try:
        proc = subprocess.run(
            [
                ffprobe_bin,
                "-v", "error",
                "-select_streams", "v:0",
                "-show_entries", "packet=pts,size",
                "-of", "csv=p=0",
                str(video_path),
            ],
            capture_output=True,
            text=True,
            timeout=30,
            check=False,
        )
    except Exception as exc:
        return [], f"ffprobe invocation failed: {exc}"
    if proc.returncode != 0:
        err = proc.stderr.strip() or f"exit {proc.returncode}"
        return [], f"ffprobe failed: {err}"
    packets: list[tuple[int, int]] = []
    for row in csv.reader(io.StringIO(proc.stdout)):
        if len(row) < 2:
            continue
        try:
            packets.append((int(row[0].strip()), int(row[1].strip())))
        except ValueError:
            continue
    return packets, None


def inspect_episode(ep_dir: Path, ffprobe_bin: str | None = None) -> dict[str, Any]:
    """Audit one episode directory for container integrity, clock monotonicity, and metadata."""
    ep_dir = Path(ep_dir)
    issues: list[str] = []
    result: dict[str, Any] = {
        "episode_dir": str(ep_dir),
    }

    manifest_path = ep_dir / "manifest.json"
    if not manifest_path.is_file():
        result["ok"] = False
        result["issues"] = ["missing manifest.json"]
        return result

    try:
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
    except Exception as exc:
        result["ok"] = False
        result["issues"] = [f"invalid manifest.json: {exc}"]
        return result

    result["schema_version"] = manifest.get("schema_version")
    result["episode_id"] = manifest.get("episode_id", ep_dir.name)
    result["state"] = manifest.get("state")
    result["discarded"] = bool(manifest.get("discarded", False))
    result["discard_reason"] = manifest.get("discard_reason", "")
    result["tag"] = manifest.get("tag", "")
    with_audio = bool(manifest.get("with_audio", False))
    result["with_audio"] = with_audio
    result["quality"] = manifest.get("quality", {})
    result["clocks"] = manifest.get("clocks", {})

    # 1. Frames index
    frames, f_errs = _read_jsonl(ep_dir / "frames.jsonl")
    issues.extend(f_errs)
    non_mono_pts = 0
    dts_ms: list[float] = []
    pts_sources: dict[str, int] = {}
    key_frames = 0
    robot_dropped = 0
    tutk_dropped = 0
    offsets_ms: list[float] = []

    prev_pts: int | None = None
    for fr in frames:
        pts_90k = int(fr.get("pts_90k", 0))
        if prev_pts is not None:
            if pts_90k <= prev_pts:
                non_mono_pts += 1
            else:
                dts_ms.append((pts_90k - prev_pts) / TICKS_PER_MS)
        prev_pts = pts_90k
        src = str(fr.get("pts_source", "unknown"))
        pts_sources[src] = pts_sources.get(src, 0) + 1
        if fr.get("is_key"):
            key_frames += 1
        robot_dropped += int(fr.get("robot_dropped_frames", 0))
        tutk_dropped += int(fr.get("tutk_dropped_frames", 0))
        rx_ns = fr.get("rx_complete_mono_ns")
        if rx_ns is not None:
            pts_ns = round(pts_90k * 1_000_000_000 / 90_000)
            offsets_ms.append((int(rx_ns) - pts_ns) / NS_PER_MS)

    if not frames:
        issues.append("frames.jsonl has 0 frames")
    if non_mono_pts > 0:
        issues.append(f"frames.jsonl has {non_mono_pts} non-monotonic PTS entries")

    duration_sec = 0.0
    if len(frames) >= 2:
        duration_sec = round(
            (int(frames[-1].get("pts_90k", 0)) - int(frames[0].get("pts_90k", 0))) / 90_000.0,
            3,
        )
    wifi_jitter_ms = round(max(offsets_ms) - min(offsets_ms), 3) if offsets_ms else 0.0

    video_info: dict[str, Any] = {
        "indexed_frames": len(frames),
        "key_frames": key_frames,
        "duration_sec": duration_sec,
        "robot_dropped_frames": robot_dropped,
        "tutk_dropped_frames": tutk_dropped,
        "pts_sources": pts_sources,
        "dt_ms_p50": _percentile(dts_ms, 0.50),
        "dt_ms_p95": _percentile(dts_ms, 0.95),
        "dt_ms_max": round(max(dts_ms), 3) if dts_ms else 0.0,
        "wifi_jitter_span_ms": wifi_jitter_ms,
    }

    # 2. Container verification via ffprobe
    video_path = ep_dir / "video.mp4"
    if not video_path.is_file():
        issues.append("missing video.mp4")
    else:
        video_info["video_bytes"] = video_path.stat().st_size
        if ffprobe_bin is None:
            _, ffprobe_bin = find_ffmpeg_pair()
        if ffprobe_bin:
            packets, probe_err = _ffprobe_packets(video_path, ffprobe_bin)
            if probe_err:
                issues.append(probe_err)
            else:
                video_info["ffprobe_checked"] = True
                video_info["mp4_frames"] = len(packets)
                if len(packets) != len(frames):
                    issues.append(
                        f"frame count mismatch: frames.jsonl={len(frames)} video.mp4={len(packets)}"
                    )
                n = min(len(packets), len(frames))
                max_err_ticks = 0
                size_mismatches = 0
                for i in range(n):
                    mp4_pts, mp4_sz = packets[i]
                    err_ticks = abs(mp4_pts - int(frames[i].get("pts_90k", 0)))
                    if err_ticks > max_err_ticks:
                        max_err_ticks = err_ticks
                    if mp4_sz != int(frames[i].get("bytes", -1)):
                        size_mismatches += 1
                max_err_ms = round(max_err_ticks / TICKS_PER_MS, 3)
                video_info["max_pts_error_ms"] = max_err_ms
                video_info["size_mismatches"] = size_mismatches
                if max_err_ms > 0.05:
                    issues.append(f"video PTS drift exceeds threshold: {max_err_ms:.3f} ms")
                if size_mismatches > 0:
                    issues.append(f"video packet size mismatches: {size_mismatches}")
        else:
            video_info["ffprobe_checked"] = False
    result["video"] = video_info

    # 3. Audio WAV
    if with_audio:
        aud_info, aud_issues = _inspect_wav(ep_dir / "audio.wav")
        issues.extend(aud_issues)
        if aud_info and duration_sec > 0:
            aud_info["video_minus_audio_sec"] = round(
                duration_sec - float(aud_info.get("duration_sec", 0.0)), 3
            )
        result["audio"] = aud_info

    # 4. Controls
    controls, c_errs = _read_jsonl(ep_dir / "controls.jsonl")
    issues.extend(c_errs)
    ctrl_sources: dict[str, int] = {}
    ctrl_actions: dict[str, int] = {}
    ctrl_acked = 0
    ctrl_active_motor = 0
    ctrl_non_mono = 0
    rtts: list[float] = []
    prev_tx: int | None = None
    for c in controls:
        tx = int(c.get("tx_mono_ns", 0))
        if prev_tx is not None and tx < prev_tx:
            ctrl_non_mono += 1
        prev_tx = tx
        if c.get("acked"):
            ctrl_acked += 1
            if c.get("rtt_ms") is not None:
                rtts.append(float(c["rtt_ms"]))
        ly = float(c.get("ly", 0.0))
        rx = float(c.get("rx", 0.0))
        if abs(ly) > 1e-6 or abs(rx) > 1e-6:
            ctrl_active_motor += 1
        src = str(c.get("source", "unknown"))
        act = str(c.get("action", "unknown"))
        ctrl_sources[src] = ctrl_sources.get(src, 0) + 1
        ctrl_actions[act] = ctrl_actions.get(act, 0) + 1
    if ctrl_non_mono > 0:
        issues.append(f"controls.jsonl has {ctrl_non_mono} out-of-order tx_mono_ns entries")

    result["controls"] = {
        "total": len(controls),
        "acked": ctrl_acked,
        "ack_rate": round(ctrl_acked / len(controls), 4) if controls else 1.0,
        "active_motor": ctrl_active_motor,
        "sources": ctrl_sources,
        "actions": ctrl_actions,
        "rtt_p50_ms": _percentile(rtts, 0.50),
        "rtt_p95_ms": _percentile(rtts, 0.95),
        "rtt_max_ms": round(max(rtts), 3) if rtts else 0.0,
    }

    # 5. Telemetry & audio_sync diagnostics
    telemetry, t_errs = _read_jsonl(ep_dir / "telemetry.jsonl")
    issues.extend(t_errs)
    tel_counts: dict[str, int] = {}
    audio_sync_rows: list[dict[str, Any]] = []
    markers: list[dict[str, Any]] = []
    for t in telemetry:
        tp = str(t.get("type", "unknown"))
        tel_counts[tp] = tel_counts.get(tp, 0) + 1
        if tp == "audio_sync":
            audio_sync_rows.append(t)
        elif tp == "marker":
            markers.append(t)

    audio_sync_summary: dict[str, Any] = {"samples": len(audio_sync_rows)}
    if audio_sync_rows:
        hw_ts_vals = [
            int(r["data"]["robot_ts_ms"])
            for r in audio_sync_rows
            if isinstance(r.get("data"), dict) and r["data"].get("has_frame_info")
        ]
        audio_sync_summary["with_frame_info"] = len(hw_ts_vals)
        if hw_ts_vals:
            audio_sync_summary["robot_ts_ms_first"] = hw_ts_vals[0]
            audio_sync_summary["robot_ts_ms_last"] = hw_ts_vals[-1]
            audio_sync_summary["robot_ts_ms_advances"] = hw_ts_vals[-1] > hw_ts_vals[0]
            audio_sync_summary["first_chunk"] = audio_sync_rows[0].get("data")

    result["telemetry"] = {
        "total": len(telemetry),
        "counts": tel_counts,
        "marker_count": len(markers),
        "audio_sync": audio_sync_summary,
    }

    result["ok"] = len(issues) == 0
    result["issues"] = issues
    return result


def compute_sliding_anchors(
    frames: list[dict[str, Any]],
    window_ms: float = 30_000.0,
) -> list[int]:
    """Compute per-frame lower-envelope host clock anchors in O(N) via monotonic deque.

    For each frame i with hardware PTS `pts_ns[i]` and host receive time
    `rx_complete_mono_ns[i]`, define `offset[j] = rx_complete_mono_ns[j] - pts_ns[j]`.
    Over a centered window `[pts_ms[i] - window_ms/2, pts_ms[i] + window_ms/2]`,
    `anchor[i] = min_j offset[j]` tracks the minimum Wi-Fi propagation floor while
    absorbing slow crystal drift over long episodes.
    """
    n = len(frames)
    if n == 0:
        return []
    half = max(0.0, window_ms / 2.0)
    pts_ms = [int(fr["pts_90k"]) / TICKS_PER_MS for fr in frames]
    offsets = [
        int(fr["rx_complete_mono_ns"]) - round(int(fr["pts_90k"]) * 1_000_000_000 / 90_000)
        for fr in frames
    ]

    dq: deque[int] = deque()
    anchors = [0] * n
    right = 0
    for i in range(n):
        hi = pts_ms[i] + half
        while right < n and pts_ms[right] <= hi:
            while dq and offsets[dq[-1]] >= offsets[right]:
                dq.pop()
            dq.append(right)
            right += 1
        lo = pts_ms[i] - half
        while dq and pts_ms[dq[0]] < lo:
            dq.popleft()
        anchors[i] = offsets[dq[0]]
    return anchors


def _is_motor_control(rec: dict[str, Any]) -> bool:
    if int(rec.get("mavlink_msgid", 0)) == MOTOR_MSG_ID:
        return True
    return str(rec.get("action", "")) in MOTOR_ACTIONS


def _control_time_ns(rec: dict[str, Any], mode: str) -> int:
    tx = int(rec.get("tx_mono_ns", 0))
    ack = int(rec.get("ack_mono_ns", 0) or 0)
    if mode == "ack" and ack > 0:
        return ack
    if mode == "mid" and ack > 0:
        return (tx + ack) // 2
    return tx


def _build_motor_segments(
    controls: list[dict[str, Any]],
    watchdog_ms: float,
    control_time: str,
) -> list[dict[str, Any]]:
    """Build piecewise-constant motor command intervals with EBO watchdog decay to zero."""
    watchdog_ns = int(round(max(1.0, watchdog_ms) * NS_PER_MS))
    motor_events: list[tuple[int, dict[str, Any]]] = []
    for rec in controls:
        if not _is_motor_control(rec):
            continue
        t_ns = _control_time_ns(rec, control_time)
        motor_events.append((t_ns, rec))
    motor_events.sort(key=lambda item: item[0])

    segments: list[dict[str, Any]] = []
    for idx, (t_start, rec) in enumerate(motor_events):
        next_t = motor_events[idx + 1][0] if idx + 1 < len(motor_events) else t_start + watchdog_ns
        t_end = min(next_t, t_start + watchdog_ns)
        if t_end < t_start:
            t_end = t_start
        segments.append({
            "t_start": t_start,
            "t_end": t_end,
            "lx": float(rec.get("lx", 0.0)),
            "ly": float(rec.get("ly", 0.0)),
            "rx": float(rec.get("rx", 0.0)),
            "ry": float(rec.get("ry", 0.0)),
            "buttons": int(rec.get("buttons", 0)),
        })
    return segments


def _sample_zoh(
    segments: list[dict[str, Any]],
    seg_starts: list[int],
    t_ns: int,
) -> dict[str, Any]:
    idx = bisect_right(seg_starts, t_ns) - 1
    if idx < 0:
        return {
            "lx": 0.0,
            "ly": 0.0,
            "rx": 0.0,
            "ry": 0.0,
            "buttons": 0,
            "active": False,
            "age_ms": None,
        }
    seg = segments[idx]
    age_ms = round((t_ns - seg["t_start"]) / NS_PER_MS, 3)
    if t_ns > seg["t_end"]:
        return {
            "lx": 0.0,
            "ly": 0.0,
            "rx": 0.0,
            "ry": 0.0,
            "buttons": 0,
            "active": False,
            "age_ms": age_ms,
        }
    active = (
        abs(seg["lx"]) > 1e-6
        or abs(seg["ly"]) > 1e-6
        or abs(seg["rx"]) > 1e-6
        or abs(seg["ry"]) > 1e-6
    )
    return {
        "lx": seg["lx"],
        "ly": seg["ly"],
        "rx": seg["rx"],
        "ry": seg["ry"],
        "buttons": seg["buttons"],
        "active": active,
        "age_ms": age_ms,
    }


def _integrate_interval(
    segments: list[dict[str, Any]],
    seg_starts: list[int],
    t0_ns: int,
    t1_ns: int,
) -> dict[str, float]:
    if t1_ns <= t0_ns or not segments:
        z = _sample_zoh(segments, seg_starts, t1_ns)
        return {"lx": z["lx"], "ly": z["ly"], "rx": z["rx"], "ry": z["ry"]}

    span = float(t1_ns - t0_ns)
    acc_lx = acc_ly = acc_rx = acc_ry = 0.0
    # Start scanning at the segment that could overlap t0_ns
    idx = max(0, bisect_right(seg_starts, t0_ns) - 1)
    n = len(segments)
    while idx < n and segments[idx]["t_start"] < t1_ns:
        seg = segments[idx]
        ov_start = max(t0_ns, seg["t_start"])
        ov_end = min(t1_ns, seg["t_end"])
        if ov_end > ov_start:
            w = float(ov_end - ov_start) / span
            acc_lx += seg["lx"] * w
            acc_ly += seg["ly"] * w
            acc_rx += seg["rx"] * w
            acc_ry += seg["ry"] * w
        idx += 1

    return {
        "lx": round(acc_lx, 6),
        "ly": round(acc_ly, 6),
        "rx": round(acc_rx, 6),
        "ry": round(acc_ry, 6),
    }


def _extract_initial_dynamics(manifest: dict[str, Any]) -> dict[str, Any]:
    init_tel = manifest.get("initial_telemetry") or {}
    params = init_tel.get("params") or {}
    dyn: dict[str, Any] = {
        "onboard_speed": None,
        "auto_avoidance": None,
        "fall_arrest": None,
    }
    if isinstance(params.get("control-speed"), dict):
        dyn["onboard_speed"] = float(params["control-speed"].get("value", 0.0))
    if isinstance(params.get("control-auto_avoidance"), dict):
        dyn["auto_avoidance"] = float(params["control-auto_avoidance"].get("value", 0.0)) > 0.5
    if isinstance(params.get("control-fallarrest"), dict):
        dyn["fall_arrest"] = float(params["control-fallarrest"].get("value", 0.0)) > 0.5
    return dyn


def _extract_initial_electrical(manifest: dict[str, Any]) -> dict[str, Any]:
    init_tel = manifest.get("initial_telemetry") or {}
    return {
        "battery": init_tel.get("battery"),
        "charge": init_tel.get("charge"),
        "voltage_v": init_tel.get("voltage_v"),
        "current_a": init_tel.get("current_a"),
        "ebo_status_bits": init_tel.get("ebo_status_bits"),
    }


def align_episode(
    ep_dir: Path,
    lag_ms: float = 0.0,
    window_ms: float = 30_000.0,
    watchdog_ms: float = 350.0,
    control_time: str = "tx",
) -> tuple[dict[str, Any], list[dict[str, Any]]]:
    """Align video frames, continuous motor controls, dynamics params, telemetry, audio, and markers.

    Default `lag_ms=0.0` preserves raw causal timestamps (recommended for world-model training).
    """
    ep_dir = Path(ep_dir)
    manifest = json.loads((ep_dir / "manifest.json").read_text(encoding="utf-8"))
    frames, f_errs = _read_jsonl(ep_dir / "frames.jsonl")
    if f_errs or not frames:
        raise ValueError(f"cannot align {ep_dir}: {f_errs or ['no frames']}")
    controls, c_errs = _read_jsonl(ep_dir / "controls.jsonl")
    if c_errs:
        raise ValueError(f"invalid controls.jsonl in {ep_dir}: {c_errs}")
    telemetry, t_errs = _read_jsonl(ep_dir / "telemetry.jsonl")
    if t_errs:
        raise ValueError(f"invalid telemetry.jsonl in {ep_dir}: {t_errs}")

    # 1. Compute sliding lower-envelope host clock anchors for each frame
    anchors = compute_sliding_anchors(frames, window_ms=window_ms)
    frame_host_ns: list[int] = []
    pts_ms_list: list[float] = []
    for i, fr in enumerate(frames):
        pts_90k = int(fr["pts_90k"])
        pts_ns = round(pts_90k * 1_000_000_000 / 90_000)
        pts_ms_list.append(pts_90k / TICKS_PER_MS)
        t_host = anchors[i] + pts_ns
        if i > 0 and t_host <= frame_host_ns[-1]:
            t_host = frame_host_ns[-1] + 1_000_000
        frame_host_ns.append(t_host)

    dts = [
        pts_ms_list[i] - pts_ms_list[i - 1]
        for i in range(1, len(pts_ms_list))
        if pts_ms_list[i] > pts_ms_list[i - 1]
    ]
    median_dt_ms = statistics.median(dts) if dts else 33.333

    # 2. Motor control timeline
    segments = _build_motor_segments(controls, watchdog_ms=watchdog_ms, control_time=control_time)
    seg_starts = [s["t_start"] for s in segments]

    # 3. Dynamics state timeline (from controls + telemetry param updates)
    dyn_state = _extract_initial_dynamics(manifest)
    dyn_events: list[tuple[int, dict[str, Any]]] = []
    for rec in controls:
        t_ns = _control_time_ns(rec, control_time)
        patch: dict[str, Any] = {}
        if rec.get("onboard_speed") is not None:
            patch["onboard_speed"] = float(rec["onboard_speed"])
        if rec.get("auto_avoidance") is not None:
            patch["auto_avoidance"] = bool(rec["auto_avoidance"])
        if rec.get("fall_arrest") is not None:
            patch["fall_arrest"] = bool(rec["fall_arrest"])
        if patch:
            dyn_events.append((t_ns, patch))
    for t in telemetry:
        if t.get("type") != "param" or not isinstance(t.get("data"), dict):
            continue
        t_ns = int(t.get("mono_ns", 0))
        pname = t["data"].get("id") or t["data"].get("name")
        pval = t["data"].get("value")
        if pval is None:
            continue
        if pname == "control-speed":
            dyn_events.append((t_ns, {"onboard_speed": float(pval)}))
        elif pname == "control-auto_avoidance":
            dyn_events.append((t_ns, {"auto_avoidance": float(pval) > 0.5}))
        elif pname == "control-fallarrest":
            dyn_events.append((t_ns, {"fall_arrest": float(pval) > 0.5}))
    dyn_events.sort(key=lambda item: item[0])

    # 4. Electrical telemetry & markers timeline
    elec_state = _extract_initial_electrical(manifest)
    elec_events: list[tuple[int, dict[str, Any]]] = []
    marker_events: list[tuple[int, dict[str, Any]]] = []
    for t in telemetry:
        tp = t.get("type")
        t_ns = int(t.get("mono_ns", 0))
        data = t.get("data") if isinstance(t.get("data"), dict) else {}
        if tp == "battery":
            patch = {}
            for k in ("battery", "charge", "voltage_v", "current_a"):
                if data.get(k) is not None:
                    patch[k] = data[k]
            if patch:
                elec_events.append((t_ns, patch))
        elif tp == "ebo_status":
            if data.get("bits") is not None:
                elec_events.append((t_ns, {"ebo_status_bits": data["bits"]}))
        elif tp == "marker":
            marker_events.append((
                t_ns,
                {
                    "index": data.get("index"),
                    "label": data.get("label", "mark"),
                    "note": data.get("note", ""),
                    "source": data.get("source", ""),
                    "rel_ms": t.get("rel_ms"),
                },
            ))
    elec_events.sort(key=lambda item: item[0])
    marker_events.sort(key=lambda item: item[0])

    # 5. Audio WAV bounds & hardware-clock offset calibration (if present)
    with_audio = bool(manifest.get("with_audio", False))
    total_audio_samples = 0
    audio_sr = AUDIO_SAMPLE_RATE
    audio_wav_t0_pts_ms = 0.0
    audio_sync_calibrated = False
    if with_audio and (ep_dir / "audio.wav").is_file():
        aud_info, _ = _inspect_wav(ep_dir / "audio.wav")
        total_audio_samples = int(aud_info.get("samples", 0))
        audio_sr = int(aud_info.get("sample_rate_hz", AUDIO_SAMPLE_RATE))
        video_robot_t0 = (manifest.get("clocks") or {}).get("robot_t0_ts_ms")
        if video_robot_t0 is not None:
            aud_offsets: list[float] = []
            for t in telemetry:
                if t.get("type") != "audio_sync" or not isinstance(t.get("data"), dict):
                    continue
                d = t["data"]
                if not d.get("has_frame_info"):
                    continue
                smp = int(d.get("wav_samples", 0))
                if smp <= 0 or d.get("robot_ts_ms") is None:
                    continue
                dt_ms = (int(d["robot_ts_ms"]) - int(video_robot_t0)) & 0xFFFFFFFF
                if dt_ms >= 0x80000000:
                    dt_ms -= 0x100000000
                wav_ms = smp * 1000.0 / max(1, audio_sr)
                aud_offsets.append(float(dt_ms) - wav_ms)
            if aud_offsets:
                audio_wav_t0_pts_ms = round(statistics.median(aud_offsets), 3)
                audio_sync_calibrated = True

    lag_ns = int(round(lag_ms * NS_PER_MS))
    t0_host_ns = frame_host_ns[0]
    dyn_ptr = 0
    elec_ptr = 0
    marker_ptr = 0

    aligned: list[dict[str, Any]] = []
    for i, fr in enumerate(frames):
        t_host = frame_host_ns[i]
        t_prev_host = frame_host_ns[i - 1] if i > 0 else t_host
        t_query = t_host - lag_ns
        t_prev_query = t_prev_host - lag_ns

        while dyn_ptr < len(dyn_events) and dyn_events[dyn_ptr][0] <= t_query:
            dyn_state.update(dyn_events[dyn_ptr][1])
            dyn_ptr += 1

        while elec_ptr < len(elec_events) and elec_events[elec_ptr][0] <= t_host:
            elec_state.update(elec_events[elec_ptr][1])
            elec_ptr += 1

        frame_markers: list[dict[str, Any]] = []
        while marker_ptr < len(marker_events) and marker_events[marker_ptr][0] <= t_host:
            if i == 0 or marker_events[marker_ptr][0] > t_prev_host:
                frame_markers.append(marker_events[marker_ptr][1])
            marker_ptr += 1

        dt_ms = round(pts_ms_list[i] - pts_ms_list[i - 1], 3) if i > 0 else 0.0
        robot_drop = int(fr.get("robot_dropped_frames", 0))
        tutk_drop = int(fr.get("tutk_dropped_frames", 0))
        is_gap = (
            robot_drop > 0
            or tutk_drop > 0
            or (i > 0 and dt_ms > 1.8 * median_dt_ms)
        )

        zoh = _sample_zoh(segments, seg_starts, t_query)
        mean = _integrate_interval(segments, seg_starts, t_prev_query, t_query) if i > 0 else {
            "lx": zoh["lx"],
            "ly": zoh["ly"],
            "rx": zoh["rx"],
            "ry": zoh["ry"],
        }

        # Count motor commands transmitted in (t_prev_query, t_query]
        c_lo = bisect_right(seg_starts, t_prev_query)
        c_hi = bisect_right(seg_starts, t_query)
        cmds_in_interval = max(0, c_hi - c_lo) if i > 0 else c_hi

        audio_span: dict[str, int] | None = None
        if with_audio:
            p0 = (pts_ms_list[i - 1] if i > 0 else 0.0) - audio_wav_t0_pts_ms
            p1 = pts_ms_list[i] - audio_wav_t0_pts_ms
            s0 = int(round(p0 * audio_sr / 1000.0))
            s1 = int(round(p1 * audio_sr / 1000.0))
            if total_audio_samples > 0:
                s0 = max(0, min(total_audio_samples, s0))
                s1 = max(s0, min(total_audio_samples, s1))
            else:
                s0 = max(0, s0)
                s1 = max(s0, s1)
            audio_span = {"sample_start": s0, "sample_end": s1}

        row: dict[str, Any] = {
            "frame_idx": int(fr.get("frame_idx", i)),
            "pts_90k": int(fr["pts_90k"]),
            "pts_ms": round(pts_ms_list[i], 3),
            "dt_ms": dt_ms,
            "is_key": bool(fr.get("is_key", False)),
            "is_gap": is_gap,
            "robot_dropped_frames": robot_drop,
            "tutk_dropped_frames": tutk_drop,
            "t_host_mono_ns": t_host,
            "t_rel_ms": round((t_host - t0_host_ns) / NS_PER_MS, 3),
            "action_zoh": zoh,
            "action_mean": mean,
            "commands_in_interval": cmds_in_interval,
            "dynamics": dict(dyn_state),
            "telemetry": dict(elec_state),
            "markers": frame_markers,
        }
        if audio_span is not None:
            row["audio"] = audio_span
        aligned.append(row)

    meta = {
        "episode_id": manifest.get("episode_id", ep_dir.name),
        "schema_version": manifest.get("schema_version"),
        "discarded": bool(manifest.get("discarded", False)),
        "frames": len(aligned),
        "median_dt_ms": round(median_dt_ms, 3),
        "gap_frames": sum(1 for r in aligned if r["is_gap"]),
        "active_action_frames": sum(1 for r in aligned if r["action_zoh"]["active"]),
        "lag_ms": lag_ms,
        "window_ms": window_ms,
        "watchdog_ms": watchdog_ms,
        "control_time": control_time,
        "with_audio": with_audio,
        "audio_wav_t0_pts_ms": audio_wav_t0_pts_ms,
        "audio_sync_calibrated": audio_sync_calibrated,
    }
    return meta, aligned


def export_aligned(out_path: Path, meta: dict[str, Any], rows: list[dict[str, Any]]) -> None:
    out_path = Path(out_path)
    out_path.parent.mkdir(parents=True, exist_ok=True)
    if out_path.suffix.lower() == ".npz":
        try:
            import numpy as np  # type: ignore
        except ImportError as exc:
            raise RuntimeError("exporting .npz requires numpy; use .jsonl instead") from exc

        np.savez_compressed(
            out_path,
            meta_json=json.dumps(meta, ensure_ascii=False),
            frame_idx=np.array([r["frame_idx"] for r in rows], dtype=np.int64),
            pts_90k=np.array([r["pts_90k"] for r in rows], dtype=np.int64),
            pts_ms=np.array([r["pts_ms"] for r in rows], dtype=np.float64),
            dt_ms=np.array([r["dt_ms"] for r in rows], dtype=np.float32),
            t_host_mono_ns=np.array([r["t_host_mono_ns"] for r in rows], dtype=np.int64),
            t_rel_ms=np.array([r["t_rel_ms"] for r in rows], dtype=np.float64),
            is_key=np.array([r["is_key"] for r in rows], dtype=np.bool_),
            is_gap=np.array([r["is_gap"] for r in rows], dtype=np.bool_),
            action_zoh=np.array(
                [[r["action_zoh"]["lx"], r["action_zoh"]["ly"], r["action_zoh"]["rx"], r["action_zoh"]["ry"]] for r in rows],
                dtype=np.float32,
            ),
            action_mean=np.array(
                [[r["action_mean"]["lx"], r["action_mean"]["ly"], r["action_mean"]["rx"], r["action_mean"]["ry"]] for r in rows],
                dtype=np.float32,
            ),
            audio_samples=np.array(
                [
                    [r["audio"]["sample_start"], r["audio"]["sample_end"]] if "audio" in r else [0, 0]
                    for r in rows
                ],
                dtype=np.int64,
            ),
        )
        return

    with out_path.open("w", encoding="utf-8") as f:
        for r in rows:
            f.write(json.dumps(r, ensure_ascii=False) + "\n")


def _pearson(xs: list[float], ys: list[float]) -> float:
    n = len(xs)
    if n < 3:
        return 0.0
    mx = sum(xs) / n
    my = sum(ys) / n
    num = sum((x - mx) * (y - my) for x, y in zip(xs, ys))
    dx = math.sqrt(sum((x - mx) ** 2 for x in xs))
    dy = math.sqrt(sum((y - my) ** 2 for y in ys))
    if dx <= 1e-12 or dy <= 1e-12:
        return 0.0
    return num / (dx * dy)


def _compute_onset_and_transport_stats(
    frames: list[dict[str, Any]],
    segments: list[dict[str, Any]],
    frame_host_ns: list[int],
    mads: list[float],
    max_lag_ms: int = 600,
) -> dict[str, Any]:
    """Compute true motion-onset latencies (both robot capture and host Wi-Fi arrival)
    and large P-frame / I-frame UDP assembly statistics without cross-correlation bias."""
    n = min(len(frames), len(frame_host_ns), len(mads))

    def _seg_active(seg: dict[str, Any]) -> bool:
        return (
            abs(seg["lx"]) > 1e-4
            or abs(seg["ly"]) > 1e-4
            or abs(seg["rx"]) > 1e-4
            or abs(seg["ry"]) > 1e-4
        )

    # Identify distinct motion bursts separated by >= 250 ms of zero/inactive state
    bursts: list[dict[str, Any]] = []
    last_active_end: int | None = None
    for seg in segments:
        if not _seg_active(seg):
            continue
        if last_active_end is None or (seg["t_start"] - last_active_end) >= int(250 * NS_PER_MS):
            bursts.append(seg)
        last_active_end = max(last_active_end or seg["t_end"], seg["t_end"])

    # Baseline static MAD from frames where no active command overlapped the prior 700 ms
    active_spans = [(s["t_start"], s["t_end"]) for s in segments if _seg_active(s)]
    quiet_window_ns = int(700 * NS_PER_MS)
    static_mads = []
    for i in range(1, n):
        t = frame_host_ns[i]
        lo = t - quiet_window_ns
        if not any(a_end >= lo and a_start <= t for a_start, a_end in active_spans):
            static_mads.append(mads[i])
    baseline_mad = _percentile(static_mads, 0.50) if static_mads else _percentile(mads[1:n], 0.15)
    mad_thresh = max(1.5, baseline_mad * 5.0)

    t0_ns = frame_host_ns[0] if n > 0 else 0
    window_hi_ms = float(max_lag_ms + 400)
    onset_events: list[dict[str, Any]] = []
    for b in bursts:
        t_tx = b["t_start"]
        for j in range(1, n):
            dt_cap_ms = (frame_host_ns[j] - t_tx) / NS_PER_MS
            if dt_cap_ms < 0.0:
                continue
            if dt_cap_ms > window_hi_ms:
                break
            if mads[j] >= mad_thresh:
                fr = frames[j]
                rx_ns = int(fr.get("rx_complete_mono_ns") or frame_host_ns[j])
                dt_arr_ms = (rx_ns - t_tx) / NS_PER_MS
                onset_events.append({
                    "cmd_tx_rel_ms": round((t_tx - t0_ns) / NS_PER_MS, 1),
                    "ly": round(float(b["ly"]), 3),
                    "rx": round(float(b["rx"]), 3),
                    "buttons": int(b["buttons"]),
                    "capture_onset_ms": round(dt_cap_ms, 1),
                    "arrival_onset_ms": round(dt_arr_ms, 1),
                    "wifi_jitter_ms": round(dt_arr_ms - dt_cap_ms, 1),
                    "onset_frame_idx": int(fr.get("frame_idx", j)),
                    "onset_frame_bytes": int(fr.get("bytes", 0)),
                    "onset_frame_pkts": int(fr.get("pkt_total", 0)),
                    "onset_frame_asm_ms": round(float(fr.get("asm_ms", 0.0)), 1),
                    "onset_mad": round(mads[j], 2),
                })
                break

    cap_lags = [e["capture_onset_ms"] for e in onset_events]
    arr_lags = [e["arrival_onset_ms"] for e in onset_events]
    p_large_asms = [
        float(fr.get("asm_ms", 0.0))
        for fr in frames[:n]
        if not fr.get("is_key") and int(fr.get("pkt_total", 0)) >= 16
    ]
    iframe_asms = [
        float(fr.get("asm_ms", 0.0))
        for fr in frames[:n]
        if fr.get("is_key") and int(fr.get("pkt_total", 0)) > 0
    ]

    return {
        "onset_mad_threshold": round(mad_thresh, 3),
        "onset_capture_lag_p50_ms": _percentile(cap_lags, 0.50) if cap_lags else None,
        "onset_arrival_lag_p50_ms": _percentile(arr_lags, 0.50) if arr_lags else None,
        "onset_events": onset_events,
        "pframe_large_count": len(p_large_asms),
        "pframe_large_asm_p50_ms": _percentile(p_large_asms, 0.50) if p_large_asms else None,
        "pframe_large_asm_max_ms": round(max(p_large_asms), 1) if p_large_asms else None,
        "iframe_asm_p50_ms": _percentile(iframe_asms, 0.50) if iframe_asms else None,
        "iframe_asm_max_ms": round(max(iframe_asms), 1) if iframe_asms else None,
    }


def measure_lag(
    ep_dir: Path,
    ffmpeg_bin: str | None = None,
    min_lag_ms: int = -100,
    max_lag_ms: int = 600,
    step_ms: int = 10,
    watchdog_ms: float = 350.0,
) -> dict[str, Any]:
    """Diagnostic-only estimation of physical command-to-pixel actuation lag.

    Extracts low-res grayscale frames from video.mp4, computes frame-to-frame luma MAD,
    and cross-correlates with wire motor command magnitude across candidate lag offsets.
    Does not modify any recorded files.
    """
    ep_dir = Path(ep_dir)
    if ffmpeg_bin is None:
        ffmpeg_bin, _ = find_ffmpeg_pair()
    if not ffmpeg_bin:
        return {"ok": False, "error": "ffmpeg binary not found"}

    frames, f_errs = _read_jsonl(ep_dir / "frames.jsonl")
    controls, c_errs = _read_jsonl(ep_dir / "controls.jsonl")
    if f_errs or c_errs or len(frames) < 5:
        return {"ok": False, "error": f"insufficient episode data: {f_errs + c_errs}"}

    segments = _build_motor_segments(controls, watchdog_ms=watchdog_ms, control_time="tx")
    active_segs = [s for s in segments if abs(s["ly"]) > 1e-4 or abs(s["rx"]) > 1e-4]
    if not active_segs:
        return {
            "ok": True,
            "measurable": False,
            "reason": "no non-zero motor commands in controls.jsonl",
            "frames": len(frames),
            "control_segments": len(segments),
        }

    w, h = 80, 45
    frame_bytes = w * h
    proc = subprocess.run(
        [
            ffmpeg_bin,
            "-v", "error",
            "-i", str(ep_dir / "video.mp4"),
            "-vsync", "0",
            "-vf", f"scale={w}:{h},format=gray",
            "-f", "rawvideo",
            "pipe:1",
        ],
        capture_output=True,
        timeout=60,
        check=False,
    )
    if proc.returncode != 0:
        return {"ok": False, "error": f"ffmpeg decode failed: {proc.stderr.decode('utf-8', 'replace').strip()}"}

    raw = proc.stdout
    decoded = len(raw) // frame_bytes
    n = min(decoded, len(frames))
    if n < 5:
        return {"ok": False, "error": f"decoded only {decoded} frames"}

    mads = [0.0] * n
    for i in range(1, n):
        a = raw[(i - 1) * frame_bytes : i * frame_bytes]
        b = raw[i * frame_bytes : (i + 1) * frame_bytes]
        mads[i] = sum(abs(x - y) for x, y in zip(a, b)) / frame_bytes

    anchors = compute_sliding_anchors(frames[:n])
    frame_host_ns = [
        anchors[i] + round(int(frames[i]["pts_90k"]) * 1_000_000_000 / 90_000)
        for i in range(n)
    ]
    seg_starts = [s["t_start"] for s in segments]

    best_lag = 0
    best_corr = -2.0
    curve: list[dict[str, Any]] = []
    for lag in range(min_lag_ms, max_lag_ms + 1, max(1, step_ms)):
        lag_ns = int(round(lag * NS_PER_MS))
        u_vals = []
        for i in range(1, n):
            z = _sample_zoh(segments, seg_starts, frame_host_ns[i] - lag_ns)
            u_vals.append(abs(z["ly"]) + abs(z["rx"]))
        corr = _pearson(u_vals, mads[1:n])
        curve.append({"lag_ms": lag, "corr": round(corr, 4)})
        if corr > best_corr:
            best_corr = corr
            best_lag = lag

    onset_stats = _compute_onset_and_transport_stats(
        frames=frames[:n],
        segments=segments,
        frame_host_ns=frame_host_ns,
        mads=mads,
        max_lag_ms=max_lag_ms,
    )

    return {
        "ok": True,
        "measurable": True,
        "episode_dir": str(ep_dir),
        "frames_analyzed": n,
        "active_motor_commands": len(active_segs),
        "mad_p50": _percentile(mads[1:n], 0.50),
        "mad_max": round(max(mads[1:n]), 3),
        "best_lag_ms": best_lag,
        "peak_correlation": round(best_corr, 4),
        **onset_stats,
        "note": "diagnostic estimate only; keep --lag-ms 0 during world-model training unless explicitly comparing shifted baselines",
        "curve_sample": curve[:: max(1, len(curve) // 15)],
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        prog="ebo_dataset.py",
        description="Inspect, align, and diagnose EBO world-model recording episodes.",
    )
    sub = parser.add_subparsers(dest="cmd", required=True)

    p_ins = sub.add_parser("inspect", help="Verify one episode dir or all episodes under a root dir.")
    p_ins.add_argument("path", type=Path, help="Episode directory or recordings root directory.")
    p_ins.add_argument("--ffprobe", default=None, help="Optional explicit ffprobe path.")

    p_aln = sub.add_parser("align", help="Build per-frame aligned dataset table from an episode.")
    p_aln.add_argument("episode_dir", type=Path, help="Episode directory containing manifest.json.")
    p_aln.add_argument("--out", type=Path, required=True, help="Output path (.jsonl or .npz).")
    p_aln.add_argument(
        "--lag-ms",
        type=float,
        default=0.0,
        help="Optional causal lag shift in ms (default 0.0: let the world model learn physical lag).",
    )
    p_aln.add_argument(
        "--window-ms",
        type=float,
        default=30_000.0,
        help="Sliding lower-envelope window in ms for de-jittering robot hardware timestamps.",
    )
    p_aln.add_argument(
        "--watchdog-ms",
        type=float,
        default=350.0,
        help="Motor command hold timeout in ms before zeroing ZOH action.",
    )
    p_aln.add_argument(
        "--control-time",
        choices=("tx", "mid", "ack"),
        default="tx",
        help="Which wire control timestamp to align against (default: tx).",
    )

    p_lag = sub.add_parser("measure-lag", help="Diagnostic command-to-motion lag estimation (read-only).")
    p_lag.add_argument("episode_dir", type=Path, help="Episode directory.")
    p_lag.add_argument("--ffmpeg", default=None, help="Optional explicit ffmpeg path.")
    p_lag.add_argument("--max-lag-ms", type=int, default=600, help="Maximum lag to scan in ms.")
    p_lag.add_argument("--step-ms", type=int, default=10, help="Lag scan step in ms.")

    args = parser.parse_args(argv)

    if args.cmd == "inspect":
        eps = discover_episodes(args.path)
        if not eps:
            print(json.dumps({"ok": False, "error": f"no episodes found under {args.path}"}, ensure_ascii=False, indent=2))
            return 1
        reports = [inspect_episode(ep, ffprobe_bin=args.ffprobe) for ep in eps]
        if len(reports) == 1:
            print(json.dumps(reports[0], ensure_ascii=False, indent=2))
            return 0 if reports[0]["ok"] else 1
        all_ok = all(r["ok"] for r in reports)
        summary = {
            "ok": all_ok,
            "episodes_total": len(reports),
            "episodes_valid": sum(1 for r in reports if r["ok"]),
            "episodes_discarded": sum(1 for r in reports if r.get("discarded")),
            "episodes": reports,
        }
        print(json.dumps(summary, ensure_ascii=False, indent=2))
        return 0 if all_ok else 1

    if args.cmd == "align":
        meta, rows = align_episode(
            args.episode_dir,
            lag_ms=args.lag_ms,
            window_ms=args.window_ms,
            watchdog_ms=args.watchdog_ms,
            control_time=args.control_time,
        )
        export_aligned(args.out, meta, rows)
        out = {"ok": True, "out": str(args.out), **meta}
        print(json.dumps(out, ensure_ascii=False, indent=2))
        return 0

    if args.cmd == "measure-lag":
        rep = measure_lag(
            args.episode_dir,
            ffmpeg_bin=args.ffmpeg,
            max_lag_ms=args.max_lag_ms,
            step_ms=args.step_ms,
        )
        print(json.dumps(rep, ensure_ascii=False, indent=2))
        return 0 if rep.get("ok") else 1

    return 2


if __name__ == "__main__":
    raise SystemExit(main())
