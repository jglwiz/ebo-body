package media

import (
	"encoding/binary"
	"io"
	"os"
)

const (
	AudioSampleRate = 8000
	AudioChannels   = 1
	AudioBitsPerSmp = 16
)

var alawDecodeTable [256]int16

func init() {
	for i := 0; i < 256; i++ {
		alawDecodeTable[i] = decodeALawByte(byte(i))
	}
}

// decodeALawByte converts one ITU-T G.711 A-law sample to signed 16-bit linear PCM.
func decodeALawByte(a byte) int16 {
	a ^= 0x55
	t := int16(a&0x0F) << 4
	seg := (a & 0x70) >> 4
	switch seg {
	case 0:
		t += 8
	case 1:
		t += 0x108
	default:
		t += 0x108
		t <<= seg - 1
	}
	if a&0x80 != 0 {
		return t
	}
	return -t
}

// wavWriter streams 8 kHz mono 16-bit signed PCM directly to a standard RIFF/WAVE file.
// SyncHeader can be called periodically so the file stays readable even after an abrupt crash.
type wavWriter struct {
	f              *os.File
	samplesWritten int64
	silenceSamples int64
}

func newWAVWriter(path string) (*wavWriter, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	hdr := buildWAVHeader(0)
	if _, err := f.Write(hdr[:]); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &wavWriter{f: f}, nil
}

func buildWAVHeader(dataBytes uint32) [44]byte {
	var h [44]byte
	copy(h[0:4], "RIFF")
	binary.LittleEndian.PutUint32(h[4:8], 36+dataBytes)
	copy(h[8:12], "WAVE")
	copy(h[12:16], "fmt ")
	binary.LittleEndian.PutUint32(h[16:20], 16)                                                    // PCM fmt chunk size
	binary.LittleEndian.PutUint16(h[20:22], 1)                                                     // AudioFormat = 1 (PCM)
	binary.LittleEndian.PutUint16(h[22:24], AudioChannels)                                         // NumChannels = 1
	binary.LittleEndian.PutUint32(h[24:28], AudioSampleRate)                                       // SampleRate = 8000
	binary.LittleEndian.PutUint32(h[28:32], AudioSampleRate*AudioChannels*(AudioBitsPerSmp/8))     // ByteRate = 16000
	binary.LittleEndian.PutUint16(h[32:34], AudioChannels*(AudioBitsPerSmp/8))                     // BlockAlign = 2
	binary.LittleEndian.PutUint16(h[34:36], AudioBitsPerSmp)                                       // BitsPerSample = 16
	copy(h[36:40], "data")
	binary.LittleEndian.PutUint32(h[40:44], dataBytes)
	return h
}

func (w *wavWriter) WriteALaw(alaw []byte) error {
	if len(alaw) == 0 {
		return nil
	}
	pcm := make([]byte, len(alaw)*2)
	for i, b := range alaw {
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(alawDecodeTable[b]))
	}
	if _, err := w.f.Write(pcm); err != nil {
		return err
	}
	w.samplesWritten += int64(len(alaw))
	return nil
}

func (w *wavWriter) WriteSilence(samples int) error {
	if samples <= 0 {
		return nil
	}
	zeros := make([]byte, samples*2)
	if _, err := w.f.Write(zeros); err != nil {
		return err
	}
	w.samplesWritten += int64(samples)
	w.silenceSamples += int64(samples)
	return nil
}

func (w *wavWriter) SyncHeader() error {
	if w.f == nil {
		return nil
	}
	dataBytes := w.samplesWritten * 2
	if dataBytes > 0xFFFFFF00 {
		dataBytes = 0xFFFFFF00
	}
	hdr := buildWAVHeader(uint32(dataBytes))
	if _, err := w.f.WriteAt(hdr[:], 0); err != nil {
		return err
	}
	_, err := w.f.Seek(0, io.SeekEnd)
	return err
}

func (w *wavWriter) Close() error {
	if w.f == nil {
		return nil
	}
	err1 := w.SyncHeader()
	err2 := w.f.Close()
	w.f = nil
	if err1 != nil {
		return err1
	}
	return err2
}
