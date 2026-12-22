package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"ebo-win-bridge/internal/config"
	"ebo-win-bridge/internal/media"
	"ebo-win-bridge/internal/tutk"
)

func newTestServer(t *testing.T) *Server {
	t.Helper()
	cfg := config.Config{
		Name:    "EBO-TEST",
		WebUser: "u",
		WebPass: "p",
	}
	hub, err := media.NewHub(cfg)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(hub.Close)
	cl := tutk.NewClient(tutk.Credentials{}, tutk.Callbacks{
		OnVideo:           hub.PushVideo,
		OnAudio:           hub.PushAudio,
		OnControl:         hub.PushControl,
		OnTelemetryRecord: hub.PushTelemetry,
	})
	return NewServer(cfg, cl, hub, nil)
}

func TestViewingRequiresAuthAndCannotResumeDisconnectedRobot(t *testing.T) {
	s := newTestServer(t)
	before := s.lastActivity
	for _, code := range []int{http.StatusUnauthorized, http.StatusNoContent} {
		req := httptest.NewRequest(http.MethodPost, "/viewing", nil)
		if code == http.StatusNoContent {
			req.SetBasicAuth("u", "p")
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != code || s.lastActivity != before {
			t.Fatalf("viewing: code=%d, activity changed=%v", rec.Code, s.lastActivity != before)
		}
	}
}

func TestRecordingMotionState(t *testing.T) {
	s := newTestServer(t)
	_, finishOld := s.startMotionContext(context.Background())
	_, finishNext := s.startMotionContext(context.Background())
	finishOld()
	if !s.isMotionActive() {
		t.Fatal("previous move cleared current motion")
	}
	finishNext()
	if s.isMotionActive() {
		t.Fatal("motion stuck")
	}
	s.lastDrive = time.Now()
	if !s.isMotionActive() {
		t.Fatal("joystick not detected")
	}
}

func TestManualSessionDoesNotExpireOrReconnectAfterRelease(t *testing.T) {
	s := newTestServer(t)
	s.cfg.IdleReleaseSec = 120
	handler := s.Handler()
	run := func(action string, code int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/connection/"+action, nil)
		req.SetBasicAuth("u", "p")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != code {
			t.Fatalf("%s: got %d", action, rec.Code)
		}
	}
	run("hold", 200)
	s.lastActivity = time.Now().Add(-10 * time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.StartWatchdog(ctx)
	time.Sleep(250 * time.Millisecond)
	if manual, _ := s.idleState(); !manual || s.client.Status().Paused {
		t.Fatal("manual session expired")
	}
	run("stop", 200)
	run("hold", 409)
	if manual, _ := s.idleState(); manual || !s.client.Status().Paused {
		t.Fatal("stale tab resumed session")
	}
	run("manual", 200)
	run("start", 200)
	if manual, _ := s.idleState(); !manual || s.client.Status().Paused {
		t.Fatal("manual reconnect lost hold")
	}
	run("auto", 200)
	if manual, left := s.idleState(); manual || left < 119*time.Second {
		t.Fatal("did not restart idle timer")
	}
	s.idleMu.Lock()
	s.lastActivity = time.Now().Add(-3 * time.Minute)
	s.idleMu.Unlock()
	deadline := time.Now().Add(2 * time.Second)
	for !s.client.Status().Paused && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !s.client.Status().Paused {
		t.Fatal("auto session did not expire")
	}
}

func TestTelemetryAndRecordStatusEndpoints(t *testing.T) {
	srv := newTestServer(t)
	h := srv.Handler()

	// Unauth must be 401
	req := httptest.NewRequest(http.MethodGet, "/telemetry", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauth, got %d", rec.Code)
	}

	// Authorized /telemetry
	req = httptest.NewRequest(http.MethodGet, "/telemetry", nil)
	req.SetBasicAuth("u", "p")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 /telemetry, got %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if ok, _ := body["ok"].(bool); !ok {
		t.Fatalf("expected ok=true, got %v", body)
	}

	// Authorized /record/status
	req = httptest.NewRequest(http.MethodGet, "/record/status", nil)
	req.SetBasicAuth("u", "p")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 /record/status, got %d", rec.Code)
	}
}

func TestTrajectoryValidation(t *testing.T) {
	srv := newTestServer(t)
	h := srv.Handler()

	// Empty segments -> 400
	req := httptest.NewRequest(http.MethodPost, "/trajectory", bytes.NewBufferString(`{"segments":[]}`))
	req.SetBasicAuth("u", "p")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on empty trajectory, got %d", rec.Code)
	}

	// Exceeds 20s hard limit -> 400
	over := `{"segments":[{"ly":0.2,"duration":5},{"ly":0.2,"duration":5},{"ly":0.2,"duration":5},{"ly":0.2,"duration":5},{"ly":0.2,"duration":1}]}`
	req = httptest.NewRequest(http.MethodPost, "/trajectory", bytes.NewBufferString(over))
	req.SetBasicAuth("u", "p")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on >20s trajectory, got %d", rec.Code)
	}
}

func TestSpeedAndQualityValidation(t *testing.T) {
	srv := newTestServer(t)
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodPost, "/speed", bytes.NewBufferString(`{"level":200}`))
	req.SetBasicAuth("u", "p")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for out-of-range speed, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/quality", bytes.NewBufferString(`{}`))
	req.SetBasicAuth("u", "p")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty quality preset, got %d", rec.Code)
	}
}

func TestRecordMarkerAndDiscardConflictWhenIdle(t *testing.T) {
	srv := newTestServer(t)
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodPost, "/record/marker", bytes.NewBufferString(`{"label":"bump"}`))
	req.SetBasicAuth("u", "p")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 marker when idle, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/record/discard", bytes.NewBufferString(`{"discarded":true}`))
	req.SetBasicAuth("u", "p")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 discard when no episode exists, got %d", rec.Code)
	}
}

func TestDriveEmitsWireControlRecordWithSource(t *testing.T) {
	var got []tutk.ControlRecord
	cfg := config.Config{Name: "EBO-TEST", WebUser: "u", WebPass: "p"}
	hub, err := media.NewHub(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Close()
	cl := tutk.NewClient(tutk.Credentials{}, tutk.Callbacks{
		OnControl: func(r tutk.ControlRecord) { got = append(got, r) },
	})
	srv := NewServer(cfg, cl, hub, nil)
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodPost, "/drive", bytes.NewBufferString(`{"ly":0.4,"rx":-0.15,"client_seq":7,"client_ts_ms":123456}`))
	req.SetBasicAuth("u", "p")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 /drive, got %d", rec.Code)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 wire control record from /drive, got %d", len(got))
	}
	if got[0].Source != "drive" || got[0].Action != "motor" || got[0].LY != 0.4 || got[0].RX != -0.15 || got[0].Buttons != 1 || got[0].ClientSeq != 7 || got[0].ClientTsMs != 123456 {
		t.Fatalf("unexpected control record: %+v", got[0])
	}
}
