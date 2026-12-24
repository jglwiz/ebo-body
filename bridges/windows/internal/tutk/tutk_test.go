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

func TestCloseGracefulOfficialFullWireSequence(t *testing.T) {
	robotConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer robotConn.Close()
	robotAddr := robotConn.LocalAddr().(*net.UDPAddr)

	cliConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer cliConn.Close()

	sid := []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88}
	cl := NewClient(Credentials{}, Callbacks{})
	s := &session{
		parent:        cl,
		conn:          cliConn,
		addr:          robotAddr,
		sid:           sid,
		rxPktStart:    0xffff,
		rxPktEnd:      0xffff,
		rxCmdSeq:      0xffff,
		lastRxAt:      time.Now(),
		remoteRdtID:   0x04,
		rdtRxAcked:    make(map[uint32]bool),
		rdtTxAckMap:   make(map[uint32]chan struct{}),
		ioAckCh:       make(chan uint16, 32),
		reorder:       NewReorderBuffer[mediaPacket](8),
		kaStopCh:      make(chan struct{}),
		rdtAbortAckCh: make(chan struct{}),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}
	s.readerStarted.Store(true)
	s.avStarted.Store(true)
	go s.readerLoop()
	s.kaWG.Add(1)
	go s.keepaliveLoop()

	var events []string
	mockDone := make(chan struct{})
	go func() {
		defer close(mockDone)
		buf := make([]byte, 2048)
		closeCount := 0
		for {
			_ = robotConn.SetReadDeadline(time.Now().Add(800 * time.Millisecond))
			n, cAddr, rerr := robotConn.ReadFromUDP(buf)
			if rerr != nil {
				return
			}
			dec := ReverseTransCodeBlob(buf[:n])
			if len(dec) < 16 || dec[0] != 0x04 || dec[1] != 0x02 {
				continue
			}
			cmd := binary.LittleEndian.Uint16(dec[8:])
			if cmd == cmdDataTX && len(dec) > 28 {
				ch := dec[14]
				inner := dec[28:]
				if ch == 0 && len(inner) >= 40 && binary.LittleEndian.Uint16(inner[0:]) == 0x000c && binary.LittleEndian.Uint16(inner[16:]) == 0x7000 {
					cseq := binary.LittleEndian.Uint16(inner[18:])
					ioType := binary.LittleEndian.Uint32(inner[36:])
					events = append(events, hex.EncodeToString([]byte{byte(ioType >> 8), byte(ioType)}))
					// Reply with 0x0009 ACK for cmdSeq
					ack := make([]byte, 28+24)
					ack[0], ack[1], ack[2], ack[3] = 0x04, 0x02, 0x1d, 0x0a
					binary.LittleEndian.PutUint16(ack[4:], 12+24)
					binary.LittleEndian.PutUint16(ack[8:], cmdDataRX)
					binary.LittleEndian.PutUint16(ack[10:], 0x0012)
					ack[14] = 0
					binary.LittleEndian.PutUint32(ack[16:], 0x0c)
					copy(ack[20:28], sid)
					binary.LittleEndian.PutUint16(ack[28:], 0x0009)
					binary.LittleEndian.PutUint16(ack[30:], avProtoVer)
					binary.LittleEndian.PutUint16(ack[28+12:], cseq)
					_, _ = robotConn.WriteToUDP(TransCodeBlob(ack), cAddr)
				} else if ch == 1 && len(inner) >= 20 && binary.LittleEndian.Uint32(inner[0:]) == rdtMagic {
					rt := inner[4]
					if rt == rdtTypeExit || rt == rdtTypeCtrlAck || rt == rdtTypeAbort {
						if inner[17] != 0x04 {
							t.Errorf("expected RDT dstID=0x04, got 0x%02x", inner[17])
						}
						events = append(events, "rdt_"+hex.EncodeToString([]byte{rt}))
						if rt == rdtTypeAbort {
							// Reply with robot RDT 0x20 abort
							rep := make([]byte, 28+20)
							rep[0], rep[1], rep[2], rep[3] = 0x04, 0x02, 0x1d, 0x0a
							binary.LittleEndian.PutUint16(rep[4:], 12+20)
							binary.LittleEndian.PutUint16(rep[8:], cmdDataRX)
							binary.LittleEndian.PutUint16(rep[10:], 0x0012)
							rep[14] = 1
							binary.LittleEndian.PutUint32(rep[16:], 0x0c)
							copy(rep[20:28], sid)
							binary.LittleEndian.PutUint32(rep[28:], rdtMagic)
							rep[32] = rdtTypeAbort
							rep[33] = 0x05
							rep[45] = 0x01
							_, _ = robotConn.WriteToUDP(TransCodeBlob(rep), cAddr)
						}
					}
				}
			} else if cmd == cmdClientClose {
				if len(dec) != 24 || dec[3] != 0x0a || binary.LittleEndian.Uint16(dec[10:]) != 0x0021 || !bytes.Equal(dec[16:24], sid) {
					t.Errorf("malformed 0x0417 close packet: %x", dec)
				}
				events = append(events, "iotc_0417")
				closeCount++
				if closeCount == 3 {
					return
				}
			} else if cmd == 0x0405 {
				t.Errorf("unexpected legacy 0x0405 close packet emitted")
			}
		}
	}()

	s.closeGraceful()
	<-mockDone

	want := []string{
		"02ff",
		"0301",
		"rdt_70",
		"rdt_04",
		"rdt_20",
		"rdt_04",
		"iotc_0417",
		"iotc_0417",
		"iotc_0417",
	}
	if len(events) != len(want) {
		t.Fatalf("teardown sequence mismatch: got %v, want %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("step %d mismatch: got %v, want %v", i, events, want)
		}
	}
}

func TestRemoteDeviceClose0418TerminatesSessionCleanly(t *testing.T) {
	robotConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer robotConn.Close()
	robotAddr := robotConn.LocalAddr().(*net.UDPAddr)

	cliConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer cliConn.Close()
	cliAddr := cliConn.LocalAddr().(*net.UDPAddr)

	sid := []byte{0xaa, 0xbb, 0xcc, 0xdd, 0x11, 0x22, 0x33, 0x44}
	s := &session{
		parent:        NewClient(Credentials{}, Callbacks{}),
		conn:          cliConn,
		addr:          robotAddr,
		sid:           sid,
		lastRxAt:      time.Now(),
		remoteRdtID:   0x03,
		kaStopCh:      make(chan struct{}),
		rdtAbortAckCh: make(chan struct{}),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}
	s.readerStarted.Store(true)
	s.avStarted.Store(true)
	go s.readerLoop()
	s.kaWG.Add(1)
	go s.keepaliveLoop()

	// Robot sends 24-byte 0x0418 device close
	devClose := make([]byte, 24)
	devClose[0], devClose[1], devClose[2], devClose[3] = 0x04, 0x02, 0x1d, 0x0a
	binary.LittleEndian.PutUint16(devClose[4:], 8)
	binary.LittleEndian.PutUint16(devClose[8:], cmdDeviceClose)
	binary.LittleEndian.PutUint16(devClose[10:], 0x0012)
	copy(devClose[16:24], sid)
	if _, err := robotConn.WriteToUDP(TransCodeBlob(devClose), cliAddr); err != nil {
		t.Fatal(err)
	}

	select {
	case <-s.doneCh:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("session readerLoop did not exit on 0x0418 remote close")
	}
	if !s.remoteClosed.Load() {
		t.Fatal("expected remoteClosed flag to be set")
	}
	// Ensure keepaliveLoop also stopped cleanly
	doneKA := make(chan struct{})
	go func() {
		s.kaWG.Wait()
		close(doneKA)
	}()
	select {
	case <-doneKA:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("session keepaliveLoop did not exit after remote close")
	}
}
