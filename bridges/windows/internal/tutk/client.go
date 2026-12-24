package tutk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ebo-win-bridge/internal/mavlink"
)

const (
	iotcVerTx    byte   = 0x1e
	avProtoVer   uint16 = 0x000d
	cmdDiscoReq  uint16 = 0x0601
	cmdDiscoRes  uint16 = 0x0602
	cmdP2PReq      uint16 = 0x0401
	cmdP2PRes      uint16 = 0x0402
	cmdP2POk       uint16 = 0x0404
	cmdDataTX      uint16 = 0x0407
	cmdDataRX      uint16 = 0x0408
	cmdClientClose uint16 = 0x0417
	cmdDeviceClose uint16 = 0x0418
	cmdKeepReq     uint16 = 0x0427
	cmdKeepRes     uint16 = 0x0428
	rdtMagic       uint32 = 0xf1c2975a
	rdtTypeHello   byte   = 0x01
	rdtTypeData    byte   = 0x02
	rdtTypeClose   byte   = 0x03
	rdtTypeCtrlAck byte   = 0x04
	rdtTypeAbort   byte   = 0x20
	rdtTypeHAck    byte   = 0x41
	rdtTypeDAck    byte   = 0x46
	rdtTypeExit    byte   = 0x70

	CodecH264 byte = 0x4e
	CodecH265 byte = 0x50
	CodecPCMA byte = 0x8a

	IOCtrlSetQuality    uint32 = 0x9906
	IOCtrlSetQualityRsp uint32 = 0x9907
	IOCtrlGetQuality    uint32 = 0x9908
	IOCtrlGetQualityRsp uint32 = 0x9909
	IOCtrlSetQualityV2  uint32 = 0x990a
	IOCtrlSetQualityR2  uint32 = 0x990b
	IOCtrlGetQualityV2  uint32 = 0x990c
	IOCtrlGetQualityR2  uint32 = 0x990d
)

// QualityPreset maps human-readable video quality names to EBO SE IOCTL 0x9906 parameters.
type QualityPreset struct {
	Name    string
	Level   uint32
	Bitrate uint32
	Width   int
	Height  int
}

var QualityPresets = map[string]QualityPreset{
	"1080p":    {Name: "1080p", Level: 1, Bitrate: 4096, Width: 1920, Height: 1080},
	"480p":     {Name: "480p", Level: 3, Bitrate: 1500, Width: 848, Height: 480},
	"480p_low": {Name: "480p_low", Level: 3, Bitrate: 768, Width: 848, Height: 480},
}

func PresetForLevelBitrate(level, bitrate uint32) (name string, width, height int) {
	switch level {
	case 1:
		return "1080p", 1920, 1080
	case 3:
		if bitrate > 0 && bitrate <= 1000 {
			return "480p_low", 848, 480
		}
		return "480p", 848, 480
	default:
		return fmt.Sprintf("level_%d", level), 0, 0
	}
}

type QualityInfo struct {
	Known     bool   `json:"known"`
	Preset    string `json:"preset,omitempty"`
	Level     uint32 `json:"level,omitempty"`
	Bitrate   uint32 `json:"bitrate_kbps,omitempty"`
	Flag      uint32 `json:"flag,omitempty"`
	Result    uint32 `json:"result"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

type ParamEntry struct {
	Value     float32 `json:"value"`
	Type      byte    `json:"type"`
	UpdatedAt string  `json:"updated_at,omitempty"`
}

type Event struct {
	Type      string         `json:"type"`
	Timestamp string         `json:"timestamp"`
	UnixMs    int64          `json:"unix_ms"`
	MonoNs    int64          `json:"mono_ns"`
	Data      map[string]any `json:"data,omitempty"`
}

type TelemetrySnapshot struct {
	Connected        bool                  `json:"connected"`
	Paused           bool                  `json:"paused"`
	Awake            bool                  `json:"awake"`
	Battery          int                   `json:"battery"`
	Charge           int                   `json:"charge"`
	MeasuredVoltage  float64               `json:"voltage_v"`
	MeasuredCurrent  float64               `json:"current_a"`
	EstimatedVoltage float64               `json:"estimated_voltage"`
	ChargeVoltage    float64               `json:"charge_voltage"`
	HasEboStatus     bool                  `json:"has_ebo_status"`
	EboStatusBits    uint32                `json:"ebo_status_bits"`
	EboStatusHex     string                `json:"ebo_status_hex,omitempty"`
	PetModules       uint8                 `json:"pet_modules"`
	HeartbeatExtra   uint16                `json:"heartbeat_extra"`
	HeartbeatCount   int64                 `json:"heartbeat_count"`
	Quality          QualityInfo           `json:"quality"`
	Params           map[string]ParamEntry `json:"params"`
	MsgCounts        map[string]int64      `json:"msg_counts"`
	IMUSupported     bool                  `json:"imu_supported"`
	IMUNote          string                `json:"imu_note"`
}

var sdkVer4391 = []byte{0x01, 0x09, 0x03, 0x04}

type Credentials struct {
	UID        string
	AuthKey    string
	Identity   string
	Token      string
	LocalIP    string // optional override; empty = auto-discover all eligible LAN NICs
	RobotIP    string // optional direct unicast robot IPv4 (useful across WSL2 NAT or routed subnets)
	LANSubnet  string // optional /24 subnet for unicast fallback scan (e.g. "192.168.1.0/24")
	RuntimeDir string // optional directory for caching last discovered robot IPv4
}

type Status struct {
	Connected      bool
	ConnectionMode string
	LocalIP        string
	RobotIP        string
	RobotSDK       string
	Paused         bool
	Awake          bool
	CodecName      string
	FramesReceived int64
	AudioCodec     byte
	AudioFlags     byte
	AudioCount     int64
	HasAudio       bool
	Battery        int
	Charge         int
	UptimeSec      float64
	RxPackets      int64
	PacketGaps     int
	OutOfOrder     int
	SeqWraps       int
}

type Callbacks struct {
	OnVideo           func(VideoFrame)
	OnAudio           func(AudioFrame)
	OnControl         func(ControlRecord)
	OnTelemetryRecord func(TelemetryRecord)
	OnTelemetry       func(battery, charge int)
	OnQualityChanged  func(q QualityInfo)
}

type mediaPacket struct {
	chType       byte
	subFlags     byte
	pktSeq       uint16
	pktTotal     uint16
	pktIdxOrInfo uint16
	frameNo      uint32
	rxAt         time.Time
	chunk        []byte
}

type frameAsm struct {
	frameNo      uint32
	total        uint16
	chunks       map[uint16][]byte
	chType       byte
	firstRxAt    time.Time
	lastRxAt     time.Time
	videoCodec   byte
	hasFrameInfo bool
	frameInfo    FrameInfo
}

// Client manages the lifecycle, reconnection, media reception, and bidirectional
// RDT control channel with an EBO SE robot over local L2 LAN.
type Client struct {
	creds     Credentials
	cb        Callbacks
	startedAt time.Time

	ctrlMu  sync.Mutex
	paused  bool
	stopped bool
	sess    *session
	wakeCh  chan struct{}

	// Aggregated status visible to HTTP /info
	statMu           sync.RWMutex
	connected        bool
	connectionMode   string
	localIP          string
	robotIP          string
	robotSDK         string
	lastFrameAt      time.Time
	codecName        string
	framesReceived   int64
	audioCodec       byte
	audioFlags       byte
	audioCount       int64
	hasAudio         bool
	battery          int
	charge           int
	measuredVoltage  float32
	measuredCurrent  float32
	estimatedVoltage float32
	chargeVoltage    float32
	hasEboStatus     bool
	eboStatusBits    uint32
	eboStatusHex     string
	petModules       uint8
	heartbeatExtra   uint16
	heartbeatCount   int64
	quality          QualityInfo
	params           map[string]ParamEntry
	msgCounts        map[byte]int64
	rxPackets        int64
	packetGaps       int
	outOfOrder       int
	seqWraps         int

	evMu    sync.Mutex
	evSubs  map[int]chan Event
	evSeq   int
	ctrlSeq atomic.Uint64
}

func NewClient(creds Credentials, cb Callbacks) *Client {
	return &Client{
		creds:     creds,
		cb:        cb,
		startedAt: time.Now(),
		wakeCh:    make(chan struct{}, 1),
		battery:   -1,
		charge:    -1,
		params:    make(map[string]ParamEntry),
		msgCounts: make(map[byte]int64),
		evSubs:    make(map[int]chan Event),
	}
}

// PublishEvent broadcasts a non-blocking structured event to all live SSE & recorder subscribers.
func (c *Client) PublishEvent(eventType string, data map[string]any) {
	now := time.Now()
	ev := Event{
		Type:      eventType,
		Timestamp: now.Format(time.RFC3339Nano),
		UnixMs:    now.UnixMilli(),
		MonoNs:    MonoNs(now),
		Data:      data,
	}
	c.evMu.Lock()
	for _, ch := range c.evSubs {
		select {
		case ch <- ev:
		default:
		}
	}
	c.evMu.Unlock()
}

// SubscribeEvents registers a buffered subscriber for live telemetry and control events.
func (c *Client) SubscribeEvents() (<-chan Event, func()) {
	ch := make(chan Event, 64)
	c.evMu.Lock()
	id := c.evSeq
	c.evSeq++
	c.evSubs[id] = ch
	c.evMu.Unlock()
	unsub := func() {
		c.evMu.Lock()
		if existing, ok := c.evSubs[id]; ok {
			delete(c.evSubs, id)
			close(existing)
		}
		c.evMu.Unlock()
	}
	return ch, unsub
}

// Start runs the supervised connection loop until ctx is canceled.
func (c *Client) Start(ctx context.Context) {
	go c.supervise(ctx)
}

func (c *Client) supervise(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			c.closeActiveSession()
			return
		default:
		}

		c.ctrlMu.Lock()
		isPaused := c.paused
		c.ctrlMu.Unlock()
		if isPaused {
			select {
			case <-ctx.Done():
				return
			case <-c.wakeCh:
			case <-time.After(500 * time.Millisecond):
			}
			continue
		}

		s, err := c.connectSession(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("[tutk] connect attempt failed: %v (retry in 2s)", err)
			select {
			case <-ctx.Done():
				return
			case <-c.wakeCh:
			case <-time.After(2 * time.Second):
			}
			continue
		}

		c.ctrlMu.Lock()
		if c.paused || c.stopped {
			c.ctrlMu.Unlock()
			s.closeGraceful()
			continue
		}
		c.sess = s
		c.ctrlMu.Unlock()

		c.statMu.Lock()
		c.connected = true
		c.statMu.Unlock()

		// Block until session exits (error, stall timeout, pause, or ctx cancel)
		select {
		case <-ctx.Done():
			c.closeActiveSession()
			return
		case <-s.doneCh:
		}

		c.ctrlMu.Lock()
		if c.sess == s {
			c.sess = nil
		}
		wasPaused := c.paused
		c.ctrlMu.Unlock()

		c.statMu.Lock()
		c.connected = false
		c.statMu.Unlock()

		if !wasPaused && ctx.Err() == nil {
			log.Printf("[tutk] session ended, reconnecting in 1s")
			select {
			case <-ctx.Done():
				return
			case <-c.wakeCh:
			case <-time.After(1 * time.Second):
			}
		}
	}
}

func (c *Client) closeActiveSession() {
	c.ctrlMu.Lock()
	s := c.sess
	c.sess = nil
	c.ctrlMu.Unlock()
	if s != nil {
		s.closeGraceful()
	}
	c.statMu.Lock()
	c.connected = false
	c.lastFrameAt = time.Time{}
	c.statMu.Unlock()
}

// Pause gracefully releases the single robot session so the mobile ROLA app can connect.
func (c *Client) Pause() {
	c.ctrlMu.Lock()
	if c.paused {
		c.ctrlMu.Unlock()
		return
	}
	c.paused = true
	s := c.sess
	c.sess = nil
	c.ctrlMu.Unlock()

	if s != nil {
		log.Printf("[tutk] pausing bridge (releasing robot session)")
		s.closeGraceful()
	}
	c.statMu.Lock()
	c.connected = false
	c.lastFrameAt = time.Time{}
	c.statMu.Unlock()
}

// Resume exits paused state and triggers immediate reconnection.
func (c *Client) Resume() {
	c.ctrlMu.Lock()
	if !c.paused {
		c.ctrlMu.Unlock()
		return
	}
	c.paused = false
	c.ctrlMu.Unlock()

	log.Printf("[tutk] resuming bridge")
	select {
	case c.wakeCh <- struct{}{}:
	default:
	}
}

// Close permanently stops the client and releases the robot session.
func (c *Client) Close() {
	c.ctrlMu.Lock()
	c.stopped = true
	c.paused = true
	s := c.sess
	c.sess = nil
	c.ctrlMu.Unlock()
	if s != nil {
		s.closeGraceful()
	}
	c.statMu.Lock()
	c.connected = false
	c.lastFrameAt = time.Time{}
	c.statMu.Unlock()
}

// SendRDT sends a MAVLink payload reliably over the robot's RDT control channel (ch=1).
// If payload is a known outgoing control frame (motor/command/speed/param-set), it is
// automatically captured via OnControl so no control action can bypass recording.
func (c *Client) SendRDT(payload []byte) error {
	if meta, isCtrl := inferControlMeta(payload); isCtrl {
		return c.SendControlRDT(payload, meta)
	}
	c.ctrlMu.Lock()
	s := c.sess
	c.ctrlMu.Unlock()
	if s == nil {
		return errors.New("robot session not connected")
	}
	return s.sendRDTDataReliable(payload)
}

func inferControlMeta(payload []byte) (ControlMeta, bool) {
	if len(payload) < 8 || payload[0] != 0xfe {
		return ControlMeta{}, false
	}
	plen := int(payload[1])
	msgid := payload[5]
	pay := payload[6:]
	switch msgid {
	case mavlink.MsgIDMotor:
		m := ControlMeta{Source: "raw", Action: "motor", SegmentIdx: -1}
		if plen >= 17 && len(pay) >= 17 {
			m.LX = math.Float32frombits(binary.LittleEndian.Uint32(pay[0:4]))
			m.LY = -math.Float32frombits(binary.LittleEndian.Uint32(pay[4:8]))
			if m.LY == 0 {
				m.LY = 0
			}
			m.RX = math.Float32frombits(binary.LittleEndian.Uint32(pay[8:12]))
			m.RY = math.Float32frombits(binary.LittleEndian.Uint32(pay[12:16]))
			m.Buttons = pay[16]
		}
		return m, true
	case mavlink.MsgIDCommand:
		return ControlMeta{Source: "raw", Action: "command", SegmentIdx: -1}, true
	case mavlink.MsgIDSpeedLevel:
		return ControlMeta{Source: "raw", Action: "speed_level", SegmentIdx: -1}, true
	case mavlink.MsgIDParamSet:
		return ControlMeta{Source: "raw", Action: "param_set", SegmentIdx: -1}, true
	default:
		return ControlMeta{}, false
	}
}

func (c *Client) dynamicsContext() (speed *float32, avoid *bool, fall *bool) {
	c.statMu.RLock()
	defer c.statMu.RUnlock()
	if e, ok := c.params["control-speed"]; ok {
		v := e.Value
		speed = &v
	}
	if e, ok := c.params["control-auto_avoidance"]; ok {
		b := e.Value > 0.5
		avoid = &b
	}
	if e, ok := c.params["control-fallarrest"]; ok {
		b := e.Value > 0.5
		fall = &b
	}
	return
}

// SendControlRDT transmits a control MAVLink frame reliably over RDT and emits a wire-level
// ControlRecord capturing both exact send time and robot acknowledgement time on the unified monotonic clock.
func (c *Client) SendControlRDT(payload []byte, meta ControlMeta) error {
	var msgID byte
	if len(payload) >= 6 && payload[0] == 0xfe {
		msgID = payload[5]
	}
	txAt := time.Now()
	txMono := MonoNs(txAt)

	c.ctrlMu.Lock()
	s := c.sess
	c.ctrlMu.Unlock()

	var (
		rdtSeq   uint32
		attempts int
		err      error
	)
	if s == nil {
		err = errors.New("robot session not connected")
	} else {
		rdtSeq, attempts, err = s.sendRDTDataReliableInfo(payload)
	}
	ackAt := time.Now()
	ackMono := MonoNs(ackAt)

	if c.cb.OnControl != nil {
		speed, avoid, fall := c.dynamicsContext()
		rec := ControlRecord{
			Seq:           c.ctrlSeq.Add(1),
			TxMonoNs:      txMono,
			WallTs:        txAt.Format(time.RFC3339Nano),
			Acked:         err == nil,
			RdtSeq:        rdtSeq,
			Attempts:      attempts,
			Source:        meta.Source,
			Action:        meta.Action,
			MavlinkMsgID:  msgID,
			LX:            meta.LX,
			LY:            meta.LY,
			RX:            meta.RX,
			RY:            meta.RY,
			Buttons:       meta.Buttons,
			ClientSeq:     meta.ClientSeq,
			ClientTsMs:    meta.ClientTsMs,
			OnboardSpeed:  speed,
			AutoAvoidance: avoid,
			FallArrest:    fall,
			Extra:         meta.Extra,
		}
		if err == nil {
			rec.AckMonoNs = ackMono
			rec.RttMs = roundMs3(ackAt.Sub(txAt))
		} else {
			rec.Error = err.Error()
		}
		if meta.SegmentIdx >= 0 {
			idx := meta.SegmentIdx
			rec.SegmentIdx = &idx
		}
		c.cb.OnControl(rec)
	}
	return err
}

// EmitTelemetryRecord emits an unthrottled TelemetryRecord directly to the telemetry callback.
func (c *Client) EmitTelemetryRecord(kind string, at time.Time, data map[string]any) {
	if c.cb.OnTelemetryRecord == nil {
		return
	}
	c.cb.OnTelemetryRecord(TelemetryRecord{
		Type:   kind,
		MonoNs: MonoNs(at),
		WallTs: at.Format(time.RFC3339Nano),
		Data:   data,
	})
}

// KickMedia re-sends stream-start IOCtrls (0x1ff video + 0x300 audio) on the active session (useful right after wake).
func (c *Client) KickMedia() {
	c.ctrlMu.Lock()
	s := c.sess
	c.ctrlMu.Unlock()
	if s == nil {
		return
	}
	go func() {
		z8 := make([]byte, 8)
		_ = s.sendIOCtrlReliable(0x1ff, z8)
		_ = s.sendIOCtrlReliable(0x300, z8)
	}()
}

// ParamsSnapshot returns a copy of all synchronized device parameters.
func (c *Client) ParamsSnapshot() map[string]ParamEntry {
	c.statMu.RLock()
	defer c.statMu.RUnlock()
	out := make(map[string]ParamEntry, len(c.params))
	for k, v := range c.params {
		out[k] = v
	}
	return out
}

// QualitySnapshot returns the last confirmed video quality state.
func (c *Client) QualitySnapshot() QualityInfo {
	c.statMu.RLock()
	defer c.statMu.RUnlock()
	return c.quality
}

func round3(v float32) float64 {
	return math.Round(float64(v)*1000) / 1000
}

// Telemetry returns the complete structured telemetry & device state snapshot.
func (c *Client) Telemetry() TelemetrySnapshot {
	c.ctrlMu.Lock()
	paused := c.paused
	c.ctrlMu.Unlock()

	c.statMu.RLock()
	defer c.statMu.RUnlock()

	awake := !c.lastFrameAt.IsZero() && time.Since(c.lastFrameAt) < 6*time.Second
	params := make(map[string]ParamEntry, len(c.params))
	for k, v := range c.params {
		params[k] = v
	}
	counts := make(map[string]int64, len(c.msgCounts))
	for k, v := range c.msgCounts {
		counts[fmt.Sprintf("%d", k)] = v
	}
	return TelemetrySnapshot{
		Connected:        c.connected,
		Paused:           paused,
		Awake:            awake,
		Battery:          c.battery,
		Charge:           c.charge,
		MeasuredVoltage:  round3(c.measuredVoltage),
		MeasuredCurrent:  round3(c.measuredCurrent),
		EstimatedVoltage: round3(c.estimatedVoltage),
		ChargeVoltage:    round3(c.chargeVoltage),
		HasEboStatus:     c.hasEboStatus,
		EboStatusBits:    c.eboStatusBits,
		EboStatusHex:     c.eboStatusHex,
		PetModules:       c.petModules,
		HeartbeatExtra:   c.heartbeatExtra,
		HeartbeatCount:   c.heartbeatCount,
		Quality:          c.quality,
		Params:           params,
		MsgCounts:        counts,
		IMUSupported:     false,
		IMUNote:          "EBO SE LAN firmware does not emit IMU/ToF/wheel MAVLink telemetry",
	}
}

// ReadParams actively queries the robot via PARAM_REQUEST_READ(226) for each requested key
// (or all KnownParamKeys if keys is empty) and waits briefly for PARAM_VALUE(228) replies.
func (c *Client) ReadParams(ctx context.Context, keys []string) (map[string]ParamEntry, error) {
	if len(keys) == 0 {
		keys = mavlink.KnownParamKeys
	}
	c.ctrlMu.Lock()
	s := c.sess
	c.ctrlMu.Unlock()
	if s == nil {
		return c.ParamsSnapshot(), errors.New("robot session not connected")
	}

	var sent int
	var lastErr error
	for _, key := range keys {
		select {
		case <-ctx.Done():
			return c.ParamsSnapshot(), ctx.Err()
		default:
		}
		if err := s.sendRDTDataReliable(mavlink.ParamRequestReadFrame(key)); err != nil {
			lastErr = err
		} else {
			sent++
		}
		time.Sleep(45 * time.Millisecond)
	}
	if sent == 0 && lastErr != nil {
		return c.ParamsSnapshot(), lastErr
	}
	// Wait briefly for the final PARAM_VALUE replies to settle
	select {
	case <-time.After(350 * time.Millisecond):
	case <-ctx.Done():
	}
	return c.ParamsSnapshot(), nil
}

// QueryVideoQuality queries the robot's current live video quality via IOCTL 0x9908.
func (c *Client) QueryVideoQuality(ctx context.Context) (QualityInfo, error) {
	c.ctrlMu.Lock()
	s := c.sess
	c.ctrlMu.Unlock()
	if s == nil {
		return c.QualitySnapshot(), errors.New("robot session not connected")
	}

	// Drain stale quality query responses
	for {
		select {
		case <-s.qualityGetCh:
		default:
			goto drained
		}
	}
drained:
	z8 := make([]byte, 8)
	if err := s.sendIOCtrlReliable(IOCtrlGetQuality, z8); err != nil {
		return c.QualitySnapshot(), err
	}
	select {
	case q := <-s.qualityGetCh:
		return q, nil
	case <-time.After(1800 * time.Millisecond):
		return c.QualitySnapshot(), errors.New("timed out waiting for video quality response (0x9909)")
	case <-ctx.Done():
		return c.QualitySnapshot(), ctx.Err()
	}
}

// SetVideoQuality switches the live HEVC stream preset ("1080p", "480p", or "480p_low") via IOCTL 0x9906.
func (c *Client) SetVideoQuality(ctx context.Context, preset string) (QualityInfo, error) {
	key := strings.ToLower(strings.TrimSpace(preset))
	p, ok := QualityPresets[key]
	if !ok {
		return c.QualitySnapshot(), fmt.Errorf("unknown quality preset %q (use: 1080p, 480p, 480p_low)", preset)
	}
	c.ctrlMu.Lock()
	s := c.sess
	c.ctrlMu.Unlock()
	if s == nil {
		return c.QualitySnapshot(), errors.New("robot session not connected")
	}

	prev := c.QualitySnapshot()
	for {
		select {
		case <-s.qualitySetCh:
		default:
			goto drained
		}
	}
drained:
	pay := make([]byte, 12)
	binary.LittleEndian.PutUint32(pay[0:], p.Level)
	binary.LittleEndian.PutUint32(pay[4:], p.Bitrate)
	binary.LittleEndian.PutUint32(pay[8:], 1)
	if err := s.sendIOCtrlReliable(IOCtrlSetQuality, pay); err != nil {
		return c.QualitySnapshot(), err
	}

	var got QualityInfo
	select {
	case got = <-s.qualitySetCh:
	case <-time.After(2200 * time.Millisecond):
		return c.QualitySnapshot(), errors.New("timed out waiting for video quality switch confirmation (0x9907)")
	case <-ctx.Done():
		return c.QualitySnapshot(), ctx.Err()
	}

	if got.Result != 0 {
		return got, fmt.Errorf("robot rejected quality preset %q (result=%d)", key, got.Result)
	}
	if (!prev.Known || prev.Width != got.Width || prev.Height != got.Height) && c.cb.OnQualityChanged != nil {
		c.cb.OnQualityChanged(got)
	}
	c.PublishEvent("quality", map[string]any{
		"preset":       got.Preset,
		"level":        got.Level,
		"bitrate_kbps": got.Bitrate,
		"width":        got.Width,
		"height":       got.Height,
	})
	return got, nil
}

// SetSpeed updates EBO SE's onboard control-speed setting (1..100) and reads back the confirmed value.
func (c *Client) SetSpeed(ctx context.Context, level int) (float32, error) {
	if level < 1 {
		level = 1
	}
	if level > 100 {
		level = 100
	}
	if err := c.SendControlRDT(mavlink.ParamSetTypedFrame("control", "speed", float32(level), 9), ControlMeta{
		Source:     "speed",
		Action:     "param_set_speed",
		SegmentIdx: -1,
		Extra:      map[string]any{"level": level},
	}); err != nil {
		return 0, err
	}
	_ = c.SendControlRDT(mavlink.SpeedLevelFrame(byte(level)), ControlMeta{
		Source:     "speed",
		Action:     "speed_level",
		SegmentIdx: -1,
		Extra:      map[string]any{"level": level},
	})
	time.Sleep(100 * time.Millisecond)
	params, _ := c.ReadParams(ctx, []string{"control-speed"})
	if e, ok := params["control-speed"]; ok {
		return e.Value, nil
	}
	return float32(level), nil
}

// DefaultLANIP returns the first eligible non-loopback, non-link-local, non-TUN-proxy IPv4 address.
func DefaultLANIP() string {
	cands := discoverLANInterfaces("")
	if len(cands) > 0 {
		return cands[0].localIP.String()
	}
	return "127.0.0.1"
}

func (c *Client) Status() Status {
	c.ctrlMu.Lock()
	paused := c.paused
	c.ctrlMu.Unlock()

	c.statMu.RLock()
	defer c.statMu.RUnlock()

	awake := !c.lastFrameAt.IsZero() && time.Since(c.lastFrameAt) < 6*time.Second
	return Status{
		Connected:      c.connected,
		ConnectionMode: c.connectionMode,
		LocalIP:        c.localIP,
		RobotIP:        c.robotIP,
		RobotSDK:       c.robotSDK,
		Paused:         paused,
		Awake:          awake,
		CodecName:      c.codecName,
		FramesReceived: c.framesReceived,
		AudioCodec:     c.audioCodec,
		AudioFlags:     c.audioFlags,
		AudioCount:     c.audioCount,
		HasAudio:       c.hasAudio,
		Battery:        c.battery,
		Charge:         c.charge,
		UptimeSec:      float64(int64(time.Since(c.startedAt).Seconds()*10)) / 10.0,
		RxPackets:      c.rxPackets,
		PacketGaps:     c.packetGaps,
		OutOfOrder:     c.outOfOrder,
		SeqWraps:       c.seqWraps,
	}
}

// HasParamSet checks whether an Annex-B bitstream contains a keyframe parameter set
// (HEVC VPS/SPS NAL types 32/33 or H.264 SPS NAL type 7).
func HasParamSet(data []byte, codec byte) bool {
	n := len(data)
	for i := 0; i+4 < n; {
		if data[i] == 0 && data[i+1] == 0 && (data[i+2] == 1 || (data[i+2] == 0 && i+3 < n && data[i+3] == 1)) {
			j := i + 3
			if data[i+2] == 0 {
				j = i + 4
			}
			if j < n {
				if codec == CodecH265 {
					t := (data[j] >> 1) & 0x3f
					if t == 32 || t == 33 {
						return true
					}
				} else {
					if (data[j] & 0x1f) == 7 {
						return true
					}
				}
			}
			i = j
		} else {
			i++
		}
	}
	return false
}

// ---- LAN multi-NIC auto-discovery ----

type lanCandidate struct {
	ifaceName string
	localIP   net.IP
	bcastIP   net.IP
	ipNet     *net.IPNet
}

func discoverLANInterfaces(localOverride string) []lanCandidate {
	if localOverride != "" {
		ip4 := net.ParseIP(localOverride).To4()
		if ip4 == nil {
			return nil
		}
		mask := net.CIDRMask(24, 32)
		return []lanCandidate{{
			ifaceName: "configured",
			localIP:   ip4,
			bcastIP:   net.IPv4(ip4[0], ip4[1], ip4[2], 255),
			ipNet:     &net.IPNet{IP: ip4.Mask(mask), Mask: mask},
		}}
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []lanCandidate
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipnet.IP.To4()
			if ip4 == nil || len(ipnet.Mask) != 4 {
				continue
			}
			// Skip link-local 169.254.0.0/16 and Clash/TUN fake-IP 198.18.0.0/15
			if (ip4[0] == 169 && ip4[1] == 254) || (ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19)) {
				continue
			}
			bcast := net.IPv4(
				ip4[0]|^ipnet.Mask[0],
				ip4[1]|^ipnet.Mask[1],
				ip4[2]|^ipnet.Mask[2],
				ip4[3]|^ipnet.Mask[3],
			)
			out = append(out, lanCandidate{
				ifaceName: iface.Name,
				localIP:   ip4,
				bcastIP:   bcast,
				ipNet:     ipnet,
			})
		}
	}
	return out
}

// ---- Single live session ----

type session struct {
	parent *Client
	conn   *net.UDPConn
	addr   *net.UDPAddr
	sid    []byte

	mu         sync.Mutex
	iotcSeq    [4]uint16 // per-channel IOTC sequence counters (must start at 0!)
	avSeq      uint16
	cmdSeq     uint16
	ackCnt     uint16
	rxPktStart uint16
	rxPktEnd   uint16
	rxPktInit  bool
	rxCmdSeq   uint16

	lastRxAt    time.Time
	remoteRdtID byte
	rdtTxSeq    uint32
	rdtRxAcked  map[uint32]bool
	rdtTxAckMap map[uint32]chan struct{}

	avLoginCh    chan struct{}
	ioAckCh      chan uint16
	qualityGetCh chan QualityInfo
	qualitySetCh chan QualityInfo
	syncOnce     sync.Once
	reorder      *ReorderBuffer[mediaPacket]
	videoAsm     *frameAsm
	gotKeyFrame  bool

	avStarted     atomic.Bool
	avStopped     atomic.Bool
	readerStarted atomic.Bool
	remoteClosed  atomic.Bool
	stalled       atomic.Bool

	kaStopCh      chan struct{}
	kaStopOnce    sync.Once
	kaWG          sync.WaitGroup
	rdtAbortAckCh chan struct{}
	rdtAbortOnce  sync.Once

	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once
	doneOnce sync.Once
}

func (c *Client) connectSession(ctx context.Context) (*session, error) {
	cands := discoverLANInterfaces(c.creds.LocalIP)
	if len(cands) == 0 {
		return nil, errors.New("no eligible IPv4 LAN interfaces found")
	}

	s := &session{
		parent:        c,
		sid:           GenSessionID(),
		rxPktStart:    0xffff,
		rxPktEnd:      0xffff,
		rxCmdSeq:      0xffff,
		lastRxAt:      time.Now(),
		rdtRxAcked:    make(map[uint32]bool),
		rdtTxAckMap:   make(map[uint32]chan struct{}),
		avLoginCh:     make(chan struct{}, 4),
		ioAckCh:       make(chan uint16, 32),
		qualityGetCh:  make(chan QualityInfo, 8),
		qualitySetCh:  make(chan QualityInfo, 8),
		reorder:       NewReorderBuffer[mediaPacket](8),
		kaStopCh:      make(chan struct{}),
		rdtAbortAckCh: make(chan struct{}),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}

	// 1. Smart discovery:
	//    - Explicit EBO_ROBOT_IP unicast first if configured.
	//    - Otherwise concurrent L2 broadcast across local NICs (+ cached robot IP unicast on WSL2/Linux).
	//    - If broadcast times out (e.g. WSL2 default NAT or routed subnet), auto-detect Windows host LAN
	//      subnet (or use EBO_LAN_SUBNET / cached IP subnet) and run a fast /24 UDP unicast scan.
	pkt1 := TransCodeBlob(s.msgDisco(1))
	cachedIP := readCachedRobotIP(c.creds.RuntimeDir)

	var win discoFound
	foundOK := false

	if explicitIP := net.ParseIP(strings.TrimSpace(c.creds.RobotIP)).To4(); explicitIP != nil {
		if f, ok := unicastProbeTargets(ctx, pkt1, []net.IP{explicitIP}, "unicast-configured", 220*time.Millisecond, 1400*time.Millisecond); ok {
			win = f
			foundOK = true
		}
	}

	if !foundOK {
		// Fast phase: local L2 broadcast (+ cached IP direct unicast on WSL2 so reconnects finish in <50ms)
		resCh := make(chan discoFound, len(cands)+1)
		discoDone := make(chan struct{})
		var conns []*net.UDPConn
		var wg sync.WaitGroup

		bcastTimeout := 2600 * time.Millisecond
		if IsWSL() {
			bcastTimeout = 1400 * time.Millisecond
			if cip := net.ParseIP(cachedIP).To4(); cip != nil {
				wg.Add(1)
				go func() {
					defer wg.Done()
					subCtx, subCancel := context.WithCancel(ctx)
					go func() {
						select {
						case <-discoDone:
							subCancel()
						case <-subCtx.Done():
						}
					}()
					if f, ok := unicastProbeTargets(subCtx, pkt1, []net.IP{cip}, "unicast-cached", 200*time.Millisecond, 1300*time.Millisecond); ok {
						select {
						case resCh <- f:
						default:
							_ = f.conn.Close()
						}
					}
					subCancel()
				}()
			}
		}

		for _, cand := range cands {
			udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: cand.localIP, Port: 0})
			if err != nil {
				continue
			}
			_ = udp.SetReadBuffer(2 * 1024 * 1024)
			conns = append(conns, udp)

			wg.Add(1)
			go func(u *net.UDPConn, lc lanCandidate) {
				defer wg.Done()
				target := &net.UDPAddr{IP: lc.bcastIP, Port: 32761}
				buf := make([]byte, 2048)
				deadline := time.Now().Add(bcastTimeout)
				for time.Now().Before(deadline) {
					select {
					case <-discoDone:
						return
					case <-ctx.Done():
						return
					default:
					}
					_, _ = u.WriteToUDP(pkt1, target)
					_ = u.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
					n, addr, err := u.ReadFromUDP(buf)
					if err != nil {
						continue
					}
					dec := ReverseTransCodeBlob(buf[:n])
					if len(dec) >= 16 && dec[0] == 0x04 && dec[1] == 0x02 && binary.LittleEndian.Uint16(dec[8:]) == cmdDiscoRes {
						select {
						case resCh <- discoFound{conn: u, addr: addr, dec: bytes.Clone(dec), ifaceName: lc.ifaceName}:
						default:
						}
						return
					}
				}
			}(udp, cand)
		}

		select {
		case win = <-resCh:
			foundOK = true
			close(discoDone)
		case <-ctx.Done():
			close(discoDone)
			wg.Wait()
			for _, u := range conns {
				_ = u.Close()
			}
			return nil, ctx.Err()
		case <-time.After(bcastTimeout + 200*time.Millisecond):
			close(discoDone)
		}
		wg.Wait()
		for _, u := range conns {
			if !foundOK || u != win.conn {
				_ = u.Close()
			}
		}
	}

	if !foundOK {
		// Fallback phase: try cached IP (if not already tried) then fast unicast /24 scan across configured / host LAN subnets
		if !IsWSL() {
			if cip := net.ParseIP(cachedIP).To4(); cip != nil {
				if f, ok := unicastProbeTargets(ctx, pkt1, []net.IP{cip}, "unicast-cached", 200*time.Millisecond, 1000*time.Millisecond); ok {
					win = f
					foundOK = true
				}
			}
		}
	}

	if !foundOK {
		var prefixes []net.IP
		if p, ok := ParseSubnetPrefix(c.creds.LANSubnet); ok {
			prefixes = append(prefixes, p)
		}
		if p, ok := ParseSubnetPrefix(cachedIP); ok {
			prefixes = append(prefixes, p)
		}
		if IsWSL() {
			var localNets []*net.IPNet
			for _, lc := range cands {
				if lc.ipNet != nil {
					localNets = append(localNets, lc.ipNet)
				}
			}
			prefixes = append(prefixes, discoverHostSubnetsFromWSL(localNets)...)
		}
		hosts := expandSubnetHosts(prefixes)
		if len(hosts) > 0 {
			log.Printf("[tutk] L2 broadcast timed out; scanning %d LAN host(s) via unicast UDP 32761", len(hosts))
			if f, ok := unicastProbeTargets(ctx, pkt1, hosts, "unicast-scan", 1*time.Millisecond, 2600*time.Millisecond); ok {
				win = f
				foundOK = true
			}
		}
	}

	if !foundOK {
		return nil, fmt.Errorf("robot discovery timed out across %d local interface(s) and unicast fallback (check LAN connectivity or set EBO_ROBOT_IP / EBO_LAN_SUBNET)", len(cands))
	}

	s.conn = win.conn
	s.addr = win.addr
	_ = s.conn.SetReadDeadline(time.Time{})
	writeCachedRobotIP(c.creds.RuntimeDir, s.addr.IP.String())

	robotSDK := ""
	if len(win.dec) >= 16 {
		n := len(win.dec)
		robotSDK = fmt.Sprintf("%d.%d.%d.%d", win.dec[n-13], win.dec[n-14], win.dec[n-15], win.dec[n-16])
	}
	log.Printf("[tutk] discovered robot on NIC %q -> %s (SDK %s)", win.ifaceName, s.addr.String(), robotSDK)

	// 2. Stage-2 LAN confirm + P2P session accept (0x0401 -> 0x0402 -> 0x0404)
	if err := s.sendRaw(s.msgDisco(2)); err != nil {
		_ = s.conn.Close()
		return nil, err
	}
	time.Sleep(40 * time.Millisecond)

	_ = s.sendRaw(s.msgP2P(cmdP2PReq))
	buf := make([]byte, 2048)
	_ = s.conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	for i := 0; i < 6; i++ {
		n2, addr2, err2 := s.conn.ReadFromUDP(buf)
		if err2 != nil {
			break
		}
		if addr2.IP.Equal(s.addr.IP) {
			s.addr = addr2
			d2 := ReverseTransCodeBlob(buf[:n2])
			if len(d2) >= 10 && binary.LittleEndian.Uint16(d2[8:]) == cmdP2PRes {
				_ = s.sendRaw(s.msgP2P(cmdP2POk))
				break
			}
		}
	}
	_ = s.conn.SetReadDeadline(time.Time{})

	// Start reader loop before AV login
	s.readerStarted.Store(true)
	go s.readerLoop()

	// 3. Plaintext token AV login (0x0000 + 0x2000 -> 0x2100)
	randID := GenSessionID()[:4]
	pktLogin1 := s.msgAVLogin(0x0000, 570, 0x0001, randID)
	randID2 := bytes.Clone(randID)
	randID2[0]++
	pktLogin2 := s.msgAVLogin(0x2000, 572, 0x0000, randID2)

	loggedIn := false
	for attempt := 0; attempt < 3 && !loggedIn; attempt++ {
		_ = s.sendRaw(s.wrapData(0, pktLogin1))
		time.Sleep(10 * time.Millisecond)
		_ = s.sendRaw(s.wrapData(0, pktLogin2))
		select {
		case <-s.avLoginCh:
			loggedIn = true
		case <-time.After(1200 * time.Millisecond):
		case <-ctx.Done():
			s.closeGraceful()
			return nil, ctx.Err()
		}
	}
	if !loggedIn {
		s.closeGraceful()
		return nil, errors.New("AV login timeout")
	}

	localIPStr := ""
	if la, ok := s.conn.LocalAddr().(*net.UDPAddr); ok && la != nil && la.IP != nil && !la.IP.IsUnspecified() {
		localIPStr = la.IP.String()
	}
	c.statMu.Lock()
	c.connectionMode = "LAN"
	c.localIP = localIPStr
	c.robotIP = s.addr.IP.String()
	c.robotSDK = robotSDK
	c.statMu.Unlock()

	logLocal := localIPStr
	if logLocal == "" {
		logLocal = "unicast"
	}
	log.Printf("[tutk] connected LAN %s -> %s (plaintext token AV + RDT)", logLocal, s.addr.String())

	// Start keepalive & stall-watchdog loop
	s.avStarted.Store(true)
	s.kaWG.Add(1)
	go s.keepaliveLoop()

	// Initiate RDT hello on ch=1
	_ = s.sendRaw(s.wrapData(1, s.buildRDT(rdtTypeHello, 0, 0x00, 0x01, nil)))

	// Reliable stream-start IOCtrls (no ioctl9930.bin needed!)
	z4 := make([]byte, 4)
	z8 := make([]byte, 8)
	_ = s.sendIOCtrlReliable(0xff, z4)
	_ = s.sendIOCtrlReliable(0x32a, z8)
	_ = s.sendIOCtrlReliable(0x1ff, z8)
	_ = s.sendIOCtrlReliable(0x9936, z8)
	_ = s.sendIOCtrlReliable(0x300, z8)

	// Video startup watchdog: re-send 0x1ff if no video arrives yet (e.g. rapid <500ms reconnect
	// while the robot SoC is still finishing encoder teardown from the prior session's 0x02ff).
	go func() {
		startFrames := c.Status().FramesReceived
		for _, delay := range []time.Duration{800 * time.Millisecond, 1000 * time.Millisecond, 1200 * time.Millisecond} {
			select {
			case <-time.After(delay):
			case <-s.kaStopCh:
				return
			case <-s.stopCh:
				return
			}
			if s.avStopped.Load() || c.Status().FramesReceived > startFrames {
				return
			}
			_ = s.sendIOCtrlReliable(0x1ff, z8)
		}
	}()

	return s, nil
}

func (s *session) sendRaw(plain []byte) error {
	if s.conn == nil || s.addr == nil {
		return net.ErrClosed
	}
	_, err := s.conn.WriteToUDP(TransCodeBlob(plain), s.addr)
	return err
}

func (s *session) msgDisco(stage byte) []byte {
	b := make([]byte, 88)
	b[0], b[1], b[2], b[3] = 0x04, 0x02, iotcVerTx, 0x02
	binary.LittleEndian.PutUint16(b[4:], 72)
	binary.LittleEndian.PutUint16(b[8:], cmdDiscoReq)
	binary.LittleEndian.PutUint16(b[10:], 0x0021)
	copy(b[16:36], s.parent.creds.UID)
	copy(b[52:56], sdkVer4391)
	copy(b[56:64], s.sid)
	b[64] = stage
	if stage == 1 {
		copy(b[74:82], s.parent.creds.AuthKey)
	}
	return b
}

func (s *session) msgP2P(cmd uint16) []byte {
	b := make([]byte, 52)
	b[0], b[1], b[2], b[3] = 0x04, 0x02, iotcVerTx, 0x02
	binary.LittleEndian.PutUint16(b[4:], 36)
	binary.LittleEndian.PutUint16(b[8:], cmd)
	binary.LittleEndian.PutUint16(b[10:], 0x0033)
	copy(b[16:36], s.parent.creds.UID)
	copy(b[36:44], s.sid)
	copy(b[48:52], sdkVer4391)
	return b
}

func (s *session) wrapData(ch byte, payload []byte) []byte {
	s.mu.Lock()
	seq := s.iotcSeq[ch]
	s.iotcSeq[ch]++
	s.mu.Unlock()

	bodySize := 12 + len(payload)
	b := make([]byte, 16+bodySize)
	b[0], b[1], b[2], b[3] = 0x04, 0x02, iotcVerTx, 0x0a
	binary.LittleEndian.PutUint16(b[4:], uint16(bodySize))
	binary.LittleEndian.PutUint16(b[6:], seq)
	binary.LittleEndian.PutUint16(b[8:], cmdDataTX)
	binary.LittleEndian.PutUint16(b[10:], 0x0021)
	copy(b[12:14], s.sid[:2])
	b[14] = ch
	b[15] = 0x00
	binary.LittleEndian.PutUint32(b[16:], 0x0000000c)
	copy(b[20:28], s.sid[:8])
	copy(b[28:], payload)
	return b
}

func (s *session) msgKeepalive() []byte {
	b := make([]byte, 24)
	b[0], b[1], b[2], b[3] = 0x04, 0x02, iotcVerTx, 0x0a
	binary.LittleEndian.PutUint16(b[4:], 8)
	binary.LittleEndian.PutUint16(b[8:], cmdKeepReq)
	binary.LittleEndian.PutUint16(b[10:], 0x0021)
	copy(b[16:24], s.sid[:8])
	return b
}

func (s *session) msgAVLogin(magic uint16, size int, flags uint16, randID []byte) []byte {
	b := make([]byte, size)
	binary.LittleEndian.PutUint16(b[0:], magic)
	binary.LittleEndian.PutUint16(b[2:], avProtoVer)
	binary.LittleEndian.PutUint16(b[16:], uint16(size-24))
	binary.LittleEndian.PutUint16(b[18:], flags)
	copy(b[20:24], randID[:4])
	copy(b[24:280], s.parent.creds.Identity)
	tokHash := sha256.Sum256([]byte(s.parent.creds.Token))
	copy(b[281:313], tokHash[:])
	binary.LittleEndian.PutUint32(b[538:], 1)
	binary.LittleEndian.PutUint32(b[542:], 4)
	binary.LittleEndian.PutUint32(b[546:], 0x001f07fb)
	binary.LittleEndian.PutUint16(b[560:], 3)
	binary.LittleEndian.PutUint16(b[562:], 1)
	binary.LittleEndian.PutUint32(b[566:], 1)
	return b
}

func (s *session) msgAVAck() []byte {
	s.mu.Lock()
	avSeq := s.avSeq
	s.avSeq++
	start := s.rxPktStart
	end := s.rxPktEnd
	if s.rxPktInit {
		s.rxPktStart = s.rxPktEnd
	}
	cmdSeq := s.rxCmdSeq
	ackCnt := s.ackCnt
	s.ackCnt++
	s.mu.Unlock()

	b := make([]byte, 24)
	binary.LittleEndian.PutUint16(b[0:], 0x0009)
	binary.LittleEndian.PutUint16(b[2:], avProtoVer)
	binary.LittleEndian.PutUint16(b[4:], avSeq)
	binary.LittleEndian.PutUint16(b[8:], start)
	binary.LittleEndian.PutUint16(b[10:], end)
	binary.LittleEndian.PutUint16(b[12:], cmdSeq)
	binary.LittleEndian.PutUint16(b[18:], ackCnt)
	binary.LittleEndian.PutUint16(b[20:], uint16(time.Now().UnixMilli()))
	return b
}

func (s *session) sendIOCtrlReliable(ctrlType uint32, ctrlData []byte) error {
	return s.sendIOCtrlBounded(ctrlType, ctrlData, 5, 250*time.Millisecond)
}

func (s *session) sendIOCtrlBounded(ctrlType uint32, ctrlData []byte, maxAttempts int, perAttemptTimeout time.Duration) error {
	s.mu.Lock()
	cmdSeq := s.cmdSeq
	s.cmdSeq++
	s.mu.Unlock()

	// Drain any stale ACK values queued from earlier periodic 0x0009 packets
	for {
		select {
		case <-s.ioAckCh:
		default:
			goto drained
		}
	}
drained:

	for attempt := 0; attempt < maxAttempts; attempt++ {
		s.mu.Lock()
		avSeq := s.avSeq
		s.avSeq++
		s.mu.Unlock()

		b := make([]byte, 40+len(ctrlData))
		binary.LittleEndian.PutUint16(b[0:], 0x000c)
		binary.LittleEndian.PutUint16(b[2:], avProtoVer)
		binary.LittleEndian.PutUint16(b[4:], avSeq)
		binary.LittleEndian.PutUint16(b[16:], 0x7000)
		binary.LittleEndian.PutUint16(b[18:], cmdSeq)
		binary.LittleEndian.PutUint16(b[20:], 1)
		binary.LittleEndian.PutUint16(b[22:], 0)
		binary.LittleEndian.PutUint32(b[24:], uint32(4+len(ctrlData)))
		binary.LittleEndian.PutUint32(b[28:], uint32(cmdSeq))
		binary.LittleEndian.PutUint32(b[36:], ctrlType)
		copy(b[40:], ctrlData)
		if err := s.sendRaw(s.wrapData(0, b)); err != nil {
			return err
		}
		timer := time.NewTimer(perAttemptTimeout)
		for {
			select {
			case acked := <-s.ioAckCh:
				if int16(acked-cmdSeq) >= 0 {
					timer.Stop()
					return nil
				}
			case <-timer.C:
				goto retry
			case <-s.stopCh:
				timer.Stop()
				return net.ErrClosed
			}
		}
	retry:
	}
	return fmt.Errorf("ioctrl 0x%x seq=%d ack timeout", ctrlType, cmdSeq)
}

func (s *session) buildRDT(pktType byte, seq uint32, b16, b17 byte, payload []byte) []byte {
	b := make([]byte, 20+len(payload))
	binary.LittleEndian.PutUint32(b[0:], rdtMagic)
	b[4] = pktType
	b[5] = 0x05
	binary.LittleEndian.PutUint16(b[6:], uint16(len(payload)))
	binary.LittleEndian.PutUint32(b[8:], seq)
	b[16] = b16
	b[17] = b17
	copy(b[20:], payload)
	return b
}

func (s *session) sendRDTDataReliable(payload []byte) error {
	_, _, err := s.sendRDTDataReliableInfo(payload)
	return err
}

func (s *session) sendRDTDataReliableInfo(payload []byte) (uint32, int, error) {
	// Wait briefly if robot's dynamic remoteRdtID hasn't arrived yet
	for i := 0; i < 20; i++ {
		s.mu.Lock()
		dst := s.remoteRdtID
		s.mu.Unlock()
		if dst != 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	s.mu.Lock()
	dstID := s.remoteRdtID
	if dstID == 0 {
		s.mu.Unlock()
		return 0, 0, errors.New("RDT channel not ready yet")
	}
	seq := s.rdtTxSeq
	s.rdtTxSeq++
	ackCh := make(chan struct{}, 1)
	s.rdtTxAckMap[seq] = ackCh
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.rdtTxAckMap, seq)
		s.mu.Unlock()
	}()

	pkt := s.buildRDT(rdtTypeData, seq, 0x01, dstID, payload)
	for attempt := 1; attempt <= 3; attempt++ {
		if err := s.sendRaw(s.wrapData(1, pkt)); err != nil {
			return seq, attempt, err
		}
		select {
		case <-ackCh:
			return seq, attempt, nil
		case <-time.After(300 * time.Millisecond):
		case <-s.stopCh:
			return seq, attempt, net.ErrClosed
		}
	}
	return seq, 3, fmt.Errorf("RDT TX seq=%d ack timeout", seq)
}

func (s *session) msgClientClose() []byte {
	b := make([]byte, 24)
	b[0], b[1], b[2], b[3] = 0x04, 0x02, iotcVerTx, 0x0a
	binary.LittleEndian.PutUint16(b[4:], 8)
	binary.LittleEndian.PutUint16(b[8:], cmdClientClose)
	binary.LittleEndian.PutUint16(b[10:], 0x0021)
	copy(b[16:24], s.sid[:8])
	return b
}

func (s *session) stopKeepalive() {
	if s.kaStopCh != nil {
		s.kaStopOnce.Do(func() {
			close(s.kaStopCh)
		})
	}
	s.kaWG.Wait()
}

func (s *session) closeGraceful() {
	s.stopOnce.Do(func() {
		// 1. Stop periodic keepalives & stream-kick tickers first so nothing races with teardown.
		s.stopKeepalive()

		peerLive := s.conn != nil && s.addr != nil && !s.remoteClosed.Load() && !s.stalled.Load()

		// 2. Stop active AV streams (0x02ff STOP_VIDEO + 0x0301 STOP_AUDIO) before closing IOTC,
		//    matching official ROLA 2.2.1 teardown so the robot's video sender never wedges on fast reconnect.
		if peerLive && s.avStarted.Load() {
			z8 := make([]byte, 8)
			_ = s.sendIOCtrlBounded(0x02ff, z8, 2, 150*time.Millisecond)
			_ = s.sendIOCtrlBounded(0x0301, z8, 2, 150*time.Millisecond)
		}

		// 3. Silence local ch=0 ACK/sync replies (equivalent to avClientStop + avClientExit).
		s.avStopped.Store(true)

		// 4. Official RDT bidirectional teardown (RDT_Create_Exit + RDT_Abort: 0x70, 0x04, 0x20, 0x04).
		s.mu.Lock()
		dstID := s.remoteRdtID
		s.mu.Unlock()
		if peerLive && dstID != 0 {
			for i, rt := range []byte{rdtTypeExit, rdtTypeCtrlAck, rdtTypeAbort, rdtTypeCtrlAck} {
				if i > 0 {
					time.Sleep(1 * time.Millisecond)
				}
				_ = s.sendRaw(s.wrapData(1, s.buildRDT(rt, 0, 0x00, dstID, nil)))
			}
			if s.rdtAbortAckCh != nil {
				select {
				case <-s.rdtAbortAckCh:
				case <-time.After(180 * time.Millisecond):
				}
			}
		}

		// 5. Official IOTC_Session_Close: 3x 0x0417 outer packets, then close UDP socket.
		if s.conn != nil && s.addr != nil && !s.remoteClosed.Load() {
			pktClose := s.msgClientClose()
			for i := 0; i < 3; i++ {
				if i > 0 {
					time.Sleep(2 * time.Millisecond)
				}
				_ = s.sendRaw(pktClose)
			}
			time.Sleep(3 * time.Millisecond)
		}

		if s.stopCh != nil {
			close(s.stopCh)
		}
		if s.conn != nil {
			_ = s.conn.Close()
		}
		if s.readerStarted.Load() && s.doneCh != nil {
			<-s.doneCh
		}
	})
}

func (s *session) keepaliveLoop() {
	defer s.kaWG.Done()
	ackTick := time.NewTicker(45 * time.Millisecond)
	kaTick := time.NewTicker(2 * time.Second)
	rdtTick := time.NewTicker(1500 * time.Millisecond)
	avKaTick := time.NewTicker(10 * time.Second)
	stallTick := time.NewTicker(3 * time.Second)
	statTick := time.NewTicker(60 * time.Second)
	defer ackTick.Stop()
	defer kaTick.Stop()
	defer rdtTick.Stop()
	defer avKaTick.Stop()
	defer stallTick.Stop()
	defer statTick.Stop()

	z8 := make([]byte, 8)
	for {
		select {
		case <-s.kaStopCh:
			return
		case <-s.stopCh:
			return
		case <-ackTick.C:
			if !s.avStopped.Load() {
				_ = s.sendRaw(s.wrapData(0, s.msgAVAck()))
			}
		case <-kaTick.C:
			_ = s.sendRaw(s.msgKeepalive())
		case <-rdtTick.C:
			_ = s.sendRaw(s.wrapData(1, s.buildRDT(rdtTypeHello, 0, 0x00, 0x01, nil)))
		case <-avKaTick.C:
			if !s.avStopped.Load() {
				go func() {
					if !s.avStopped.Load() {
						_ = s.sendIOCtrlReliable(0x1ff, z8)
					}
				}()
			}
		case <-statTick.C:
			st := s.parent.Status()
			log.Printf("[tutk] stats: frames=%d audio=%d rxPkts=%d gaps=%d ooo=%d wraps=%d batt=%d%% chg=%d",
				st.FramesReceived, st.AudioCount, st.RxPackets, st.PacketGaps, st.OutOfOrder, st.SeqWraps, st.Battery, st.Charge)
		case <-stallTick.C:
			s.mu.Lock()
			idle := time.Since(s.lastRxAt)
			s.mu.Unlock()
			if idle > 15*time.Second {
				log.Printf("[tutk] session stalled (%v without RX), resetting", idle.Round(time.Second))
				s.stalled.Store(true)
				go s.closeGraceful()
				return
			}
		}
	}
}

func (s *session) readerLoop() {
	defer s.doneOnce.Do(func() { close(s.doneCh) })
	buf := make([]byte, 4096)
	for {
		select {
		case <-s.stopCh:
			return
		default:
		}
		_ = s.conn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		n, addr, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		if !addr.IP.Equal(s.addr.IP) {
			continue
		}
		rxAt := time.Now()
		dec := ReverseTransCodeBlob(buf[:n])
		if len(dec) < 16 || dec[0] != 0x04 || dec[1] != 0x02 {
			continue
		}

		s.mu.Lock()
		s.lastRxAt = rxAt
		s.mu.Unlock()

		cmd := binary.LittleEndian.Uint16(dec[8:])
		switch cmd {
		case cmdKeepRes:
		case cmdDeviceClose:
			log.Printf("[tutk] received remote close (0x0418) from robot")
			s.remoteClosed.Store(true)
			s.avStopped.Store(true)
			go s.closeGraceful()
			return
		case cmdDataRX:
			if len(dec) <= 28 {
				continue
			}
			ch := dec[14]
			inner := dec[28:]
			if ch == 0 {
				s.handleCh0(inner, rxAt)
			} else if ch == 1 {
				s.handleCh1RDT(inner, rxAt)
			}
		}
	}
}

func (s *session) handleCh0(inner []byte, rxAt time.Time) {
	if len(inner) < 4 {
		return
	}
	magic := binary.LittleEndian.Uint16(inner[0:])
	switch magic {
	case 0x2100:
		select {
		case s.avLoginCh <- struct{}{}:
		default:
		}
	case 0x080a:
		if !s.avStopped.Load() && len(inner) >= 10 {
			resp := make([]byte, 20)
			binary.LittleEndian.PutUint16(resp[0:], 0x000b)
			binary.LittleEndian.PutUint16(resp[2:], avProtoVer)
			copy(resp[8:10], inner[8:10])
			resp[10] = 0x03
			resp[12] = 0x04
			_ = s.sendRaw(s.wrapData(0, resp))
		}
	case 0x0009:
		if len(inner) >= 14 {
			acked := binary.LittleEndian.Uint16(inner[12:])
			if acked != 0xffff {
				select {
				case s.ioAckCh <- acked:
				default:
				}
			}
		}
	case 0x000b:
	default:
		if inner[0] == 0x0c {
			s.handleAVPacket(inner, rxAt)
		}
	}
}

func (s *session) handleAVPacket(inner []byte, rxAt time.Time) {
	if len(inner) < 36 {
		return
	}
	flags := inner[1]
	hdrOff := 16
	if flags&0x08 != 0 {
		hdrOff = 24
	}
	if len(inner) < hdrOff+20 {
		return
	}
	sub := inner[hdrOff:]
	chType := sub[0]
	subFlags := sub[1]
	pktSeq := binary.LittleEndian.Uint16(sub[2:])
	pktTotal := binary.LittleEndian.Uint16(sub[4:])
	pktIdxOrInfo := binary.LittleEndian.Uint16(sub[6:])
	payloadLen := int(binary.LittleEndian.Uint16(sub[8:]))
	frameNo := binary.LittleEndian.Uint32(sub[16:])

	if chType != 0x03 && chType != 0x05 && chType != 0x07 {
		if chType == 0x00 && (subFlags == 0x10 || subFlags == 0x70) {
			s.mu.Lock()
			s.rxCmdSeq = pktSeq
			s.mu.Unlock()
			dataStart := hdrOff + 20
			if dataStart+4 <= len(inner) {
				end := min(len(inner), dataStart+payloadLen)
				if end < dataStart+4 {
					end = len(inner)
				}
				s.handleIOCtrlResp(inner[dataStart:end])
			}
			if !s.avStopped.Load() {
				_ = s.sendRaw(s.wrapData(0, s.msgAVAck()))
			}
		}
		return
	}

	s.mu.Lock()
	s.rxPktInit = true
	s.rxPktEnd = pktSeq
	s.mu.Unlock()

	dataStart := hdrOff + 20
	if dataStart+payloadLen > len(inner) {
		payloadLen = len(inner) - dataStart
	}
	if payloadLen <= 0 {
		return
	}

	if rxAt.IsZero() {
		rxAt = time.Now()
	}
	mp := mediaPacket{
		chType:       chType,
		subFlags:     subFlags,
		pktSeq:       pktSeq,
		pktTotal:     pktTotal,
		pktIdxOrInfo: pktIdxOrInfo,
		frameNo:      frameNo,
		rxAt:         rxAt,
		chunk:        bytes.Clone(inner[dataStart : dataStart+payloadLen]),
	}

	// Both keyframes (0x05) and large motion P-frames (0x07, up to ~45+ packets)
	// can exceed the robot's TUTK send window. Acknowledge progress every 8
	// fragments so the sender never stalls waiting for the periodic ACK timer.
	// The final fragment still uses the usual whole-frame ACK below.
	if (chType == 0x05 || chType == 0x07) && subFlags&1 == 0 && pktIdxOrInfo < pktTotal && (pktIdxOrInfo+1)%8 == 0 && !s.avStopped.Load() {
		_ = s.sendRaw(s.wrapData(0, s.msgAVAck()))
	}
	ordered := s.reorder.Push(pktSeq, mp)
	s.parent.statMu.Lock()
	s.parent.rxPackets++
	s.parent.packetGaps = s.reorder.Gaps
	s.parent.outOfOrder = s.reorder.Reord
	s.parent.seqWraps = s.reorder.Wraps
	s.parent.statMu.Unlock()

	for _, pkt := range ordered {
		s.processOrderedMedia(pkt)
	}
}

func (s *session) processOrderedMedia(mp mediaPacket) {
	if mp.chType == 0x03 {
		// Audio frame (G.711 A-law)
		audioCodec := CodecPCMA
		audioFlags := byte(0x02)
		data := mp.chunk
		var fi FrameInfo
		hasFI := false
		if mp.pktIdxOrInfo == 0x0010 && len(data) >= 16 {
			if parsed, ok := ParseFrameInfo16(data[len(data)-16:]); ok {
				fi = parsed
				hasFI = true
				audioCodec = byte(parsed.CodecID)
				audioFlags = parsed.Flags
			}
			data = data[:len(data)-16]
		}
		s.parent.statMu.Lock()
		s.parent.audioCodec = audioCodec
		s.parent.audioFlags = audioFlags
		s.parent.audioCount++
		s.parent.hasAudio = true
		s.parent.statMu.Unlock()
		if s.parent.cb.OnAudio != nil && len(data) > 0 {
			rxAt := mp.rxAt
			if rxAt.IsZero() {
				rxAt = time.Now()
			}
			s.parent.cb.OnAudio(AudioFrame{
				Codec:        audioCodec,
				Flags:        audioFlags,
				Data:         data,
				TutkFrameNo:  mp.frameNo,
				RxAt:         rxAt,
				RxMonoNs:     MonoNs(rxAt),
				HasFrameInfo: hasFI,
				FrameInfo:    fi,
			})
		}
		return
	}

	// Video frame (0x05 = I-frame, 0x07 = P-frame)
	isLast := (mp.subFlags & 0x01) != 0
	var idx uint16
	chunk := mp.chunk
	videoCodec := CodecH265
	var fi FrameInfo
	hasFI := false
	if isLast {
		if mp.pktTotal > 0 {
			idx = mp.pktTotal - 1
		}
		if mp.pktIdxOrInfo == 0x0010 && len(chunk) >= 16 {
			if parsed, ok := ParseFrameInfo16(chunk[len(chunk)-16:]); ok {
				fi = parsed
				hasFI = true
				videoCodec = byte(parsed.CodecID)
			}
			chunk = chunk[:len(chunk)-16]
		}
	} else {
		idx = mp.pktIdxOrInfo
	}

	if s.videoAsm != nil && s.videoAsm.frameNo != mp.frameNo {
		s.videoAsm = nil
	}
	if s.videoAsm == nil {
		s.videoAsm = &frameAsm{
			frameNo:    mp.frameNo,
			total:      mp.pktTotal,
			chunks:     make(map[uint16][]byte, mp.pktTotal),
			chType:     mp.chType,
			firstRxAt:  mp.rxAt,
			lastRxAt:   mp.rxAt,
			videoCodec: CodecH265,
		}
	}
	if !mp.rxAt.IsZero() {
		if s.videoAsm.firstRxAt.IsZero() || mp.rxAt.Before(s.videoAsm.firstRxAt) {
			s.videoAsm.firstRxAt = mp.rxAt
		}
		if s.videoAsm.lastRxAt.IsZero() || mp.rxAt.After(s.videoAsm.lastRxAt) {
			s.videoAsm.lastRxAt = mp.rxAt
		}
	}
	if hasFI {
		s.videoAsm.hasFrameInfo = true
		s.videoAsm.frameInfo = fi
		s.videoAsm.videoCodec = videoCodec
	}
	s.videoAsm.chunks[idx] = chunk

	if len(s.videoAsm.chunks) == int(s.videoAsm.total) {
		asm := s.videoAsm
		var full bytes.Buffer
		complete := true
		for i := uint16(0); i < asm.total; i++ {
			part, ok := asm.chunks[i]
			if !ok {
				complete = false
				break
			}
			full.Write(part)
		}
		s.videoAsm = nil
		if complete {
			raw := full.Bytes()
			vc := asm.videoCodec
			isKey := asm.chType == 0x05 || (asm.hasFrameInfo && asm.frameInfo.Flags == 0x01) || HasParamSet(raw, vc)
			codecName := "hevc"
			if vc == CodecH264 {
				codecName = "h264"
			}
			if isKey {
				s.gotKeyFrame = true
			}
			completeAt := asm.lastRxAt
			if completeAt.IsZero() {
				completeAt = time.Now()
			}
			firstAt := asm.firstRxAt
			if firstAt.IsZero() {
				firstAt = completeAt
			}
			s.parent.statMu.Lock()
			s.parent.framesReceived++
			if s.gotKeyFrame {
				s.parent.lastFrameAt = completeAt
			}
			s.parent.codecName = codecName
			gaps := s.parent.packetGaps
			ooo := s.parent.outOfOrder
			s.parent.statMu.Unlock()
			if s.parent.cb.OnVideo != nil {
				s.parent.cb.OnVideo(VideoFrame{
					Codec:            vc,
					Data:             raw,
					IsKey:            isKey,
					TutkFrameNo:      asm.frameNo,
					PktTotal:         asm.total,
					RxFirstAt:        firstAt,
					RxCompleteAt:     completeAt,
					RxFirstMonoNs:    MonoNs(firstAt),
					RxCompleteMonoNs: MonoNs(completeAt),
					HasFrameInfo:     asm.hasFrameInfo,
					FrameInfo:        asm.frameInfo,
					UDPGaps:          gaps,
					UDPOOO:           ooo,
				})
			}
		}
		if !s.avStopped.Load() {
			_ = s.sendRaw(s.wrapData(0, s.msgAVAck()))
		}
	}
}

func (s *session) handleCh1RDT(inner []byte, rxAt time.Time) {
	if len(inner) < 20 || binary.LittleEndian.Uint32(inner[0:]) != rdtMagic {
		return
	}
	pktType := inner[4]
	payLen := int(binary.LittleEndian.Uint16(inner[6:]))
	seq := binary.LittleEndian.Uint32(inner[8:])

	switch pktType {
	case rdtTypeHello:
		s.mu.Lock()
		s.remoteRdtID = inner[17]
		s.mu.Unlock()
		ack := s.buildRDT(rdtTypeHAck, seq, inner[16], inner[17], nil)
		_ = s.sendRaw(s.wrapData(1, ack))
		s.syncOnce.Do(func() {
			go s.initialSync()
		})
	case rdtTypeHAck, rdtTypeCtrlAck:
	case rdtTypeAbort:
		if s.rdtAbortAckCh != nil {
			s.rdtAbortOnce.Do(func() {
				close(s.rdtAbortAckCh)
			})
		}
	case rdtTypeData:
		s.mu.Lock()
		dstID := s.remoteRdtID
		s.mu.Unlock()
		ack := s.buildRDT(rdtTypeDAck, seq, 0x01, dstID, nil)
		_ = s.sendRaw(s.wrapData(1, ack))
		if !s.rdtRxAcked[seq] {
			s.rdtRxAcked[seq] = true
			if len(s.rdtRxAcked) > 4096 {
				// Bound dedup map memory over multi-day sessions
				clear(s.rdtRxAcked)
				s.rdtRxAcked[seq] = true
			}
			if 20+payLen <= len(inner) {
				s.processMavlinkPayload(inner[20:20+payLen], rxAt)
			}
		}
	case rdtTypeDAck:
		s.mu.Lock()
		ch := s.rdtTxAckMap[seq]
		s.mu.Unlock()
		if ch != nil {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
}

func (s *session) handleIOCtrlResp(raw []byte) {
	if len(raw) < 4 {
		return
	}
	ioType := binary.LittleEndian.Uint32(raw[0:4])
	pay := raw[4:]
	switch ioType {
	case IOCtrlSetQualityRsp, IOCtrlGetQualityRsp:
		if len(pay) >= 16 {
			lvl := binary.LittleEndian.Uint32(pay[0:4])
			br := binary.LittleEndian.Uint32(pay[4:8])
			flg := binary.LittleEndian.Uint32(pay[8:12])
			res := binary.LittleEndian.Uint32(pay[12:16])
			name, w, h := PresetForLevelBitrate(lvl, br)
			qi := QualityInfo{
				Known:     true,
				Preset:    name,
				Level:     lvl,
				Bitrate:   br,
				Flag:      flg,
				Result:    res,
				Width:     w,
				Height:    h,
				UpdatedAt: time.Now().Format(time.RFC3339),
			}
			s.parent.statMu.Lock()
			s.parent.quality = qi
			s.parent.statMu.Unlock()
			targetCh := s.qualityGetCh
			if ioType == IOCtrlSetQualityRsp {
				targetCh = s.qualitySetCh
			}
			select {
			case targetCh <- qi:
			default:
			}
		}
	case IOCtrlSetQualityR2, IOCtrlGetQualityR2:
		if len(pay) >= 24 {
			// V2 layout: user_level(0), user_bitrate(4), ipc_level(8), ipc_bitrate(12), flag(16), result(20)
			lvl := binary.LittleEndian.Uint32(pay[8:12])
			br := binary.LittleEndian.Uint32(pay[12:16])
			flg := binary.LittleEndian.Uint32(pay[16:20])
			res := binary.LittleEndian.Uint32(pay[20:24])
			name, w, h := PresetForLevelBitrate(lvl, br)
			qi := QualityInfo{
				Known:     true,
				Preset:    name,
				Level:     lvl,
				Bitrate:   br,
				Flag:      flg,
				Result:    res,
				Width:     w,
				Height:    h,
				UpdatedAt: time.Now().Format(time.RFC3339),
			}
			s.parent.statMu.Lock()
			s.parent.quality = qi
			s.parent.statMu.Unlock()
			targetCh := s.qualityGetCh
			if ioType == IOCtrlSetQualityR2 {
				targetCh = s.qualitySetCh
			}
			select {
			case targetCh <- qi:
			default:
			}
		}
	}
}

func (s *session) processMavlinkPayload(payload []byte, rxAt time.Time) {
	batch := mavlink.ParseFrames(payload)
	if len(batch.MsgIDs) == 0 {
		return
	}
	if rxAt.IsZero() {
		rxAt = time.Now()
	}
	nowStr := rxAt.Format(time.RFC3339)

	var prevBatt, prevChg int
	var prevBits uint32
	var hadBits bool

	s.parent.statMu.Lock()
	for _, id := range batch.MsgIDs {
		s.parent.msgCounts[id]++
	}
	if batch.Battery != nil {
		prevBatt = s.parent.battery
		prevChg = s.parent.charge
		s.parent.battery = batch.Battery.Battery
		s.parent.charge = batch.Battery.Charge
		s.parent.measuredVoltage = batch.Battery.MeasuredVoltage
		s.parent.measuredCurrent = batch.Battery.MeasuredCurrent
		s.parent.estimatedVoltage = batch.Battery.EstimatedVoltage
		s.parent.chargeVoltage = batch.Battery.ChargeVoltage
	}
	if batch.EboStatus != nil {
		hadBits = s.parent.hasEboStatus
		prevBits = s.parent.eboStatusBits
		s.parent.hasEboStatus = true
		s.parent.eboStatusBits = batch.EboStatus.BitStatus
		s.parent.eboStatusHex = fmt.Sprintf("0x%08x", batch.EboStatus.BitStatus)
		s.parent.petModules = batch.EboStatus.PetModules
	}
	if batch.Heartbeat != nil {
		s.parent.heartbeatExtra = batch.Heartbeat.ExtraValue
		s.parent.heartbeatCount++
	}
	for _, pv := range batch.Params {
		s.parent.params[pv.ID] = ParamEntry{
			Value:     pv.Value,
			Type:      pv.Type,
			UpdatedAt: nowStr,
		}
	}
	s.parent.statMu.Unlock()

	if batch.Battery != nil {
		battData := map[string]any{
			"battery":           batch.Battery.Battery,
			"charge":            batch.Battery.Charge,
			"voltage_v":         round3(batch.Battery.MeasuredVoltage),
			"current_a":         round3(batch.Battery.MeasuredCurrent),
			"estimated_voltage": round3(batch.Battery.EstimatedVoltage),
			"charge_voltage":    round3(batch.Battery.ChargeVoltage),
		}
		// Unthrottled ~1 Hz electrical telemetry for world-model recording (motor current / voltage sag)
		s.parent.EmitTelemetryRecord("battery", rxAt, battData)
		if s.parent.cb.OnTelemetry != nil {
			s.parent.cb.OnTelemetry(batch.Battery.Battery, batch.Battery.Charge)
		}
		if batch.Battery.Battery != prevBatt || batch.Battery.Charge != prevChg {
			s.parent.PublishEvent("battery", map[string]any{
				"battery":   batch.Battery.Battery,
				"charge":    batch.Battery.Charge,
				"voltage_v": round3(batch.Battery.MeasuredVoltage),
				"current_a": round3(batch.Battery.MeasuredCurrent),
			})
		}
	}
	if batch.EboStatus != nil && (!hadBits || batch.EboStatus.BitStatus != prevBits) {
		stData := map[string]any{
			"bit_status":     batch.EboStatus.BitStatus,
			"bit_status_hex": fmt.Sprintf("0x%08x", batch.EboStatus.BitStatus),
			"pet_modules":    batch.EboStatus.PetModules,
		}
		s.parent.EmitTelemetryRecord("ebo_status", rxAt, stData)
		s.parent.PublishEvent("ebo_status", stData)
	}
	for _, pv := range batch.Params {
		pData := map[string]any{
			"id":    pv.ID,
			"value": pv.Value,
			"type":  pv.Type,
		}
		s.parent.EmitTelemetryRecord("param", rxAt, pData)
		s.parent.PublishEvent("param", pData)
	}
}

func (s *session) initialSync() {
	select {
	case <-time.After(300 * time.Millisecond):
	case <-s.kaStopCh:
		return
	case <-s.stopCh:
		return
	}
	if s.avStopped.Load() {
		return
	}
	// Query current video quality (0x9908)
	_ = s.sendIOCtrlReliable(IOCtrlGetQuality, make([]byte, 8))
	// Sync all known readable EBO SE device parameters so UI/API reflect true hardware state
	for _, k := range mavlink.KnownParamKeys {
		select {
		case <-s.kaStopCh:
			return
		case <-s.stopCh:
			return
		default:
		}
		_ = s.sendRDTDataReliable(mavlink.ParamRequestReadFrame(k))
		time.Sleep(45 * time.Millisecond)
	}
}
