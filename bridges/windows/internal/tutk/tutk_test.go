package tutk

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"net"
	"testing"
	"time"

	"ebo-win-bridge/internal/mavlink"
)

func TestVideoFrameProgressAcknowledgements(t *testing.T) {
	for _, tc := range []struct {
		kind            byte
		fragments, acks int
	}{{5, 1, 1}, {5, 8, 1}, {5, 9, 2}, {5, 89, 12}, {7, 4, 1}, {7, 8, 1}, {7, 17, 3}, {7, 36, 5}} {
		delivered := 0
		s := &session{
			sid: make([]byte, 8), reorder: NewReorderBuffer[mediaPacket](8),
			parent: NewClient(Credentials{}, Callbacks{OnVideo: func(vf VideoFrame) {
				delivered++
				if len(vf.Data) != tc.fragments {
					t.Fatalf("incomplete frame: %d", len(vf.Data))
				}
			}}),
		}
		for i := 0; i < tc.fragments; i++ {
			packet := make([]byte, 37)
			packet[0] = 0x0c
			body := packet[16:]
			body[0] = tc.kind
			binary.LittleEndian.PutUint16(body[2:], uint16(i+1))
			binary.LittleEndian.PutUint16(body[4:], uint16(tc.fragments))
			binary.LittleEndian.PutUint16(body[6:], uint16(i))
			binary.LittleEndian.PutUint16(body[8:], 1)
			if i == tc.fragments-1 {
				body[1] = 1
				body[6] = 0x10
			}
			s.handleAVPacket(packet, time.Now())
			if i < tc.fragments-1 && delivered != 0 {
				t.Fatal("partial frame reached preview or recorder")
			}
		}
		if int(s.ackCnt) != tc.acks || delivered != 1 {
			t.Errorf("kind=%d fragments=%d: acks=%d frames=%d", tc.kind, tc.fragments, s.ackCnt, delivered)
		}
	}
}

func TestTransCodeBlobRoundtrip(t *testing.T) {
	// Full transcode mode (byte 3 even: 0x0a)
	full := make([]byte, 92)
	full[0], full[1], full[2], full[3] = 0x04, 0x02, 0x1e, 0x0a
	for i := 4; i < len(full); i++ {
		full[i] = byte(i * 7)
	}
	encFull := TransCodeBlob(full)
	if bytes.Equal(encFull, full) {
		t.Fatal("expected TransCodeBlob(full) to transform bytes")
	}
	if dec := ReverseTransCodeBlob(encFull); !bytes.Equal(dec, full) {
		t.Fatalf("full roundtrip mismatch")
	}

	// Partial transcode mode (byte 3 odd: 0x0b)
	part := make([]byte, 128)
	part[0], part[1], part[2], part[3] = 0x04, 0x02, 0x1e, 0x0b
	for i := 4; i < len(part); i++ {
		part[i] = byte(i * 13)
	}
	encPart := TransCodeBlob(part)
	if !bytes.Equal(encPart[64:], part[64:]) {
		t.Fatal("expected tail beyond 64B to remain untouched in partial mode")
	}
	if dec := ReverseTransCodeBlob(encPart); !bytes.Equal(dec, part) {
		t.Fatalf("partial roundtrip mismatch")
	}
}

func TestReorderBufferOutOfOrderAndWraparound(t *testing.T) {
	rb := NewReorderBuffer[int](4)
	// Arrive out of order across 16-bit wraparound: 65534, 0, 65535, 1
	var got []int
	got = append(got, rb.Push(65534, 1)...)
	got = append(got, rb.Push(0, 3)...)
	got = append(got, rb.Push(65535, 2)...)
	got = append(got, rb.Push(1, 4)...)

	want := []int{1, 2, 3, 4}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	if rb.Wraps != 1 || rb.Gaps != 0 {
		t.Fatalf("expected 1 wrap and 0 gaps, got wraps=%d gaps=%d", rb.Wraps, rb.Gaps)
	}
}

func TestReorderBufferAdvancesPastPermanentGap(t *testing.T) {
	rb := NewReorderBuffer[int](3)
	var got []int
	got = append(got, rb.Push(10, 10)...)
	// Packet 11 is lost forever; push 12, 13, 14 -> window overflows and emits 12, 13, 14
	got = append(got, rb.Push(12, 12)...)
	got = append(got, rb.Push(13, 13)...)
	got = append(got, rb.Push(14, 14)...)

	want := []int{10, 12, 13, 14}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	if rb.Gaps != 1 {
		t.Fatalf("expected 1 gap, got %d", rb.Gaps)
	}
}

func TestHasParamSetHEVC(t *testing.T) {
	vps := []byte{0x00, 0x00, 0x00, 0x01, 0x40, 0x01, 0x0c} // NAL type (0x40>>1)&0x3f = 32 (VPS)
	if !HasParamSet(vps, CodecH265) {
		t.Fatal("expected HEVC VPS to be detected as keyframe param set")
	}
	pframe := []byte{0x00, 0x00, 0x00, 0x01, 0x02, 0x01, 0x00} // NAL type 1 (TRAIL_R)
	if HasParamSet(pframe, CodecH265) {
		t.Fatal("expected HEVC P-frame not to be detected as param set")
	}
}

func TestQualityPresetMappingAndEventBus(t *testing.T) {
	if name, w, h := PresetForLevelBitrate(1, 4096); name != "1080p" || w != 1920 || h != 1080 {
		t.Fatalf("unexpected 1080p mapping: %s %dx%d", name, w, h)
	}
	if name, w, h := PresetForLevelBitrate(3, 1500); name != "480p" || w != 848 || h != 480 {
		t.Fatalf("unexpected 480p mapping: %s %dx%d", name, w, h)
	}
	if name, w, h := PresetForLevelBitrate(3, 768); name != "480p_low" || w != 848 || h != 480 {
		t.Fatalf("unexpected 480p_low mapping: %s %dx%d", name, w, h)
	}

	cl := NewClient(Credentials{}, Callbacks{})
	ch, unsub := cl.SubscribeEvents()
	defer unsub()

	cl.PublishEvent("control", map[string]any{"cmd": "stop"})
	ev := <-ch
	if ev.Type != "control" || ev.Data["cmd"] != "stop" {
		t.Fatalf("unexpected event: %+v", ev)
	}

	tel := cl.Telemetry()
	if tel.IMUSupported {
		t.Fatal("expected IMUSupported=false for EBO SE")
	}
}

func TestParseSubnetPrefixAndIPConfigSubnets(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"192.168.1.0/24", "192.168.1.0"},
		{"192.168.1.139", "192.168.1.0"},
		{"10.0.5", "10.0.5.0"},
	} {
		got, ok := ParseSubnetPrefix(tc.in)
		if !ok || got.String() != tc.want {
			t.Fatalf("ParseSubnetPrefix(%q) = (%v, %v), want %s", tc.in, got, ok, tc.want)
		}
	}
	if _, ok := ParseSubnetPrefix("not-an-ip"); ok {
		t.Fatal("expected invalid subnet to fail")
	}

	sample := []byte(`
Windows IP 配置

未知适配器 Meta:
   IPv4 地址 . . . . . . . . . . . . : 198.18.0.1
   子网掩码  . . . . . . . . . . . . : 255.255.255.252
   默认网关. . . . . . . . . . . . . : 198.18.0.2

以太网适配器 以太网:
   IPv4 地址 . . . . . . . . . . . . : 192.168.1.10
   子网掩码  . . . . . . . . . . . . : 255.255.255.0
   默认网关. . . . . . . . . . . . . : 192.168.1.1

以太网适配器 vEthernet (WSL (Hyper-V firewall)):
   IPv4 地址 . . . . . . . . . . . . : 172.19.32.1
   子网掩码  . . . . . . . . . . . . : 255.255.240.0
   默认网关. . . . . . . . . . . . . :
`)
	_, wslNet, _ := net.ParseCIDR("172.19.32.0/20")
	got := ParseIPConfigSubnets(sample, []*net.IPNet{wslNet})
	if len(got) != 1 || got[0].String() != "192.168.1.0" {
		t.Fatalf("ParseIPConfigSubnets = %v, want [192.168.1.0]", got)
	}

	dir := t.TempDir()
	writeCachedRobotIP(dir, "192.168.1.139")
	if ip := readCachedRobotIP(dir); ip != "192.168.1.139" {
		t.Fatalf("cached robot ip = %q, want 192.168.1.139", ip)
	}
}

func TestParseFrameInfo16AndVideoFrameMetadata(t *testing.T) {
	// Real EBO SE 16-byte trailer captured in zero-motion probe Run 3 frame 1
	fiBytes, err := hex.DecodeString("5000010002000100ef01000044073700")
	if err != nil {
		t.Fatal(err)
	}
	fi, ok := ParseFrameInfo16(fiBytes)
	if !ok {
		t.Fatal("expected ParseFrameInfo16 ok")
	}
	if fi.CodecID != 0x0050 || fi.Flags != 0x01 || fi.OnlineNum != 2 || fi.RobotRingIdx != 495 || fi.RobotTsMs != 3606340 {
		t.Fatalf("unexpected FrameInfo: %+v", fi)
	}

	var got VideoFrame
	s := &session{
		sid:     make([]byte, 8),
		reorder: NewReorderBuffer[mediaPacket](8),
		parent: NewClient(Credentials{}, Callbacks{
			OnVideo: func(vf VideoFrame) { got = vf },
		}),
	}
	t0 := time.Now()
	t1 := t0.Add(15 * time.Millisecond)

	// Fragment 0
	p0 := make([]byte, 36+4)
	p0[0] = 0x0c
	b0 := p0[16:]
	b0[0] = 0x05
	binary.LittleEndian.PutUint16(b0[2:], 1)
	binary.LittleEndian.PutUint16(b0[4:], 2)
	binary.LittleEndian.PutUint16(b0[6:], 0)
	binary.LittleEndian.PutUint16(b0[8:], 4)
	binary.LittleEndian.PutUint32(b0[16:], 42)
	copy(p0[36:], []byte{0, 0, 0, 1})
	s.handleAVPacket(p0, t0)

	// Fragment 1 (last, with 16-byte FRAMEINFO)
	pay1 := append([]byte{0x40, 0x01}, fiBytes...)
	p1 := make([]byte, 36+len(pay1))
	p1[0] = 0x0c
	b1 := p1[16:]
	b1[0] = 0x05
	b1[1] = 0x01
	binary.LittleEndian.PutUint16(b1[2:], 2)
	binary.LittleEndian.PutUint16(b1[4:], 2)
	binary.LittleEndian.PutUint16(b1[6:], 0x0010)
	binary.LittleEndian.PutUint16(b1[8:], uint16(len(pay1)))
	binary.LittleEndian.PutUint32(b1[16:], 42)
	copy(p1[36:], pay1)
	s.handleAVPacket(p1, t1)

	if !got.HasFrameInfo || got.FrameInfo.RobotTsMs != 3606340 || got.FrameInfo.RobotRingIdx != 495 {
		t.Fatalf("missing frame info on VideoFrame: %+v", got)
	}
	if got.TutkFrameNo != 42 || got.PktTotal != 2 || !got.IsKey || len(got.Data) != 6 {
		t.Fatalf("unexpected assembled VideoFrame: fn=%d pkts=%d key=%v len=%d", got.TutkFrameNo, got.PktTotal, got.IsKey, len(got.Data))
	}
	if got.RxCompleteMonoNs <= got.RxFirstMonoNs {
		t.Fatalf("expected RxCompleteMonoNs (%d) > RxFirstMonoNs (%d)", got.RxCompleteMonoNs, got.RxFirstMonoNs)
	}
}

func TestControlAutoInterceptAndUnthrottledTelemetry(t *testing.T) {
	var ctrls []ControlRecord
	var tels []TelemetryRecord
	cl := NewClient(Credentials{}, Callbacks{
		OnControl:         func(r ControlRecord) { ctrls = append(ctrls, r) },
		OnTelemetryRecord: func(r TelemetryRecord) { tels = append(tels, r) },
	})
	cl.statMu.Lock()
	cl.params["control-speed"] = ParamEntry{Value: 25, Type: 9}
	cl.params["control-auto_avoidance"] = ParamEntry{Value: 0, Type: 11}
	cl.params["control-fallarrest"] = ParamEntry{Value: 1, Type: 11}
	cl.statMu.Unlock()

	// SendRDT on a motor frame must still emit a ControlRecord even when session is disconnected
	_ = cl.SendRDT(mavlink.MotorFrame(0, 0.4, -0.15, 0, 0))
	if len(ctrls) != 1 {
		t.Fatalf("expected 1 control record, got %d", len(ctrls))
	}
	r := ctrls[0]
	if r.MavlinkMsgID != mavlink.MsgIDMotor || r.LY != 0.4 || r.RX != -0.15 || r.Acked {
		t.Fatalf("unexpected motor control record: %+v", r)
	}
	if r.OnboardSpeed == nil || *r.OnboardSpeed != 25 || r.AutoAvoidance == nil || *r.AutoAvoidance || r.FallArrest == nil || !*r.FallArrest {
		t.Fatalf("missing dynamics context on control record: %+v", r)
	}

	// Unthrottled telemetry: two battery packets with same pct (88%) but different current must BOTH emit
	s := &session{parent: cl}
	makeBatt := func(curr float32) []byte {
		pay := make([]byte, 18)
		binary.LittleEndian.PutUint32(pay[0:], 0x40800000) // 4.0V
		binary.LittleEndian.PutUint32(pay[4:], binary.LittleEndian.Uint32([]byte{0, 0, 0, 0}))
		_ = curr
		// Build valid MAVLink v1 battery frame
		hdr := []byte{18, 0, 0, 0, mavlink.MsgIDBattery}
		b := append([]byte{0xfe}, hdr...)
		b = append(b, pay...)
		b = append(b, 0, 0)
		b[6+16] = 88
		b[6+17] = 0
		return b
	}
	s.processMavlinkPayload(makeBatt(-0.3), time.Now())
	s.processMavlinkPayload(makeBatt(-0.8), time.Now().Add(time.Second))
	if len(tels) != 2 || tels[0].Type != "battery" || tels[1].Type != "battery" {
		t.Fatalf("expected 2 unthrottled battery telemetry records, got %d (%+v)", len(tels), tels)
	}
}
