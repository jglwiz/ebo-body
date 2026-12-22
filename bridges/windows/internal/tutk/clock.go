package tutk

import (
	"encoding/binary"
	"math"
	"time"
)

var (
	monoOrigin     = time.Now()
	monoOriginWall = monoOrigin.UTC()
)

// MonoNs returns a process-wide strictly monotonic nanosecond timestamp for t.
// Go's time.Time embeds a monotonic clock reading; Sub against monoOrigin uses
// the monotonic clock exclusively and is immune to NTP/system wall-clock jumps.
func MonoNs(t time.Time) int64 {
	return t.Sub(monoOrigin).Nanoseconds()
}

// MonoNow returns the current wall+monotonic timestamp and its monotonic nanoseconds.
func MonoNow() (time.Time, int64) {
	now := time.Now()
	return now, MonoNs(now)
}

// ClockOriginUTC returns the UTC wall-clock anchor corresponding to mono_ns = 0.
func ClockOriginUTC() string {
	return monoOriginWall.Format(time.RFC3339Nano)
}

// FrameInfo represents the 16-byte TUTK per-frame trailer verified on EBO SE hardware.
// Layout:
//   [0..1]   CodecID (uint16 LE: 0x0050=HEVC, 0x004e=H.264, 0x008a=PCMA)
//   [2]      Flags (video: 0x01=keyframe, 0x00=P-frame; audio: sample/ch flags)
//   [3]      CamIndex
//   [4]      OnlineNum
//   [5..7]   Reserve1
//   [8..11]  RobotRingIdx (uint32 LE; on EBO SE video: 0..511 rolling camera frame index)
//   [12..15] RobotTsMs (uint32 LE; on EBO SE video: monotonic hardware capture clock in ms)
type FrameInfo struct {
	CodecID      uint16
	Flags        byte
	CamIndex     byte
	OnlineNum    byte
	RobotRingIdx uint32
	RobotTsMs    uint32
}

// ParseFrameInfo16 decodes a 16-byte TUTK FRAMEINFO_t trailer.
func ParseFrameInfo16(b []byte) (FrameInfo, bool) {
	if len(b) < 16 {
		return FrameInfo{}, false
	}
	return FrameInfo{
		CodecID:      binary.LittleEndian.Uint16(b[0:2]),
		Flags:        b[2],
		CamIndex:     b[3],
		OnlineNum:    b[4],
		RobotRingIdx: binary.LittleEndian.Uint32(b[8:12]),
		RobotTsMs:    binary.LittleEndian.Uint32(b[12:16]),
	}, true
}

// VideoFrame carries one complete Annex-B video access unit plus hardware and host timestamps.
type VideoFrame struct {
	Codec            byte
	Data             []byte
	IsKey            bool
	TutkFrameNo      uint32
	PktTotal         uint16
	RxFirstAt        time.Time
	RxCompleteAt     time.Time
	RxFirstMonoNs    int64
	RxCompleteMonoNs int64
	HasFrameInfo     bool
	FrameInfo        FrameInfo
	UDPGaps          int
	UDPOOO           int
}

// AudioFrame carries one live audio chunk plus hardware and host timestamps.
type AudioFrame struct {
	Codec        byte
	Flags        byte
	Data         []byte
	TutkFrameNo  uint32
	RxAt         time.Time
	RxMonoNs     int64
	HasFrameInfo bool
	FrameInfo    FrameInfo
}

// ControlMeta supplies semantic caller context when transmitting an RDT control command.
type ControlMeta struct {
	Source     string
	Action     string
	LX         float32
	LY         float32
	RX         float32
	RY         float32
	Buttons    byte
	SegmentIdx int // >=0 for trajectory segments; negative omitted
	ClientSeq  int64
	ClientTsMs int64
	Extra      map[string]any
}

// ControlRecord is emitted for every wire-level RDT control packet transmitted to the robot.
type ControlRecord struct {
	Seq           uint64         `json:"seq"`
	TxMonoNs      int64          `json:"tx_mono_ns"`
	AckMonoNs     int64          `json:"ack_mono_ns,omitempty"`
	RttMs         float64        `json:"rtt_ms,omitempty"`
	WallTs        string         `json:"wall_ts"`
	Acked         bool           `json:"acked"`
	Error         string         `json:"error,omitempty"`
	RdtSeq        uint32         `json:"rdt_seq"`
	Attempts      int            `json:"attempts"`
	Source        string         `json:"source"`
	Action        string         `json:"action"`
	MavlinkMsgID  byte           `json:"mavlink_msgid"`
	LX            float32        `json:"lx"`
	LY            float32        `json:"ly"`
	RX            float32        `json:"rx"`
	RY            float32        `json:"ry"`
	Buttons       byte           `json:"buttons"`
	SegmentIdx    *int           `json:"segment_idx,omitempty"`
	ClientSeq     int64          `json:"client_seq,omitempty"`
	ClientTsMs    int64          `json:"client_ts_ms,omitempty"`
	OnboardSpeed  *float32       `json:"onboard_speed,omitempty"`
	AutoAvoidance *bool          `json:"auto_avoidance,omitempty"`
	FallArrest    *bool          `json:"fall_arrest,omitempty"`
	Extra         map[string]any `json:"extra,omitempty"`
}

// TelemetryRecord captures an unthrottled robot telemetry/state sample with monotonic timestamp.
type TelemetryRecord struct {
	Type     string         `json:"type"`
	MonoNs   int64          `json:"mono_ns"`
	WallTs   string         `json:"wall_ts"`
	Data     map[string]any `json:"data,omitempty"`
}

func roundMs3(d time.Duration) float64 {
	return math.Round(float64(d.Nanoseconds())/1e3) / 1000.0
}
