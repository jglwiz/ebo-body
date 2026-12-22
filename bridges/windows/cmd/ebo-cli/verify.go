package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"ebo-win-bridge/internal/config"
)

type verifyFrameRow struct {
	FrameIdx           int64   `json:"frame_idx"`
	PTS90k             int64   `json:"pts_90k"`
	PTSSource          string  `json:"pts_source"`
	RxCompleteMonoNs   int64   `json:"rx_complete_mono_ns"`
	RobotDroppedFrames int     `json:"robot_dropped_frames"`
	TutkDroppedFrames  int     `json:"tutk_dropped_frames"`
	IsKey              bool    `json:"is_key"`
	Bytes              int     `json:"bytes"`
}

type verifyControlRow struct {
	TxMonoNs int64   `json:"tx_mono_ns"`
	Acked    bool    `json:"acked"`
	RttMs    float64 `json:"rtt_ms"`
	Source   string  `json:"source"`
	LY       float32 `json:"ly"`
	RX       float32 `json:"rx"`
}

type verifyTelemetryRow struct {
	Type string `json:"type"`
}

func findFFprobeBin(repoRoot string) string {
	cfg, _ := config.Load(repoRoot, "")
	if cfg.FFmpegBin != "" {
		name := "ffprobe"
		if runtime.GOOS == "windows" {
			name = "ffprobe.exe"
		}
		cand := filepath.Join(filepath.Dir(cfg.FFmpegBin), name)
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	if p, err := exec.LookPath("ffprobe"); err == nil {
		return p
	}
	return ""
}

func percentileFloat(vals []float64, q float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	idx := int(math.Round(q * float64(len(cp)-1)))
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return math.Round(cp[idx]*1000) / 1000
}

func verifyEpisodeDir(epDir, repoRoot string) map[string]any {
	issues := []string{}
	out := map[string]any{
		"episode_dir": epDir,
	}

	manifestPath := filepath.Join(epDir, "manifest.json")
	videoPath := filepath.Join(epDir, "video.mp4")
	audioPath := filepath.Join(epDir, "audio.wav")
	framesPath := filepath.Join(epDir, "frames.jsonl")
	controlsPath := filepath.Join(epDir, "controls.jsonl")
	telemetryPath := filepath.Join(epDir, "telemetry.jsonl")

	manRaw, err := os.ReadFile(manifestPath)
	if err != nil {
		issues = append(issues, "missing manifest.json: "+err.Error())
		out["ok"] = false
		out["issues"] = issues
		return out
	}
	var man map[string]any
	if err := json.Unmarshal(manRaw, &man); err != nil {
		issues = append(issues, "invalid manifest.json: "+err.Error())
		out["ok"] = false
		out["issues"] = issues
		return out
	}
	out["schema_version"] = man["schema_version"]
	out["episode_id"] = man["episode_id"]
	out["state"] = man["state"]
	out["discarded"] = man["discarded"]
	withAudio, _ := man["with_audio"].(bool)
	out["with_audio"] = withAudio

	// 1. Parse frames.jsonl
	var frames []verifyFrameRow
	var keyFrames, robotDropped, tutkDropped int
	nonMonoPTS := 0
	ptsSources := map[string]int{}
	if f, err := os.Open(framesPath); err != nil {
		issues = append(issues, "missing frames.jsonl: "+err.Error())
	} else {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			ln := strings.TrimSpace(sc.Text())
			if ln == "" {
				continue
			}
			var r verifyFrameRow
			if err := json.Unmarshal([]byte(ln), &r); err != nil {
				issues = append(issues, "invalid frames.jsonl line: "+err.Error())
				break
			}
			if len(frames) > 0 && r.PTS90k <= frames[len(frames)-1].PTS90k {
				nonMonoPTS++
			}
			if r.IsKey {
				keyFrames++
			}
			robotDropped += r.RobotDroppedFrames
			tutkDropped += r.TutkDroppedFrames
			ptsSources[r.PTSSource]++
			frames = append(frames, r)
		}
		_ = f.Close()
	}
	if len(frames) == 0 {
		issues = append(issues, "frames.jsonl has 0 frames")
	}
	if nonMonoPTS > 0 {
		issues = append(issues, fmt.Sprintf("frames.jsonl has %d non-monotonic PTS entries", nonMonoPTS))
	}

	// 2. Verify video.mp4 against frames.jsonl via ffprobe
	videoCheck := map[string]any{
		"indexed_frames":       len(frames),
		"key_frames":           keyFrames,
		"robot_dropped_frames": robotDropped,
		"tutk_dropped_frames":  tutkDropped,
		"pts_sources":          ptsSources,
	}
	if fi, err := os.Stat(videoPath); err != nil {
		issues = append(issues, "missing video.mp4: "+err.Error())
	} else {
		videoCheck["video_bytes"] = fi.Size()
		if fp := findFFprobeBin(repoRoot); fp != "" {
			raw, err := exec.Command(fp,
				"-v", "error",
				"-select_streams", "v:0",
				"-show_entries", "packet=pts,size",
				"-of", "csv=p=0",
				videoPath,
			).Output()
			if err != nil {
				issues = append(issues, "ffprobe failed: "+err.Error())
			} else {
				rows, _ := csv.NewReader(bytes.NewReader(raw)).ReadAll()
				videoCheck["mp4_frames"] = len(rows)
				if len(rows) != len(frames) {
					issues = append(issues, fmt.Sprintf("frame count mismatch: frames.jsonl=%d video.mp4=%d", len(frames), len(rows)))
				}
				n := min(len(rows), len(frames))
				var maxErrTicks int64
				sizeMis := 0
				for i := 0; i < n; i++ {
					if len(rows[i]) < 2 {
						continue
					}
					pts, e1 := strconv.ParseInt(strings.TrimSpace(rows[i][0]), 10, 64)
					sz, e2 := strconv.Atoi(strings.TrimSpace(rows[i][1]))
					if e1 == nil {
						d := pts - frames[i].PTS90k
						if d < 0 {
							d = -d
						}
						if d > maxErrTicks {
							maxErrTicks = d
						}
					}
					if e2 == nil && sz != frames[i].Bytes {
						sizeMis++
					}
				}
				maxErrMs := math.Round(float64(maxErrTicks)/90.0*1000) / 1000
				videoCheck["max_pts_error_ms"] = maxErrMs
				videoCheck["size_mismatches"] = sizeMis
				if maxErrMs > 0.05 {
					issues = append(issues, fmt.Sprintf("video PTS drift exceeds threshold: %.3f ms", maxErrMs))
				}
				if sizeMis > 0 {
					issues = append(issues, fmt.Sprintf("video packet size mismatches: %d", sizeMis))
				}
			}
		} else {
			videoCheck["ffprobe_checked"] = false
		}
	}
	out["video"] = videoCheck

	// 3. Verify audio.wav when audio is enabled
	if withAudio {
		audCheck := map[string]any{}
		if raw, err := os.ReadFile(audioPath); err != nil {
			issues = append(issues, "missing audio.wav: "+err.Error())
		} else if len(raw) < 44 || string(raw[0:4]) != "RIFF" || string(raw[8:12]) != "WAVE" {
			issues = append(issues, "invalid audio.wav RIFF/WAVE header")
		} else {
			sr := binary.LittleEndian.Uint32(raw[24:28])
			ch := binary.LittleEndian.Uint16(raw[22:24])
			bits := binary.LittleEndian.Uint16(raw[34:36])
			dataSz := binary.LittleEndian.Uint32(raw[40:44])
			actualData := len(raw) - 44
			samples := actualData / 2
			audCheck["sample_rate_hz"] = sr
			audCheck["channels"] = ch
			audCheck["bits_per_sample"] = bits
			audCheck["samples"] = samples
			audCheck["duration_sec"] = math.Round(float64(samples)/float64(max(uint32(1), sr))*1000) / 1000
			audCheck["header_data_bytes"] = dataSz
			audCheck["actual_data_bytes"] = actualData
			if int(dataSz) != actualData {
				issues = append(issues, fmt.Sprintf("audio.wav header data_bytes=%d != actual=%d", dataSz, actualData))
			}
		}
		out["audio"] = audCheck
	}

	// 4. Parse controls.jsonl
	ctrlSources := map[string]int{}
	var ctrlTotal, ctrlAcked, ctrlActive int
	var rtts []float64
	if f, err := os.Open(controlsPath); err != nil {
		issues = append(issues, "missing controls.jsonl: "+err.Error())
	} else {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			ln := strings.TrimSpace(sc.Text())
			if ln == "" {
				continue
			}
			var r verifyControlRow
			if err := json.Unmarshal([]byte(ln), &r); err != nil {
				issues = append(issues, "invalid controls.jsonl line: "+err.Error())
				break
			}
			ctrlTotal++
			if r.Acked {
				ctrlAcked++
				rtts = append(rtts, r.RttMs)
			}
			if r.LY != 0 || r.RX != 0 {
				ctrlActive++
			}
			ctrlSources[r.Source]++
		}
		_ = f.Close()
	}
	out["controls"] = map[string]any{
		"total":            ctrlTotal,
		"acked":            ctrlAcked,
		"active_motor":     ctrlActive,
		"sources":          ctrlSources,
		"rtt_p50_ms":       percentileFloat(rtts, 0.5),
		"rtt_p95_ms":       percentileFloat(rtts, 0.95),
	}

	// 5. Parse telemetry.jsonl
	telCounts := map[string]int{}
	telTotal := 0
	if f, err := os.Open(telemetryPath); err != nil {
		issues = append(issues, "missing telemetry.jsonl: "+err.Error())
	} else {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			ln := strings.TrimSpace(sc.Text())
			if ln == "" {
				continue
			}
			var r verifyTelemetryRow
			if err := json.Unmarshal([]byte(ln), &r); err != nil {
				issues = append(issues, "invalid telemetry.jsonl line: "+err.Error())
				break
			}
			telTotal++
			telCounts[r.Type]++
		}
		_ = f.Close()
	}
	out["telemetry"] = map[string]any{
		"total":  telTotal,
		"counts": telCounts,
	}

	out["ok"] = len(issues) == 0
	out["issues"] = issues
	return out
}
