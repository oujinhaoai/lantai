// Package media provides small, deterministic synthetic inputs for review tests.
package media

import "encoding/binary"

const (
	PCM24Rate         = 48000
	PCM24Pulse        = 24017 // zero-based video frame 12 at 24 fps, plus 17 audio sample frames
	PCM24ReviewFrames = 4 * PCM24Rate
	PCM24StemFrames   = 80 * PCM24Rate
)

// PCM24Stereo returns otherwise silent interleaved stereo, with a positive
// full-scale left and negative full-scale right pulse at PCM24Pulse.
func PCM24Stereo(frames int, extensible bool) []byte {
	fmtSize := 16
	if extensible {
		fmtSize = 40
	}
	data := 28 + fmtSize
	b := make([]byte, data+frames*6)
	le := binary.LittleEndian
	copy(b, "RIFF")
	le.PutUint32(b[4:], uint32(len(b)-8))
	copy(b[8:], "WAVEfmt ")
	le.PutUint32(b[16:], uint32(fmtSize))
	le.PutUint16(b[20:], 1)
	le.PutUint16(b[22:], 2)
	le.PutUint32(b[24:], PCM24Rate)
	le.PutUint32(b[28:], PCM24Rate*6)
	le.PutUint16(b[32:], 6)
	le.PutUint16(b[34:], 24)
	if extensible {
		le.PutUint16(b[20:], 0xfffe)
		le.PutUint16(b[36:], 22)
		le.PutUint16(b[38:], 24)
		le.PutUint32(b[40:], 3)
		copy(b[44:], []byte{1, 0, 0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xaa, 0, 0x38, 0x9b, 0x71})
	}
	copy(b[data-8:], "data")
	le.PutUint32(b[data-4:], uint32(frames*6))
	if frames > PCM24Pulse {
		copy(b[data+PCM24Pulse*6:], []byte{0xff, 0xff, 0x7f, 0, 0, 0x80})
	}
	return b
}
