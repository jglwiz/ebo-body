package mavlink

import (
	"encoding/binary"
	"encoding/hex"
	"math"
	"testing"
)

func TestMotorFrameZeroMatchesCapturedWireBytes(t *testing.T) {
	got := MotorFrame(0, 0, 0, 0, MotorModeSingle)
	// Exact zero-velocity stop frame (single-stick mode 0) verified against real EBO SE robot
	wantHex := "fe11000000ca0000000000000000000000000000000000654f"
	if hex.EncodeToString(got) != wantHex {
		t.Fatalf("MotorFrame(0) = %x, want %s", got, wantHex)
	}
	dual := MotorFrame(0, 0.4, -0.2, 0, MotorModeDual)
	if len(dual) != 25 || dual[0] != 0xfe || dual[5] != MsgIDMotor || dual[6+16] != MotorModeDual {
		t.Fatalf("unexpected dual-stick motor frame: len=%d mode=%d", len(dual), dual[6+16])
	}
}

func TestParseTelemetry(t *testing.T) {
	// Real captured msgid=207 telemetry frame: battery=0x59 (89%), charge=0x01 (charging)
	raw, err := hex.DecodeString("fe12cc0103cf355e82400000000000e0da4400809b4359015f16")
	if err != nil {
		t.Fatal(err)
	}
	tel, ok := ParseTelemetry(raw)
	if !ok {
		t.Fatal("expected telemetry frame to be parsed")
	}
	if tel.Battery != 89 || tel.Charge != 1 {
		t.Fatalf("got battery=%d charge=%d, want 89 / 1", tel.Battery, tel.Charge)
	}
	if tel.MeasuredVoltage < 4.0 || tel.MeasuredVoltage > 4.2 {
		t.Fatalf("unexpected measured voltage: %.3f", tel.MeasuredVoltage)
	}
}

func TestCommandAndParamFramesLength(t *testing.T) {
	dock := CommandFrame(CmdDock)
	if len(dock) != 12 || dock[0] != 0xfe || dock[5] != MsgIDCommand {
		t.Fatalf("unexpected dock frame: len=%d bytes=%x", len(dock), dock)
	}
	tog := ParamToggles["eyes_on"]
	eyes := ParamSetFrame(tog.Group, tog.Key, tog.Value)
	if len(eyes) != 47 || eyes[0] != 0xfe || eyes[5] != MsgIDParamSet {
		t.Fatalf("unexpected eyes frame: len=%d", len(eyes))
	}
	readReq := ParamRequestReadFrame("control-auto_avoidance")
	if len(readReq) != 44 || readReq[0] != 0xfe || readReq[5] != MsgIDParamRequestRead {
		t.Fatalf("unexpected param read frame: len=%d", len(readReq))
	}
	if readReq[6] != 0xFF || readReq[7] != 0xFF || readReq[8] != 255 || readReq[9] != 3 {
		t.Fatalf("unexpected param read header bytes: %x", readReq[6:10])
	}
	spd := SpeedLevelFrame(42)
	if len(spd) != 9 || spd[0] != 0xfe || spd[5] != MsgIDSpeedLevel || spd[6] != 42 {
		t.Fatalf("unexpected speed level frame: %x", spd)
	}
}

func TestParseFramesMultiMessage(t *testing.T) {
	// Build a composite buffer with EBO_STATUS(203), HEARTBEAT(222), and PARAM_VALUE(228)
	eboPay := make([]byte, 20)
	binary.LittleEndian.PutUint32(eboPay[0:], 0x00000008)
	fStatus := buildFrame(MsgIDEboStatus, eboPay, 48)

	hbPay := make([]byte, 2)
	binary.LittleEndian.PutUint16(hbPay[0:], 0x0804)
	fHB := buildFrame(MsgIDHeartbeat, hbPay, 182)

	pvPay := make([]byte, 41)
	binary.LittleEndian.PutUint32(pvPay[0:], math.Float32bits(42.0))
	binary.LittleEndian.PutUint16(pvPay[4:], 12)
	binary.LittleEndian.PutUint16(pvPay[6:], 2)
	copy(pvPay[8:40], "control-speed")
	pvPay[40] = 9
	fPV := buildFrame(MsgIDParamValue, pvPay, 164)

	var combined []byte
	combined = append(combined, fStatus...)
	combined = append(combined, fHB...)
	combined = append(combined, fPV...)

	batch := ParseFrames(combined)
	if len(batch.MsgIDs) != 3 {
		t.Fatalf("expected 3 msgids, got %v", batch.MsgIDs)
	}
	if batch.EboStatus == nil || batch.EboStatus.BitStatus != 0x08 {
		t.Fatalf("unexpected ebo status: %+v", batch.EboStatus)
	}
	if batch.Heartbeat == nil || batch.Heartbeat.ExtraValue != 0x0804 {
		t.Fatalf("unexpected heartbeat: %+v", batch.Heartbeat)
	}
	if len(batch.Params) != 1 || batch.Params[0].ID != "control-speed" || batch.Params[0].Value != 42.0 || batch.Params[0].Type != 9 {
		t.Fatalf("unexpected params: %+v", batch.Params)
	}
}
