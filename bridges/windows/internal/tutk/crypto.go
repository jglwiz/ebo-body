package tutk

import (
	"crypto/rand"
	"encoding/binary"
	"math/bits"
	"time"
)

// Outer packet obfuscation algorithm matching TUTK IOTC 0x0402 framing
// (MIT License; algorithm documented in AlexxIT/go2rtc pkg/tutk/crypto.go).
const transcodeKey = "Charlie is the designer of P2P!!"

func swapBytes(dst, src []byte, n int) {
	switch n {
	case 2:
		dst[0], dst[1] = src[1], src[0]
	case 4:
		dst[0], dst[1], dst[2], dst[3] = src[2], src[3], src[0], src[1]
	case 8:
		dst[0], dst[1], dst[2], dst[3] = src[7], src[4], src[3], src[2]
		dst[4], dst[5], dst[6], dst[7] = src[1], src[6], src[5], src[0]
	case 16:
		dst[0], dst[1], dst[2], dst[3] = src[11], src[9], src[8], src[15]
		dst[4], dst[5], dst[6], dst[7] = src[13], src[10], src[12], src[14]
		dst[8], dst[9], dst[10], dst[11] = src[2], src[1], src[5], src[0]
		dst[12], dst[13], dst[14], dst[15] = src[6], src[4], src[7], src[3]
	default:
		copy(dst, src[:n])
	}
}

func transcodePartial(src []byte) []byte {
	n := len(src)
	dst := make([]byte, n)
	tmp := make([]byte, n)
	s, t, d := src, tmp, dst
	for ; n >= 16; n -= 16 {
		for i := 0; i < 16; i += 4 {
			x := binary.LittleEndian.Uint32(s[i:])
			binary.LittleEndian.PutUint32(t[i:], bits.RotateLeft32(x, -i-1))
		}
		for i := 0; i < 16; i++ {
			d[i] = t[i] ^ transcodeKey[i]
		}
		swapBytes(t, d, 16)
		for i := 0; i < 16; i += 4 {
			x := binary.LittleEndian.Uint32(t[i:])
			binary.LittleEndian.PutUint32(d[i:], bits.RotateLeft32(x, -i-3))
		}
		s, t, d = s[16:], t[16:], d[16:]
	}
	for i := 0; i < n; i++ {
		t[i] = s[i] ^ transcodeKey[i]
	}
	swapBytes(d, t, n)
	return dst
}

func reverseTranscodePartial(src []byte) []byte {
	n := len(src)
	dst := make([]byte, n)
	tmp := make([]byte, n)
	s, t, d := src, tmp, dst
	for ; n >= 16; n -= 16 {
		for i := 0; i < 16; i += 4 {
			x := binary.LittleEndian.Uint32(s[i:])
			binary.LittleEndian.PutUint32(t[i:], bits.RotateLeft32(x, i+3))
		}
		swapBytes(d, t, 16)
		for i := 0; i < 16; i++ {
			t[i] = d[i] ^ transcodeKey[i]
		}
		for i := 0; i < 16; i += 4 {
			x := binary.LittleEndian.Uint32(t[i:])
			binary.LittleEndian.PutUint32(d[i:], bits.RotateLeft32(x, i+1))
		}
		s, t, d = s[16:], t[16:], d[16:]
	}
	swapBytes(t, s, n)
	for i := 0; i < n; i++ {
		d[i] = t[i] ^ transcodeKey[i]
	}
	return dst
}

// TransCodeBlob encodes a TUTK IOTC 0x0402 packet using full or partial transcode depending on header byte 3.
func TransCodeBlob(src []byte) []byte {
	if len(src) < 16 {
		return transcodePartial(src)
	}
	dst := make([]byte, len(src))
	copy(dst[:16], transcodePartial(src[:16]))
	if len(src) > 16 {
		if src[3]&1 != 0 {
			encLen := min(len(src)-16, 48)
			copy(dst[16:16+encLen], transcodePartial(src[16:16+encLen]))
			if len(src) > 16+encLen {
				copy(dst[16+encLen:], src[16+encLen:])
			}
		} else {
			copy(dst[16:], transcodePartial(src[16:]))
		}
	}
	return dst
}

// ReverseTransCodeBlob decodes an incoming TUTK IOTC 0x0402 UDP packet.
func ReverseTransCodeBlob(src []byte) []byte {
	if len(src) < 16 {
		return reverseTranscodePartial(src)
	}
	dst := make([]byte, len(src))
	copy(dst[:16], reverseTranscodePartial(src[:16]))
	if len(src) > 16 {
		if dst[3]&1 != 0 {
			decLen := min(len(src)-16, 48)
			copy(dst[16:16+decLen], reverseTranscodePartial(src[16:16+decLen]))
			if len(src) > 16+decLen {
				copy(dst[16+decLen:], src[16+decLen:])
			}
		} else {
			copy(dst[16:], reverseTranscodePartial(src[16:]))
		}
	}
	return dst
}

// GenSessionID returns an 8-byte random session identifier.
func GenSessionID() []byte {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		binary.LittleEndian.PutUint64(b, uint64(time.Now().UnixNano()))
	}
	return b
}
