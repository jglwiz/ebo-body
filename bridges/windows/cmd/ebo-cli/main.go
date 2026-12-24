package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image/jpeg"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"ebo-win-bridge/internal/config"
	"ebo-win-bridge/internal/tutk"
)

const (
	defaultPort           = 18580
	defaultAutoIdleSec    = 120
	defaultSafeMaxDur     = 2.0
	defaultSafeMaxSpeed   = 0.8
	hardMaxDur            = 5.0
	hardMaxSpeed          = 1.0
	lowLightLumaThreshold = 25.0
	monoSpreadThreshold   = 2.0
)

type cliConfigFile struct {
	RepoRoot string `json:"repo_root"`
	BaseURL  string `json:"base_url"`
}

type accessFile struct {
	WebUser    string `json:"web_user"`
	WebPass    string `json:"web_pass"`
	StreamUser string `json:"stream_user"`
	StreamPass string `json:"stream_pass"`
}

type bridgeInfo struct {
	Backend          string         `json:"backend"`
	Name             string         `json:"name"`
	Connected        bool           `json:"connected"`
	ConnectionMode   any            `json:"connection_mode"`
	RobotIP          any            `json:"robot_ip"`
	Paused           bool           `json:"paused"`
	Awake            bool           `json:"awake"`
	Codec            any            `json:"codec"`
	FramesReceived   int64          `json:"frames_received"`
	Audio            map[string]any `json:"audio"`
	Battery          int            `json:"battery"`
	Charge           int            `json:"charge"`
	VoltageV         float64        `json:"voltage_v,omitempty"`
	CurrentA         float64        `json:"current_a,omitempty"`
	EboStatusBits    uint32         `json:"ebo_status_bits,omitempty"`
	Quality          map[string]any `json:"quality,omitempty"`
	Params           map[string]any `json:"params,omitempty"`
	Recording        map[string]any `json:"recording,omitempty"`
	UptimeSec        float64        `json:"uptime_sec"`
	IdleReleaseSec   int            `json:"idle_release_sec,omitempty"`
	IdleRemainingSec *float64       `json:"idle_remaining_sec,omitempty"`
	RTSP             string         `json:"rtsp"`
}

type imageQuality struct {
	Width      int     `json:"width"`
	Height     int     `json:"height"`
	Bytes      int     `json:"bytes"`
	MeanLuma   float64 `json:"mean_luma"`
	RGBSpread  float64 `json:"rgb_spread"`
	LowLight   bool    `json:"low_light"`
	Monochrome bool    `json:"monochrome"`
}

type appCtx struct {
	repoRoot   string
	baseURL    string
	authHeader string
	httpClient *http.Client
}

func emitJSON(v map[string]any, exitCode int) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
	os.Exit(exitCode)
}

func fail(msg string, extra map[string]any) {
	out := map[string]any{"ok": false, "error": msg}
	for k, v := range extra {
		out[k] = v
	}
	emitJSON(out, 1)
}

func readSiblingConfig() cliConfigFile {
	exe, err := os.Executable()
	if err != nil {
		return cliConfigFile{}
	}
	p := filepath.Join(filepath.Dir(exe), "ebo.config.json")
	raw, err := os.ReadFile(p)
	if err != nil {
		return cliConfigFile{}
	}
	var c cliConfigFile
	_ = json.Unmarshal(raw, &c)
	return c
}

func readEnvKey(envPath, key string) string {
	f, err := os.Open(envPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		ln := strings.TrimSpace(sc.Text())
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		k, v, ok := strings.Cut(ln, "=")
		if ok && strings.TrimSpace(k) == key {
			return strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return ""
}

func detectWSLHostGateway() string {
	if !tutk.IsWSL() {
		return ""
	}
	raw, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return ""
	}
	for _, ln := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(ln)
		if len(fields) >= 3 && fields[1] == "00000000" && len(fields[2]) == 8 {
			v, err := strconv.ParseUint(fields[2], 16, 32)
			if err == nil && v != 0 {
				return fmt.Sprintf("%d.%d.%d.%d", byte(v), byte(v>>8), byte(v>>16), byte(v>>24))
			}
		}
	}
	return ""
}

func tcpPortOpen(host string, port int, timeout time.Duration) bool {
	c, err := net.DialTimeout("tcp4", fmt.Sprintf("%s:%d", host, port), timeout)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func initApp(repoFlag, urlFlag string) *appCtx {
	sib := readSiblingConfig()
	repo := strings.TrimSpace(repoFlag)
	if repo == "" {
		repo = strings.TrimSpace(os.Getenv("EBO_REPO"))
	}
	if repo == "" && sib.RepoRoot != "" {
		repo = sib.RepoRoot
	}
	repo = config.FindRepoRoot(repo)

	baseURL := strings.TrimSpace(urlFlag)
	if baseURL == "" {
		baseURL = strings.TrimSpace(os.Getenv("EBO_BRIDGE_URL"))
	}
	if baseURL == "" && sib.BaseURL != "" {
		baseURL = sib.BaseURL
	}
	if baseURL == "" {
		port := defaultPort
		if envPort := strings.TrimSpace(os.Getenv("EBO_PORT")); envPort != "" {
			if n, err := strconv.Atoi(envPort); err == nil && n > 0 {
				port = n
			}
		} else if filePort := readEnvKey(filepath.Join(repo, "config", "bridge.env"), "EBO_PORT"); filePort != "" {
			if n, err := strconv.Atoi(filePort); err == nil && n > 0 {
				port = n
			}
		}
		// Prefer local loopback (Windows native or WSL2 pure-Go Mode 1).
		// On WSL2, if local loopback is closed and the Windows host bridge is already reachable via gateway (Mode 2), reuse it automatically.
		host := "127.0.0.1"
		if tutk.IsWSL() && !tcpPortOpen("127.0.0.1", port, 150*time.Millisecond) {
			if gw := detectWSLHostGateway(); gw != "" && tcpPortOpen(gw, port, 300*time.Millisecond) {
				host = gw
			}
		}
		baseURL = fmt.Sprintf("http://%s:%d", host, port)
	}
	baseURL = strings.TrimRight(baseURL, "/")

	// Load Basic Auth credentials in memory only; never log or output them.
	authHdr := ""
	accessPath := os.Getenv("EBO_ACCESS_JSON")
	if accessPath == "" {
		accessPath = filepath.Join(repo, "config", "bridge_access.json")
	}
	if raw, err := os.ReadFile(accessPath); err == nil {
		var acc accessFile
		if json.Unmarshal(raw, &acc) == nil && acc.WebUser != "" {
			tok := base64.StdEncoding.EncodeToString([]byte(acc.WebUser + ":" + acc.WebPass))
			authHdr = "Basic " + tok
		}
	}
	if authHdr == "" {
		u := readEnvKey(filepath.Join(repo, "config", "bridge.env"), "EBO_WEB_USER")
		p := readEnvKey(filepath.Join(repo, "config", "bridge.env"), "EBO_WEB_PASS")
		if u != "" {
			tok := base64.StdEncoding.EncodeToString([]byte(u + ":" + p))
			authHdr = "Basic " + tok
		}
	}

	return &appCtx{
		repoRoot:   repo,
		baseURL:    baseURL,
		authHeader: authHdr,
		httpClient: &http.Client{Timeout: 15 * time.Second},
	}
}

func (a *appCtx) doHTTP(method, path string, body any, timeout time.Duration) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, a.baseURL+path, rdr)
	if err != nil {
		return 0, nil, err
	}
	if a.authHeader != "" {
		req.Header.Set("Authorization", a.authHeader)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	cl := a.httpClient
	if timeout > 0 && timeout != cl.Timeout {
		cl = &http.Client{Timeout: timeout}
	}
	resp, err := cl.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, data, err
}

func (a *appCtx) getInfo(timeout time.Duration) (*bridgeInfo, int, error) {
	sc, raw, err := a.doHTTP(http.MethodGet, "/info", nil, timeout)
	if err != nil {
		return nil, 0, err
	}
	if sc != http.StatusOK {
		return nil, sc, fmt.Errorf("HTTP %d: %s", sc, strings.TrimSpace(string(raw)))
	}
	var inf bridgeInfo
	if err := json.Unmarshal(raw, &inf); err != nil {
		return nil, sc, fmt.Errorf("invalid /info json: %w", err)
	}
	return &inf, sc, nil
}

func (a *appCtx) startNativeDaemon(idleReleaseSec int) error {
	var candidates []string
	if runtime.GOOS == "windows" {
		candidates = []string{filepath.Join(a.repoRoot, "local", "bin", "ebo-win-bridge.exe")}
	} else {
		candidates = []string{
			filepath.Join(a.repoRoot, "local", "bin", "ebo-bridge-linux"),
			filepath.Join(a.repoRoot, "local", "bin", "ebo-win-bridge"),
		}
	}
	exePath := ""
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			exePath = c
			break
		}
	}
	if exePath == "" {
		return fmt.Errorf("native bridge binary not found at %s (build bridges/windows first)", candidates[0])
	}
	runtimeDir := filepath.Join(a.repoRoot, "local", "runtime")
	_ = os.MkdirAll(runtimeDir, 0755)

	logPrefix := "win-bridge"
	if runtime.GOOS != "windows" {
		logPrefix = "wsl-go-bridge"
	}
	outF, err := os.OpenFile(filepath.Join(runtimeDir, logPrefix+".log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return fmt.Errorf("open bridge stdout log: %w", err)
	}
	errF, err := os.OpenFile(filepath.Join(runtimeDir, logPrefix+".err.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		_ = outF.Close()
		return fmt.Errorf("open bridge stderr log: %w", err)
	}

	args := []string{"-repo", a.repoRoot}
	if idleReleaseSec >= 0 {
		args = append(args, "-idle-release", strconv.Itoa(idleReleaseSec))
	}
	cmd := exec.Command(exePath, args...)
	cmd.Dir = a.repoRoot
	cmd.Stdout = outF
	cmd.Stderr = errF
	configureDetached(cmd)
	err = cmd.Start()
	_ = outF.Close()
	_ = errF.Close()
	if err != nil {
		return fmt.Errorf("start native bridge: %w", err)
	}
	_ = cmd.Process.Release()
	return nil
}

func (a *appCtx) startWSLMode(distro string) error {
	script := filepath.Join(a.repoRoot, "scripts", "start_bridge.ps1")
	if _, err := os.Stat(script); err != nil {
		return fmt.Errorf("start_bridge.ps1 not found at %s", script)
	}
	args := []string{"-NoProfile", "-ExecutionPolicy", "Bypass", "-File", script, "-Mode", "wsl"}
	if distro != "" {
		args = append(args, "-Distro", distro)
	}
	cmd := exec.Command("powershell.exe", args...)
	cmd.Dir = a.repoRoot
	configureDetached(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("start wsl bridge failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ensureReady guarantees the bridge is running and connected to the robot.
// If not running, auto-launches native Windows bridge with idleReleaseSec (120s for Agent sessions).
// If paused/released, automatically resumes the connection.
func (a *appCtx) ensureReady(autoIdleSec int) (*bridgeInfo, bool, error) {
	started := false
	inf, sc, err := a.getInfo(2 * time.Second)
	if err != nil {
		if sc == http.StatusUnauthorized {
			return nil, false, errors.New("bridge rejected credentials (HTTP 401); check config/bridge_access.json")
		}
		if err := a.startNativeDaemon(autoIdleSec); err != nil {
			return nil, false, err
		}
		started = true
		deadline := time.Now().Add(14 * time.Second)
		for time.Now().Before(deadline) {
			time.Sleep(350 * time.Millisecond)
			inf, sc, err = a.getInfo(2 * time.Second)
			if err == nil && inf != nil {
				break
			}
		}
		if err != nil || inf == nil {
			return nil, started, fmt.Errorf("bridge did not become reachable within 14s: %v", err)
		}
	}

	if inf.Paused {
		_, _, _ = a.doHTTP(http.MethodPost, "/connection/start", nil, 5*time.Second)
	}

	if !inf.Connected || inf.Paused {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			time.Sleep(300 * time.Millisecond)
			inf2, _, err2 := a.getInfo(2 * time.Second)
			if err2 == nil && inf2 != nil {
				inf = inf2
				if inf.Connected && !inf.Paused {
					break
				}
			}
		}
	}
	if !inf.Connected {
		return inf, started, errors.New("bridge is running but robot did not connect within 10s (ensure robot is powered on, on same LAN, and mobile ROLA app is closed)")
	}
	return inf, started, nil
}

func analyzeJPEG(raw []byte) (imageQuality, error) {
	img, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil {
		return imageQuality{}, fmt.Errorf("decode jpeg: %w", err)
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	stepX := max(1, w/64)
	stepY := max(1, h/36)
	var sumLuma, sumSpread float64
	var count int
	for y := b.Min.Y; y < b.Max.Y; y += stepY {
		for x := b.Min.X; x < b.Max.X; x += stepX {
			r16, g16, b16, _ := img.At(x, y).RGBA()
			r, g, bl := float64(r16>>8), float64(g16>>8), float64(b16>>8)
			sumLuma += 0.299*r + 0.587*g + 0.114*bl
			mx := math.Max(r, math.Max(g, bl))
			mn := math.Min(r, math.Min(g, bl))
			sumSpread += mx - mn
			count++
		}
	}
	meanLuma := 0.0
	rgbSpread := 0.0
	if count > 0 {
		meanLuma = math.Round((sumLuma/float64(count))*100) / 100
		rgbSpread = math.Round((sumSpread/float64(count))*100) / 100
	}
	return imageQuality{
		Width:      w,
		Height:     h,
		Bytes:      len(raw),
		MeanLuma:   meanLuma,
		RGBSpread:  rgbSpread,
		LowLight:   meanLuma < lowLightLumaThreshold,
		Monochrome: rgbSpread < monoSpreadThreshold,
	}, nil
}

func isConfirmedSleeping(inf *bridgeInfo, baseFrames int64) bool {
	if inf == nil || inf.FramesReceived > baseFrames {
		return false
	}
	if inf.Params == nil {
		return false
	}
	raw, ok := inf.Params["power-sleep"]
	if !ok {
		return false
	}
	if m, ok := raw.(map[string]any); ok {
		if v, ok := m["value"].(float64); ok && v >= 0.5 {
			return true
		}
	}
	return false
}

func (a *appCtx) waitForFirstKeyframe(inf *bridgeInfo) *bridgeInfo {
	if inf == nil || inf.Awake {
		return inf
	}
	baseFrames := inf.FramesReceived
	tWait := time.Now()
	deadline := tWait.Add(6500 * time.Millisecond)
	for time.Now().Before(deadline) {
		time.Sleep(250 * time.Millisecond)
		if i2, _, e2 := a.getInfo(2 * time.Second); e2 == nil && i2 != nil {
			inf = i2
			if inf.Awake {
				break
			}
			if time.Since(tWait) >= 1800*time.Millisecond && isConfirmedSleeping(inf, baseFrames) {
				break
			}
		}
	}
	return inf
}

func (a *appCtx) captureSnapshot(outPath string, fresh, autoWake bool) (map[string]any, error) {
	if outPath == "" {
		return nil, errors.New("output path is required")
	}
	if !filepath.IsAbs(outPath) {
		return nil, fmt.Errorf("output path must be absolute, got %q", outPath)
	}

	// Wait for first IDR keyframe after connect/reconnect (1080p static GOP can span ~4.4s,
	// whereas a genuinely sleeping robot reports power-sleep=1 with zero new video frames).
	inf, _, err := a.getInfo(3 * time.Second)
	if err != nil {
		return nil, err
	}
	inf = a.waitForFirstKeyframe(inf)
	if !inf.Awake {
		if !autoWake {
			return nil, errors.New("robot is sleeping or has no video frames yet; run 'wake' or pass --wake")
		}
		_, _, _ = a.doHTTP(http.MethodPost, "/action/wake", nil, 5*time.Second)
		deadline := time.Now().Add(7 * time.Second)
		for time.Now().Before(deadline) {
			time.Sleep(300 * time.Millisecond)
			if i2, _, e2 := a.getInfo(2 * time.Second); e2 == nil && i2 != nil {
				inf = i2
				if inf.Awake {
					break
				}
			}
		}
		if !inf.Awake {
			return nil, errors.New("robot did not wake up with video frames within 7s")
		}
	}

	path := "/snapshot.jpg"
	if fresh {
		path = "/snapshot.jpg?fresh=1"
	}
	t0 := time.Now()
	sc, raw, err := a.doHTTP(http.MethodGet, path, nil, 12*time.Second)
	if err != nil {
		return nil, fmt.Errorf("snapshot request failed: %w", err)
	}
	if sc != http.StatusOK {
		return nil, fmt.Errorf("snapshot HTTP %d: %s", sc, strings.TrimSpace(string(raw)))
	}
	if len(raw) < 3 || raw[0] != 0xff || raw[1] != 0xd8 || raw[2] != 0xff {
		return nil, errors.New("server did not return a valid JPEG image")
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0755); err != nil {
		return nil, fmt.Errorf("create output dir: %w", err)
	}
	if err := os.WriteFile(outPath, raw, 0644); err != nil {
		return nil, fmt.Errorf("write snapshot: %w", err)
	}
	q, err := analyzeJPEG(raw)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"output":     outPath,
		"fresh":      fresh,
		"latency_ms": time.Since(t0).Milliseconds(),
		"quality":    q,
	}, nil
}

// reorderFlags moves flags appearing after positional args ahead of them so standard Go flag.FlagSet
// accepts both `snapshot D:\a.jpg --wake` and `snapshot --wake --output D:\a.jpg`.
func reorderFlags(args []string, boolFlags map[string]bool) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && len(arg) > 1 {
			// Handle negative numbers like -0.4 as positional/value rather than flag
			if len(arg) >= 2 && arg[0] == '-' && (arg[1] >= '0' && arg[1] <= '9' || arg[1] == '.') {
				pos = append(pos, arg)
				continue
			}
			flags = append(flags, arg)
			if !strings.Contains(arg, "=") {
				name := strings.TrimLeft(arg, "-")
				if !boolFlags[name] && i+1 < len(args) {
					i++
					flags = append(flags, args[i])
				}
			}
		} else {
			pos = append(pos, arg)
		}
	}
	return append(flags, pos...)
}

func clampVal(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

type trajSeg struct {
	LY       float64 `json:"ly"`
	RX       float64 `json:"rx"`
	Duration float64 `json:"duration"`
}

func parseTrajectoryInput(stepsSpec, segsJSON, segsFile string, posArgs []string) ([]trajSeg, error) {
	stepsSpec = strings.TrimSpace(stepsSpec)
	segsJSON = strings.TrimSpace(segsJSON)
	segsFile = strings.TrimSpace(segsFile)

	if stepsSpec != "" {
		parts := strings.Split(stepsSpec, ",")
		out := make([]trajSeg, 0, len(parts))
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			cols := strings.Split(p, ":")
			if len(cols) != 3 {
				return nil, fmt.Errorf("invalid --steps entry %q (expected ly:rx:duration)", p)
			}
			ly, e1 := strconv.ParseFloat(strings.TrimSpace(cols[0]), 64)
			rx, e2 := strconv.ParseFloat(strings.TrimSpace(cols[1]), 64)
			dur, e3 := strconv.ParseFloat(strings.TrimSpace(cols[2]), 64)
			if e1 != nil || e2 != nil || e3 != nil {
				return nil, fmt.Errorf("invalid numbers in --steps entry %q", p)
			}
			out = append(out, trajSeg{LY: ly, RX: rx, Duration: dur})
		}
		if len(out) == 0 {
			return nil, errors.New("--steps produced no segments")
		}
		return out, nil
	}

	if segsFile != "" {
		raw, err := os.ReadFile(segsFile)
		if err != nil {
			return nil, fmt.Errorf("read --segments-file: %w", err)
		}
		segsJSON = strings.TrimSpace(string(raw))
	}
	if segsJSON == "" && len(posArgs) > 0 {
		segsJSON = strings.TrimSpace(posArgs[0])
	}
	if segsJSON == "" {
		return nil, errors.New("trajectory requires --steps 'ly:rx:dur,...', --segments '<json>', or --segments-file <path>")
	}
	var out []trajSeg
	if err := json.Unmarshal([]byte(segsJSON), &out); err != nil {
		return nil, fmt.Errorf("invalid --segments JSON: %w", err)
	}
	if len(out) == 0 {
		return nil, errors.New("segments array must not be empty")
	}
	return out, nil
}

func parseGlobalPrefix(args []string) (repoFlag, urlFlag string, rest []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--repo" || a == "-repo" {
			if i+1 < len(args) {
				repoFlag = args[i+1]
				i++
				continue
			}
		} else if strings.HasPrefix(a, "--repo=") {
			repoFlag = strings.TrimPrefix(a, "--repo=")
			continue
		} else if a == "--url" || a == "-url" {
			if i+1 < len(args) {
				urlFlag = args[i+1]
				i++
				continue
			}
		} else if strings.HasPrefix(a, "--url=") {
			urlFlag = strings.TrimPrefix(a, "--url=")
			continue
		}
		rest = args[i:]
		return
	}
	return
}

func main() {
	repoFlag, urlFlag, rest := parseGlobalPrefix(os.Args[1:])
	if len(rest) == 0 || rest[0] == "-h" || rest[0] == "--help" || rest[0] == "help" {
		emitJSON(map[string]any{
			"ok": true,
			"commands": []string{
				"status", "telemetry", "params", "quality", "speed",
				"start", "close", "release", "reconnect",
				"snapshot", "record", "move", "trajectory", "stop",
				"dock", "undock", "wake", "sleep", "toggle", "panel",
			},
			"usage": "ebo [--repo PATH] [--url URL] <command> [options]",
		}, 0)
	}

	cmd := strings.ToLower(rest[0])
	subArgs := rest[1:]
	app := initApp(repoFlag, urlFlag)

	switch cmd {
	case "status":
		inf, sc, err := app.getInfo(3 * time.Second)
		if err != nil {
			if sc == http.StatusUnauthorized {
				fail("bridge rejected credentials (HTTP 401)", map[string]any{"running": true, "url": app.baseURL})
			}
			emitJSON(map[string]any{
				"ok":      true,
				"running": false,
				"url":     app.baseURL,
			}, 0)
		}
		emitJSON(map[string]any{
			"ok":      true,
			"running": true,
			"url":     app.baseURL,
			"info":    inf,
		}, 0)

	case "start":
		fs := flag.NewFlagSet("start", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		mode := fs.String("mode", "native", "backend mode: native or wsl")
		distro := fs.String("distro", "Ubuntu-22.04", "WSL distro when --mode wsl")
		idleSec := fs.Int("idle-release", 0, "seconds of inactivity before auto-releasing robot session (0 = disabled)")
		if err := fs.Parse(reorderFlags(subArgs, nil)); err != nil {
			fail(err.Error(), nil)
		}
		if *mode != "native" && *mode != "wsl" {
			fail("mode must be 'native' or 'wsl'", nil)
		}
		if *mode == "wsl" {
			if err := app.startWSLMode(*distro); err != nil {
				fail(err.Error(), nil)
			}
			inf, _, err := app.getInfo(5 * time.Second)
			if err != nil {
				fail("WSL bridge started but /info unreachable: "+err.Error(), nil)
			}
			emitJSON(map[string]any{"ok": true, "started": true, "mode": "wsl", "url": app.baseURL, "info": inf}, 0)
		}
		// Native mode: if already running, return current info unless caller explicitly stops first
		if inf, _, err := app.getInfo(1500 * time.Millisecond); err == nil && inf != nil {
			if inf.Paused {
				_, _, _ = app.doHTTP(http.MethodPost, "/connection/start", nil, 5*time.Second)
				time.Sleep(800 * time.Millisecond)
				if i2, _, e2 := app.getInfo(2 * time.Second); e2 == nil {
					inf = i2
				}
			}
			emitJSON(map[string]any{"ok": true, "already_running": true, "url": app.baseURL, "info": inf}, 0)
		}
		if err := app.startNativeDaemon(*idleSec); err != nil {
			fail(err.Error(), nil)
		}
		var inf *bridgeInfo
		var lastErr error
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			time.Sleep(350 * time.Millisecond)
			inf, _, lastErr = app.getInfo(2 * time.Second)
			if lastErr == nil && inf != nil && inf.Connected {
				break
			}
		}
		if inf == nil {
			fail("native bridge did not respond within 15s: "+fmt.Sprint(lastErr), nil)
		}
		emitJSON(map[string]any{"ok": true, "started": true, "mode": "native", "url": app.baseURL, "info": inf}, 0)

	case "close":
		inf, _, err := app.getInfo(2 * time.Second)
		if err != nil || inf == nil {
			emitJSON(map[string]any{"ok": true, "was_running": false, "closed": true}, 0)
		}
		_, _, _ = app.doHTTP(http.MethodPost, "/connection/stop", nil, 4*time.Second)
		time.Sleep(150 * time.Millisecond)
		sc, _, _ := app.doHTTP(http.MethodPost, "/shutdown", nil, 4*time.Second)
		closed := false
		if sc == http.StatusOK {
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				time.Sleep(200 * time.Millisecond)
				if _, _, e := app.getInfo(800 * time.Millisecond); e != nil {
					closed = true
					break
				}
			}
		}
		if !closed && runtime.GOOS == "windows" {
			stopScript := filepath.Join(app.repoRoot, "scripts", "stop_bridge.ps1")
			if _, stErr := os.Stat(stopScript); stErr == nil {
				c := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", stopScript, "-Mode", "all", "-Quiet")
				configureDetached(c)
				_ = c.Run()
				time.Sleep(300 * time.Millisecond)
				if _, _, e := app.getInfo(800 * time.Millisecond); e != nil {
					closed = true
				}
			}
		}
		if !closed {
			fail("bridge did not exit cleanly within timeout", nil)
		}
		emitJSON(map[string]any{"ok": true, "was_running": true, "closed": true}, 0)

	case "release":
		inf, _, err := app.getInfo(2 * time.Second)
		if err != nil || inf == nil {
			emitJSON(map[string]any{"ok": true, "running": false, "paused": true}, 0)
		}
		sc, raw, err := app.doHTTP(http.MethodPost, "/connection/stop", nil, 5*time.Second)
		if err != nil || sc != http.StatusOK {
			fail(fmt.Sprintf("release failed (HTTP %d): %v %s", sc, err, strings.TrimSpace(string(raw))), nil)
		}
		emitJSON(map[string]any{"ok": true, "paused": true}, 0)

	case "reconnect":
		inf, started, err := app.ensureReady(defaultAutoIdleSec)
		if err != nil {
			fail(err.Error(), map[string]any{"auto_started": started, "info": inf})
		}
		emitJSON(map[string]any{"ok": true, "auto_started": started, "info": inf}, 0)

	case "snapshot":
		fs := flag.NewFlagSet("snapshot", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		output := fs.String("output", "", "absolute output .jpg path")
		fresh := fs.Bool("fresh", true, "wait for a new video frame after request starts")
		wake := fs.Bool("wake", false, "wake robot automatically if currently sleeping")
		if err := fs.Parse(reorderFlags(subArgs, map[string]bool{"fresh": true, "wake": true})); err != nil {
			fail(err.Error(), nil)
		}
		outPath := strings.TrimSpace(*output)
		if outPath == "" && fs.NArg() > 0 {
			outPath = strings.TrimSpace(fs.Arg(0))
		}
		if outPath == "" {
			fail("snapshot requires an absolute output path (--output <path> or positional <path>)", nil)
		}
		if !filepath.IsAbs(outPath) {
			fail(fmt.Sprintf("snapshot output path must be absolute, got %q", outPath), nil)
		}
		inf, started, err := app.ensureReady(defaultAutoIdleSec)
		if err != nil {
			fail(err.Error(), map[string]any{"auto_started": started, "info": inf})
		}
		snap, err := app.captureSnapshot(outPath, *fresh, *wake)
		if err != nil {
			latest, _, _ := app.getInfo(2 * time.Second)
			fail(err.Error(), map[string]any{"auto_started": started, "info": latest})
		}
		latest, _, _ := app.getInfo(2 * time.Second)
		emitJSON(map[string]any{
			"ok":           true,
			"auto_started": started,
			"snapshot":     snap,
			"info":         latest,
		}, 0)

	case "wake":
		inf, started, err := app.ensureReady(defaultAutoIdleSec)
		if err != nil {
			fail(err.Error(), map[string]any{"auto_started": started, "info": inf})
		}
		sc, raw, err := app.doHTTP(http.MethodPost, "/action/wake", nil, 6*time.Second)
		if err != nil || sc != http.StatusOK {
			fail(fmt.Sprintf("wake failed (HTTP %d): %v %s", sc, err, strings.TrimSpace(string(raw))), nil)
		}
		deadline := time.Now().Add(7 * time.Second)
		for time.Now().Before(deadline) {
			time.Sleep(300 * time.Millisecond)
			if i2, _, e2 := app.getInfo(2 * time.Second); e2 == nil && i2 != nil {
				inf = i2
				if inf.Awake {
					break
				}
			}
		}
		emitJSON(map[string]any{"ok": inf.Awake, "action": "wake", "auto_started": started, "info": inf}, func() int {
			if inf.Awake {
				return 0
			}
			return 1
		}())

	case "sleep":
		inf, started, err := app.ensureReady(defaultAutoIdleSec)
		if err != nil {
			fail(err.Error(), map[string]any{"auto_started": started, "info": inf})
		}
		sc, raw, err := app.doHTTP(http.MethodPost, "/action/sleep", nil, 6*time.Second)
		if err != nil || sc != http.StatusOK {
			fail(fmt.Sprintf("sleep failed (HTTP %d): %v %s", sc, err, strings.TrimSpace(string(raw))), nil)
		}
		var resp map[string]any
		_ = json.Unmarshal(raw, &resp)
		if okv, _ := resp["ok"].(bool); !okv {
			fail("robot did not confirm sleep command", map[string]any{"response": resp})
		}
		emitJSON(map[string]any{"ok": true, "action": "sleep", "auto_started": started}, 0)

	case "move":
		fs := flag.NewFlagSet("move", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		ly := fs.Float64("ly", 0.0, "forward(+)/backward(-) speed")
		rx := fs.Float64("rx", 0.0, "right(+)/left(-) turn speed")
		dur := fs.Float64("duration", 0.4, "duration in seconds")
		maxDur := fs.Float64("max-duration", defaultSafeMaxDur, "safety ceiling for duration (up to 5.0)")
		maxSpd := fs.Float64("max-speed", defaultSafeMaxSpeed, "safety ceiling for speed (up to 1.0)")
		detectStall := fs.Bool("detect-stall", false, "compare pre/post frame luma MAD to detect obstacle/ToF stall")
		output := fs.String("output", "", "optional absolute .jpg path to capture after move settles")
		settleMs := fs.Int("settle-ms", 350, "milliseconds to wait after move before optional snapshot")
		if err := fs.Parse(reorderFlags(subArgs, map[string]bool{"detect-stall": true})); err != nil {
			fail(err.Error(), nil)
		}
		if *ly == 0 && *rx == 0 {
			fail("move requires non-zero --ly or --rx (use 'stop' to brake)", nil)
		}
		if *output != "" && !filepath.IsAbs(*output) {
			fail(fmt.Sprintf("--output path must be absolute, got %q", *output), nil)
		}
		durCap := clampVal(*maxDur, 0.05, hardMaxDur)
		spdCap := clampVal(*maxSpd, 0.1, hardMaxSpeed)
		clampedLY := clampVal(*ly, -spdCap, spdCap)
		clampedRX := clampVal(*rx, -spdCap, spdCap)
		clampedDur := clampVal(*dur, 0.05, durCap)

		inf, started, err := app.ensureReady(defaultAutoIdleSec)
		if err != nil {
			fail(err.Error(), map[string]any{"auto_started": started, "info": inf})
		}
		sc, raw, err := app.doHTTP(http.MethodPost, "/move", map[string]any{
			"ly": clampedLY, "rx": clampedRX, "duration": clampedDur, "detect_stall": *detectStall,
		}, time.Duration(clampedDur*1000+12000)*time.Millisecond)
		if err != nil || sc != http.StatusOK {
			fail(fmt.Sprintf("move failed (HTTP %d): %v %s", sc, err, strings.TrimSpace(string(raw))), nil)
		}
		var moveResp map[string]any
		_ = json.Unmarshal(raw, &moveResp)
		if okv, present := moveResp["ok"].(bool); present && !okv {
			fail("robot did not confirm move command", map[string]any{"response": moveResp})
		}
		res := map[string]any{
			"ok":           true,
			"auto_started": started,
			"command": map[string]any{
				"ly":           clampedLY,
				"rx":           clampedRX,
				"duration":     clampedDur,
				"detect_stall": *detectStall,
			},
		}
		for _, k := range []string{"acked_frames", "sent_frames", "aborted", "visual_change_mad", "possible_stall"} {
			if v, ok := moveResp[k]; ok {
				res[k] = v
			}
		}
		if *output != "" {
			if *settleMs > 0 {
				time.Sleep(time.Duration(*settleMs) * time.Millisecond)
			}
			snap, sErr := app.captureSnapshot(*output, true, false)
			if sErr != nil {
				res["snapshot_error"] = sErr.Error()
			} else {
				res["snapshot"] = snap
			}
		}
		if latest, _, e2 := app.getInfo(2 * time.Second); e2 == nil {
			res["info"] = latest
		}
		emitJSON(res, 0)

	case "stop":
		inf, _, err := app.getInfo(2 * time.Second)
		if err != nil || inf == nil {
			emitJSON(map[string]any{"ok": true, "running": false, "stopped": true}, 0)
		}
		sc, raw, err := app.doHTTP(http.MethodPost, "/stop", nil, 5*time.Second)
		if err != nil || sc != http.StatusOK {
			fail(fmt.Sprintf("stop failed (HTTP %d): %v %s", sc, err, strings.TrimSpace(string(raw))), nil)
		}
		var stopResp map[string]any
		_ = json.Unmarshal(raw, &stopResp)
		if okv, present := stopResp["ok"].(bool); present && !okv {
			fail("robot did not confirm stop command", map[string]any{"response": stopResp})
		}
		emitJSON(map[string]any{"ok": true, "stopped": true}, 0)

	case "undock":
		fs := flag.NewFlagSet("undock", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		output := fs.String("output", "", "optional absolute .jpg path after undock")
		settleMs := fs.Int("settle-ms", 450, "milliseconds to wait before optional snapshot")
		if err := fs.Parse(reorderFlags(subArgs, nil)); err != nil {
			fail(err.Error(), nil)
		}
		if *output != "" && !filepath.IsAbs(*output) {
			fail(fmt.Sprintf("--output path must be absolute, got %q", *output), nil)
		}
		inf, started, err := app.ensureReady(defaultAutoIdleSec)
		if err != nil {
			fail(err.Error(), map[string]any{"auto_started": started, "info": inf})
		}
		sc, raw, err := app.doHTTP(http.MethodPost, "/action/undock", nil, 8*time.Second)
		if err != nil || sc != http.StatusOK {
			fail(fmt.Sprintf("undock failed (HTTP %d): %v %s", sc, err, strings.TrimSpace(string(raw))), nil)
		}
		var undockResp map[string]any
		_ = json.Unmarshal(raw, &undockResp)
		if okv, present := undockResp["ok"].(bool); present && !okv {
			fail("robot did not confirm undock command", map[string]any{"response": undockResp})
		}
		res := map[string]any{"ok": true, "action": "undock", "auto_started": started}
		if v, ok := undockResp["acked_frames"]; ok {
			res["acked_frames"] = v
		}
		if *output != "" {
			if *settleMs > 0 {
				time.Sleep(time.Duration(*settleMs) * time.Millisecond)
			}
			if snap, sErr := app.captureSnapshot(*output, true, false); sErr != nil {
				res["snapshot_error"] = sErr.Error()
			} else {
				res["snapshot"] = snap
			}
		}
		if latest, _, e2 := app.getInfo(2 * time.Second); e2 == nil {
			res["info"] = latest
		}
		emitJSON(res, 0)

	case "dock":
		fs := flag.NewFlagSet("dock", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		waitDock := fs.Bool("wait", false, "poll until charging state confirms robot docked")
		timeoutSec := fs.Int("timeout", 45, "max seconds to wait when --wait is enabled")
		output := fs.String("output", "", "optional absolute .jpg path captured after dock")
		if err := fs.Parse(reorderFlags(subArgs, map[string]bool{"wait": true})); err != nil {
			fail(err.Error(), nil)
		}
		if *output != "" && !filepath.IsAbs(*output) {
			fail(fmt.Sprintf("--output path must be absolute, got %q", *output), nil)
		}
		inf, started, err := app.ensureReady(defaultAutoIdleSec)
		if err != nil {
			fail(err.Error(), map[string]any{"auto_started": started, "info": inf})
		}
		t0 := time.Now()
		sc, raw, err := app.doHTTP(http.MethodPost, "/action/dock", nil, 10*time.Second)
		if err != nil || sc != http.StatusOK {
			fail(fmt.Sprintf("dock failed (HTTP %d): %v %s", sc, err, strings.TrimSpace(string(raw))), nil)
		}
		var dockResp map[string]any
		_ = json.Unmarshal(raw, &dockResp)
		if okv, present := dockResp["ok"].(bool); present && !okv {
			fail("robot did not confirm dock command", map[string]any{"response": dockResp})
		}
		res := map[string]any{"ok": true, "action": "dock", "auto_started": started}
		if v, ok := dockResp["acked_frames"]; ok {
			res["acked_frames"] = v
		}
		if *waitDock {
			docked := false
			deadline := time.Now().Add(time.Duration(max(5, *timeoutSec)) * time.Second)
			for time.Now().Before(deadline) {
				time.Sleep(1500 * time.Millisecond)
				if i2, _, e2 := app.getInfo(3 * time.Second); e2 == nil && i2 != nil {
					inf = i2
					if time.Since(t0) >= 3*time.Second && inf.Charge > 0 {
						docked = true
						break
					}
				}
			}
			res["docked"] = docked
			res["elapsed_sec"] = math.Round(time.Since(t0).Seconds()*10) / 10
			if !docked {
				res["ok"] = false
				res["error"] = fmt.Sprintf("robot did not reach charging state within %ds", *timeoutSec)
			}
		}
		if *output != "" {
			if snap, sErr := app.captureSnapshot(*output, true, false); sErr != nil {
				res["snapshot_error"] = sErr.Error()
			} else {
				res["snapshot"] = snap
			}
		}
		if latest, _, e2 := app.getInfo(2 * time.Second); e2 == nil {
			res["info"] = latest
		}
		code := 0
		if okv, _ := res["ok"].(bool); !okv {
			code = 1
		}
		emitJSON(res, code)

	case "toggle":
		fs := flag.NewFlagSet("toggle", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		output := fs.String("output", "", "optional absolute .jpg path after toggle")
		settleMs := fs.Int("settle-ms", -1, "milliseconds to wait before optional snapshot (default 3500 for night, 400 otherwise)")
		if err := fs.Parse(reorderFlags(subArgs, nil)); err != nil {
			fail(err.Error(), nil)
		}
		if fs.NArg() < 2 {
			fail("usage: ebo toggle <eyes|night|avoid|fall|patrol> <on|off> [--output <abs_path>]", nil)
		}
		feat := strings.ToLower(fs.Arg(0))
		state := strings.ToLower(fs.Arg(1))
		validFeats := map[string]bool{"eyes": true, "night": true, "avoid": true, "fall": true, "patrol": true}
		if !validFeats[feat] {
			fail("feature must be one of: eyes, night, avoid, fall, patrol", nil)
		}
		if state != "on" && state != "off" {
			fail("state must be 'on' or 'off'", nil)
		}
		if *output != "" && !filepath.IsAbs(*output) {
			fail(fmt.Sprintf("--output path must be absolute, got %q", *output), nil)
		}
		inf, started, err := app.ensureReady(defaultAutoIdleSec)
		if err != nil {
			fail(err.Error(), map[string]any{"auto_started": started, "info": inf})
		}
		actionName := feat + "_" + state
		sc, raw, err := app.doHTTP(http.MethodPost, "/action/"+actionName, nil, 6*time.Second)
		if err != nil || sc != http.StatusOK {
			fail(fmt.Sprintf("toggle %s failed (HTTP %d): %v %s", actionName, sc, err, strings.TrimSpace(string(raw))), nil)
		}
		var resp map[string]any
		_ = json.Unmarshal(raw, &resp)
		if okv, _ := resp["ok"].(bool); !okv {
			fail(fmt.Sprintf("robot did not confirm %s", actionName), map[string]any{"response": resp})
		}
		res := map[string]any{"ok": true, "action": actionName, "auto_started": started}
		if *output != "" {
			waitMs := *settleMs
			if waitMs < 0 {
				if feat == "night" {
					waitMs = 3500
				} else {
					waitMs = 400
				}
			}
			if waitMs > 0 {
				time.Sleep(time.Duration(waitMs) * time.Millisecond)
			}
			if snap, sErr := app.captureSnapshot(*output, true, false); sErr != nil {
				res["snapshot_error"] = sErr.Error()
			} else {
				res["snapshot"] = snap
			}
		}
		emitJSON(res, 0)

	case "telemetry":
		fs := flag.NewFlagSet("telemetry", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		connect := fs.Bool("connect", false, "auto-start/reconnect bridge if not running")
		if err := fs.Parse(reorderFlags(subArgs, map[string]bool{"connect": true})); err != nil {
			fail(err.Error(), nil)
		}
		if *connect {
			if inf, started, err := app.ensureReady(defaultAutoIdleSec); err != nil {
				fail(err.Error(), map[string]any{"auto_started": started, "info": inf})
			}
		}
		sc, raw, err := app.doHTTP(http.MethodGet, "/telemetry", nil, 5*time.Second)
		if err != nil {
			emitJSON(map[string]any{"ok": true, "running": false, "url": app.baseURL}, 0)
		}
		if sc != http.StatusOK {
			fail(fmt.Sprintf("telemetry HTTP %d: %s", sc, strings.TrimSpace(string(raw))), nil)
		}
		var resp map[string]any
		if err := json.Unmarshal(raw, &resp); err != nil {
			fail("invalid /telemetry json: "+err.Error(), nil)
		}
		resp["running"] = true
		emitJSON(resp, 0)

	case "params":
		fs := flag.NewFlagSet("params", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		refresh := fs.Bool("refresh", true, "actively query robot parameters over RDT")
		keys := fs.String("keys", "", "optional comma-separated param keys to query")
		if err := fs.Parse(reorderFlags(subArgs, map[string]bool{"refresh": true})); err != nil {
			fail(err.Error(), nil)
		}
		inf, started, err := app.ensureReady(defaultAutoIdleSec)
		if err != nil {
			fail(err.Error(), map[string]any{"auto_started": started, "info": inf})
		}
		path := "/params"
		var qs []string
		if *refresh {
			qs = append(qs, "refresh=1")
		}
		if strings.TrimSpace(*keys) != "" {
			qs = append(qs, "keys="+strings.TrimSpace(*keys))
		}
		if len(qs) > 0 {
			path += "?" + strings.Join(qs, "&")
		}
		sc, raw, err := app.doHTTP(http.MethodGet, path, nil, 10*time.Second)
		if err != nil || sc != http.StatusOK {
			fail(fmt.Sprintf("params failed (HTTP %d): %v %s", sc, err, strings.TrimSpace(string(raw))), nil)
		}
		var resp map[string]any
		_ = json.Unmarshal(raw, &resp)
		resp["auto_started"] = started
		emitJSON(resp, 0)

	case "quality":
		fs := flag.NewFlagSet("quality", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		output := fs.String("output", "", "optional absolute .jpg path captured after quality switch")
		if err := fs.Parse(reorderFlags(subArgs, nil)); err != nil {
			fail(err.Error(), nil)
		}
		if *output != "" && !filepath.IsAbs(*output) {
			fail(fmt.Sprintf("--output path must be absolute, got %q", *output), nil)
		}
		inf, started, err := app.ensureReady(defaultAutoIdleSec)
		if err != nil {
			fail(err.Error(), map[string]any{"auto_started": started, "info": inf})
		}
		action := "get"
		preset := ""
		if fs.NArg() >= 1 {
			a0 := strings.ToLower(strings.TrimSpace(fs.Arg(0)))
			switch a0 {
			case "get", "status":
				action = "get"
			case "set":
				action = "set"
				if fs.NArg() < 2 {
					fail("usage: ebo quality set <1080p|480p|480p_low> [--output <abs_path>]", nil)
				}
				preset = strings.ToLower(strings.TrimSpace(fs.Arg(1)))
			default:
				action = "set"
				preset = a0
			}
		}
		if action == "get" {
			sc, raw, err := app.doHTTP(http.MethodGet, "/quality?refresh=1", nil, 8*time.Second)
			if err != nil || sc != http.StatusOK {
				fail(fmt.Sprintf("quality get failed (HTTP %d): %v %s", sc, err, strings.TrimSpace(string(raw))), nil)
			}
			var resp map[string]any
			_ = json.Unmarshal(raw, &resp)
			resp["auto_started"] = started
			emitJSON(resp, 0)
		}
		sc, raw, err := app.doHTTP(http.MethodPost, "/quality", map[string]any{"preset": preset}, 10*time.Second)
		if err != nil || sc != http.StatusOK {
			fail(fmt.Sprintf("quality set failed (HTTP %d): %v %s", sc, err, strings.TrimSpace(string(raw))), nil)
		}
		var resp map[string]any
		_ = json.Unmarshal(raw, &resp)
		if okv, present := resp["ok"].(bool); present && !okv {
			fail("robot rejected quality switch", map[string]any{"response": resp})
		}
		resp["auto_started"] = started
		if *output != "" {
			if snap, sErr := app.captureSnapshot(*output, true, false); sErr != nil {
				resp["snapshot_error"] = sErr.Error()
			} else {
				resp["snapshot"] = snap
			}
		}
		emitJSON(resp, 0)

	case "speed":
		fs := flag.NewFlagSet("speed", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		if err := fs.Parse(reorderFlags(subArgs, nil)); err != nil {
			fail(err.Error(), nil)
		}
		inf, started, err := app.ensureReady(defaultAutoIdleSec)
		if err != nil {
			fail(err.Error(), map[string]any{"auto_started": started, "info": inf})
		}
		action := "get"
		valStr := ""
		if fs.NArg() >= 1 {
			a0 := strings.ToLower(strings.TrimSpace(fs.Arg(0)))
			if a0 == "get" || a0 == "status" {
				action = "get"
			} else if a0 == "set" {
				action = "set"
				if fs.NArg() < 2 {
					fail("usage: ebo speed set <1..100|slow|medium|fast>", nil)
				}
				valStr = strings.TrimSpace(fs.Arg(1))
			} else {
				action = "set"
				valStr = a0
			}
		}
		if action == "get" {
			sc, raw, err := app.doHTTP(http.MethodGet, "/speed", nil, 6*time.Second)
			if err != nil || sc != http.StatusOK {
				fail(fmt.Sprintf("speed get failed (HTTP %d): %v %s", sc, err, strings.TrimSpace(string(raw))), nil)
			}
			var resp map[string]any
			_ = json.Unmarshal(raw, &resp)
			resp["auto_started"] = started
			emitJSON(resp, 0)
		}
		body := map[string]any{}
		if n, err := strconv.Atoi(valStr); err == nil {
			body["level"] = n
		} else {
			body["preset"] = valStr
		}
		sc, raw, err := app.doHTTP(http.MethodPost, "/speed", body, 8*time.Second)
		if err != nil || sc != http.StatusOK {
			fail(fmt.Sprintf("speed set failed (HTTP %d): %v %s", sc, err, strings.TrimSpace(string(raw))), nil)
		}
		var resp map[string]any
		_ = json.Unmarshal(raw, &resp)
		resp["auto_started"] = started
		emitJSON(resp, 0)

	case "record":
		if len(subArgs) == 0 {
			fail("usage: ebo record <start|stop|status|marker|discard|verify> [options]", nil)
		}
		sub := strings.ToLower(strings.TrimSpace(subArgs[0]))
		restRec := subArgs[1:]
		switch sub {
		case "status":
			sc, raw, err := app.doHTTP(http.MethodGet, "/record/status", nil, 4*time.Second)
			if err != nil {
				emitJSON(map[string]any{"ok": true, "running": false, "recording": map[string]any{"active": false}}, 0)
			}
			if sc != http.StatusOK {
				fail(fmt.Sprintf("record status HTTP %d: %s", sc, strings.TrimSpace(string(raw))), nil)
			}
			var resp map[string]any
			_ = json.Unmarshal(raw, &resp)
			resp["running"] = true
			emitJSON(resp, 0)
		case "stop":
			fs := flag.NewFlagSet("record stop", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			discard := fs.Bool("discard", false, "mark episode as discarded when stopping")
			reason := fs.String("reason", "", "optional discard reason")
			if err := fs.Parse(reorderFlags(restRec, map[string]bool{"discard": true})); err != nil {
				fail(err.Error(), nil)
			}
			sc, raw, err := app.doHTTP(http.MethodPost, "/record/stop", map[string]any{
				"discard": *discard,
				"reason":  strings.TrimSpace(*reason),
			}, 20*time.Second)
			if err != nil {
				fail("record stop failed: "+err.Error(), nil)
			}
			if sc != http.StatusOK {
				fail(fmt.Sprintf("record stop HTTP %d: %s", sc, strings.TrimSpace(string(raw))), nil)
			}
			var resp map[string]any
			_ = json.Unmarshal(raw, &resp)
			emitJSON(resp, 0)
		case "marker":
			fs := flag.NewFlagSet("record marker", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			label := fs.String("label", "", "short marker label (e.g. bump, turn, carpet)")
			note := fs.String("note", "", "optional detail note")
			if err := fs.Parse(reorderFlags(restRec, nil)); err != nil {
				fail(err.Error(), nil)
			}
			lbl := strings.TrimSpace(*label)
			if lbl == "" && fs.NArg() > 0 {
				lbl = strings.TrimSpace(fs.Arg(0))
			}
			if lbl == "" {
				lbl = "mark"
			}
			sc, raw, err := app.doHTTP(http.MethodPost, "/record/marker", map[string]any{
				"label":  lbl,
				"note":   strings.TrimSpace(*note),
				"source": "cli",
			}, 5*time.Second)
			if err != nil || sc != http.StatusOK {
				fail(fmt.Sprintf("record marker failed (HTTP %d): %v %s", sc, err, strings.TrimSpace(string(raw))), nil)
			}
			var resp map[string]any
			_ = json.Unmarshal(raw, &resp)
			emitJSON(resp, 0)
		case "discard":
			fs := flag.NewFlagSet("record discard", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			reason := fs.String("reason", "", "optional discard reason")
			undo := fs.Bool("undo", false, "clear discarded flag on current or last episode")
			if err := fs.Parse(reorderFlags(restRec, map[string]bool{"undo": true})); err != nil {
				fail(err.Error(), nil)
			}
			sc, raw, err := app.doHTTP(http.MethodPost, "/record/discard", map[string]any{
				"discarded": !*undo,
				"reason":    strings.TrimSpace(*reason),
			}, 5*time.Second)
			if err != nil || sc != http.StatusOK {
				fail(fmt.Sprintf("record discard failed (HTTP %d): %v %s", sc, err, strings.TrimSpace(string(raw))), nil)
			}
			var resp map[string]any
			_ = json.Unmarshal(raw, &resp)
			emitJSON(resp, 0)
		case "verify":
			fs := flag.NewFlagSet("record verify", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			dirFlag := fs.String("dir", "", "absolute path to episode directory")
			if err := fs.Parse(reorderFlags(restRec, nil)); err != nil {
				fail(err.Error(), nil)
			}
			epDir := strings.TrimSpace(*dirFlag)
			if epDir == "" && fs.NArg() > 0 {
				epDir = strings.TrimSpace(fs.Arg(0))
			}
			if epDir == "" {
				fail("usage: ebo record verify <episode_dir>", nil)
			}
			if !filepath.IsAbs(epDir) {
				if abs, err := filepath.Abs(epDir); err == nil {
					epDir = abs
				}
			}
			rep := verifyEpisodeDir(epDir, app.repoRoot)
			code := 0
			if okv, _ := rep["ok"].(bool); !okv {
				code = 1
			}
			emitJSON(rep, code)
		case "start":
			fs := flag.NewFlagSet("record start", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			epDirFlag := fs.String("dir", "", "optional absolute episode directory path (defaults to local/recordings/ep-...)")
			tag := fs.String("tag", "", "optional short scene/session tag")
			notes := fs.String("notes", "", "optional free-text notes recorded in manifest.json")
			audio := fs.Bool("audio", true, "capture decoupled lossless 8 kHz WAV audio track")
			maxDur := fs.Int("max-duration", 300, "maximum recording duration in seconds (5..3600)")
			if err := fs.Parse(reorderFlags(restRec, map[string]bool{"audio": true})); err != nil {
				fail(err.Error(), nil)
			}
			epDir := strings.TrimSpace(*epDirFlag)
			if epDir == "" && fs.NArg() > 0 {
				epDir = strings.TrimSpace(fs.Arg(0))
			}
			if epDir != "" && !filepath.IsAbs(epDir) {
				fail(fmt.Sprintf("record --dir must be absolute, got %q", epDir), nil)
			}
			inf, started, err := app.ensureReady(defaultAutoIdleSec)
			if err != nil {
				fail(err.Error(), map[string]any{"auto_started": started, "info": inf})
			}
			// Wait for first IDR keyframe right after fresh startup/reconnect (up to 5.2s for 1080p GOP)
			inf = app.waitForFirstKeyframe(inf)
			sc, raw, err := app.doHTTP(http.MethodPost, "/record/start", map[string]any{
				"episode_dir":      epDir,
				"tag":              strings.TrimSpace(*tag),
				"notes":            strings.TrimSpace(*notes),
				"audio":            *audio,
				"max_duration_sec": *maxDur,
			}, 10*time.Second)
			if err != nil || sc != http.StatusOK {
				fail(fmt.Sprintf("record start failed (HTTP %d): %v %s", sc, err, strings.TrimSpace(string(raw))), nil)
			}
			var resp map[string]any
			_ = json.Unmarshal(raw, &resp)
			resp["auto_started"] = started
			if inf != nil {
				resp["dynamics_snapshot"] = map[string]any{
					"quality": inf.Quality,
					"params":  inf.Params,
				}
			}
			emitJSON(resp, 0)
		default:
			fail("usage: ebo record <start|stop|status|marker|discard|verify> [options]", nil)
		}

	case "trajectory":
		fs := flag.NewFlagSet("trajectory", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		stepsSpec := fs.String("steps", "", "PowerShell-safe compact steps 'ly:rx:dur,ly:rx:dur' (e.g. '0.3:0:0.6,0:0.35:0.5')")
		segsJSON := fs.String("segments", "", `JSON array of segments, e.g. '[{"ly":0.35,"rx":0,"duration":0.8}]'`)
		segsFile := fs.String("segments-file", "", "path to JSON file containing segments array")
		maxSpd := fs.Float64("max-speed", defaultSafeMaxSpeed, "safety ceiling for speed (up to 1.0)")
		maxTotal := fs.Float64("max-total-duration", 15.0, "safety ceiling for total duration (up to 20.0)")
		detectStall := fs.Bool("detect-stall", true, "compare pre/post frame MAD to detect obstacle/ToF stall")
		output := fs.String("output", "", "optional absolute .jpg path after trajectory settles")
		settleMs := fs.Int("settle-ms", 350, "milliseconds to wait before optional snapshot")
		if err := fs.Parse(reorderFlags(subArgs, map[string]bool{"detect-stall": true})); err != nil {
			fail(err.Error(), nil)
		}
		if *output != "" && !filepath.IsAbs(*output) {
			fail(fmt.Sprintf("--output path must be absolute, got %q", *output), nil)
		}
		segs, parseErr := parseTrajectoryInput(*stepsSpec, *segsJSON, *segsFile, fs.Args())
		if parseErr != nil {
			fail(parseErr.Error(), nil)
		}
		spdCap := clampVal(*maxSpd, 0.1, hardMaxSpeed)
		totCap := clampVal(*maxTotal, 0.1, 20.0)
		var totalDur float64
		for i := range segs {
			segs[i].LY = clampVal(segs[i].LY, -spdCap, spdCap)
			segs[i].RX = clampVal(segs[i].RX, -spdCap, spdCap)
			segs[i].Duration = clampVal(segs[i].Duration, 0.05, hardMaxDur)
			totalDur += segs[i].Duration
		}
		if totalDur > totCap {
			fail(fmt.Sprintf("trajectory total duration %.2fs exceeds cap %.2fs", totalDur, totCap), nil)
		}
		inf, started, err := app.ensureReady(defaultAutoIdleSec)
		if err != nil {
			fail(err.Error(), map[string]any{"auto_started": started, "info": inf})
		}
		sc, raw, err := app.doHTTP(http.MethodPost, "/trajectory", map[string]any{
			"segments":     segs,
			"detect_stall": *detectStall,
		}, time.Duration(totalDur*1000+15000)*time.Millisecond)
		if err != nil || sc != http.StatusOK {
			fail(fmt.Sprintf("trajectory failed (HTTP %d): %v %s", sc, err, strings.TrimSpace(string(raw))), nil)
		}
		var resp map[string]any
		_ = json.Unmarshal(raw, &resp)
		if okv, present := resp["ok"].(bool); present && !okv {
			fail("robot did not confirm trajectory", map[string]any{"response": resp})
		}
		resp["auto_started"] = started
		if *output != "" {
			if *settleMs > 0 {
				time.Sleep(time.Duration(*settleMs) * time.Millisecond)
			}
			if snap, sErr := app.captureSnapshot(*output, true, false); sErr != nil {
				resp["snapshot_error"] = sErr.Error()
			} else {
				resp["snapshot"] = snap
			}
		}
		if latest, _, e2 := app.getInfo(2 * time.Second); e2 == nil {
			resp["info"] = latest
		}
		emitJSON(resp, 0)

	case "panel":
		inf, _, err := app.getInfo(2 * time.Second)
		out := map[string]any{
			"ok":      true,
			"running": err == nil && inf != nil,
			"web_url": app.baseURL + "/",
			"note":    "Basic Auth credentials are stored in config/bridge_access.json and never printed",
		}
		if inf != nil {
			out["backend"] = inf.Backend
			out["rtsp_url"] = inf.RTSP
			out["connected"] = inf.Connected
			out["paused"] = inf.Paused
		}
		emitJSON(out, 0)

	default:
		fail("unknown command: "+cmd, map[string]any{
			"commands": []string{
				"status", "telemetry", "params", "quality", "speed",
				"start", "close", "release", "reconnect",
				"snapshot", "record", "move", "trajectory", "stop",
				"dock", "undock", "wake", "sleep", "toggle", "panel",
			},
		})
	}
}
