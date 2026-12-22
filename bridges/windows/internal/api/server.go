package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"ebo-win-bridge/internal/config"
	"ebo-win-bridge/internal/mavlink"
	"ebo-win-bridge/internal/media"
	"ebo-win-bridge/internal/tutk"
)

// BackendName reports the current pure-Go backend platform identifier.
func BackendName() string {
	if runtime.GOOS == "windows" {
		return "windows-native"
	}
	if tutk.IsWSL() {
		return "wsl-native"
	}
	return "linux-native"
}

type Server struct {
	cfg        config.Config
	client     *tutk.Client
	media      *media.Hub
	onShutdown func()

	driveMu   sync.Mutex
	lastDrive time.Time

	motionMu     sync.Mutex
	motionCancel context.CancelFunc
	motionCtx    context.Context
	sessionMu    sync.Mutex // serialize recording startup with release/sleep

	idleMu       sync.Mutex
	lastActivity time.Time
	manual       bool // session-wide opt-in, independent of browser timer throttling
}

func NewServer(cfg config.Config, client *tutk.Client, hub *media.Hub, onShutdown func()) *Server {
	return &Server{
		cfg:          cfg,
		client:       client,
		media:        hub,
		onShutdown:   onShutdown,
		lastActivity: time.Now(),
	}
}

func (s *Server) touchActivity() {
	s.idleMu.Lock()
	s.lastActivity = time.Now()
	s.idleMu.Unlock()
}

// Caller holds sessionMu. Leaving manual mode starts a fresh idle interval.
func (s *Server) setManual(enabled bool) {
	s.idleMu.Lock()
	s.manual = enabled
	s.lastActivity = time.Now()
	s.idleMu.Unlock()
}

func (s *Server) idleState() (manual bool, remaining time.Duration) {
	s.idleMu.Lock()
	defer s.idleMu.Unlock()
	return s.manual, time.Duration(s.cfg.IdleReleaseSec)*time.Second - time.Since(s.lastActivity)
}

func (s *Server) startMotionContext(parent context.Context) (context.Context, func()) {
	s.motionMu.Lock()
	if s.motionCancel != nil {
		s.motionCancel()
	}
	ctx, cancel := context.WithCancel(parent)
	s.motionCancel = cancel
	s.motionCtx = ctx
	s.motionMu.Unlock()

	cleanup := func() {
		cancel()
		s.motionMu.Lock()
		if s.motionCtx == ctx {
			s.motionCtx = nil
			s.motionCancel = nil
		}
		s.motionMu.Unlock()
	}
	return ctx, cleanup
}

func (s *Server) cancelMotion() {
	s.motionMu.Lock()
	if s.motionCancel != nil {
		s.motionCancel()
	}
	s.motionMu.Unlock()
}

func (s *Server) isMotionActive() bool {
	s.motionMu.Lock()
	moving := s.motionCtx != nil
	s.motionMu.Unlock()
	s.driveMu.Lock()
	defer s.driveMu.Unlock()
	return moving || !s.lastDrive.IsZero()
}

// StartWatchdog stops the robot if continuous /drive commands cease for >350ms,
// and optionally releases the single robot session after IdleReleaseSec without active commands
// (automatically suppressed while video recording or a trajectory is active).
func (s *Server) StartWatchdog(ctx context.Context) {
	go func() {
		tk := time.NewTicker(100 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				s.driveMu.Lock()
				ld := s.lastDrive
				expired := !ld.IsZero() && time.Since(ld) > 350*time.Millisecond
				if expired {
					s.lastDrive = time.Time{}
				}
				s.driveMu.Unlock()
				if expired {
					_ = s.client.SendControlRDT(mavlink.MotorFrame(0, 0, 0, 0, mavlink.MotorModeDual), tutk.ControlMeta{
						Source:     "watchdog",
						Action:     "auto_stop",
						Buttons:    mavlink.MotorModeDual,
						SegmentIdx: -1,
					})
				}

				if s.cfg.IdleReleaseSec > 0 {
					if s.media.IsRecording() || s.isMotionActive() {
						s.touchActivity()
						continue
					}
					st := s.client.Status()
					// Never wait on a recording or release request in the motor watchdog.
					if !st.Paused && s.sessionMu.TryLock() {
						manual, remaining := s.idleState()
						if !manual && remaining <= 0 && !s.media.IsRecording() && !s.isMotionActive() {
							log.Printf("[api] idle timeout (%ds) reached without active commands; releasing robot session", s.cfg.IdleReleaseSec)
							s.client.Pause()
							s.media.ResetVideoStreams()
						}
						s.sessionMu.Unlock()
					}
				}
			}
		}
	}()
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /sleep.svg", s.handleSleepSVG)
	mux.HandleFunc("GET /info", s.handleInfo)
	mux.HandleFunc("GET /telemetry", s.handleTelemetry)
	mux.HandleFunc("GET /params", s.handleParams)
	mux.HandleFunc("GET /events", s.handleEvents)
	mux.HandleFunc("GET /quality", s.handleGetQuality)
	mux.HandleFunc("POST /quality", s.handleSetQuality)
	mux.HandleFunc("GET /speed", s.handleGetSpeed)
	mux.HandleFunc("POST /speed", s.handleSetSpeed)
	mux.HandleFunc("GET /snapshot.jpg", s.handleSnapshot)
	mux.HandleFunc("POST /whep", s.handleWHEP)
	mux.HandleFunc("POST /viewing", s.handleViewing)
	mux.HandleFunc("GET /hls/{path...}", s.handleHLS)
	mux.HandleFunc("POST /move", s.handleMove)
	mux.HandleFunc("POST /trajectory", s.handleTrajectory)
	mux.HandleFunc("POST /drive", s.handleDrive)
	mux.HandleFunc("POST /stop", s.handleStop)
	mux.HandleFunc("POST /action/{name}", s.handleAction)
	mux.HandleFunc("POST /record/start", s.handleRecordStart)
	mux.HandleFunc("POST /record/stop", s.handleRecordStop)
	mux.HandleFunc("POST /record/marker", s.handleRecordMarker)
	mux.HandleFunc("POST /record/discard", s.handleRecordDiscard)
	mux.HandleFunc("GET /record/status", s.handleRecordStatus)
	mux.HandleFunc("POST /connection/{state}", s.handleConnection)
	mux.HandleFunc("POST /shutdown", s.handleShutdown)

	return s.basicAuthMiddleware(mux)
}

func (s *Server) basicAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sleep.svg" || s.cfg.WebUser == "" {
			next.ServeHTTP(w, r)
			return
		}
		u, p, ok := r.BasicAuth()
		uOK := subtle.ConstantTimeCompare([]byte(u), []byte(s.cfg.WebUser)) == 1
		pOK := subtle.ConstantTimeCompare([]byte(p), []byte(s.cfg.WebPass)) == 1
		if !ok || !uOK || !pOK {
			w.Header().Set("WWW-Authenticate", `Basic realm="EBO SE Bridge"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) webFilePath(name string) string {
	return filepath.Join(s.cfg.RepoRoot, "web", name)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	s.touchActivity()
	raw, err := os.ReadFile(s.webFilePath("ebo.html"))
	if err != nil {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, "<h1>%s</h1>", s.cfg.Name)
		return
	}
	html := strings.ReplaceAll(string(raw), "EBO-531", s.cfg.Name)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(html))
}

func (s *Server) handleSleepSVG(w http.ResponseWriter, r *http.Request) {
	raw, err := os.ReadFile(s.webFilePath("sleep.svg"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml")
	_, _ = w.Write(raw)
}

func (s *Server) rtspHost(st tutk.Status) string {
	if s.cfg.LocalIP != "" {
		return s.cfg.LocalIP
	}
	if tutk.IsWSL() {
		return "127.0.0.1"
	}
	if st.LocalIP != "" && st.LocalIP != "0.0.0.0" {
		return st.LocalIP
	}
	return tutk.DefaultLANIP()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	st := s.client.Status()
	tel := s.client.Telemetry()
	rec := s.media.RecordingStatus()

	var connMode any
	if st.ConnectionMode != "" {
		connMode = st.ConnectionMode
	}
	var robotIP any
	if st.RobotIP != "" {
		robotIP = st.RobotIP
	}
	var codecName any
	if st.CodecName != "" {
		codecName = st.CodecName
	}
	var audioInfo any
	if st.HasAudio {
		audioInfo = map[string]any{
			"codec": fmt.Sprintf("0x%02x", st.AudioCodec),
			"flags": fmt.Sprintf("0x%02x", st.AudioFlags),
			"count": st.AudioCount,
		}
	}
	var idleRem any
	manual, rem := s.idleState()
	if s.cfg.IdleReleaseSec > 0 && !st.Paused && !manual {
		if rem < 0 {
			rem = 0
		}
		idleRem = float64(int64(rem.Seconds()*10)) / 10.0
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"backend":            BackendName(),
		"name":               s.cfg.Name,
		"connected":          st.Connected,
		"connection_mode":    connMode,
		"robot_ip":           robotIP,
		"paused":             st.Paused,
		"awake":              st.Awake,
		"codec":              codecName,
		"frames_received":    st.FramesReceived,
		"audio":              audioInfo,
		"battery":            st.Battery,
		"charge":             st.Charge,
		"voltage_v":          tel.MeasuredVoltage,
		"current_a":          tel.MeasuredCurrent,
		"ebo_status_bits":    tel.EboStatusBits,
		"quality":            tel.Quality,
		"params":             tel.Params,
		"recording":          rec,
		"uptime_sec":         st.UptimeSec,
		"idle_release_sec":   s.cfg.IdleReleaseSec,
		"manual_connection":  manual,
		"idle_remaining_sec": idleRem,
		"rtsp":               fmt.Sprintf("rtsp://%s:%d/ebo", s.rtspHost(st), s.cfg.RTSPPort),
	})
}

func (s *Server) handleTelemetry(w http.ResponseWriter, r *http.Request) {
	tel := s.client.Telemetry()
	rec := s.media.RecordingStatus()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"backend":   BackendName(),
		"telemetry": tel,
		"recording": rec,
	})
}

func (s *Server) handleParams(w http.ResponseWriter, r *http.Request) {
	refresh := r.URL.Query().Get("refresh") == "1" || strings.EqualFold(r.URL.Query().Get("refresh"), "true")
	var keys []string
	if rawKeys := strings.TrimSpace(r.URL.Query().Get("keys")); rawKeys != "" {
		for _, k := range strings.Split(rawKeys, ",") {
			if tk := strings.TrimSpace(k); tk != "" {
				keys = append(keys, tk)
			}
		}
		refresh = true
	}

	params := s.client.ParamsSnapshot()
	refreshed := false
	if refresh || len(params) == 0 {
		s.touchActivity()
		st := s.client.Status()
		if !st.Connected {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"ok":     false,
				"detail": "Bridge not connected",
				"params": params,
			})
			return
		}
		updated, err := s.client.ReadParams(r.Context(), keys)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":        false,
				"err":       err.Error(),
				"params":    updated,
				"refreshed": false,
			})
			return
		}
		params = updated
		refreshed = true
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"refreshed": refreshed,
		"params":    params,
	})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	// Emit initial snapshot immediately so subscribers start synchronized
	initPayload, _ := json.Marshal(map[string]any{
		"telemetry": s.client.Telemetry(),
		"recording": s.media.RecordingStatus(),
	})
	_, _ = fmt.Fprintf(w, "event: snapshot\ndata: %s\n\n", initPayload)
	flusher.Flush()

	ch, unsub := s.client.SubscribeEvents()
	defer unsub()

	ka := time.NewTicker(15 * time.Second)
	defer ka.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ka.C:
			_, _ = fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		case ev, ok := <-ch:
			if !ok {
				return
			}
			b, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, b)
			flusher.Flush()
		}
	}
}

func (s *Server) handleGetQuality(w http.ResponseWriter, r *http.Request) {
	refresh := r.URL.Query().Get("refresh") == "1" || strings.EqualFold(r.URL.Query().Get("refresh"), "true")
	q := s.client.QualitySnapshot()
	if refresh || !q.Known {
		s.touchActivity()
		if !s.client.Status().Connected {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "detail": "Bridge not connected", "quality": q})
			return
		}
		got, err := s.client.QueryVideoQuality(r.Context())
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "err": err.Error(), "quality": got})
			return
		}
		q = got
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "quality": q})
}

type qualityReq struct {
	Preset string `json:"preset"`
}

func (s *Server) handleSetQuality(w http.ResponseWriter, r *http.Request) {
	s.touchActivity()
	if s.media.IsRecording() {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok":     false,
			"detail": "cannot change video quality while recording is active; stop recording first",
		})
		return
	}
	var req qualityReq
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	if strings.TrimSpace(req.Preset) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":     false,
			"detail": "preset is required (1080p, 480p, or 480p_low)",
		})
		return
	}
	if !s.client.Status().Connected {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "detail": "Bridge not connected"})
		return
	}
	prevQ := s.client.QualitySnapshot()
	prevFmt := s.media.FormatSeq()
	q, err := s.client.SetVideoQuality(r.Context(), req.Preset)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "err": err.Error(), "quality": q})
		return
	}
	// When resolution actually changes (480P <-> 1080P), wait for the real new-SPS
	// keyframe so immediate snapshots and reconnecting preview clients start cleanly
	// on the new resolution instead of trailing old-resolution frames.
	if prevQ.Known && (prevQ.Width != q.Width || prevQ.Height != q.Height) {
		_ = s.media.WaitFormatChange(r.Context(), prevFmt, 4500*time.Millisecond)
	} else {
		_ = s.media.WaitFreshFrame(r.Context(), 2500*time.Millisecond)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "quality": q})
}

func (s *Server) handleGetSpeed(w http.ResponseWriter, r *http.Request) {
	params := s.client.ParamsSnapshot()
	e, ok := params["control-speed"]
	if !ok && s.client.Status().Connected {
		s.touchActivity()
		if updated, err := s.client.ReadParams(r.Context(), []string{"control-speed"}); err == nil {
			e, ok = updated["control-speed"]
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"known": ok,
		"level": e.Value,
	})
}

type speedReq struct {
	Level  int    `json:"level"`
	Preset string `json:"preset"`
}

func (s *Server) handleSetSpeed(w http.ResponseWriter, r *http.Request) {
	s.touchActivity()
	var req speedReq
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	lvl := req.Level
	if lvl <= 0 && req.Preset != "" {
		switch strings.ToLower(strings.TrimSpace(req.Preset)) {
		case "slow", "low":
			lvl = 25
		case "medium", "normal":
			lvl = 50
		case "fast", "high":
			lvl = 80
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "detail": "unknown speed preset (slow, medium, fast)"})
			return
		}
	}
	if lvl < 1 || lvl > 100 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "detail": "speed level must be between 1 and 100"})
		return
	}
	if !s.client.Status().Connected {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "detail": "Bridge not connected"})
		return
	}
	got, err := s.client.SetSpeed(r.Context(), lvl)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "err": err.Error()})
		return
	}
	s.client.PublishEvent("control", map[string]any{"cmd": "speed", "level": got})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "level": got})
}

func (s *Server) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	s.touchActivity()
	st := s.client.Status()
	if !st.Connected {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "Bridge not connected"})
		return
	}
	if fresh := r.URL.Query().Get("fresh"); fresh == "1" || strings.EqualFold(fresh, "true") {
		if err := s.media.WaitFreshFrame(r.Context(), 3500*time.Millisecond); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": err.Error()})
			return
		}
	}
	jpg, err := s.media.SnapshotJPEG(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(jpg)
}

// Only an active viewer renews the lease. Status polling never takes the session back.
func (s *Server) handleViewing(w http.ResponseWriter, r *http.Request) {
	st := s.client.Status()
	if st.Connected && st.Awake && !st.Paused {
		s.touchActivity()
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleWHEP(w http.ResponseWriter, r *http.Request) {
	s.touchActivity()
	s.media.ProxyWHEP(w, r)
}

func (s *Server) handleHLS(w http.ResponseWriter, r *http.Request) {
	s.touchActivity()
	s.media.ProxyHLS(w, r, r.PathValue("path"))
}

type moveReq struct {
	LY          float64 `json:"ly"`
	RX          float64 `json:"rx"`
	Duration    float64 `json:"duration"`
	DetectStall bool    `json:"detect_stall"`
	ClientSeq   int64   `json:"client_seq,omitempty"`
	ClientTsMs  int64   `json:"client_ts_ms,omitempty"`
}

func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func (s *Server) handleMove(w http.ResponseWriter, r *http.Request) {
	s.touchActivity()
	req := moveReq{Duration: 0.4}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	dur := clamp(req.Duration, 0.05, 5.0)
	ly := float32(clamp(req.LY, -1.0, 1.0))
	rx := float32(clamp(req.RX, -1.0, 1.0))

	var preJPG []byte
	if req.DetectStall && s.client.Status().Awake {
		preJPG, _ = s.media.SnapshotJPEG(r.Context())
	}

	mctx, cleanup := s.startMotionContext(r.Context())
	defer cleanup()

	steps := int(dur * 20)
	if steps < 1 {
		steps = 1
	}
	frame := mavlink.MotorFrame(0, ly, rx, 0, mavlink.MotorModeDual)
	acked := 0
	aborted := false
	var lastErr error
	for i := 0; i < steps; i++ {
		if mctx.Err() != nil {
			aborted = true
			break
		}
		if err := s.client.SendControlRDT(frame, tutk.ControlMeta{
			Source:     "move",
			Action:     "motor",
			LY:         ly,
			RX:         rx,
			Buttons:    mavlink.MotorModeDual,
			SegmentIdx: -1,
		}); err != nil {
			lastErr = err
		} else {
			acked++
		}
		select {
		case <-mctx.Done():
			aborted = true
		case <-time.After(50 * time.Millisecond):
		}
		if aborted {
			break
		}
	}
	_ = s.client.SendControlRDT(mavlink.MotorFrame(0, 0, 0, 0, mavlink.MotorModeDual), tutk.ControlMeta{
		Source:     "move",
		Action:     "brake",
		Buttons:    mavlink.MotorModeDual,
		SegmentIdx: -1,
	})

	evData := map[string]any{
		"cmd":          "move",
		"ly":           ly,
		"rx":           rx,
		"duration":     dur,
		"acked_frames": acked,
		"sent_frames":  steps,
		"aborted":      aborted,
	}

	resp := map[string]any{
		"ok":           acked > 0 || lastErr == nil,
		"acked_frames": acked,
		"sent_frames":  steps,
		"aborted":      aborted,
	}
	if acked == 0 && lastErr != nil {
		resp["ok"] = false
		resp["err"] = lastErr.Error()
		s.client.PublishEvent("control", evData)
		writeJSON(w, http.StatusOK, resp)
		return
	}

	if req.DetectStall && len(preJPG) > 0 && !aborted {
		time.Sleep(220 * time.Millisecond)
		if err := s.media.WaitFreshFrame(r.Context(), 1800*time.Millisecond); err == nil {
			if postJPG, err := s.media.SnapshotJPEG(r.Context()); err == nil {
				if mad, err := media.ComputeFrameMAD(preJPG, postJPG); err == nil {
					stall := mad < media.StallMADThreshold
					resp["visual_change_mad"] = mad
					resp["possible_stall"] = stall
					evData["visual_change_mad"] = mad
					evData["possible_stall"] = stall
				}
			}
		}
	}
	s.client.EmitTelemetryRecord("control_summary", time.Now(), evData)
	s.client.PublishEvent("control", evData)
	writeJSON(w, http.StatusOK, resp)
}

type trajectorySegment struct {
	LY       float64 `json:"ly"`
	RX       float64 `json:"rx"`
	Duration float64 `json:"duration"`
}

type trajectoryReq struct {
	Segments    []trajectorySegment `json:"segments"`
	DetectStall bool                `json:"detect_stall"`
}

func (s *Server) handleTrajectory(w http.ResponseWriter, r *http.Request) {
	s.touchActivity()
	var req trajectoryReq
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "detail": "invalid JSON: " + err.Error()})
			return
		}
	}
	if len(req.Segments) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "detail": "segments array must not be empty"})
		return
	}
	if len(req.Segments) > 20 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "detail": "maximum 20 segments per trajectory"})
		return
	}

	var totalDur float64
	clamped := make([]trajectorySegment, len(req.Segments))
	for i, seg := range req.Segments {
		d := clamp(seg.Duration, 0.05, 5.0)
		clamped[i] = trajectorySegment{
			LY:       clamp(seg.LY, -1.0, 1.0),
			RX:       clamp(seg.RX, -1.0, 1.0),
			Duration: d,
		}
		totalDur += d
	}
	if totalDur > 20.0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "detail": fmt.Sprintf("total trajectory duration %.2fs exceeds 20.0s hard limit", totalDur)})
		return
	}

	var preJPG []byte
	if req.DetectStall && s.client.Status().Awake {
		preJPG, _ = s.media.SnapshotJPEG(r.Context())
	}

	mctx, cleanup := s.startMotionContext(r.Context())
	defer cleanup()

	trajStart := map[string]any{
		"cmd":            "trajectory_start",
		"segments":       clamped,
		"total_duration": totalDur,
	}
	s.client.EmitTelemetryRecord("control_summary", time.Now(), trajStart)
	s.client.PublishEvent("control", trajStart)

	type segResult struct {
		Index       int     `json:"index"`
		LY          float64 `json:"ly"`
		RX          float64 `json:"rx"`
		Duration    float64 `json:"duration"`
		SentFrames  int     `json:"sent_frames"`
		AckedFrames int     `json:"acked_frames"`
	}
	results := make([]segResult, 0, len(clamped))
	totalSent, totalAcked := 0, 0
	aborted := false
	var lastErr error

	for idx, seg := range clamped {
		steps := int(seg.Duration * 20)
		if steps < 1 {
			steps = 1
		}
		frame := mavlink.MotorFrame(0, float32(seg.LY), float32(seg.RX), 0, mavlink.MotorModeDual)
		acked := 0
		sent := 0
		for i := 0; i < steps; i++ {
			if mctx.Err() != nil {
				aborted = true
				break
			}
			sent++
			if err := s.client.SendControlRDT(frame, tutk.ControlMeta{
				Source:     "trajectory",
				Action:     "motor",
				LY:         float32(seg.LY),
				RX:         float32(seg.RX),
				Buttons:    mavlink.MotorModeDual,
				SegmentIdx: idx,
			}); err != nil {
				lastErr = err
			} else {
				acked++
			}
			s.touchActivity()
			select {
			case <-mctx.Done():
				aborted = true
			case <-time.After(50 * time.Millisecond):
			}
			if aborted {
				break
			}
		}
		totalSent += sent
		totalAcked += acked
		results = append(results, segResult{
			Index:       idx,
			LY:          seg.LY,
			RX:          seg.RX,
			Duration:    seg.Duration,
			SentFrames:  sent,
			AckedFrames: acked,
		})
		if aborted {
			break
		}
	}
	// Smooth completion brake at end of entire trajectory
	_ = s.client.SendControlRDT(mavlink.MotorFrame(0, 0, 0, 0, mavlink.MotorModeDual), tutk.ControlMeta{
		Source:     "trajectory",
		Action:     "brake",
		Buttons:    mavlink.MotorModeDual,
		SegmentIdx: -1,
	})

	resp := map[string]any{
		"ok":           totalAcked > 0 || lastErr == nil,
		"acked_frames": totalAcked,
		"sent_frames":  totalSent,
		"aborted":      aborted,
		"segments":     results,
	}
	if totalAcked == 0 && lastErr != nil {
		resp["ok"] = false
		resp["err"] = lastErr.Error()
	}

	evEnd := map[string]any{
		"cmd":          "trajectory_end",
		"acked_frames": totalAcked,
		"sent_frames":  totalSent,
		"aborted":      aborted,
	}
	if req.DetectStall && len(preJPG) > 0 && !aborted && totalAcked > 0 {
		time.Sleep(220 * time.Millisecond)
		if err := s.media.WaitFreshFrame(r.Context(), 1800*time.Millisecond); err == nil {
			if postJPG, err := s.media.SnapshotJPEG(r.Context()); err == nil {
				if mad, err := media.ComputeFrameMAD(preJPG, postJPG); err == nil {
					stall := mad < media.StallMADThreshold
					resp["visual_change_mad"] = mad
					resp["possible_stall"] = stall
					evEnd["visual_change_mad"] = mad
					evEnd["possible_stall"] = stall
				}
			}
		}
	}
	s.client.EmitTelemetryRecord("control_summary", time.Now(), evEnd)
	s.client.PublishEvent("control", evEnd)
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDrive(w http.ResponseWriter, r *http.Request) {
	s.touchActivity()
	var req moveReq
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	ly := float32(clamp(req.LY, -1.0, 1.0))
	rx := float32(clamp(req.RX, -1.0, 1.0))
	if err := s.client.SendControlRDT(mavlink.MotorFrame(0, ly, rx, 0, mavlink.MotorModeDual), tutk.ControlMeta{
		Source:     "drive",
		Action:     "motor",
		LY:         ly,
		RX:         rx,
		Buttons:    mavlink.MotorModeDual,
		SegmentIdx: -1,
		ClientSeq:  req.ClientSeq,
		ClientTsMs: req.ClientTsMs,
	}); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "err": err.Error()})
		return
	}
	s.driveMu.Lock()
	s.lastDrive = time.Now()
	s.driveMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	s.touchActivity()
	s.cancelMotion()
	s.driveMu.Lock()
	s.lastDrive = time.Time{}
	s.driveMu.Unlock()
	stop := mavlink.MotorFrame(0, 0, 0, 0, mavlink.MotorModeDual)
	acked := 0
	var lastErr error
	for i := 0; i < 3; i++ {
		if err := s.client.SendControlRDT(stop, tutk.ControlMeta{
			Source:     "stop",
			Action:     "stop",
			Buttons:    mavlink.MotorModeDual,
			SegmentIdx: -1,
		}); err != nil {
			lastErr = err
		} else {
			acked++
		}
		time.Sleep(20 * time.Millisecond)
	}
	s.client.PublishEvent("control", map[string]any{"cmd": "stop", "acked_frames": acked})
	if acked == 0 && lastErr != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "err": lastErr.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAction(w http.ResponseWriter, r *http.Request) {
	s.touchActivity()
	name := r.PathValue("name")
	if name == "sleep" {
		s.sessionMu.Lock()
		defer s.sessionMu.Unlock()
		if s.media.IsRecording() {
			writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "detail": "recording active"})
			return
		}
	}
	switch name {
	case "dock":
		s.cancelMotion()
		cmd := mavlink.CommandFrame(mavlink.CmdDock)
		acked := 0
		var lastErr error
		for i := 0; i < 5; i++ {
			if err := s.client.SendControlRDT(cmd, tutk.ControlMeta{
				Source:     "dock",
				Action:     "dock",
				SegmentIdx: -1,
			}); err != nil {
				lastErr = err
			} else {
				acked++
			}
			time.Sleep(150 * time.Millisecond)
		}
		s.client.PublishEvent("control", map[string]any{"cmd": "dock", "acked_frames": acked})
		if acked == 0 && lastErr != nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "action": name, "err": lastErr.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "action": name, "acked_frames": acked})
	case "undock":
		s.cancelMotion()
		fwd := mavlink.MotorFrame(0, 0.5, 0, 0, mavlink.MotorModeDual)
		acked := 0
		var lastErr error
		for i := 0; i < 6; i++ {
			if err := s.client.SendControlRDT(fwd, tutk.ControlMeta{
				Source:     "undock",
				Action:     "motor",
				LY:         0.5,
				Buttons:    mavlink.MotorModeDual,
				SegmentIdx: -1,
			}); err != nil {
				lastErr = err
			} else {
				acked++
			}
			time.Sleep(50 * time.Millisecond)
		}
		_ = s.client.SendControlRDT(mavlink.MotorFrame(0, 0, 0, 0, mavlink.MotorModeDual), tutk.ControlMeta{
			Source:     "undock",
			Action:     "brake",
			Buttons:    mavlink.MotorModeDual,
			SegmentIdx: -1,
		})
		s.client.PublishEvent("control", map[string]any{"cmd": "undock", "acked_frames": acked})
		if acked == 0 && lastErr != nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "action": name, "err": lastErr.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "action": name, "acked_frames": acked})
	default:
		tog, ok := mavlink.ParamToggles[name]
		if !ok {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "err": "unknown"})
			return
		}
		if err := s.client.SendControlRDT(mavlink.ParamSetFrame(tog.Group, tog.Key, tog.Value), tutk.ControlMeta{
			Source:     "action",
			Action:     name,
			SegmentIdx: -1,
			Extra:      map[string]any{"group": tog.Group, "key": tog.Key, "value": tog.Value},
		}); err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "action": name, "err": err.Error()})
			return
		}
		s.client.PublishEvent("control", map[string]any{"cmd": "action", "action": name})
		paramID := tog.Group + "-" + tog.Key
		go func() {
			time.Sleep(180 * time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, _ = s.client.ReadParams(ctx, []string{paramID})
		}()
		if name == "wake" {
			go func() {
				time.Sleep(400 * time.Millisecond)
				st := s.client.Status()
				if !st.Awake || !st.HasAudio {
					s.client.KickMedia()
				}
			}()
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "action": name})
	}
}

type recordStartReq struct {
	EpisodeDir        string `json:"episode_dir"`
	Tag               string `json:"tag"`
	Notes             string `json:"notes"`
	Audio             *bool  `json:"audio"`
	MaxDurationSec    int    `json:"max_duration_sec"`
	FinishAfterMotion bool   `json:"finish_after_motion"`
}

type recordStopReq struct {
	Discard bool   `json:"discard"`
	Reason  string `json:"reason"`
}

type recordMarkerReq struct {
	Label  string `json:"label"`
	Note   string `json:"note"`
	Source string `json:"source"`
}

type recordDiscardReq struct {
	Discarded *bool  `json:"discarded"`
	Reason    string `json:"reason"`
}

func sanitizeTag(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else if r == ' ' {
			b.WriteByte('-')
		}
		if b.Len() >= 32 {
			break
		}
	}
	return strings.Trim(b.String(), "-_")
}

func (s *Server) handleRecordStart(w http.ResponseWriter, r *http.Request) {
	var req recordStartReq
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	s.touchActivity()
	st := s.client.Status()
	if !st.Connected {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "detail": "Bridge not connected"})
		return
	}
	if !st.Awake {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "detail": "Robot is sleeping (no live video frames); wake robot before recording"})
		return
	}
	safeTag := sanitizeTag(req.Tag)
	epDir := strings.TrimSpace(req.EpisodeDir)
	if epDir == "" {
		recDir := filepath.Join(s.cfg.RepoRoot, "local", "recordings")
		epName := fmt.Sprintf("ep-%s", time.Now().Format("20060102-150405"))
		if safeTag != "" {
			epName += "-" + safeTag
		}
		epDir = filepath.Join(recDir, epName)
	}
	withAudio := true
	if req.Audio != nil {
		withAudio = *req.Audio
	}
	tel := s.client.Telemetry()
	opts := media.RecordOptions{
		EpisodeDir:       epDir,
		Tag:              strings.TrimSpace(req.Tag),
		Notes:            strings.TrimSpace(req.Notes),
		WithAudio:        withAudio,
		MaxDurationSec:   req.MaxDurationSec,
		Quality:          tel.Quality,
		InitialTelemetry: tel,
	}
	if req.FinishAfterMotion && req.MaxDurationSec == 0 {
		opts.MotionActive = s.isMotionActive
	}
	recSt, err := s.media.StartRecording(opts)
	if err != nil {
		code := http.StatusBadRequest
		if strings.Contains(err.Error(), "already active") {
			code = http.StatusConflict
		}
		writeJSON(w, code, map[string]any{"ok": false, "detail": err.Error(), "recording": recSt})
		return
	}
	s.client.PublishEvent("recording", map[string]any{
		"state":          "started",
		"episode_id":     recSt.EpisodeID,
		"episode_dir":    recSt.EpisodeDir,
		"with_audio":     recSt.WithAudio,
		"quality_preset": recSt.QualityPreset,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recording": recSt})
}

func (s *Server) handleRecordStop(w http.ResponseWriter, r *http.Request) {
	s.touchActivity()
	var req recordStopReq
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	recSt, err := s.media.StopRecording(r.Context(), "manual", req.Discard, req.Reason)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "detail": err.Error(), "recording": recSt})
		return
	}
	s.client.PublishEvent("recording", map[string]any{
		"state":           "stopped",
		"episode_id":      recSt.EpisodeID,
		"episode_dir":     recSt.EpisodeDir,
		"elapsed_sec":     recSt.ElapsedSec,
		"video_frames":    recSt.VideoFrames,
		"control_records": recSt.ControlRecords,
		"discarded":       recSt.Discarded,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recording": recSt})
}

func (s *Server) handleRecordMarker(w http.ResponseWriter, r *http.Request) {
	s.touchActivity()
	var req recordMarkerReq
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	marker, count, err := s.media.AddMarker(req.Label, req.Note, req.Source)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "detail": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "marker": marker, "marker_count": count})
}

func (s *Server) handleRecordDiscard(w http.ResponseWriter, r *http.Request) {
	s.touchActivity()
	var req recordDiscardReq
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	discarded := true
	if req.Discarded != nil {
		discarded = *req.Discarded
	}
	recSt, err := s.media.SetDiscarded(discarded, req.Reason)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "detail": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recording": recSt})
}

func (s *Server) handleRecordStatus(w http.ResponseWriter, r *http.Request) {
	recSt := s.media.RecordingStatus()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recording": recSt})
}

func (s *Server) handleConnection(w http.ResponseWriter, r *http.Request) {
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	state := r.PathValue("state")
	switch state {
	case "stop":
		// A stale browser tab must not finalize an ongoing recording. The explicit
		// CLI release command retains its documented stop-and-release behavior.
		if (r.Header.Get("X-Keep-Recording") == "1" || r.Header.Get("Origin") != "") && s.media.IsRecording() {
			writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "detail": "recording active"})
			return
		}
		s.cancelMotion()
		if s.media.IsRecording() {
			_, _ = s.media.StopRecording(r.Context(), "connection_released", false, "")
		}
		s.client.Pause()
		s.setManual(false)
		s.media.ResetVideoStreams()
	case "manual":
		s.setManual(true)
		s.client.Resume()
	case "hold", "auto":
		if s.client.Status().Paused {
			writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "detail": "connection released"})
			return
		}
		s.setManual(state == "hold")
	case "start":
		s.touchActivity()
		s.client.Resume()
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "err": "unknown"})
		return
	}
	st := s.client.Status()
	manual, _ := s.idleState()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "paused": st.Paused, "manual_connection": manual})
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	s.cancelMotion()
	if s.media.IsRecording() {
		_, _ = s.media.StopRecording(r.Context(), "shutdown", false, "")
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "shutting_down": true})
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	if s.onShutdown != nil {
		go func() {
			time.Sleep(50 * time.Millisecond)
			s.onShutdown()
		}()
	}
}
