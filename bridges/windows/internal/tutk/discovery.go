package tutk

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

var (
	wslCheckOnce sync.Once
	wslDetected  bool
)

// IsWSL reports whether the current process is running inside Windows Subsystem for Linux.
func IsWSL() bool {
	wslCheckOnce.Do(func() {
		if runtime.GOOS != "linux" {
			return
		}
		if raw, err := os.ReadFile("/proc/version"); err == nil {
			low := strings.ToLower(string(raw))
			if strings.Contains(low, "microsoft") || strings.Contains(low, "wsl") {
				wslDetected = true
			}
		}
	})
	return wslDetected
}

// ParseSubnetPrefix normalizes a /24 CIDR ("192.168.1.0/24"), host IP ("192.168.1.10"),
// or 3-octet prefix ("192.168.1") into a 4-byte IPv4 /24 base address (x.y.z.0).
func ParseSubnetPrefix(spec string) (net.IP, bool) {
	s := strings.TrimSpace(spec)
	if s == "" {
		return nil, false
	}
	if strings.Contains(s, "/") {
		ip, _, err := net.ParseCIDR(s)
		if err != nil {
			return nil, false
		}
		ip4 := ip.To4()
		if ip4 == nil {
			return nil, false
		}
		return net.IPv4(ip4[0], ip4[1], ip4[2], 0).To4(), true
	}
	if ip := net.ParseIP(s).To4(); ip != nil {
		return net.IPv4(ip[0], ip[1], ip[2], 0).To4(), true
	}
	parts := strings.Split(s, ".")
	if len(parts) == 3 {
		if ip := net.ParseIP(s + ".0").To4(); ip != nil {
			return net.IPv4(ip[0], ip[1], ip[2], 0).To4(), true
		}
	}
	return nil, false
}

func isSkippableIPv4(ip4 net.IP) bool {
	if ip4 == nil || len(ip4) != 4 {
		return true
	}
	if ip4[0] == 127 || ip4[0] == 0 {
		return true
	}
	// Link-local 169.254.0.0/16
	if ip4[0] == 169 && ip4[1] == 254 {
		return true
	}
	// Clash/TUN fake-IP benchmark range 198.18.0.0/15
	if ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19) {
		return true
	}
	return false
}

var (
	reIPv4Line = regexp.MustCompile(`(?i)IPv4[^:]*:\s*(\d{1,3}(?:\.\d{1,3}){3})`)
	reAnyIPv4  = regexp.MustCompile(`\b(\d{1,3}(?:\.\d{1,3}){3})\b`)
)

// ParseIPConfigSubnets extracts eligible Windows host physical LAN /24 prefixes from
// `ipconfig.exe` output (locale-independent: works on both English UTF-8 and Chinese GBK output).
// Adapters with virtual/tunnel names (vEthernet/WSL/Meta/Docker/VMware/VirtualBox) or matching
// skipSubnets are filtered out; adapters carrying a default gateway are prioritized first.
func ParseIPConfigSubnets(raw []byte, skipSubnets []*net.IPNet) []net.IP {
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(text, "\n")

	type cand struct {
		prefix     net.IP
		hasGateway bool
	}

	var cands []cand
	var curHeader string
	var curIP net.IP
	var curHasGW bool

	flush := func() {
		if curIP == nil {
			return
		}
		hdrLow := strings.ToLower(curHeader)
		isVirtual := strings.Contains(hdrLow, "vethernet") ||
			strings.Contains(hdrLow, "wsl") ||
			strings.Contains(hdrLow, "meta") ||
			strings.Contains(hdrLow, "docker") ||
			strings.Contains(hdrLow, "vmware") ||
			strings.Contains(hdrLow, "virtualbox") ||
			strings.Contains(hdrLow, "tailscale") ||
			strings.Contains(hdrLow, "zerotier") ||
			strings.Contains(hdrLow, "wintun") ||
			strings.Contains(hdrLow, "clash")
		skip := isVirtual || isSkippableIPv4(curIP)
		if !skip {
			for _, sn := range skipSubnets {
				if sn != nil && sn.Contains(curIP) {
					skip = true
					break
				}
			}
		}
		if !skip {
			p := net.IPv4(curIP[0], curIP[1], curIP[2], 0).To4()
			cands = append(cands, cand{prefix: p, hasGateway: curHasGW})
		}
		curIP = nil
		curHasGW = false
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		// Non-indented line ending with ":" starts a new adapter section
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") && strings.HasSuffix(trimmed, ":") {
			flush()
			curHeader = trimmed
			continue
		}
		if m := reIPv4Line.FindStringSubmatch(line); len(m) == 2 {
			if ip4 := net.ParseIP(m[1]).To4(); ip4 != nil {
				curIP = ip4
			}
			continue
		}
		// Detect non-empty IPv4 gateway line (both English "Default Gateway" and Chinese GBK lines contain ":" + IPv4 after IPv4/Mask)
		if curIP != nil && strings.Contains(line, ":") {
			low := strings.ToLower(line)
			if strings.Contains(low, "mask") || strings.Contains(low, "ipv4") || strings.Contains(low, "ipv6") {
				continue
			}
			_, rhs, ok := strings.Cut(line, ":")
			if ok {
				if m := reAnyIPv4.FindStringSubmatch(rhs); len(m) == 2 {
					if gw := net.ParseIP(m[1]).To4(); gw != nil && !isSkippableIPv4(gw) && gw[0] != 255 {
						curHasGW = true
					}
				}
			}
		}
	}
	flush()

	seen := map[string]bool{}
	var out []net.IP
	for _, wantGW := range []bool{true, false} {
		for _, c := range cands {
			if c.hasGateway != wantGW {
				continue
			}
			k := c.prefix.String()
			if !seen[k] {
				seen[k] = true
				out = append(out, c.prefix)
			}
		}
	}
	return out
}

func discoverHostSubnetsFromWSL(skipSubnets []*net.IPNet) []net.IP {
	if !IsWSL() {
		return nil
	}
	exe, err := exec.LookPath("ipconfig.exe")
	if err != nil {
		if _, stErr := os.Stat("/mnt/c/Windows/System32/ipconfig.exe"); stErr == nil {
			exe = "/mnt/c/Windows/System32/ipconfig.exe"
		} else {
			return nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, exe).Output()
	if err != nil || len(out) == 0 {
		return nil
	}
	return ParseIPConfigSubnets(out, skipSubnets)
}

func cachedRobotIPPath(runtimeDir string) string {
	if strings.TrimSpace(runtimeDir) == "" {
		return ""
	}
	return filepath.Join(runtimeDir, "last_robot_ip.txt")
}

func readCachedRobotIP(runtimeDir string) string {
	p := cachedRobotIPPath(runtimeDir)
	if p == "" {
		return ""
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	ipStr := strings.TrimSpace(string(raw))
	if ip4 := net.ParseIP(ipStr).To4(); ip4 != nil && !isSkippableIPv4(ip4) {
		return ip4.String()
	}
	return ""
}

func writeCachedRobotIP(runtimeDir, ipStr string) {
	p := cachedRobotIPPath(runtimeDir)
	if p == "" {
		return
	}
	ip4 := net.ParseIP(strings.TrimSpace(ipStr)).To4()
	if ip4 == nil || isSkippableIPv4(ip4) {
		return
	}
	_ = os.MkdirAll(filepath.Dir(p), 0755)
	_ = os.WriteFile(p, []byte(ip4.String()+"\n"), 0644)
}

type discoFound struct {
	conn      *net.UDPConn
	addr      *net.UDPAddr
	dec       []byte
	ifaceName string
}

// matchingLocalBindIP returns a local physical LAN interface IPv4 address when all
// unicast targets belong to that interface's subnet (bypassing TUN/proxy default routes
// such as Clash Meta 198.18.0.1 on Windows), or net.IPv4zero when routing across subnets
// (e.g. WSL2 NAT virtual subnet probing the host LAN).
func matchingLocalBindIP(targets []net.IP) net.IP {
	if len(targets) == 0 {
		return net.IPv4zero
	}
	cands := discoverLANInterfaces("")
	for _, c := range cands {
		if c.ipNet == nil || c.localIP == nil {
			continue
		}
		allInNet := true
		for _, t := range targets {
			t4 := t.To4()
			if t4 == nil || !c.ipNet.Contains(t4) {
				allInNet = false
				break
			}
		}
		if allInNet {
			return c.localIP
		}
	}
	return net.IPv4zero
}

// unicastProbeTargets sends discovery packets to one or more specific IPv4 hosts (port 32761)
// using a single UDP socket and returns the first valid 0x0602 response.
func unicastProbeTargets(ctx context.Context, pkt1 []byte, targets []net.IP, label string, pace time.Duration, timeout time.Duration) (discoFound, bool) {
	if len(targets) == 0 {
		return discoFound{}, false
	}
	bindIP := matchingLocalBindIP(targets)
	u, err := net.ListenUDP("udp4", &net.UDPAddr{IP: bindIP, Port: 0})
	if err != nil && !bindIP.Equal(net.IPv4zero) {
		u, err = net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	}
	if err != nil {
		return discoFound{}, false
	}
	_ = u.SetReadBuffer(2 * 1024 * 1024)

	resCh := make(chan discoFound, 1)
	stopRd := make(chan struct{})
	var rdWg sync.WaitGroup
	rdWg.Add(1)
	go func() {
		defer rdWg.Done()
		buf := make([]byte, 2048)
		for {
			select {
			case <-stopRd:
				return
			case <-ctx.Done():
				return
			default:
			}
			_ = u.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
			n, addr, err := u.ReadFromUDP(buf)
			if err != nil {
				continue
			}
			dec := ReverseTransCodeBlob(buf[:n])
			if len(dec) >= 16 && dec[0] == 0x04 && dec[1] == 0x02 && binary.LittleEndian.Uint16(dec[8:]) == cmdDiscoRes {
				select {
				case resCh <- discoFound{conn: u, addr: addr, dec: bytes.Clone(dec), ifaceName: label}:
				default:
				}
				return
			}
		}
	}()

	deadline := time.Now().Add(timeout)
	pass := 0
	for time.Now().Before(deadline) && pass < 2 {
		pass++
		for _, ip := range targets {
			select {
			case f := <-resCh:
				close(stopRd)
				rdWg.Wait()
				_ = u.SetReadDeadline(time.Time{})
				return f, true
			case <-ctx.Done():
				close(stopRd)
				rdWg.Wait()
				_ = u.Close()
				return discoFound{}, false
			default:
			}
			if !time.Now().Before(deadline) {
				break
			}
			_, _ = u.WriteToUDP(pkt1, &net.UDPAddr{IP: ip, Port: 32761})
			if pace > 0 {
				time.Sleep(pace)
			}
		}
		// Wait briefly after each pass for late responses
		waitRem := time.Until(deadline)
		if waitRem > 450*time.Millisecond {
			waitRem = 450 * time.Millisecond
		}
		if waitRem > 0 {
			select {
			case f := <-resCh:
				close(stopRd)
				rdWg.Wait()
				_ = u.SetReadDeadline(time.Time{})
				return f, true
			case <-ctx.Done():
				close(stopRd)
				rdWg.Wait()
				_ = u.Close()
				return discoFound{}, false
			case <-time.After(waitRem):
			}
		}
	}

	close(stopRd)
	rdWg.Wait()
	_ = u.Close()
	return discoFound{}, false
}

func expandSubnetHosts(prefixes []net.IP) []net.IP {
	seen := map[string]bool{}
	var out []net.IP
	for _, p := range prefixes {
		ip4 := p.To4()
		if ip4 == nil {
			continue
		}
		key := net.IPv4(ip4[0], ip4[1], ip4[2], 0).String()
		if seen[key] {
			continue
		}
		seen[key] = true
		for host := 1; host <= 254; host++ {
			out = append(out, net.IPv4(ip4[0], ip4[1], ip4[2], byte(host)).To4())
		}
	}
	return out
}
