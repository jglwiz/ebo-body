package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestReorderFlagsAllowsFlagsAfterPositional(t *testing.T) {
	in := []string{`D:\captures\shot.jpg`, "--wake", "--fresh=false"}
	got := reorderFlags(in, map[string]bool{"wake": true, "fresh": true})
	want := []string{"--wake", "--fresh=false", `D:\captures\shot.jpg`}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("reorderFlags got=%v want=%v", got, want)
	}
}

func TestReorderFlagsPreservesNegativeNumbers(t *testing.T) {
	in := []string{"--ly", "-0.4", "--rx", "-0.25", "--duration", "0.5"}
	got := reorderFlags(in, nil)
	want := []string{"--ly", "-0.4", "--rx", "-0.25", "--duration", "0.5"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("reorderFlags got=%v want=%v", got, want)
	}
}

func TestAnalyzeJPEGDetectsLowLightAndMonochrome(t *testing.T) {
	makeJPEG := func(c color.RGBA) []byte {
		img := image.NewRGBA(image.Rect(0, 0, 64, 36))
		for y := 0; y < 36; y++ {
			for x := 0; x < 64; x++ {
				img.Set(x, y, c)
			}
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	dark := makeJPEG(color.RGBA{10, 5, 5, 255})
	qDark, err := analyzeJPEG(dark)
	if err != nil {
		t.Fatal(err)
	}
	if !qDark.LowLight || qDark.Width != 64 || qDark.Height != 36 {
		t.Fatalf("expected low-light 64x36, got %+v", qDark)
	}

	gray := makeJPEG(color.RGBA{120, 120, 120, 255})
	qGray, err := analyzeJPEG(gray)
	if err != nil {
		t.Fatal(err)
	}
	if !qGray.Monochrome || qGray.LowLight {
		t.Fatalf("expected bright monochrome, got %+v", qGray)
	}

	vivid := makeJPEG(color.RGBA{200, 60, 40, 255})
	qVivid, err := analyzeJPEG(vivid)
	if err != nil {
		t.Fatal(err)
	}
	if qVivid.Monochrome || qVivid.LowLight {
		t.Fatalf("expected bright color, got %+v", qVivid)
	}
}

func TestParseTrajectoryInputStepsAndJSON(t *testing.T) {
	segs, err := parseTrajectoryInput("0.25:0:0.5, 0:-0.35:0.4", "", "", nil)
	if err != nil {
		t.Fatalf("parseTrajectoryInput steps: %v", err)
	}
	if len(segs) != 2 || segs[0].LY != 0.25 || segs[1].RX != -0.35 || segs[1].Duration != 0.4 {
		t.Fatalf("unexpected parsed steps: %+v", segs)
	}
	segs2, err := parseTrajectoryInput("", `[{"ly":0.3,"rx":0.1,"duration":0.6}]`, "", nil)
	if err != nil || len(segs2) != 1 || segs2[0].LY != 0.3 {
		t.Fatalf("unexpected parsed json: %+v err=%v", segs2, err)
	}
	if _, err := parseTrajectoryInput("0.25:0", "", "", nil); err == nil {
		t.Fatal("expected error for malformed --steps entry")
	}
}

func TestVerifyEpisodeDirDetectsMissingAndMalformedArtifacts(t *testing.T) {
	emptyDir := t.TempDir()
	res := verifyEpisodeDir(emptyDir, "")
	if ok, _ := res["ok"].(bool); ok {
		t.Fatalf("expected missing manifest to fail verification, got %+v", res)
	}

	epDir := t.TempDir()
	manifest := `{"schema_version":"ebo.worldmodel.v1","episode_id":"ep-synth","state":"stopped","discarded":false,"with_audio":true}`
	if err := os.WriteFile(filepath.Join(epDir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	// Non-monotonic PTS in frames.jsonl + mismatched audio.wav data size
	frames := "{\"frame_idx\":0,\"pts_90k\":3000,\"pts_source\":\"robot_hw\",\"rx_complete_mono_ns\":1000,\"is_key\":true,\"bytes\":100}\n" +
		"{\"frame_idx\":1,\"pts_90k\":2000,\"pts_source\":\"robot_hw\",\"rx_complete_mono_ns\":2000,\"is_key\":false,\"bytes\":100}\n"
	if err := os.WriteFile(filepath.Join(epDir, "frames.jsonl"), []byte(frames), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(epDir, "controls.jsonl"), []byte("{\"tx_mono_ns\":1500,\"acked\":true,\"rtt_ms\":3.2,\"source\":\"web\",\"ly\":0.3,\"rx\":0}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(epDir, "telemetry.jsonl"), []byte("{\"type\":\"marker\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Valid RIFF header claiming 16 data bytes, but only 8 actual bytes
	wav := make([]byte, 44+8)
	copy(wav[0:4], "RIFF")
	binary.LittleEndian.PutUint32(wav[4:8], uint32(len(wav)-8))
	copy(wav[8:12], "WAVE")
	copy(wav[12:16], "fmt ")
	binary.LittleEndian.PutUint32(wav[16:20], 16)
	binary.LittleEndian.PutUint16(wav[20:22], 1)
	binary.LittleEndian.PutUint16(wav[22:24], 1)
	binary.LittleEndian.PutUint32(wav[24:28], 8000)
	binary.LittleEndian.PutUint32(wav[28:32], 16000)
	binary.LittleEndian.PutUint16(wav[32:34], 2)
	binary.LittleEndian.PutUint16(wav[34:36], 16)
	copy(wav[36:40], "data")
	binary.LittleEndian.PutUint32(wav[40:44], 16)
	if err := os.WriteFile(filepath.Join(epDir, "audio.wav"), wav, 0o644); err != nil {
		t.Fatal(err)
	}

	res2 := verifyEpisodeDir(epDir, "")
	if ok, _ := res2["ok"].(bool); ok {
		t.Fatalf("expected malformed episode to fail, got %+v", res2)
	}
	issues, _ := res2["issues"].([]string)
	if len(issues) < 3 {
		t.Fatalf("expected >=3 issues (non-monotonic PTS, missing video.mp4, wav size mismatch), got %v", issues)
	}
	ctrl, _ := res2["controls"].(map[string]any)
	if ctrl["total"] != 1 || ctrl["active_motor"] != 1 {
		t.Fatalf("unexpected controls summary: %+v", ctrl)
	}
	tel, _ := res2["telemetry"].(map[string]any)
	if tel["total"] != 1 {
		t.Fatalf("unexpected telemetry summary: %+v", tel)
	}
}
