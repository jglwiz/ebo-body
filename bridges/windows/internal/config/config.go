package config

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Config holds runtime settings loaded from config/bridge.env and environment overrides.
// Secret values (UID, AuthKey, Identity, Token, passwords) must never be printed or logged.
type Config struct {
	RepoRoot string

	// Required robot credentials (4 plain strings; no EBO_LICENSE or binary vendor files needed)
	UID      string
	AuthKey  string
	Identity string
	Token    string

	// HTTP / Web panel settings
	BindHost       string
	Port           int
	WebUser        string
	WebPass        string
	Name           string
	IdleReleaseSec int

	// Media / Streaming settings
	StreamUser    string
	StreamPass    string
	RTSPPort      int
	WebRTCPort    int
	Go2RTCApiPort int
	LocalIP       string
	RobotIP       string
	LANSubnet     string
	FFmpegBin     string
	Go2RTCBin     string
}

func FindRepoRoot(explicit string) string {
	if explicit != "" {
		if abs, err := filepath.Abs(explicit); err == nil {
			return abs
		}
		return explicit
	}
	// Walk upward from CWD, then from executable directory, looking for web/ebo.html or config/
	starts := []string{}
	if wd, err := os.Getwd(); err == nil {
		starts = append(starts, wd)
	}
	if exe, err := os.Executable(); err == nil {
		starts = append(starts, filepath.Dir(exe))
	}
	for _, start := range starts {
		cur := start
		for i := 0; i < 6; i++ {
			if _, err := os.Stat(filepath.Join(cur, "web", "ebo.html")); err == nil {
				return cur
			}
			if _, err := os.Stat(filepath.Join(cur, "config", "bridge.env.example")); err == nil {
				return cur
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	if wd, err := os.Getwd(); err == nil {
		return wd
	}
	return "."
}

func parseEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	m := make(map[string]string)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		v = strings.Trim(v, `"'`)
		m[k] = v
	}
	return m, sc.Err()
}

func getVal(fileVals map[string]string, key, def string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if v, ok := fileVals[key]; ok && v != "" {
		return v
	}
	return def
}

func getInt(fileVals map[string]string, key string, def int) int {
	s := getVal(fileVals, key, "")
	if s == "" {
		return def
	}
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return n
	}
	return def
}

func discoverFFmpeg(repoRoot, configured string) string {
	if configured != "" {
		if _, err := os.Stat(configured); err == nil {
			return configured
		}
	}
	binName := "ffmpeg"
	if runtime.GOOS == "windows" {
		binName = "ffmpeg.exe"
	}
	localBin := filepath.Join(repoRoot, "local", "bin", binName)
	if _, err := os.Stat(localBin); err == nil {
		return localBin
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p
	}
	if runtime.GOOS != "windows" {
		for _, c := range []string{"/usr/bin/ffmpeg", "/usr/local/bin/ffmpeg"} {
			if _, err := os.Stat(c); err == nil {
				return c
			}
		}
		return ""
	}
	// Check active Conda environment and standard Conda/Windows install paths generically
	candidates := []string{}
	if cp := os.Getenv("CONDA_PREFIX"); cp != "" {
		candidates = append(candidates, filepath.Join(cp, "Library", "bin", "ffmpeg.exe"))
	}
	if pyPath, err := exec.LookPath("python"); err == nil {
		pyDir := filepath.Dir(pyPath)
		candidates = append(candidates, filepath.Join(pyDir, "Library", "bin", "ffmpeg.exe"))
		if matches, err := filepath.Glob(filepath.Join(pyDir, "envs", "*", "Library", "bin", "ffmpeg.exe")); err == nil {
			candidates = append(candidates, matches...)
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		for _, sub := range []string{"miniconda3", "anaconda3", "scoop\\shims"} {
			candidates = append(candidates,
				filepath.Join(home, sub, "ffmpeg.exe"),
				filepath.Join(home, sub, "Library", "bin", "ffmpeg.exe"),
			)
		}
	}
	candidates = append(candidates,
		`C:\ProgramData\chocolatey\bin\ffmpeg.exe`,
		`C:\ffmpeg\bin\ffmpeg.exe`,
	)
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return ""
}

func discoverGo2RTC(repoRoot, configured string) string {
	if configured != "" {
		if _, err := os.Stat(configured); err == nil {
			return configured
		}
	}
	binName := "go2rtc"
	if runtime.GOOS == "windows" {
		binName = "go2rtc.exe"
	}
	localBin := filepath.Join(repoRoot, "local", "bin", binName)
	if _, err := os.Stat(localBin); err == nil {
		return localBin
	}
	if p, err := exec.LookPath("go2rtc"); err == nil {
		return p
	}
	return ""
}

// Load reads bridge configuration from envPath (default: <repoRoot>/config/bridge.env)
// with process environment variable overrides.
func Load(repoRoot, envPath string) (Config, error) {
	root := FindRepoRoot(repoRoot)
	if envPath == "" {
		envPath = filepath.Join(root, "config", "bridge.env")
	}
	fileVals := map[string]string{}
	if _, err := os.Stat(envPath); err == nil {
		var err error
		fileVals, err = parseEnvFile(envPath)
		if err != nil {
			return Config{}, fmt.Errorf("parse env file %s: %w", envPath, err)
		}
	}

	cfg := Config{
		RepoRoot:      root,
		UID:           getVal(fileVals, "EBO_UID", ""),
		AuthKey:       getVal(fileVals, "EBO_AUTHKEY", ""),
		Identity:      getVal(fileVals, "EBO_IDENTITY", ""),
		Token:         getVal(fileVals, "EBO_TOKEN", ""),
		BindHost:       getVal(fileVals, "EBO_BIND", "0.0.0.0"),
		Port:           getInt(fileVals, "EBO_PORT", 18580),
		WebUser:        getVal(fileVals, "EBO_WEB_USER", ""),
		WebPass:        getVal(fileVals, "EBO_WEB_PASS", ""),
		Name:           getVal(fileVals, "EBO_NAME", "EBO-SE"),
		IdleReleaseSec: getInt(fileVals, "EBO_IDLE_RELEASE_SEC", 0),
		StreamUser:    getVal(fileVals, "EBO_STREAM_USER", "ebo"),
		StreamPass:    getVal(fileVals, "EBO_STREAM_PASS", ""),
		RTSPPort:      getInt(fileVals, "EBO_RTSP_PORT", 8554),
		WebRTCPort:    getInt(fileVals, "EBO_WEBRTC_PORT", 8555),
		Go2RTCApiPort: getInt(fileVals, "EBO_GO2RTC_API_PORT", 11984),
		LocalIP:       getVal(fileVals, "EBO_LOCAL_IP", ""),
		RobotIP:       getVal(fileVals, "EBO_ROBOT_IP", ""),
		LANSubnet:     getVal(fileVals, "EBO_LAN_SUBNET", ""),
	}
	cfg.FFmpegBin = discoverFFmpeg(root, getVal(fileVals, "EBO_FFMPEG_BIN", ""))
	cfg.Go2RTCBin = discoverGo2RTC(root, getVal(fileVals, "EBO_GO2RTC_BIN", ""))

	missing := []string{}
	if cfg.UID == "" {
		missing = append(missing, "EBO_UID")
	}
	if cfg.AuthKey == "" {
		missing = append(missing, "EBO_AUTHKEY")
	}
	if cfg.Identity == "" {
		missing = append(missing, "EBO_IDENTITY")
	}
	if cfg.Token == "" {
		missing = append(missing, "EBO_TOKEN")
	}
	if len(missing) > 0 {
		return cfg, fmt.Errorf("missing required robot credentials in %s: %s", envPath, strings.Join(missing, ", "))
	}
	return cfg, nil
}
