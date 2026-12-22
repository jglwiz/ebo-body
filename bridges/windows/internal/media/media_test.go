package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ebo-win-bridge/internal/config"
	"ebo-win-bridge/internal/tutk"
)

func TestWebRTCStream(t *testing.T) {
	for offer, want := range map[string]string{
		"a=rtpmap:96 H264/90000\r\n":                       "ebo_h264",
		"a=rtpmap:96 h264/90000\na=rtpmap:97 H265/90000\n": "ebo",
		"a=rtpmap:98 H265/90000":                           "ebo",
		"a=rtpmap:96 VP8/90000":                            "ebo",
	} {
		if got := webRTCStream([]byte(offer)); got != want {
			t.Errorf("offer %q: got %q, want %q", offer, got, want)
		}
	}
	conf := streamConfig("ffmpeg", 3456)
	native, compat, ok := strings.Cut(conf, "  ebo_h264:")
	if !ok || !strings.Contains(native, "-c:v copy") || !strings.Contains(compat, "-c:v libx264") ||
		strings.Contains(conf, "nobuffer") || strings.Count(conf, "-analyzeduration 500000 -probesize 1048576") != 2 ||
		strings.Count(conf, "tcp://127.0.0.1:3456") != 2 {
		t.Fatalf("unexpected stream configuration: %s", conf)
	}
}

func TestSlowPreviewDoesNotBlockRecording(t *testing.T) {
	h, err := NewHub(config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	a := &activeRec{vCh: make(chan tutk.VideoFrame, 64)}
	a.accepting.Store(true)
	h.rec.active = a
	defer func() { h.rec.active = nil }()
	slow, reader := net.Pipe()
	defer reader.Close()
	h.addPreview(slow)
	for i := 0; i < 40; i++ {
		now, mono := tutk.MonoNow()
		h.PushVideo(tutk.VideoFrame{
			Codec:            tutk.CodecH265,
			Data:             []byte{byte(i)},
			IsKey:            i == 0,
			RxFirstAt:        now,
			RxCompleteAt:     now,
			RxFirstMonoNs:    mono,
			RxCompleteMonoNs: mono,
		})
	}
	if len(a.vCh) != 40 {
		t.Fatal("lost recording frames")
	}
	first := <-a.vCh
	for i := 1; i < 40; i++ {
		f := <-a.vCh
		if f.Data[0] != byte(i) || f.RxCompleteAt.Sub(first.RxCompleteAt) > 250*time.Millisecond {
			t.Fatal("preview stalled recording")
		}
	}
	// A replacement receives the entire GOP followed immediately by live data.
	conn, replacement := net.Pipe()
	defer replacement.Close()
	h.addPreview(conn)
	now, mono := tutk.MonoNow()
	h.PushVideo(tutk.VideoFrame{Codec: tutk.CodecH265, Data: []byte{40}, IsKey: false, RxFirstAt: now, RxCompleteAt: now, RxFirstMonoNs: mono, RxCompleteMonoNs: mono})
	replacement.SetReadDeadline(time.Now().Add(time.Second))
	data := make([]byte, 41)
	if _, err := io.ReadFull(replacement, data); err != nil {
		t.Fatal(err)
	}
	for i, b := range data {
		if b != byte(i) {
			t.Fatalf("frame %d: got %d", i, b)
		}
	}
	h.ResetVideoStreams()
	if len(a.vCh) != 1 || !h.IsRecording() {
		t.Fatal("preview reset interrupted recorder")
	}
}

func TestRecordingLimitDuringMotion(t *testing.T) {
	var moving atomic.Bool
	moving.Store(true)
	checked := make(chan struct{}, 1)
	a := &activeRec{startedAt: time.Now(), stopCh: make(chan struct{})}
	a.opts.MotionActive = func() bool {
		v := moving.Load()
		select {
		case checked <- struct{}{}:
		default:
		}
		return v
	}
	go a.watchDuration(time.Millisecond, time.Second, 5*time.Millisecond)
	select {
	case <-checked:
	case <-time.After(time.Second):
		t.Fatal("no motion check")
	}
	select {
	case <-a.stopCh:
		t.Fatal("stopped in motion")
	case <-checked:
	}
	moving.Store(false)
	select {
	case <-a.stopCh:
	case <-time.After(time.Second):
		t.Fatal("did not finish after stopping")
	}
	for _, manual := range []bool{false, true} {
		b := &activeRec{startedAt: time.Now(), stopCh: make(chan struct{})}
		b.opts.MotionActive = func() bool { return true }
		go b.watchDuration(time.Millisecond, 20*time.Millisecond, time.Second)
		if manual {
			b.requestStop("manual")
		}
		select {
		case <-b.stopCh:
			if manual != (b.stopReason == "manual") {
				t.Fatal(b.stopReason)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("ignored manual stop or hard limit")
		}
	}
}

func TestWaitFreshFrameReceivesSubsequentFrames(t *testing.T) {
	hub, err := NewHub(config.Config{})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer hub.Close()

	// Seed an initial keyframe before WaitFreshFrame starts
	hub.PushVideo(tutk.VideoFrame{Codec: tutk.CodecH265, Data: []byte{0, 0, 0, 1, 0x40, 0x01}, IsKey: true})

	done := make(chan error, 1)
	go func() {
		done <- hub.WaitFreshFrame(context.Background(), 2*time.Second)
	}()

	time.Sleep(30 * time.Millisecond)
	hub.PushVideo(tutk.VideoFrame{Codec: tutk.CodecH265, Data: []byte{0, 0, 0, 1, 0x02, 0x01}, IsKey: false})
	hub.PushVideo(tutk.VideoFrame{Codec: tutk.CodecH265, Data: []byte{0, 0, 0, 1, 0x02, 0x02}, IsKey: false})

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WaitFreshFrame returned error: %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("WaitFreshFrame did not unblock after fresh frames arrived")
	}
}

func TestWaitFreshFrameTimeoutWhenNoFrames(t *testing.T) {
	hub, err := NewHub(config.Config{})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer hub.Close()

	err = hub.WaitFreshFrame(context.Background(), 80*time.Millisecond)
	if err == nil {
		t.Fatal("expected timeout error when no frames arrive")
	}
}

func TestExtractLastJPEG(t *testing.T) {
	f1 := []byte{0xff, 0xd8, 0xff, 0xe0, 0x01, 0x02, 0xff, 0xd9}
	f2 := []byte{0xff, 0xd8, 0xff, 0xe0, 0x09, 0x08, 0x07, 0xff, 0xd9}
	stream := append(append([]byte{}, f1...), f2...)
	got := extractLastJPEG(stream)
	if len(got) != len(f2) || got[4] != 0x09 {
		t.Fatalf("extractLastJPEG got=%x want=%x", got, f2)
	}
	if extractLastJPEG([]byte{0x00, 0x01}) != nil {
		t.Fatal("expected nil for invalid stream")
	}
}

func TestTSVideoMuxerPacketAlignmentAndMonotonicPTS(t *testing.T) {
	var buf bytes.Buffer
	m := &tsVideoMuxer{w: &buf}
	keyFrame := []byte{0, 0, 0, 1, 0x40, 0x01, 0x0c, 0x01, 0xff}
	pFrame := []byte{0, 0, 0, 1, 0x02, 0x01, 0xaa, 0xbb}

	if pts, err := m.WriteFrame(keyFrame, 0, true); err != nil || pts != 0 {
		t.Fatalf("WriteFrame key: pts=%d err=%v", pts, err)
	}
	// Supply a duplicate/non-increasing PTS; muxer must enforce monotonic advance
	if pts, err := m.WriteFrame(pFrame, 0, false); err != nil || pts <= 0 {
		t.Fatalf("WriteFrame p: pts=%d err=%v", pts, err)
	}
	if m.lastPTS <= 0 {
		t.Fatalf("expected monotonic PTS > 0, got %d", m.lastPTS)
	}
	raw := buf.Bytes()
	if len(raw) == 0 || len(raw)%188 != 0 {
		t.Fatalf("TS output must be non-empty multiple of 188 bytes, got %d", len(raw))
	}
	for off := 0; off < len(raw); off += 188 {
		if raw[off] != 0x47 {
			t.Fatalf("missing TS sync byte 0x47 at packet offset %d", off)
		}
	}
}

func TestComputeFrameMAD(t *testing.T) {
	mk := func(v uint8) []byte {
		img := image.NewRGBA(image.Rect(0, 0, 64, 36))
		c := color.RGBA{v, v, v, 255}
		for y := 0; y < 36; y++ {
			for x := 0; x < 64; x++ {
				img.Set(x, y, c)
			}
		}
		var b bytes.Buffer
		_ = jpeg.Encode(&b, img, &jpeg.Options{Quality: 95})
		return b.Bytes()
	}
	same, err := ComputeFrameMAD(mk(80), mk(80))
	if err != nil || same >= StallMADThreshold {
		t.Fatalf("expected stationary MAD < %.1f, got %.2f (err=%v)", StallMADThreshold, same, err)
	}
	moved, err := ComputeFrameMAD(mk(40), mk(160))
	if err != nil || moved <= StallMADThreshold {
		t.Fatalf("expected moved MAD > %.1f, got %.2f (err=%v)", StallMADThreshold, moved, err)
	}
}

func TestRecorderValidationRejectsBadPathsAndMissingFFmpeg(t *testing.T) {
	rec := NewRecorder("")
	if _, err := rec.Start(RecordOptions{EpisodeDir: `C:\temp\ep1`}); err == nil {
		t.Fatal("expected error when ffmpeg path is empty")
	}
	rec2 := NewRecorder("ffmpeg.exe")
	if _, err := rec2.Start(RecordOptions{EpisodeDir: "relative-dir"}); err == nil {
		t.Fatal("expected error for relative episode dir")
	}
	if _, err := rec2.Start(RecordOptions{EpisodeDir: ""}); err == nil {
		t.Fatal("expected error for empty episode dir")
	}
}

func TestWAVWriterALawDecodeAndHeaderPatch(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "audio.wav")
	w, err := newWAVWriter(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WriteALaw([]byte{0xD5, 0x2A, 0x00, 0xFF}); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteSilence(10); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	wantDataBytes := uint32(14 * 2)
	if uint32(len(raw)) != 44+wantDataBytes {
		t.Fatalf("wav length = %d, want %d", len(raw), 44+wantDataBytes)
	}
	if string(raw[0:4]) != "RIFF" || string(raw[8:12]) != "WAVE" {
		t.Fatalf("invalid wav magic")
	}
	if got := binary.LittleEndian.Uint32(raw[40:44]); got != wantDataBytes {
		t.Fatalf("wav data chunk = %d, want %d", got, wantDataBytes)
	}
}

func TestRecorderEndToEndEpisodeDirectoryAndVerification(t *testing.T) {
	// Locate local ffmpeg & optional real EBO 480P sample relative to repo root (or EBO_TEST_SAMPLE_H265)
	repoRoot, _ := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	cfg, _ := config.Load(repoRoot, "")
	samplePath := os.Getenv("EBO_TEST_SAMPLE_H265")
	if samplePath == "" {
		samplePath = filepath.Join(repoRoot, "task", "telemetry-recording-control", "proto1-probe", "sample_base.h265")
	}
	if cfg.FFmpegBin == "" {
		t.Skip("ffmpeg not found")
	}
	rawSample, err := os.ReadFile(samplePath)
	if err != nil {
		t.Skip("sample_base.h265 not available")
	}
	// Extract first 20 real Annex-B HEVC frames
	var starts []int
	for i := 0; i+4 < len(rawSample); i++ {
		if rawSample[i] == 0 && rawSample[i+1] == 0 && rawSample[i+2] == 0 && rawSample[i+3] == 1 {
			starts = append(starts, i)
		}
	}
	var frames [][]byte
	var keys []bool
	var cur []byte
	curKey := false
	for idx, s := range starts {
		end := len(rawSample)
		if idx+1 < len(starts) {
			end = starts[idx+1]
		}
		nal := rawSample[s:end]
		if len(nal) < 5 {
			continue
		}
		nt := (nal[4] >> 1) & 0x3f
		if nt == 32 {
			if len(cur) > 0 {
				frames = append(frames, cur)
				keys = append(keys, curKey)
				cur = nil
				curKey = false
			}
			cur = append(cur, nal...)
			curKey = true
		} else if nt == 33 || nt == 34 || nt == 39 {
			cur = append(cur, nal...)
		} else {
			cur = append(cur, nal...)
			frames = append(frames, cur)
			keys = append(keys, curKey || (nt >= 19 && nt <= 21))
			cur = nil
			curKey = false
		}
		if len(frames) >= 20 {
			break
		}
	}
	if len(frames) < 10 || !keys[0] {
		t.Skip("could not split enough HEVC frames")
	}

	epDir := filepath.Join(t.TempDir(), "ep-test-01")
	rec := NewRecorder(cfg.FFmpegBin)
	st, err := rec.Start(RecordOptions{
		EpisodeDir: epDir,
		Tag:        "unit",
		Notes:      "synthetic check",
		WithAudio:  true,
		Quality:    tutk.QualityInfo{Known: true, Preset: "480p", Width: 848, Height: 480},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !st.Active {
		t.Fatal("expected active recording")
	}

	// Simulate 20 frames with hardware timestamp (+33/+34ms, plus 1 simulated robot drop on frame 5: +67ms & ringIdx +2)
	// while host arrival has artificial jitter (120ms spike then 2ms burst)
	baseRobotMs := uint32(100000)
	baseRing := uint32(510) // tests 0..511 wrap!
	for i, data := range frames {
		now, mono := tutk.MonoNow()
		if i == 5 {
			baseRobotMs += 67
			baseRing = (baseRing + 2) & 0x1FF
		} else if i > 0 {
			baseRobotMs += 33
			baseRing = (baseRing + 1) & 0x1FF
		}
		rec.PushVideo(tutk.VideoFrame{
			Codec:            tutk.CodecH265,
			Data:             data,
			IsKey:            keys[i],
			TutkFrameNo:      uint32(i + 1),
			PktTotal:         2,
			RxFirstAt:        now,
			RxCompleteAt:     now,
			RxFirstMonoNs:    mono,
			RxCompleteMonoNs: mono,
			HasFrameInfo:     true,
			FrameInfo: tutk.FrameInfo{
				CodecID:      0x0050,
				Flags:        func() byte { if keys[i] { return 1 }; return 0 }(),
				RobotRingIdx: baseRing,
				RobotTsMs:    baseRobotMs,
			},
		})
		if i%2 == 0 {
			rec.PushAudio(tutk.AudioFrame{
				Codec:    tutk.CodecPCMA,
				Flags:    0x02,
				Data:     bytes.Repeat([]byte{0xD5}, 160),
				RxAt:     now,
				RxMonoNs: mono,
			})
			rec.PushControl(tutk.ControlRecord{
				Seq:       uint64(i/2 + 1),
				TxMonoNs:  mono,
				AckMonoNs: mono + 12_000_000,
				RttMs:     12.0,
				WallTs:    now.Format(time.RFC3339Nano),
				Acked:     true,
				Source:    "drive",
				Action:    "motor",
				LY:        0.4,
				RX:        -0.1,
			})
		}
		if i == 10 {
			if _, cnt, err := rec.AddMarker("turn_start", "test marker", "unit"); err != nil || cnt != 1 {
				t.Fatalf("AddMarker: cnt=%d err=%v", cnt, err)
			}
		}
		time.Sleep(15 * time.Millisecond)
	}

	finalSt, err := rec.Stop(context.Background(), "manual", false, "")
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if finalSt.VideoFrames != int64(len(frames)) {
		t.Fatalf("VideoFrames=%d want %d", finalSt.VideoFrames, len(frames))
	}
	if finalSt.RobotDroppedFrames != 1 {
		t.Fatalf("RobotDroppedFrames=%d want 1", finalSt.RobotDroppedFrames)
	}
	if finalSt.PTSClockSource != "robot_hw" {
		t.Fatalf("PTSClockSource=%q want robot_hw", finalSt.PTSClockSource)
	}
	if finalSt.ControlRecords != 10 || finalSt.MarkerCount != 1 {
		t.Fatalf("controls=%d markers=%d want 10 and 1", finalSt.ControlRecords, finalSt.MarkerCount)
	}
	if finalSt.Verification == nil || !finalSt.Verification.Verified || finalSt.Verification.MaxPTSErrorMs != 0 {
		t.Fatalf("expected verified MP4 with 0.00ms PTS error, got %+v", finalSt.Verification)
	}

	// Test post-stop SetDiscarded updates manifest.json
	discSt, err := rec.SetDiscarded(true, "bad_take")
	if err != nil || !discSt.Discarded {
		t.Fatalf("SetDiscarded failed: %+v err=%v", discSt, err)
	}
	manRaw, err := os.ReadFile(finalSt.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var man map[string]any
	if err := json.Unmarshal(manRaw, &man); err != nil {
		t.Fatal(err)
	}
	if man["discarded"] != true || man["schema_version"] != EpisodeSchemaVersion {
		t.Fatalf("unexpected manifest: %+v", man)
	}
}

func TestPushVideoDetectsSPSChangeAndResetsPreviewClients(t *testing.T) {
	h, err := NewHub(config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	// Real HEVC VPS + 480P SPS + PPS1/PPS2 + IDR vs 1080P SPS + IDR
	makeKey := func(sps, pps, idr []byte) []byte {
		var b bytes.Buffer
		vps := []byte{0x40, 0x01, 0x0c, 0x01}
		for _, nal := range [][]byte{vps, sps, pps, idr} {
			b.Write([]byte{0x00, 0x00, 0x00, 0x01})
			b.Write(nal)
		}
		return b.Bytes()
	}
	sps480 := []byte{0x42, 0x01, 0x01, 0x01, 0x60, 0x06, 0xa2, 0x01, 0xe1}
	sps1080 := []byte{0x42, 0x01, 0x01, 0x01, 0x60, 0x03, 0xc0, 0x80, 0x10}
	key480A := makeKey(sps480, []byte{0x44, 0x01, 0xe0, 0x76}, []byte{0x26, 0x01, 0xaa, 0xaa})
	key480B := makeKey(sps480, []byte{0x44, 0x01, 0xe1, 0x99}, []byte{0x26, 0x01, 0xbb, 0xbb})
	key1080 := makeKey(sps1080, []byte{0x44, 0x01, 0xe0, 0x76}, []byte{0x26, 0x01, 0xcc, 0xcc})

	// Prime 480P and attach a loopback preview TCP client
	h.PushVideo(tutk.VideoFrame{Codec: tutk.CodecH265, Data: key480A, IsKey: true})
	if h.FormatSeq() != 1 {
		t.Fatalf("expected FormatSeq=1 after first 480P keyframe, got %d", h.FormatSeq())
	}

	c1, err := net.DialTimeout("tcp", h.tcpLn.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()

	buf := make([]byte, len(key480A))
	_ = c1.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := io.ReadFull(c1, buf); err != nil {
		t.Fatalf("read initial 480P keyframe: %v", err)
	}
	if !bytes.Equal(buf, key480A) {
		t.Fatalf("initial preview bytes mismatch")
	}

	// Second 480P keyframe (different PPS, identical SPS) must NOT disconnect preview client or bump FormatSeq
	h.PushVideo(tutk.VideoFrame{Codec: tutk.CodecH265, Data: key480B, IsKey: true})
	if h.FormatSeq() != 1 {
		t.Fatalf("same-SPS keyframe bumped FormatSeq to %d", h.FormatSeq())
	}
	buf2 := make([]byte, len(key480B))
	_ = c1.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := io.ReadFull(c1, buf2); err != nil {
		t.Fatalf("same-SPS keyframe should stream without disconnect: %v", err)
	}

	// WaitFormatChange should wake immediately when 1080P SPS arrives
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- h.WaitFormatChange(context.Background(), 1, 2*time.Second)
	}()
	time.Sleep(20 * time.Millisecond)

	h.PushVideo(tutk.VideoFrame{Codec: tutk.CodecH265, Data: key1080, IsKey: true})
	if err := <-waitDone; err != nil {
		t.Fatalf("WaitFormatChange failed: %v", err)
	}
	if h.FormatSeq() != 2 {
		t.Fatalf("expected FormatSeq=2 after 1080P keyframe, got %d", h.FormatSeq())
	}

	// Old 480P preview client must receive EOF (never mixed 1080P bytes)
	_ = c1.SetReadDeadline(time.Now().Add(time.Second))
	extra := make([]byte, 16)
	if n, err := c1.Read(extra); err != io.EOF || n != 0 {
		t.Fatalf("expected old preview client EOF after SPS change, got n=%d err=%v", n, err)
	}

	// Newly connected preview client must immediately receive the pristine 1080P keyframe
	c2, err := net.DialTimeout("tcp", h.tcpLn.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	got1080 := make([]byte, len(key1080))
	_ = c2.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := io.ReadFull(c2, got1080); err != nil {
		t.Fatalf("read fresh 1080P keyframe: %v", err)
	}
	if !bytes.Equal(got1080, key1080) {
		t.Fatalf("new preview client did not receive pristine 1080P keyframe")
	}
}
