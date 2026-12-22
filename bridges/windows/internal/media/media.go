package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ebo-win-bridge/internal/config"
	"ebo-win-bridge/internal/tutk"
)

// Hub manages the latest in-memory HEVC keyframe GOP (for on-demand JPEG snapshots),
// local TCP raw Annex-B streaming, and the native Windows go2rtc supervisor process.
type Hub struct {
	cfg config.Config

	gopMu     sync.RWMutex
	gopBuf    []byte
	gopCodec  byte
	gopFrames int
	gopSPS    string
	frameSeq  uint64
	frameCh   chan struct{}
	formatSeq uint64
	formatCh  chan struct{}

	tcpLn   net.Listener
	tcpPort int
	clients map[net.Conn]*preview // protected by gopMu, including keyframe handoff

	procMu  sync.Mutex
	go2rtc  *exec.Cmd
	stopCh  chan struct{}
	stopped bool

	rec *Recorder
}

func NewHub(cfg config.Config) (*Hub, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen local hevc tcp: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	h := &Hub{
		cfg:      cfg,
		gopCodec: tutk.CodecH265,
		frameCh:  make(chan struct{}),
		formatCh: make(chan struct{}),
		tcpLn:    ln,
		tcpPort:  port,
		clients:  make(map[net.Conn]*preview),
		stopCh:   make(chan struct{}),
		rec:      NewRecorder(cfg.FFmpegBin),
	}
	go h.acceptLoop()
	return h, nil
}

func (h *Hub) StartRecording(opts RecordOptions) (RecordStatus, error) {
	return h.rec.Start(opts)
}

func (h *Hub) StopRecording(ctx context.Context, reason string, discard bool, discardReason string) (RecordStatus, error) {
	return h.rec.Stop(ctx, reason, discard, discardReason)
}

func (h *Hub) AddMarker(label, note, source string) (map[string]any, int64, error) {
	return h.rec.AddMarker(label, note, source)
}

func (h *Hub) SetDiscarded(discarded bool, reason string) (RecordStatus, error) {
	return h.rec.SetDiscarded(discarded, reason)
}

func (h *Hub) RecordingStatus() RecordStatus {
	return h.rec.Status()
}

func (h *Hub) IsRecording() bool {
	return h.rec.IsRecording()
}

// PushAudio forwards live G.711 A-law audio chunks to any active recorder.
func (h *Hub) PushAudio(af tutk.AudioFrame) {
	h.rec.PushAudio(af)
}

// PushControl forwards every wire-level outgoing control record to any active recorder.
func (h *Hub) PushControl(rec tutk.ControlRecord) {
	h.rec.PushControl(rec)
}

// PushTelemetry forwards unthrottled telemetry samples to any active recorder.
func (h *Hub) PushTelemetry(rec tutk.TelemetryRecord) {
	h.rec.PushTelemetry(rec)
}

// ResetVideoStreams drops cached keyframes and closes existing local TCP stream clients
// (such as go2rtc's ingest ffmpeg) so they cleanly re-sync after a session reset or resolution switch.
func (h *Hub) ResetVideoStreams() {
	h.gopMu.Lock()
	defer h.gopMu.Unlock()
	h.gopBuf = nil
	h.gopFrames = 0
	h.gopSPS = ""
	for conn := range h.clients {
		h.dropPreview(conn)
	}
}

// extractSPS returns the raw SPS NAL payload (HEVC NAL type 33 or H.264 NAL type 7)
// from an Annex-B access unit. EBO SE keeps SPS bytes invariant within one resolution
// and changes them deterministically across 480P <-> 1080P switches.
func extractSPS(data []byte, codec byte) string {
	n := len(data)
	var starts []int
	var payloads []int
	for i := 0; i+3 < n; {
		if data[i] == 0 && data[i+1] == 0 {
			if data[i+2] == 1 {
				starts = append(starts, i)
				payloads = append(payloads, i+3)
				i += 3
				continue
			}
			if i+4 < n && data[i+2] == 0 && data[i+3] == 1 {
				starts = append(starts, i)
				payloads = append(payloads, i+4)
				i += 4
				continue
			}
		}
		i++
	}
	for k, p := range payloads {
		end := n
		if k+1 < len(starts) {
			end = starts[k+1]
		}
		if p >= end {
			continue
		}
		if codec == tutk.CodecH264 {
			if data[p]&0x1f == 7 {
				return string(data[p:end])
			}
		} else {
			if (data[p]>>1)&0x3f == 33 {
				return string(data[p:end])
			}
		}
	}
	return ""
}

// FormatSeq returns a monotonically increasing sequence number incremented whenever
// the incoming video bitstream initializes or changes its SPS resolution/format parameters.
func (h *Hub) FormatSeq() uint64 {
	h.gopMu.RLock()
	defer h.gopMu.RUnlock()
	return h.formatSeq
}

// WaitFormatChange blocks until a keyframe with a new SPS arrives after afterSeq,
// or until timeout/cancellation expires.
func (h *Hub) WaitFormatChange(ctx context.Context, afterSeq uint64, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		h.gopMu.RLock()
		ready := len(h.gopBuf) > 0 && h.formatSeq > afterSeq
		ch := h.formatCh
		h.gopMu.RUnlock()
		if ready {
			return nil
		}
		select {
		case <-ch:
		case <-timer.C:
			return errors.New("timed out waiting for new video resolution keyframe")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

type preview struct {
	frames chan []byte
	primed bool
}

// Caller holds gopMu. A blocked writer is also woken up by closing the socket.
func (h *Hub) dropPreview(conn net.Conn) {
	if p, ok := h.clients[conn]; ok {
		delete(h.clients, conn)
		close(p.frames)
		_ = conn.Close()
	}
}

func (h *Hub) acceptLoop() {
	for {
		conn, err := h.tcpLn.Accept()
		if err != nil {
			return
		}
		h.addPreview(conn)
	}
}

func (h *Hub) addPreview(conn net.Conn) {
	h.gopMu.Lock()
	defer h.gopMu.Unlock()
	select {
	case <-h.stopCh:
		_ = conn.Close()
		return
	default:
	}
	p := &preview{frames: make(chan []byte, 16), primed: len(h.gopBuf) > 0}
	if p.primed {
		p.frames <- bytes.Clone(h.gopBuf)
	}
	h.clients[conn] = p
	go func() {
		for frame := range p.frames {
			_ = conn.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
			if _, err := conn.Write(frame); err != nil {
				h.gopMu.Lock()
				h.dropPreview(conn)
				h.gopMu.Unlock()
				return
			}
		}
	}()
}

// PushVideo ingests one assembled H.265/H.264 frame (with timestamps) from the TUTK client.
func (h *Hub) PushVideo(vf tutk.VideoFrame) {
	h.rec.PushVideo(vf)
	codec := vf.Codec
	frame := vf.Data
	isKey := vf.IsKey
	h.gopMu.Lock()
	defer h.gopMu.Unlock()
	updated := false
	formatChanged := false
	if isKey {
		sps := extractSPS(frame, codec)
		if sps != "" && sps != h.gopSPS {
			if h.gopSPS != "" {
				formatChanged = true
			}
			h.gopSPS = sps
			h.formatSeq++
			close(h.formatCh)
			h.formatCh = make(chan struct{})
		}
		h.gopBuf = bytes.Clone(frame)
		h.gopCodec = codec
		h.gopFrames = 1
		updated = true
	} else if len(h.gopBuf) > 0 && len(h.gopBuf)+len(frame) < 4*1024*1024 {
		h.gopBuf = append(h.gopBuf, frame...)
		h.gopFrames++
		updated = true
	}
	if updated {
		h.frameSeq++
		close(h.frameCh)
		h.frameCh = make(chan struct{})
	}
	// If the real video bitstream switched resolution/SPS (e.g. 480P <-> 1080P),
	// disconnect existing preview TCP clients now — after gopBuf already holds the
	// new-resolution keyframe — so go2rtc's ffmpeg restarts cleanly on the new format
	// instead of locking onto trailing old-resolution frames.
	if formatChanged {
		log.Printf("[media] video SPS changed (%d bytes keyframe); resetting %d preview client(s) onto new format", len(frame), len(h.clients))
		for conn := range h.clients {
			h.dropPreview(conn)
		}
		return
	}
	// Never wait for preview I/O on the robot's receive loop. Disconnect a
	// lagging viewer instead of dropping arbitrary predictive frames.
	var shared []byte
	for conn, p := range h.clients {
		if !p.primed && !isKey {
			continue
		}
		if shared == nil {
			shared = bytes.Clone(frame)
		}
		select {
		case p.frames <- shared:
			p.primed = true
		default:
			h.dropPreview(conn)
		}
	}
}

// ClearGOP drops cached keyframes when pausing or disconnecting.
func (h *Hub) ClearGOP() {
	h.gopMu.Lock()
	h.gopBuf = nil
	h.gopFrames = 0
	h.gopSPS = ""
	h.gopMu.Unlock()
}

// WaitFreshFrame blocks until at least two new video frames arrive after the call starts
// and a decodable keyframe GOP exists in memory, or returns an error on timeout/cancellation.
func (h *Hub) WaitFreshFrame(ctx context.Context, timeout time.Duration) error {
	h.gopMu.RLock()
	startSeq := h.frameSeq
	h.gopMu.RUnlock()
	target := startSeq + 2

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		h.gopMu.RLock()
		ready := len(h.gopBuf) > 0 && h.frameSeq >= target
		ch := h.frameCh
		h.gopMu.RUnlock()
		if ready {
			return nil
		}
		select {
		case <-ch:
		case <-timer.C:
			h.gopMu.RLock()
			hasAny := len(h.gopBuf) > 0 && h.frameSeq > startSeq
			h.gopMu.RUnlock()
			if hasAny {
				return nil
			}
			return errors.New("timed out waiting for fresh video frame (robot may be sleeping or connecting)")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// extractLastJPEG returns the final complete JPEG frame from an mjpeg image2pipe stream.
// Per ITU-T T.81, 0xFF bytes inside entropy-coded scan data are byte-stuffed as 0xFF 0x00,
// so the last SOI marker (0xFF 0xD8 0xFF) starts the final encoded frame.
func extractLastJPEG(stream []byte) []byte {
	idx := bytes.LastIndex(stream, []byte{0xff, 0xd8, 0xff})
	if idx < 0 {
		return nil
	}
	frame := stream[idx:]
	if len(frame) < 4 {
		return nil
	}
	return bytes.Clone(frame)
}

// SnapshotJPEG decodes the very latest frame in the cached HEVC/H.264 GOP into a JPEG via native ffmpeg.
func (h *Hub) SnapshotJPEG(ctx context.Context) ([]byte, error) {
	if h.cfg.FFmpegBin == "" {
		return nil, errors.New("ffmpeg binary not found; install ffmpeg or set EBO_FFMPEG_BIN")
	}
	h.gopMu.RLock()
	buf := bytes.Clone(h.gopBuf)
	codec := h.gopCodec
	nFrames := h.gopFrames
	h.gopMu.RUnlock()
	if len(buf) == 0 {
		return nil, errors.New("no video keyframe received yet (robot may be sleeping or connecting)")
	}

	fmtName := "hevc"
	if codec == tutk.CodecH264 {
		fmtName = "h264"
	}

	run := func(extraArgs ...string) ([]byte, string, error) {
		cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		args := []string{"-hide_banner", "-loglevel", "error", "-f", fmtName, "-i", "pipe:0"}
		args = append(args, extraArgs...)
		args = append(args, "-q:v", "3", "-f", "image2pipe", "-vcodec", "mjpeg", "pipe:1")
		cmd := exec.CommandContext(cctx, h.cfg.FFmpegBin, args...)
		cmd.Stdin = bytes.NewReader(buf)
		var out, stderr bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &stderr
		err := cmd.Run()
		return out.Bytes(), stderr.String(), err
	}

	// Fast path: select exact last frame index without JPEG-encoding earlier frames in the GOP
	if nFrames > 1 {
		filter := fmt.Sprintf("select=eq(n\\,%d)", nFrames-1)
		if jpg, _, err := run("-vf", filter, "-fps_mode", "passthrough", "-frames:v", "1"); err == nil && len(jpg) > 3 && jpg[0] == 0xff && jpg[1] == 0xd8 {
			return jpg, nil
		}
	}

	// Reliable fallback: decode the GOP to mjpeg stream and take the final JPEG frame
	rawStream, errText, err := run()
	if err == nil {
		if last := extractLastJPEG(rawStream); len(last) > 0 {
			return last, nil
		}
	}
	return nil, fmt.Errorf("snapshot decode failed: %v %s", err, strings.TrimSpace(errText))
}

// StartGo2RTC writes runtime go2rtc.yaml and launches go2rtc in background.
func (h *Hub) StartGo2RTC(ctx context.Context) {
	if h.cfg.Go2RTCBin == "" {
		log.Printf("[media] go2rtc not found (place in local/bin/ or set EBO_GO2RTC_BIN); RTSP/WebRTC disabled, HTTP control + snapshot still active")
		return
	}
	if h.cfg.FFmpegBin == "" {
		log.Printf("[media] ffmpeg not found; go2rtc stream ingest disabled")
		return
	}

	runtimeDir := filepath.Join(h.cfg.RepoRoot, "local", "runtime")
	_ = os.MkdirAll(runtimeDir, 0755)
	cfgPath := filepath.Join(runtimeDir, "go2rtc.yaml")

	ffSlash := filepath.ToSlash(h.cfg.FFmpegBin)
	var sb strings.Builder
	fmt.Fprintf(&sb, "api:\n  listen: \"127.0.0.1:%d\"\n", h.cfg.Go2RTCApiPort)
	fmt.Fprintf(&sb, "rtsp:\n  listen: \"0.0.0.0:%d\"\n", h.cfg.RTSPPort)
	if h.cfg.StreamUser != "" && h.cfg.StreamPass != "" {
		fmt.Fprintf(&sb, "  username: %q\n  password: %q\n", h.cfg.StreamUser, h.cfg.StreamPass)
	}
	// This bridge serves local/LAN peers. External ICE lookup can delay the
	// answer by several seconds even for a player on the same computer.
	fmt.Fprintf(&sb, "webrtc:\n  listen: \"0.0.0.0:%d\"\n  ice_servers: []\n", h.cfg.WebRTCPort)
	fmt.Fprintf(&sb, "ffmpeg:\n  bin: %q\n", ffSlash)
	sb.WriteString(streamConfig(ffSlash, h.tcpPort))

	if err := os.WriteFile(cfgPath, []byte(sb.String()), 0600); err != nil {
		log.Printf("[media] failed to write go2rtc.yaml: %v", err)
		return
	}

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-h.stopCh:
				return
			default:
			}
			cmd := exec.Command(h.cfg.Go2RTCBin, "-config", cfgPath)
			cmd.Dir = runtimeDir
			logFile, err := os.OpenFile(filepath.Join(runtimeDir, "go2rtc.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
			if err == nil {
				cmd.Stdout = logFile
				cmd.Stderr = logFile
			}
			if err := cmd.Start(); err != nil {
				if logFile != nil {
					_ = logFile.Close()
				}
				log.Printf("[media] go2rtc start error: %v", err)
				time.Sleep(3 * time.Second)
				continue
			}
			h.procMu.Lock()
			if h.stopped {
				h.procMu.Unlock()
				_ = cmd.Process.Kill()
				if logFile != nil {
					_ = logFile.Close()
				}
				return
			}
			h.go2rtc = cmd
			h.procMu.Unlock()
			log.Printf("[media] go2rtc started pid=%d (rtsp :%d, webrtc :%d, api 127.0.0.1:%d)",
				cmd.Process.Pid, h.cfg.RTSPPort, h.cfg.WebRTCPort, h.cfg.Go2RTCApiPort)

			_ = cmd.Wait()
			if logFile != nil {
				_ = logFile.Close()
			}
			h.procMu.Lock()
			if h.go2rtc == cmd {
				h.go2rtc = nil
			}
			stopped := h.stopped
			h.procMu.Unlock()
			if stopped || ctx.Err() != nil {
				return
			}
			log.Printf("[media] go2rtc exited unexpectedly, restarting in 2s")
			time.Sleep(2 * time.Second)
		}
	}()
}

// go2rtc starts either producer on demand. Recording and the original RTSP feed stay HEVC.
func streamConfig(ffmpeg string, port int) string {
	producer := func(inputFlags, encoder string) string {
		return fmt.Sprintf("exec:%s -hide_banner -loglevel warning %s -flags low_delay -f hevc -i tcp://127.0.0.1:%d %s -f rtsp {output}",
			ffmpeg, inputFlags, port, encoder)
	}
	// The TCP feed is primed with the most recent keyframe. A 1080P HEVC keyframe
	// from EBO SE is typically 165-200 KB (200-300 ms over Wi-Fi), so allow 1 MB / 500 ms
	// to probe cleanly without truncating parameter sets or first IDR slices.
	const probe = "-analyzeduration 500000 -probesize 1048576"
	copyStream := producer(probe, "-c:v copy")
	compatible := producer(probe,
		"-an -c:v libx264 -preset ultrafast -tune zerolatency -profile:v baseline -pix_fmt yuv420p -g 30 -crf 22 -maxrate 5M -bufsize 2M")
	return fmt.Sprintf("streams:\n  ebo: %q\n  ebo_h264: %q\n", copyStream, compatible)
}

func webRTCStream(offer []byte) string {
	sdp := strings.ToLower(string(offer))
	if strings.Contains(sdp, " h264/90000") && !strings.Contains(sdp, " h265/90000") {
		return "ebo_h264"
	}
	return "ebo"
}

// ProxyWHEP forwards ebo.html POST /whep (application/sdp) to go2rtc's native WHEP endpoint.
func (h *Hub) ProxyWHEP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "read sdp offer failed", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("http://127.0.0.1:%d/api/webrtc?src=%s", h.cfg.Go2RTCApiPort, webRTCStream(body))
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	req.Header.Set("Content-Type", "application/sdp")

	client := &http.Client{Timeout: 12 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		http.Error(w, "go2rtc webrtc unavailable: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/sdp"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)
}

// ProxyHLS maps ebo.html's /hls/ebo/index.m3u8 and segment requests onto go2rtc's HLS endpoints.
func (h *Hub) ProxyHLS(w http.ResponseWriter, r *http.Request, subPath string) {
	var target string
	rewriteM3U8 := false
	switch subPath {
	case "ebo/index.m3u8", "index.m3u8":
		target = fmt.Sprintf("http://127.0.0.1:%d/api/stream.m3u8?src=ebo", h.cfg.Go2RTCApiPort)
		rewriteM3U8 = true
	default:
		// Map /hls/<file>?id=... -> /api/hls/<file>?id=...
		clean := strings.TrimPrefix(subPath, "ebo/")
		clean = strings.TrimPrefix(clean, "hls/")
		target = fmt.Sprintf("http://127.0.0.1:%d/api/hls/%s", h.cfg.Go2RTCApiPort, clean)
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		if strings.HasSuffix(clean, ".m3u8") {
			rewriteM3U8 = true
		}
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		http.Error(w, "", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	ct := resp.Header.Get("Content-Type")
	if ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if rewriteM3U8 {
		raw, _ := io.ReadAll(resp.Body)
		text := strings.ReplaceAll(string(raw), "hls/", "/hls/")
		w.WriteHeader(resp.StatusCode)
		_, _ = io.WriteString(w, text)
		return
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (h *Hub) Close() {
	_, _ = h.rec.Stop(context.Background(), "shutdown", false, "")

	h.procMu.Lock()
	h.stopped = true
	cmd := h.go2rtc
	h.go2rtc = nil
	h.procMu.Unlock()

	select {
	case <-h.stopCh:
	default:
		close(h.stopCh)
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	if h.tcpLn != nil {
		_ = h.tcpLn.Close()
	}
	h.ResetVideoStreams()
}
