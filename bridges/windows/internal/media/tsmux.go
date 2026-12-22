package media

import (
	"io"
)

// tsVideoMuxer wraps raw Annex-B HEVC or H.264 access units into 188-byte MPEG-TS packets
// carrying exact 90 kHz monotonic wallclock PTS (and PCR on keyframes).
// This enables lossless variable-FPS video recording (-c:v copy) in FFmpeg without
// non-monotonic DTS warnings and with accurate A/V sync across 480P (~30fps) and 1080P (~20fps).
type tsVideoMuxer struct {
	w       io.Writer
	isH264  bool
	patCC   byte
	pmtCC   byte
	vidCC   byte
	lastPTS int64
	hasPTS  bool
}

func crc32MPEG2(data []byte) uint32 {
	crc := uint32(0xFFFFFFFF)
	for _, b := range data {
		crc ^= uint32(b) << 24
		for i := 0; i < 8; i++ {
			if crc&0x80000000 != 0 {
				crc = (crc << 1) ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

func (m *tsVideoMuxer) writePSI(pid uint16, cc *byte, section []byte) error {
	crc := crc32MPEG2(section)
	sec := make([]byte, len(section)+4)
	copy(sec, section)
	sec[len(section)] = byte(crc >> 24)
	sec[len(section)+1] = byte(crc >> 16)
	sec[len(section)+2] = byte(crc >> 8)
	sec[len(section)+3] = byte(crc)

	var pkt [188]byte
	for i := range pkt {
		pkt[i] = 0xFF
	}
	pkt[0] = 0x47
	pkt[1] = 0x40 | byte((pid>>8)&0x1F)
	pkt[2] = byte(pid & 0xFF)
	pkt[3] = 0x10 | (*cc & 0x0F)
	*cc = (*cc + 1) & 0x0F
	pkt[4] = 0x00 // pointer field
	copy(pkt[5:], sec)
	_, err := m.w.Write(pkt[:])
	return err
}

func (m *tsVideoMuxer) writePATPMT() error {
	pat := []byte{
		0x00, 0xB0, 0x0D, 0x00, 0x01, 0xC1, 0x00, 0x00,
		0x00, 0x01, 0xF0, 0x00,
	}
	if err := m.writePSI(0x0000, &m.patCC, pat); err != nil {
		return err
	}
	streamType := byte(0x24) // HEVC
	if m.isH264 {
		streamType = 0x1B // H.264
	}
	pmt := []byte{
		0x02, 0xB0, 0x12, 0x00, 0x01, 0xC1, 0x00, 0x00,
		0xE1, 0x00, 0xF0, 0x00,
		streamType, 0xE1, 0x00, 0xF0, 0x00,
	}
	return m.writePSI(0x1000, &m.pmtCC, pmt)
}

func encodePTS(pts int64) [5]byte {
	var b [5]byte
	b[0] = byte(0x21 | (((pts >> 30) & 0x07) << 1))
	b[1] = byte((pts >> 22) & 0xFF)
	b[2] = byte(0x01 | (((pts >> 15) & 0x7F) << 1))
	b[3] = byte((pts >> 7) & 0xFF)
	b[4] = byte(0x01 | ((pts & 0x7F) << 1))
	return b
}

func (m *tsVideoMuxer) WriteFrame(annexB []byte, pts90k int64, isKey bool) (int64, error) {
	if pts90k < 0 {
		pts90k = 0
	}
	if m.hasPTS && pts90k <= m.lastPTS {
		pts90k = m.lastPTS + 90 // strictly monotonic (+1ms min)
	}
	m.lastPTS = pts90k
	m.hasPTS = true

	if isKey {
		if err := m.writePATPMT(); err != nil {
			return pts90k, err
		}
	}

	p := encodePTS(pts90k)
	pes := make([]byte, 14+len(annexB))
	pes[0], pes[1], pes[2], pes[3] = 0x00, 0x00, 0x01, 0xE0
	pes[4], pes[5] = 0x00, 0x00 // unbounded video PES
	pes[6] = 0x80
	pes[7] = 0x80 // PTS present
	pes[8] = 0x05
	copy(pes[9:14], p[:])
	copy(pes[14:], annexB)

	first := true
	off := 0
	for off < len(pes) {
		var pkt [188]byte
		pkt[0] = 0x47
		pkt[1] = 0x01 // PID 0x0100
		if first {
			pkt[1] |= 0x40
		}
		pkt[2] = 0x00

		rem := len(pes) - off
		needPCR := first && isKey
		afLen := 0
		if needPCR {
			afLen = 8
		}
		avail := 184 - afLen
		if rem < avail {
			afLen += avail - rem
			avail = 184 - afLen
		}

		if afLen == 0 {
			pkt[3] = 0x10 | (m.vidCC & 0x0F)
			copy(pkt[4:], pes[off:off+avail])
		} else {
			pkt[3] = 0x30 | (m.vidCC & 0x0F)
			pkt[4] = byte(afLen - 1)
			if afLen > 1 {
				for j := 5; j < 4+afLen; j++ {
					pkt[j] = 0xFF
				}
				if needPCR {
					pkt[5] = 0x50 // random_access_indicator | PCR_flag
					pcr := uint64(pts90k)
					pkt[6] = byte(pcr >> 25)
					pkt[7] = byte(pcr >> 17)
					pkt[8] = byte(pcr >> 9)
					pkt[9] = byte(pcr >> 1)
					pkt[10] = byte((pcr&1)<<7) | 0x7E
					pkt[11] = 0x00
				} else {
					pkt[5] = 0x00
				}
			}
			copy(pkt[4+afLen:], pes[off:off+avail])
		}
		m.vidCC = (m.vidCC + 1) & 0x0F
		if _, err := m.w.Write(pkt[:]); err != nil {
			return pts90k, err
		}
		off += avail
		first = false
	}
	return pts90k, nil
}
