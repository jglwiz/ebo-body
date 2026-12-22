package mavlink

import (
	"encoding/binary"
	"encoding/hex"
	"math"
	"strings"
)

const (
	MsgIDIPCStatusReq     byte   = 10
	MsgIDIPCStatusReport  byte   = 11
	MsgIDSystemInfo       byte   = 15
	MsgIDCommand          byte   = 200
	MsgIDCommandAck       byte   = 201
	MsgIDMotor            byte   = 202
	MsgIDEboStatus        byte   = 203
	MsgIDMotorResp        byte   = 203 // backward-compatible alias
	MsgIDSpeedLevel       byte   = 205
	MsgIDBattery          byte   = 207
	MsgIDHeartbeat        byte   = 222
	MsgIDParamRequestRead byte   = 226
	MsgIDParamRequestList byte   = 227
	MsgIDParamValue       byte   = 228
	MsgIDParamSet         byte   = 229
	CmdDock               uint16 = 40154

	// Motor joystick mode byte (payload[16] in GAMEPAD_RAW_MINI / msgid=202):
	// 0 = single-stick IMU heading-lock mode (ROLA LiveViewModel.p)
	// 1 = dual-stick independent throttle + continuous steering mode (ROLA LiveViewModel.q)
	MotorModeSingle byte = 0
	MotorModeDual   byte = 1
)

// KnownParamKeys lists the verified readable EBO SE MAVLink parameter IDs
// confirmed via PARAM_REQUEST_READ(226) -> PARAM_VALUE(228) on real hardware.
var KnownParamKeys = []string{
	"control-auto_avoidance",
	"control-fallarrest",
	"control-speed",
	"video-night_vision",
	"display-enable",
	"security_patrol-enable",
	"power-sleep",
	"audio-volume",
	"audio-call_volume",
	"camera-movement_record",
	"video-video_encryption",
	"time-timezone",
}

type ParamToggle struct {
	Group string
	Key   string
	Value float32
}

// ParamToggles matches the exact 12 feature toggles exposed by bridges/wsl/ebo_server_x86.py.
var ParamToggles = map[string]ParamToggle{
	"eyes_on":    {Group: "display", Key: "enable", Value: 1.0},
	"eyes_off":   {Group: "display", Key: "enable", Value: 0.0},
	"night_on":   {Group: "video", Key: "night_vision", Value: 1.0},
	"night_off":  {Group: "video", Key: "night_vision", Value: 0.0},
	"avoid_on":   {Group: "control", Key: "auto_avoidance", Value: 1.0},
	"avoid_off":  {Group: "control", Key: "auto_avoidance", Value: 0.0},
	"fall_on":    {Group: "control", Key: "fallarrest", Value: 1.0},
	"fall_off":   {Group: "control", Key: "fallarrest", Value: 0.0},
	"patrol_on":  {Group: "security_patrol", Key: "enable", Value: 1.0},
	"patrol_off": {Group: "security_patrol", Key: "enable", Value: 0.0},
	"sleep":      {Group: "power", Key: "sleep", Value: 1.0},
	"wake":       {Group: "power", Key: "sleep", Value: 0.0},
}

// CRC computes MAVLink v1 X.25/MCRF4XX CRC with crcExtra byte.
func CRC(data []byte, crcExtra byte) uint16 {
	crc := uint16(0xFFFF)
	acc := func(b byte) {
		t := b ^ byte(crc&0xFF)
		t = (t ^ (t << 4)) & 0xFF
		crc = (crc >> 8) ^ (uint16(t) << 8) ^ (uint16(t) << 3) ^ (uint16(t) >> 4)
	}
	for _, b := range data {
		acc(b)
	}
	acc(crcExtra)
	return crc
}

func buildFrame(msgid byte, payload []byte, crcExtra byte) []byte {
	hdr := []byte{byte(len(payload)), 0, 0, 0, msgid}
	body := make([]byte, 0, len(hdr)+len(payload))
	body = append(body, hdr...)
	body = append(body, payload...)
	crc := CRC(body, crcExtra)
	out := make([]byte, 0, 1+len(body)+2)
	out = append(out, 0xfe)
	out = append(out, body...)
	out = binary.LittleEndian.AppendUint16(out, crc)
	return out
}

// MotorFrame builds a MAVLink msgid=202 motor command frame.
// ly > 0 moves forward (negated on wire to match robot coordinate convention); rx > 0 turns right.
func MotorFrame(lx, ly, rx, ry float32, buttons byte) []byte {
	negLY := -ly
	if negLY == 0 {
		negLY = 0 // normalize IEEE-754 -0.0 to +0.0
	}
	payload := make([]byte, 17)
	binary.LittleEndian.PutUint32(payload[0:], math.Float32bits(lx))
	binary.LittleEndian.PutUint32(payload[4:], math.Float32bits(negLY))
	binary.LittleEndian.PutUint32(payload[8:], math.Float32bits(rx))
	binary.LittleEndian.PutUint32(payload[12:], math.Float32bits(ry))
	payload[16] = buttons
	return buildFrame(MsgIDMotor, payload, 211)
}

// ParamSetTypedFrame builds a MAVLink msgid=229 parameter set frame with explicit param_type
// (11 = boolean/toggle, 9 = numeric setting such as control-speed or audio-volume).
func ParamSetTypedFrame(group, key string, value float32, paramType byte) []byte {
	payload := make([]byte, 39)
	binary.LittleEndian.PutUint32(payload[0:], math.Float32bits(value))
	payload[4] = 255
	payload[5] = 3
	pid := group + "-" + key
	if len(pid) > 32 {
		pid = pid[:32]
	}
	copy(payload[6:38], pid)
	payload[38] = paramType
	return buildFrame(MsgIDParamSet, payload, 208)
}

// ParamSetFrame builds a MAVLink msgid=229 boolean parameter toggle frame (param_type=11).
func ParamSetFrame(group, key string, value float32) []byte {
	return ParamSetTypedFrame(group, key, value, 11)
}

// ParamRequestReadFrame builds a MAVLink msgid=226 request to read a single parameter by name.
func ParamRequestReadFrame(paramID string) []byte {
	payload := make([]byte, 36)
	binary.LittleEndian.PutUint16(payload[0:], 0xFFFF) // param_index = -1 (lookup by param_id)
	payload[2] = 255                                   // target_system
	payload[3] = 3                                     // target_component
	if len(paramID) > 32 {
		paramID = paramID[:32]
	}
	copy(payload[4:36], paramID)
	return buildFrame(MsgIDParamRequestRead, payload, 100)
}

// SpeedLevelFrame builds a MAVLink msgid=205 speed level frame.
func SpeedLevelFrame(level byte) []byte {
	return buildFrame(MsgIDSpeedLevel, []byte{level}, 42)
}

// CommandFrame builds a MAVLink msgid=200 command frame (e.g., CmdDock = 40154).
func CommandFrame(command uint16) []byte {
	payload := make([]byte, 4)
	binary.LittleEndian.PutUint16(payload[0:], command)
	payload[2] = 255
	payload[3] = 1
	return buildFrame(MsgIDCommand, payload, 196)
}

// Telemetry holds parsed robot battery & charging status from msgid=207 frames.
type Telemetry struct {
	Battery          int
	Charge           int
	MeasuredVoltage  float32
	MeasuredCurrent  float32
	EstimatedVoltage float32
	ChargeVoltage    float32
}

// EboStatus holds parsed robot status bitflags from msgid=203 frames.
type EboStatus struct {
	BitStatus  uint32
	PetModules uint8
	RawHex     string
}

// Heartbeat holds parsed msgid=222 frames.
type Heartbeat struct {
	ExtraValue uint16
}

// ParamValue holds a single decoded parameter returned in msgid=228 frames.
type ParamValue struct {
	ID    string
	Value float32
	Type  byte
	Index uint16
	Count uint16
}

// ParsedBatch aggregates all MAVLink v1 frames found in one raw RDT payload.
type ParsedBatch struct {
	Battery   *Telemetry
	EboStatus *EboStatus
	Heartbeat *Heartbeat
	Params    []ParamValue
	MsgIDs    []byte
}

// ParseFrames decodes all valid MAVLink v1 frames present in an RDT payload.
func ParseFrames(data []byte) ParsedBatch {
	var out ParsedBatch
	for i := 0; i+8 <= len(data); {
		if data[i] != 0xfe {
			i++
			continue
		}
		plen := int(data[i+1])
		frameLen := 8 + plen
		if i+frameLen > len(data) {
			i++
			continue
		}
		msgid := data[i+5]
		pay := data[i+6 : i+6+plen]
		out.MsgIDs = append(out.MsgIDs, msgid)

		switch msgid {
		case MsgIDBattery:
			if plen >= 18 {
				tel := Telemetry{
					MeasuredVoltage:  math.Float32frombits(binary.LittleEndian.Uint32(pay[0:])),
					MeasuredCurrent:  math.Float32frombits(binary.LittleEndian.Uint32(pay[4:])),
					EstimatedVoltage: math.Float32frombits(binary.LittleEndian.Uint32(pay[8:])),
					ChargeVoltage:    math.Float32frombits(binary.LittleEndian.Uint32(pay[12:])),
					Battery:          int(pay[16]),
					Charge:           int(pay[17]),
				}
				out.Battery = &tel
			}
		case MsgIDEboStatus:
			if plen >= 12 {
				st := EboStatus{
					BitStatus: binary.LittleEndian.Uint32(pay[0:]),
					RawHex:    hex.EncodeToString(pay),
				}
				if plen >= 13 {
					st.PetModules = pay[12]
				}
				out.EboStatus = &st
			}
		case MsgIDHeartbeat:
			if plen >= 2 {
				hb := Heartbeat{
					ExtraValue: binary.LittleEndian.Uint16(pay[0:]),
				}
				out.Heartbeat = &hb
			}
		case MsgIDParamValue:
			if plen >= 41 {
				pv := ParamValue{
					Value: math.Float32frombits(binary.LittleEndian.Uint32(pay[0:])),
					Count: binary.LittleEndian.Uint16(pay[4:]),
					Index: binary.LittleEndian.Uint16(pay[6:]),
					ID:    strings.TrimRight(string(pay[8:40]), "\x00"),
					Type:  pay[40],
				}
				if pv.ID != "" {
					out.Params = append(out.Params, pv)
				}
			}
		}

		if plen > 0 {
			i += frameLen
		} else {
			i++
		}
	}
	return out
}

// ParseTelemetry scans a raw RDT payload for MAVLink msgid=207 battery frames.
func ParseTelemetry(data []byte) (Telemetry, bool) {
	batch := ParseFrames(data)
	if batch.Battery != nil {
		return *batch.Battery, true
	}
	return Telemetry{}, false
}
