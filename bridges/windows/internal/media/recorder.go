package media

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ebo-win-bridge/internal/tutk"
)

const (
	EpisodeSchemaVersion = "ebo.worldmodel.v1"
	DefaultMaxRecordSec  = 300
	HardMaxRecordSec     = 3600
	MinRecordSec         = 5
)

type RecordOptions struct {
	EpisodeDir       string
	Tag              string
	Notes            string
	WithAudio        bool
	MaxDurationSec   int
	Quality          tutk.QualityInfo
	InitialTelemetry tutk.TelemetrySnapshot
	// Optional for interactive recordings. An explicit time limit always wins.
	MotionActive func() bool
}

type VerifyReport struct {
	Checked          bool    `json:"checked"`
	Verified         bool    `json:"verified"`
	ExpectedFrames   int64   `json:"expected_frames"`
	ActualFrames     int64   `json:"actual_frames"`
	MaxPTSErrorMs    float64 `json:"max_pts_error_ms"`
	SizeMismatches   int     `json:"size_mismatches"`
	AudioSamples     int64   `json:"audio_samples,omitempty"`
	AudioDurationSec float64 `json:"audio_duration_sec,omitempty"`
	Error            string  `json:"error,omitempty"`
}

type RecordStatus struct {
	Active                bool          `json:"active"`
	SchemaVersion         string        `json:"schema_version,omitempty"`
	EpisodeID             string        `json:"episode_id,omitempty"`
	EpisodeDir            string        `json:"episode_dir,omitempty"`
	VideoPath             string        `json:"video_path,omitempty"`
	AudioPath             string        `json:"audio_path,omitempty"`
	ManifestPath          string        `json:"manifest_path,omitempty"`
	FramesPath            string        `json:"frames_path,omitempty"`
	ControlsPath          string        `json:"controls_path,omitempty"`
	TelemetryPath         string        `json:"telemetry_path,omitempty"`
	WithAudio             bool          `json:"with_audio"`
	Tag                   string        `json:"tag,omitempty"`
	Notes                 string        `json:"notes,omitempty"`
	Discarded             bool          `json:"discarded"`
	DiscardReason         string        `json:"discard_reason,omitempty"`
	StartedAt             string        `json:"started_at,omitempty"`
	StoppedAt             string        `json:"stopped_at,omitempty"`
	ElapsedSec            float64       `json:"elapsed_sec"`
	MaxDurationSec        int           `json:"max_duration_sec,omitempty"`
	VideoFrames           int64         `json:"video_frames"`
	KeyFrames             int64         `json:"key_frames"`
	RobotDroppedFrames    int64         `json:"robot_dropped_frames"`
	TutkDroppedFrames     int64         `json:"tutk_dropped_frames"`
	RecorderDroppedFrames int64         `json:"recorder_dropped_frames"`
	ControlRecords        int64         `json:"control_records"`
	ControlDropped        int64         `json:"control_dropped"`
	TelemetryRecords      int64         `json:"telemetry_records"`
	TelemetryDropped      int64         `json:"telemetry_dropped"`
	MarkerCount           int64         `json:"marker_count"`
	AudioSamples          int64         `json:"audio_samples"`
	AudioSilenceSamples   int64         `json:"audio_silence_samples"`
	AudioBytes            int64         `json:"audio_bytes"`
	VideoBytes            int64         `json:"video_bytes"`
	Codec                 string        `json:"codec,omitempty"`
	QualityPreset         string        `json:"quality_preset,omitempty"`
	Width                 int           `json:"width,omitempty"`
	Height                int           `json:"height,omitempty"`
	PTSClockSource        string        `json:"pts_clock_source,omitempty"`
	MaxWiFiJitterMs       float64       `json:"max_wifi_jitter_ms"`
	StopReason            string        `json:"stop_reason,omitempty"`
	LastError             string        `json:"last_error,omitempty"`
	Verification          *VerifyReport `json:"verification,omitempty"`
}

type sentFrameCheck struct {
	pts90k int64
	bytes  int
}

type frameIndexRecord struct {
	FrameIdx           int64   `json:"frame_idx"`
	PTS90k             int64   `json:"pts_90k"`
	PTSMs              float64 `json:"pts_ms"`
	PTSSource          string  `json:"pts_source"`
	RxFirstMonoNs      int64   `json:"rx_first_mono_ns"`
	RxCompleteMonoNs   int64   `json:"rx_complete_mono_ns"`
	RxRelMs            float64 `json:"rx_rel_ms"`
	WallTs             string  `json:"wall_ts"`
	HasFrameInfo       bool    `json:"has_frame_info"`
	RobotTsMs          uint32  `json:"robot_ts_ms,omitempty"`
	RobotRingIdx       uint32  `json:"robot_ring_idx,omitempty"`
	TutkFrameNo        uint32  `json:"tutk_frame_no"`
	RobotDroppedFrames int     `json:"robot_dropped_frames"`
	TutkDroppedFrames  int     `json:"tutk_dropped_frames"`
	IsKey              bool    `json:"is_key"`
	Bytes              int     `json:"bytes"`
	PktTotal           uint16  `json:"pkt_total"`
	AsmMs              float64 `json:"asm_ms"`
	UDPGaps            int     `json:"udp_gaps"`
	UDPOOO             int     `json:"udp_ooo"`
}

type controlLogRecord struct {
	tutk.ControlRecord
	TxRelMs  *float64 `json:"tx_rel_ms,omitempty"`
	AckRelMs *float64 `json:"ack_rel_ms,omitempty"`
}

type telemetryLogRecord struct {
	Type   string         `json:"type"`
	MonoNs int64          `json:"mono_ns"`
	RelMs  *float64       `json:"rel_ms,omitempty"`
	WallTs string         `json:"wall_ts"`
	Data   map[string]any `json:"data,omitempty"`
}

type activeRec struct {
	opts         RecordOptions
	episodeID    string
	videoPath    string
	audioPath    string
	manifestPath string
	framesPath   string
	controlsPath string
	telemetryPth string

	startedAt     time.Time
	startedMonoNs int64
	codecName     string

	vLn   net.Listener
	cmd   *exec.Cmd
	vConn net.Conn

	framesFile    *os.File
	controlsFile  *os.File
	telemetryFile *os.File

	vCh chan tutk.VideoFrame
	cCh chan tutk.ControlRecord
	tCh chan tutk.TelemetryRecord

	audMu         sync.Mutex
	audBuf        []byte
	audLogCount   int
	lastAudSyncAt time.Time

	accepting   atomic.Bool
	videoT0Mono atomic.Int64 // 0 until primed

	statMu                sync.RWMutex
	videoT0Wall           time.Time
	videoStart            time.Time
	robotT0TsMs           uint32
	hasRobotT0            bool
	minHostMinusPtsNs     int64
	maxHostMinusPtsNs     int64
	hasClockAnchor        bool
	ptsClockSource        string
	videoFrames           int64
	keyFrames             int64
	robotDroppedFrames    int64
	tutkDroppedFrames     int64
	recorderDroppedFrames int64
	controlRecords        int64
	controlDropped        int64
	telemetryRecords      int64
	telemetryDropped      int64
	markerCount           int64
	audioSamples          int64
	audioSilenceSamples   int64
	discarded             bool
	discardReason         string
	lastErr               string
	stopReason            string
	verification          *VerifyReport
	sentFrames            []sentFrameCheck

	stopCh     chan struct{}
	stopOnce   sync.Once
	primedCh   chan struct{}
	primedOnce sync.Once
	doneCh     chan struct{}
	doneOnce   sync.Once

	stderrBuf bytes.Buffer
}

type Recorder struct {
	ffmpegBin  string
	ffprobeBin string

	mu     sync.Mutex
	active *activeRec
	last   *RecordStatus
}

func discoverFFprobe(ffmpegBin string) string {
	if ffmpegBin != "" {
		dir := filepath.Dir(ffmpegBin)
		name := "ffprobe"
		if runtime.GOOS == "windows" {
			name = "ffprobe.exe"
		}
		cand := filepath.Join(dir, name)
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	if p, err := exec.LookPath("ffprobe"); err == nil {
		return p
	}
	return ""
}

func NewRecorder(ffmpegBin string) *Recorder {
	return &Recorder{
		ffmpegBin:  ffmpegBin,
		ffprobeBin: discoverFFprobe(ffmpegBin),
	}
}

func (r *Recorder) IsRecording() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active != nil
}

func (r *Recorder) Status() RecordStatus {
	r.mu.Lock()
	a := r.active
	last := r.last
	r.mu.Unlock()

	if a != nil {
		return a.snapshot(true)
	}
	if last != nil {
		cp := *last
		cp.Active = false
		return cp
	}
	return RecordStatus{Active: false}
}

func roundMs3f(v float64) float64 {
	return math.Round(v*1000.0) / 1000.0
}

func (a *activeRec) relMs(monoNs int64) *float64 {
	t0 := a.videoT0Mono.Load()
	if t0 == 0 {
		return nil
	}
	v := roundMs3f(float64(monoNs-t0) / 1e6)
	return &v
}

func (a *activeRec) snapshot(active bool) RecordStatus {
	a.statMu.RLock()
	vf := a.videoFrames
	kf := a.keyFrames
	rdf := a.robotDroppedFrames
	tdf := a.tutkDroppedFrames
	recdf := a.recorderDroppedFrames
	cr := a.controlRecords
	cd := a.controlDropped
	tr := a.telemetryRecords
	td := a.telemetryDropped
	mc := a.markerCount
	asmp := a.audioSamples
	asil := a.audioSilenceSamples
	disc := a.discarded
	discReason := a.discardReason
	le := a.lastErr
	sr := a.stopReason
	codec := a.codecName
	ptsSrc := a.ptsClockSource
	var jitterMs float64
	if a.hasClockAnchor {
		jitterMs = roundMs3f(float64(a.maxHostMinusPtsNs-a.minHostMinusPtsNs) / 1e6)
	}
	var ver *VerifyReport
	if a.verification != nil {
		cp := *a.verification
		ver = &cp
	}
	a.statMu.RUnlock()

	var vBytes, aBytes int64
	if fi, err := os.Stat(a.videoPath); err == nil {
		vBytes = fi.Size()
	}
	if a.audioPath != "" {
		if fi, err := os.Stat(a.audioPath); err == nil {
			aBytes = fi.Size()
		}
	}
	elapsed := math.Round(time.Since(a.startedAt).Seconds()*100) / 100
	st := RecordStatus{
		Active:                active,
		SchemaVersion:         EpisodeSchemaVersion,
		EpisodeID:             a.episodeID,
		EpisodeDir:            a.opts.EpisodeDir,
		VideoPath:             a.videoPath,
		AudioPath:             a.audioPath,
		ManifestPath:          a.manifestPath,
		FramesPath:            a.framesPath,
		ControlsPath:          a.controlsPath,
		TelemetryPath:         a.telemetryPth,
		WithAudio:             a.opts.WithAudio,
		Tag:                   a.opts.Tag,
		Notes:                 a.opts.Notes,
		Discarded:             disc,
		DiscardReason:         discReason,
		StartedAt:             a.startedAt.Format(time.RFC3339Nano),
		ElapsedSec:            elapsed,
		MaxDurationSec:        a.opts.MaxDurationSec,
		VideoFrames:           vf,
		KeyFrames:             kf,
		RobotDroppedFrames:    rdf,
		TutkDroppedFrames:     tdf,
		RecorderDroppedFrames: recdf,
		ControlRecords:        cr,
		ControlDropped:        cd,
		TelemetryRecords:      tr,
		TelemetryDropped:      td,
		MarkerCount:           mc,
		AudioSamples:          asmp,
		AudioSilenceSamples:   asil,
		AudioBytes:            aBytes,
		VideoBytes:            vBytes,
		Codec:                 codec,
		QualityPreset:         a.opts.Quality.Preset,
		Width:                 a.opts.Quality.Width,
		Height:                a.opts.Quality.Height,
		PTSClockSource:        ptsSrc,
		MaxWiFiJitterMs:       jitterMs,
		StopReason:            sr,
		LastError:             le,
		Verification:          ver,
	}
	if !active {
		st.StoppedAt = time.Now().Format(time.RFC3339Nano)
	}
	return st
}

func (a *activeRec) writeManifest(state string, st RecordStatus) error {
	a.statMu.RLock()
	t0Wall := a.videoT0Wall
	hasRobotT0 := a.hasRobotT0
	robotT0 := a.robotT0TsMs
	hasAnchor := a.hasClockAnchor
	minAnchor := a.minHostMinusPtsNs
	maxAnchor := a.maxHostMinusPtsNs
	a.statMu.RUnlock()

	t0Mono := a.videoT0Mono.Load()
	clocks := map[string]any{
		"clock_origin_utc":     tutk.ClockOriginUTC(),
		"record_start_mono_ns": a.startedMonoNs,
		"record_start_wall":    a.startedAt.Format(time.RFC3339Nano),
		"pts_clock_source":     st.PTSClockSource,
		"video_time_base":      "1/90000",
	}
	if t0Mono != 0 {
		clocks["video_t0_mono_ns"] = t0Mono
		clocks["video_t0_wall"] = t0Wall.Format(time.RFC3339Nano)
	}
	if hasRobotT0 {
		clocks["robot_t0_ts_ms"] = robotT0
	}
	if hasAnchor {
		clocks["video_clock_anchor_mono_ns"] = minAnchor
		clocks["video_clock_max_mono_ns"] = maxAnchor
		clocks["max_wifi_jitter_ms"] = roundMs3f(float64(maxAnchor-minAnchor) / 1e6)
	}

	files := map[string]any{
		"video":     "video.mp4",
		"frames":    "frames.jsonl",
		"controls":  "controls.jsonl",
		"telemetry": "telemetry.jsonl",
		"manifest":  "manifest.json",
	}
	if a.opts.WithAudio {
		files["audio"] = "audio.wav"
	}

	doc := map[string]any{
		"schema_version": EpisodeSchemaVersion,
		"state":          state,
		"episode_id":     a.episodeID,
		"tag":            a.opts.Tag,
		"notes":          a.opts.Notes,
		"discarded":      st.Discarded,
		"discard_reason": st.DiscardReason,
		"with_audio":     a.opts.WithAudio,
		"audio_format": map[string]any{
			"encoding":        "pcm_s16le",
			"source_encoding": "g711_alaw",
			"sample_rate_hz":  AudioSampleRate,
			"channels":        AudioChannels,
			"bits_per_sample": AudioBitsPerSmp,
		},
		"quality":           a.opts.Quality,
		"codec":             st.Codec,
		"clocks":            clocks,
		"initial_telemetry": a.opts.InitialTelemetry,
		"files":             files,
		"summary": map[string]any{
			"started_at":              st.StartedAt,
			"stopped_at":              st.StoppedAt,
			"elapsed_sec":             st.ElapsedSec,
			"max_duration_sec":        st.MaxDurationSec,
			"video_frames":            st.VideoFrames,
			"key_frames":              st.KeyFrames,
			"robot_dropped_frames":    st.RobotDroppedFrames,
			"tutk_dropped_frames":     st.TutkDroppedFrames,
			"recorder_dropped_frames": st.RecorderDroppedFrames,
			"control_records":         st.ControlRecords,
			"control_dropped":         st.ControlDropped,
			"telemetry_records":       st.TelemetryRecords,
			"telemetry_dropped":       st.TelemetryDropped,
			"marker_count":            st.MarkerCount,
			"audio_samples":           st.AudioSamples,
			"audio_silence_samples":   st.AudioSilenceSamples,
			"audio_bytes":             st.AudioBytes,
			"video_bytes":             st.VideoBytes,
			"stop_reason":             st.StopReason,
			"last_error":              st.LastError,
		},
		"verification": st.Verification,
	}

	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := a.manifestPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, a.manifestPath)
}

func (r *Recorder) Start(opts RecordOptions) (RecordStatus, error) {
	if r.ffmpegBin == "" {
		return RecordStatus{}, errors.New("ffmpeg binary not found; cannot record video")
	}
	epDir := strings.TrimSpace(opts.EpisodeDir)
	if epDir == "" {
		return RecordStatus{}, errors.New("episode directory path is required")
	}
	if !filepath.IsAbs(epDir) {
		return RecordStatus{}, fmt.Errorf("episode directory must be absolute, got %q", epDir)
	}
	if opts.MaxDurationSec <= 0 {
		opts.MaxDurationSec = DefaultMaxRecordSec
	}
	if opts.MaxDurationSec < MinRecordSec {
		opts.MaxDurationSec = MinRecordSec
	}
	if opts.MaxDurationSec > HardMaxRecordSec {
		opts.MaxDurationSec = HardMaxRecordSec
	}
	opts.EpisodeDir = epDir

	r.mu.Lock()
	if r.active != nil {
		st := r.active.snapshot(true)
		r.mu.Unlock()
		return st, errors.New("recording is already active")
	}
	r.mu.Unlock()

	if err := os.MkdirAll(epDir, 0755); err != nil {
		return RecordStatus{}, fmt.Errorf("create episode dir: %w", err)
	}

	videoPath := filepath.Join(epDir, "video.mp4")
	audioPath := ""
	if opts.WithAudio {
		audioPath = filepath.Join(epDir, "audio.wav")
	}
	manifestPath := filepath.Join(epDir, "manifest.json")
	framesPath := filepath.Join(epDir, "frames.jsonl")
	controlsPath := filepath.Join(epDir, "controls.jsonl")
	telemetryPath := filepath.Join(epDir, "telemetry.jsonl")

	vLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return RecordStatus{}, fmt.Errorf("listen recorder video tcp: %w", err)
	}
	vPort := vLn.Addr().(*net.TCPAddr).Port

	framesFile, err := os.Create(framesPath)
	if err != nil {
		_ = vLn.Close()
		return RecordStatus{}, fmt.Errorf("create frames.jsonl: %w", err)
	}
	controlsFile, err := os.Create(controlsPath)
	if err != nil {
		_ = framesFile.Close()
		_ = vLn.Close()
		return RecordStatus{}, fmt.Errorf("create controls.jsonl: %w", err)
	}
	telemetryFile, err := os.Create(telemetryPath)
	if err != nil {
		_ = controlsFile.Close()
		_ = framesFile.Close()
		_ = vLn.Close()
		return RecordStatus{}, fmt.Errorf("create telemetry.jsonl: %w", err)
	}

	// Video-only fragmented MP4: proven 0.00 ms PTS shift, zero warnings, crash-resilient.
	// Audio is captured independently as lossless 8 kHz 16-bit PCM WAV in the same episode directory.
	args := []string{
		"-hide_banner", "-loglevel", "warning", "-y",
		"-analyzeduration", "500000", "-probesize", "500000",
		"-f", "mpegts",
		"-i", fmt.Sprintf("tcp://127.0.0.1:%d", vPort),
		"-map", "0:v:0",
		"-c:v", "copy",
		"-tag:v", "hvc1",
		"-an",
		"-movflags", "+frag_keyframe+empty_moov+default_base_moof",
		"-f", "mp4",
		videoPath,
	}

	cmd := exec.Command(r.ffmpegBin, args...)
	now, nowMono := tutk.MonoNow()
	a := &activeRec{
		opts:          opts,
		episodeID:     filepath.Base(epDir),
		videoPath:     videoPath,
		audioPath:     audioPath,
		manifestPath:  manifestPath,
		framesPath:    framesPath,
		controlsPath:  controlsPath,
		telemetryPth:  telemetryPath,
		startedAt:     now,
		startedMonoNs: nowMono,
		codecName:     "hevc",
		vLn:           vLn,
		cmd:           cmd,
		framesFile:    framesFile,
		controlsFile:  controlsFile,
		telemetryFile: telemetryFile,
		vCh:           make(chan tutk.VideoFrame, 256),
		cCh:           make(chan tutk.ControlRecord, 4096),
		tCh:           make(chan tutk.TelemetryRecord, 2048),
		stopCh:        make(chan struct{}),
		primedCh:      make(chan struct{}),
		doneCh:        make(chan struct{}),
	}
	a.accepting.Store(true)
	cmd.Stderr = &a.stderrBuf
	if err := cmd.Start(); err != nil {
		_ = telemetryFile.Close()
		_ = controlsFile.Close()
		_ = framesFile.Close()
		_ = vLn.Close()
		return RecordStatus{}, fmt.Errorf("start recorder ffmpeg: %w", err)
	}

	r.mu.Lock()
	if r.active != nil {
		r.mu.Unlock()
		_ = cmd.Process.Kill()
		_ = telemetryFile.Close()
		_ = controlsFile.Close()
		_ = framesFile.Close()
		_ = vLn.Close()
		return RecordStatus{}, errors.New("recording is already active")
	}
	r.active = a
	r.mu.Unlock()

	initSt := a.snapshot(true)
	_ = a.writeManifest("recording", initSt)

	go r.runSession(a)

	log.Printf("[recorder] started episode %s -> %s (audio=%v max=%ds)", a.episodeID, epDir, opts.WithAudio, opts.MaxDurationSec)
	return initSt, nil
}

func (a *activeRec) watchDuration(limit, hardLimit, interval time.Duration) {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	for {
		select {
		case <-a.stopCh:
			return
		case <-timer.C:
			remaining := hardLimit - time.Since(a.startedAt)
			if remaining <= 0 || a.opts.MotionActive == nil || !a.opts.MotionActive() {
				a.requestStop("max_duration")
				return
			}
			timer.Reset(min(interval, remaining))
		}
	}
}

func (r *Recorder) runSession(a *activeRec) {
	defer a.doneOnce.Do(func() { close(a.doneCh) })
	go a.watchDuration(time.Duration(a.opts.MaxDurationSec)*time.Second, HardMaxRecordSec*time.Second, time.Second)

	var wg sync.WaitGroup

	// 1. Controls JSONL writer (dedicated, non-blocking drain)
	wg.Add(1)
	go func() {
		defer wg.Done()
		bw := bufio.NewWriterSize(a.controlsFile, 32*1024)
		flushTick := time.NewTicker(500 * time.Millisecond)
		defer flushTick.Stop()
		writeOne := func(rec tutk.ControlRecord) {
			row := controlLogRecord{
				ControlRecord: rec,
				TxRelMs:       a.relMs(rec.TxMonoNs),
			}
			if rec.AckMonoNs != 0 {
				row.AckRelMs = a.relMs(rec.AckMonoNs)
			}
			if b, err := json.Marshal(row); err == nil {
				_, _ = bw.Write(b)
				_ = bw.WriteByte('\n')
				a.statMu.Lock()
				a.controlRecords++
				a.statMu.Unlock()
			}
		}
		for {
			select {
			case <-a.stopCh:
				for {
					select {
					case rec := <-a.cCh:
						writeOne(rec)
					default:
						_ = bw.Flush()
						_ = a.controlsFile.Close()
						return
					}
				}
			case rec := <-a.cCh:
				writeOne(rec)
			case <-flushTick.C:
				_ = bw.Flush()
			}
		}
	}()

	// 2. Telemetry & markers JSONL writer
	wg.Add(1)
	go func() {
		defer wg.Done()
		bw := bufio.NewWriterSize(a.telemetryFile, 32*1024)
		flushTick := time.NewTicker(500 * time.Millisecond)
		defer flushTick.Stop()
		writeOne := func(rec tutk.TelemetryRecord) {
			row := telemetryLogRecord{
				Type:   rec.Type,
				MonoNs: rec.MonoNs,
				RelMs:  a.relMs(rec.MonoNs),
				WallTs: rec.WallTs,
				Data:   rec.Data,
			}
			if b, err := json.Marshal(row); err == nil {
				_, _ = bw.Write(b)
				_ = bw.WriteByte('\n')
				a.statMu.Lock()
				a.telemetryRecords++
				a.statMu.Unlock()
			}
		}
		for {
			select {
			case <-a.stopCh:
				for {
					select {
					case rec := <-a.tCh:
						writeOne(rec)
					default:
						_ = bw.Flush()
						_ = a.telemetryFile.Close()
						return
					}
				}
			case rec := <-a.tCh:
				writeOne(rec)
			case <-flushTick.C:
				_ = bw.Flush()
			}
		}
	}()

	// 3. Video MPEG-TS feeder + per-frame frames.jsonl writer
	wg.Add(1)
	go func() {
		defer wg.Done()
		bw := bufio.NewWriterSize(a.framesFile, 64*1024)
		defer func() {
			_ = bw.Flush()
			_ = a.framesFile.Close()
		}()

		conn, err := a.vLn.Accept()
		if err != nil {
			select {
			case <-a.stopCh:
			default:
				a.setError("video tcp accept failed: " + err.Error())
				a.requestStop("error")
			}
			return
		}
		a.vConn = conn
		defer func() {
			if tc, ok := conn.(*net.TCPConn); ok {
				_ = tc.CloseWrite()
				var drain [1]byte
				_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
				_, _ = conn.Read(drain[:])
			}
			_ = conn.Close()
		}()

		var mux *tsVideoMuxer
		primed := false
		var t0MonoNs int64
		var prevRxMonoNs int64
		var prevHasFI bool
		var prevRobotTsMs uint32
		var prevRobotRingIdx uint32
		var prevTutkFrameNo uint32
		var robotAccumMs int64
		var usedRobotClock, usedHostClock bool

		processFrame := func(vf tutk.VideoFrame) bool {
			if !primed {
				if !vf.IsKey {
					return true
				}
				primed = true
				t0MonoNs = vf.RxCompleteMonoNs
				if t0MonoNs == 0 {
					now, m := tutk.MonoNow()
					vf.RxCompleteAt = now
					vf.RxCompleteMonoNs = m
					t0MonoNs = m
				}
				if vf.RxFirstMonoNs == 0 {
					vf.RxFirstMonoNs = vf.RxCompleteMonoNs
					vf.RxFirstAt = vf.RxCompleteAt
				}
				mux = &tsVideoMuxer{w: conn, isH264: vf.Codec == tutk.CodecH264}

				a.audMu.Lock()
				a.audBuf = a.audBuf[:0]
				a.audMu.Unlock()

				a.videoT0Mono.Store(t0MonoNs)
				a.statMu.Lock()
				if vf.Codec == tutk.CodecH264 {
					a.codecName = "h264"
				}
				a.videoStart = vf.RxCompleteAt
				a.videoT0Wall = vf.RxCompleteAt
				if vf.HasFrameInfo {
					a.hasRobotT0 = true
					a.robotT0TsMs = vf.FrameInfo.RobotTsMs
				}
				a.statMu.Unlock()
				a.primedOnce.Do(func() { close(a.primedCh) })
			}

			var pts90k int64
			ptsSource := "host"
			robotDropped := 0
			tutkDropped := 0

			frameIdx := int64(len(a.sentFrames))
			if frameIdx == 0 {
				pts90k = 0
				if vf.HasFrameInfo {
					ptsSource = "robot_hw"
					usedRobotClock = true
				} else {
					usedHostClock = true
				}
			} else {
				if vf.HasFrameInfo && prevHasFI {
					dMs := uint32(vf.FrameInfo.RobotTsMs - prevRobotTsMs)
					if dMs >= 1 && dMs <= 30000 {
						robotAccumMs += int64(dMs)
						pts90k = robotAccumMs * 90
						ptsSource = "robot_hw"
						usedRobotClock = true
					} else {
						hostDelta90k := max(int64(90), (vf.RxCompleteMonoNs-prevRxMonoNs)*90/1_000_000)
						pts90k = mux.lastPTS + hostDelta90k
						ptsSource = "host_fallback"
						usedHostClock = true
					}
					ringDelta := (vf.FrameInfo.RobotRingIdx - prevRobotRingIdx) & 0x1FF
					if ringDelta > 1 && ringDelta < 128 {
						robotDropped = int(ringDelta) - 1
					}
				} else {
					pts90k = (vf.RxCompleteMonoNs - t0MonoNs) * 90 / 1_000_000
					ptsSource = "host"
					usedHostClock = true
				}
				if vf.TutkFrameNo > prevTutkFrameNo && prevTutkFrameNo > 0 {
					if gap := int(vf.TutkFrameNo-prevTutkFrameNo) - 1; gap > 0 && gap < 10000 {
						tutkDropped = gap
					}
				}
			}

			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			actualPTS, err := mux.WriteFrame(vf.Data, pts90k, vf.IsKey)
			if err != nil {
				a.setError("video mux write failed: " + err.Error())
				a.requestStop("error")
				return false
			}

			prevRxMonoNs = vf.RxCompleteMonoNs
			prevHasFI = vf.HasFrameInfo
			if vf.HasFrameInfo {
				prevRobotTsMs = vf.FrameInfo.RobotTsMs
				prevRobotRingIdx = vf.FrameInfo.RobotRingIdx
			}
			prevTutkFrameNo = vf.TutkFrameNo

			ptsNs := actualPTS * 1_000_000 / 90
			anchorNs := vf.RxCompleteMonoNs - ptsNs
			asmMs := roundMs3f(float64(vf.RxCompleteMonoNs-vf.RxFirstMonoNs) / 1e6)
			if asmMs < 0 {
				asmMs = 0
			}

			rec := frameIndexRecord{
				FrameIdx:           frameIdx,
				PTS90k:             actualPTS,
				PTSMs:              roundMs3f(float64(actualPTS) / 90.0),
				PTSSource:          ptsSource,
				RxFirstMonoNs:      vf.RxFirstMonoNs,
				RxCompleteMonoNs:   vf.RxCompleteMonoNs,
				RxRelMs:            roundMs3f(float64(vf.RxCompleteMonoNs-t0MonoNs) / 1e6),
				WallTs:             vf.RxCompleteAt.Format(time.RFC3339Nano),
				HasFrameInfo:       vf.HasFrameInfo,
				TutkFrameNo:        vf.TutkFrameNo,
				RobotDroppedFrames: robotDropped,
				TutkDroppedFrames:  tutkDropped,
				IsKey:              vf.IsKey,
				Bytes:              len(vf.Data),
				PktTotal:           vf.PktTotal,
				AsmMs:              asmMs,
				UDPGaps:            vf.UDPGaps,
				UDPOOO:             vf.UDPOOO,
			}
			if vf.HasFrameInfo {
				rec.RobotTsMs = vf.FrameInfo.RobotTsMs
				rec.RobotRingIdx = vf.FrameInfo.RobotRingIdx
			}
			if b, mErr := json.Marshal(rec); mErr == nil {
				_, _ = bw.Write(b)
				_ = bw.WriteByte('\n')
				if vf.IsKey {
					_ = bw.Flush()
				}
			}

			a.sentFrames = append(a.sentFrames, sentFrameCheck{pts90k: actualPTS, bytes: len(vf.Data)})
			a.statMu.Lock()
			a.videoFrames++
			if vf.IsKey {
				a.keyFrames++
			}
			a.robotDroppedFrames += int64(robotDropped)
			a.tutkDroppedFrames += int64(tutkDropped)
			if !a.hasClockAnchor {
				a.hasClockAnchor = true
				a.minHostMinusPtsNs = anchorNs
				a.maxHostMinusPtsNs = anchorNs
			} else {
				if anchorNs < a.minHostMinusPtsNs {
					a.minHostMinusPtsNs = anchorNs
				}
				if anchorNs > a.maxHostMinusPtsNs {
					a.maxHostMinusPtsNs = anchorNs
				}
			}
			switch {
			case usedRobotClock && usedHostClock:
				a.ptsClockSource = "mixed"
			case usedRobotClock:
				a.ptsClockSource = "robot_hw"
			default:
				a.ptsClockSource = "host"
			}
			a.statMu.Unlock()
			return true
		}

		for {
			select {
			case <-a.stopCh:
				// Drain any frames already queued before stop was requested so zero frames drop on stop.
				for primed {
					select {
					case vf := <-a.vCh:
						if !processFrame(vf) {
							return
						}
					default:
						return
					}
				}
				return
			case vf := <-a.vCh:
				if !processFrame(vf) {
					return
				}
			}
		}
	}()

	// 4. Independent lossless WAV audio writer (8 kHz mono 16-bit PCM decoded from G.711 A-law)
	if a.opts.WithAudio {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case <-a.primedCh:
			case <-a.stopCh:
				return
			}
			wav, err := newWAVWriter(a.audioPath)
			if err != nil {
				a.setError("create audio.wav failed: " + err.Error())
				return
			}
			defer func() {
				_ = wav.Close()
				a.statMu.Lock()
				a.audioSamples = wav.samplesWritten
				a.audioSilenceSamples = wav.silenceSamples
				a.statMu.Unlock()
			}()

			const period = 20 * time.Millisecond
			const chunkLen = 160 // 20 ms @ 8000 Hz
			tk := time.NewTicker(period)
			defer tk.Stop()
			syncTick := time.NewTicker(2 * time.Second)
			defer syncTick.Stop()

			flushDue := func() error {
				a.statMu.RLock()
				vStart := a.videoStart
				a.statMu.RUnlock()
				due := int(time.Since(vStart)/period)*chunkLen - int(wav.samplesWritten)
				if due <= 0 {
					return nil
				}
				if due > 16000 {
					due = 16000
				}
				a.audMu.Lock()
				take := min(due, len(a.audBuf))
				var live []byte
				if take > 0 {
					live = bytes.Clone(a.audBuf[:take])
					a.audBuf = a.audBuf[take:]
				}
				a.audMu.Unlock()

				if len(live) > 0 {
					if err := wav.WriteALaw(live); err != nil {
						return err
					}
				}
				if sil := due - len(live); sil > 0 {
					if err := wav.WriteSilence(sil); err != nil {
						return err
					}
				}
				a.statMu.Lock()
				a.audioSamples = wav.samplesWritten
				a.audioSilenceSamples = wav.silenceSamples
				a.statMu.Unlock()
				return nil
			}

			for {
				select {
				case <-a.stopCh:
					_ = flushDue()
					return
				case <-tk.C:
					if err := flushDue(); err != nil {
						a.setError("audio wav write failed: " + err.Error())
						return
					}
				case <-syncTick.C:
					_ = wav.SyncHeader()
				}
			}
		}()
	}

	// Wait until stop requested
	<-a.stopCh
	_ = a.vLn.Close()
	// Wait for video/audio/control/telemetry goroutines to drain and flush cleanly
	wg.Wait()

	// Wait for FFmpeg to finalize video.mp4
	waitCh := make(chan error, 1)
	go func() { waitCh <- a.cmd.Wait() }()
	select {
	case err := <-waitCh:
		if err != nil {
			msg := strings.TrimSpace(a.stderrBuf.String())
			if msg != "" {
				a.setError(fmt.Sprintf("ffmpeg exit: %v (%s)", err, msg))
			} else {
				a.setError(fmt.Sprintf("ffmpeg exit: %v", err))
			}
		}
	case <-time.After(8 * time.Second):
		_ = a.cmd.Process.Kill()
		<-waitCh
		a.setError("ffmpeg finalize timeout (killed)")
	}

	// Post-stop automatic container integrity verification
	ver := verifyEpisodeMP4(r.ffprobeBin, a.videoPath, a.sentFrames)
	if a.opts.WithAudio {
		a.statMu.RLock()
		ver.AudioSamples = a.audioSamples
		a.statMu.RUnlock()
		ver.AudioDurationSec = math.Round(float64(ver.AudioSamples)/float64(AudioSampleRate)*1000) / 1000
	}
	a.statMu.Lock()
	a.verification = ver
	a.statMu.Unlock()

	finalSt := a.snapshot(false)
	_ = a.writeManifest("completed", finalSt)

	r.mu.Lock()
	if r.active == a {
		r.active = nil
	}
	r.last = &finalSt
	r.mu.Unlock()

	log.Printf("[recorder] stopped episode %s (%s) -> %.2fs, frames=%d (verified=%v), controls=%d, audio=%d smp",
		finalSt.EpisodeID, finalSt.StopReason, finalSt.ElapsedSec, finalSt.VideoFrames,
		ver.Verified, finalSt.ControlRecords, finalSt.AudioSamples)
}

func verifyEpisodeMP4(ffprobeBin, videoPath string, sent []sentFrameCheck) *VerifyReport {
	rep := &VerifyReport{
		ExpectedFrames: int64(len(sent)),
	}
	if len(sent) == 0 {
		rep.Checked = true
		rep.Verified = false
		rep.Error = "no video frames recorded"
		return rep
	}
	if ffprobeBin == "" {
		rep.Checked = false
		rep.Verified = false
		rep.Error = "ffprobe binary not found"
		return rep
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, ffprobeBin,
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "packet=pts,size",
		"-of", "csv=p=0",
		videoPath,
	).Output()
	if err != nil {
		rep.Checked = true
		rep.Verified = false
		rep.Error = fmt.Sprintf("ffprobe failed: %v", err)
		return rep
	}
	rows, err := csv.NewReader(bytes.NewReader(out)).ReadAll()
	if err != nil {
		rep.Checked = true
		rep.Verified = false
		rep.Error = fmt.Sprintf("parse ffprobe csv: %v", err)
		return rep
	}
	rep.Checked = true
	rep.ActualFrames = int64(len(rows))
	n := min(len(rows), len(sent))
	var maxErrTicks int64
	for i := 0; i < n; i++ {
		if len(rows[i]) < 2 {
			continue
		}
		pts, err1 := strconv.ParseInt(strings.TrimSpace(rows[i][0]), 10, 64)
		sz, err2 := strconv.Atoi(strings.TrimSpace(rows[i][1]))
		if err1 == nil {
			diff := pts - sent[i].pts90k
			if diff < 0 {
				diff = -diff
			}
			if diff > maxErrTicks {
				maxErrTicks = diff
			}
		}
		if err2 == nil && sz != sent[i].bytes {
			rep.SizeMismatches++
		}
	}
	rep.MaxPTSErrorMs = roundMs3f(float64(maxErrTicks) / 90.0)
	rep.Verified = rep.ActualFrames == rep.ExpectedFrames && rep.SizeMismatches == 0 && rep.MaxPTSErrorMs <= 0.05
	if !rep.Verified && rep.Error == "" {
		rep.Error = fmt.Sprintf("mismatch: expected=%d actual=%d size_mismatches=%d max_pts_err=%.3fms",
			rep.ExpectedFrames, rep.ActualFrames, rep.SizeMismatches, rep.MaxPTSErrorMs)
	}
	return rep
}

func (a *activeRec) requestStop(reason string) {
	a.accepting.Store(false)
	a.stopOnce.Do(func() {
		a.statMu.Lock()
		if a.stopReason == "" {
			a.stopReason = reason
		}
		a.statMu.Unlock()
		close(a.stopCh)
	})
}

func (a *activeRec) setError(msg string) {
	a.statMu.Lock()
	if a.lastErr == "" {
		a.lastErr = msg
	}
	a.statMu.Unlock()
}

func (r *Recorder) Stop(ctx context.Context, reason string, discard bool, discardReason string) (RecordStatus, error) {
	if reason == "" {
		reason = "manual"
	}
	r.mu.Lock()
	a := r.active
	last := r.last
	r.mu.Unlock()

	if a == nil {
		if last != nil {
			cp := *last
			cp.Active = false
			return cp, nil
		}
		return RecordStatus{Active: false}, nil
	}
	if discard {
		a.statMu.Lock()
		a.discarded = true
		if discardReason != "" {
			a.discardReason = discardReason
		} else if a.discardReason == "" {
			a.discardReason = "stopped_as_discarded"
		}
		a.statMu.Unlock()
	}
	a.requestStop(reason)
	select {
	case <-a.doneCh:
	case <-ctx.Done():
		return a.snapshot(false), ctx.Err()
	case <-time.After(12 * time.Second):
		return a.snapshot(false), errors.New("timed out waiting for recorder shutdown")
	}
	return r.Status(), nil
}

// AddMarker appends a timestamped annotation to the active episode's telemetry stream.
func (r *Recorder) AddMarker(label, note, source string) (map[string]any, int64, error) {
	r.mu.Lock()
	a := r.active
	r.mu.Unlock()
	if a == nil || !a.accepting.Load() {
		return nil, 0, errors.New("no active recording")
	}
	label = strings.TrimSpace(label)
	if label == "" {
		label = "mark"
	}
	if source == "" {
		source = "api"
	}
	now, mono := tutk.MonoNow()
	a.statMu.Lock()
	a.markerCount++
	cnt := a.markerCount
	curFrames := a.videoFrames
	a.statMu.Unlock()

	data := map[string]any{
		"index":       cnt,
		"label":       label,
		"note":        strings.TrimSpace(note),
		"source":      source,
		"video_frame": curFrames,
	}
	a.pushTelemetry(tutk.TelemetryRecord{
		Type:   "marker",
		MonoNs: mono,
		WallTs: now.Format(time.RFC3339Nano),
		Data:   data,
	})
	out := map[string]any{
		"index":       cnt,
		"label":       label,
		"note":        strings.TrimSpace(note),
		"source":      source,
		"mono_ns":     mono,
		"rel_ms":      a.relMs(mono),
		"wall_ts":     now.Format(time.RFC3339Nano),
		"video_frame": curFrames,
	}
	return out, cnt, nil
}

// SetDiscarded marks the active episode (or most recently completed episode) as discarded in its manifest.
func (r *Recorder) SetDiscarded(discarded bool, reason string) (RecordStatus, error) {
	reason = strings.TrimSpace(reason)
	r.mu.Lock()
	a := r.active
	last := r.last
	r.mu.Unlock()

	if a != nil {
		a.statMu.Lock()
		a.discarded = discarded
		if discarded {
			if reason != "" {
				a.discardReason = reason
			} else if a.discardReason == "" {
				a.discardReason = "marked_discarded"
			}
		} else {
			a.discardReason = ""
		}
		a.statMu.Unlock()
		now, mono := tutk.MonoNow()
		a.pushTelemetry(tutk.TelemetryRecord{
			Type:   "discard",
			MonoNs: mono,
			WallTs: now.Format(time.RFC3339Nano),
			Data:   map[string]any{"discarded": discarded, "reason": reason},
		})
		st := a.snapshot(true)
		_ = a.writeManifest("recording", st)
		return st, nil
	}
	if last == nil || last.ManifestPath == "" {
		return RecordStatus{}, errors.New("no active or recent episode to update")
	}
	raw, err := os.ReadFile(last.ManifestPath)
	if err != nil {
		return RecordStatus{}, fmt.Errorf("read last manifest: %w", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return RecordStatus{}, fmt.Errorf("parse last manifest: %w", err)
	}
	doc["discarded"] = discarded
	if discarded {
		if reason == "" {
			reason = "marked_discarded"
		}
		doc["discard_reason"] = reason
	} else {
		doc["discard_reason"] = ""
	}
	updated, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return RecordStatus{}, err
	}
	if err := os.WriteFile(last.ManifestPath, append(updated, '\n'), 0644); err != nil {
		return RecordStatus{}, err
	}
	r.mu.Lock()
	if r.last != nil && r.last.ManifestPath == last.ManifestPath {
		r.last.Discarded = discarded
		if discarded {
			r.last.DiscardReason = reason
		} else {
			r.last.DiscardReason = ""
		}
	}
	cp := *r.last
	r.mu.Unlock()
	cp.Active = false
	return cp, nil
}

func (r *Recorder) PushVideo(vf tutk.VideoFrame) {
	r.mu.Lock()
	a := r.active
	r.mu.Unlock()
	if a == nil || !a.accepting.Load() {
		return
	}
	cp := vf
	cp.Data = bytes.Clone(vf.Data)
	select {
	case a.vCh <- cp:
	default:
		a.statMu.Lock()
		a.recorderDroppedFrames++
		a.statMu.Unlock()
	}
}

func (r *Recorder) PushAudio(af tutk.AudioFrame) {
	if len(af.Data) == 0 {
		return
	}
	r.mu.Lock()
	a := r.active
	r.mu.Unlock()
	if a == nil || !a.opts.WithAudio || !a.accepting.Load() {
		return
	}
	a.audMu.Lock()
	a.audBuf = append(a.audBuf, af.Data...)
	if len(a.audBuf) > 16000 {
		a.audBuf = a.audBuf[len(a.audBuf)-16000:]
	}
	shouldLog := a.audLogCount < 5 || time.Since(a.lastAudSyncAt) >= time.Second
	if shouldLog {
		a.audLogCount++
		a.lastAudSyncAt = af.RxAt
	}
	a.audMu.Unlock()

	if shouldLog {
		a.statMu.RLock()
		smp := a.audioSamples
		sil := a.audioSilenceSamples
		a.statMu.RUnlock()
		d := map[string]any{
			"codec":           fmt.Sprintf("0x%02x", af.Codec),
			"flags":           fmt.Sprintf("0x%02x", af.Flags),
			"bytes":           len(af.Data),
			"tutk_frame_no":   af.TutkFrameNo,
			"has_frame_info":  af.HasFrameInfo,
			"wav_samples":     smp,
			"silence_samples": sil,
		}
		if af.HasFrameInfo {
			d["robot_ts_ms"] = af.FrameInfo.RobotTsMs
			d["robot_ring_idx"] = af.FrameInfo.RobotRingIdx
		}
		a.pushTelemetry(tutk.TelemetryRecord{
			Type:   "audio_sync",
			MonoNs: af.RxMonoNs,
			WallTs: af.RxAt.Format(time.RFC3339Nano),
			Data:   d,
		})
	}
}

func (r *Recorder) PushControl(rec tutk.ControlRecord) {
	r.mu.Lock()
	a := r.active
	r.mu.Unlock()
	if a == nil || !a.accepting.Load() {
		return
	}
	select {
	case a.cCh <- rec:
	default:
		a.statMu.Lock()
		a.controlDropped++
		a.statMu.Unlock()
	}
}

func (a *activeRec) pushTelemetry(rec tutk.TelemetryRecord) {
	if !a.accepting.Load() {
		return
	}
	select {
	case a.tCh <- rec:
	default:
		a.statMu.Lock()
		a.telemetryDropped++
		a.statMu.Unlock()
	}
}

func (r *Recorder) PushTelemetry(rec tutk.TelemetryRecord) {
	r.mu.Lock()
	a := r.active
	r.mu.Unlock()
	if a == nil {
		return
	}
	a.pushTelemetry(rec)
}
