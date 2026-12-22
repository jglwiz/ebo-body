package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"ebo-win-bridge/internal/api"
	"ebo-win-bridge/internal/config"
	"ebo-win-bridge/internal/media"
	"ebo-win-bridge/internal/tutk"
)

func main() {
	repoRoot := flag.String("repo", "", "path to repository root (auto-detected if empty)")
	envPath := flag.String("env", "", "path to bridge.env (defaults to <repo>/config/bridge.env)")
	idleRelease := flag.Int("idle-release", -1, "seconds of inactivity before auto-releasing robot session (0 = disabled; -1 = use env/config)")
	flag.Parse()

	cfg, err := config.Load(*repoRoot, *envPath)
	if err != nil {
		log.Fatalf("[win-bridge] config error: %v", err)
	}
	if *idleRelease >= 0 {
		cfg.IdleReleaseSec = *idleRelease
	}

	runtimeDir := filepath.Join(cfg.RepoRoot, "local", "runtime")
	_ = os.MkdirAll(runtimeDir, 0755)
	pidName := "win-bridge.pid"
	if runtime.GOOS != "windows" {
		pidName = "wsl-go-bridge.pid"
	}
	pidPath := filepath.Join(runtimeDir, pidName)
	_ = os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0644)
	defer os.Remove(pidPath)

	hub, err := media.NewHub(cfg)
	if err != nil {
		log.Fatalf("[ebo-bridge] media hub error: %v", err)
	}
	defer hub.Close()

	client := tutk.NewClient(
		tutk.Credentials{
			UID:        cfg.UID,
			AuthKey:    cfg.AuthKey,
			Identity:   cfg.Identity,
			Token:      cfg.Token,
			LocalIP:    cfg.LocalIP,
			RobotIP:    cfg.RobotIP,
			LANSubnet:  cfg.LANSubnet,
			RuntimeDir: runtimeDir,
		},
		tutk.Callbacks{
			OnVideo:           hub.PushVideo,
			OnAudio:           hub.PushAudio,
			OnControl:         hub.PushControl,
			OnTelemetryRecord: hub.PushTelemetry,
			OnQualityChanged: func(q tutk.QualityInfo) {
				log.Printf("[ebo-bridge] video quality switch acknowledged -> %s (%dx%d @ %d kbps); waiting for new SPS keyframe to reset preview", q.Preset, q.Width, q.Height, q.Bitrate)
			},
		},
	)
	defer client.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hub.StartGo2RTC(ctx)
	client.Start(ctx)

	var httpSrv *http.Server
	shutdownCh := make(chan string, 2)
	triggerShutdown := func(reason string) {
		select {
		case shutdownCh <- reason:
		default:
		}
	}

	apiSrv := api.NewServer(cfg, client, hub, func() { triggerShutdown("HTTP /shutdown") })
	apiSrv.StartWatchdog(ctx)

	addr := fmt.Sprintf("%s:%d", cfg.BindHost, cfg.Port)
	listenNet := "tcp4"
	if strings.Contains(cfg.BindHost, ":") {
		listenNet = "tcp"
	}
	ln, err := net.Listen(listenNet, addr)
	if err != nil {
		log.Fatalf("[ebo-bridge] listen %s %s error: %v", listenNet, addr, err)
	}
	httpSrv = &http.Server{
		Addr:              addr,
		Handler:           apiSrv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		var reason string
		select {
		case sig := <-sigCh:
			reason = sig.String()
		case reason = <-shutdownCh:
		}
		log.Printf("[ebo-bridge] received %s, shutting down cleanly", reason)
		cancel()
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer shutCancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	log.Printf("[ebo-bridge] listening on http://%s (%s, backend=%s, ffmpeg=%v, go2rtc=%v, idle_release=%ds)",
		addr, listenNet, api.BackendName(), cfg.FFmpegBin != "", cfg.Go2RTCBin != "", cfg.IdleReleaseSec)
	if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Fatalf("[ebo-bridge] http server error: %v", err)
	}
}
