package assettools

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
)

const WAVBytes = 32 << 20
const WaveformBins = 256
const wavReadBlock = 48 << 10

var errInvalidWAV = errors.New("invalid or unsupported RIFF/WAVE PCM16/24")

type WAVSample struct {
	Index  int     `json:"index"`
	Values []int32 `json:"values"`
}

type Waveform struct {
	SampleRate     int        `json:"sample_rate"`
	Channels       int        `json:"channels"`
	Frames         int        `json:"frames"`
	BitsPerSample  int        `json:"bits_per_sample"`
	Bins           [][2]int32 `json:"bins"`
	SelectedSample *WAVSample `json:"selected_sample,omitempty"`
}

// PCMWaveform consumes exactly the supplied RIFF length on success, including
// ancillary chunks and padding, with one bounded scratch block. Bins are
// min/max over all channels, not sample locations. An optional zero-based
// sample index reads one sample frame in original channel order, independently.
func PCMWaveform(ctx context.Context, r io.Reader, size int64, sampleIndex *int) (Waveform, error) {
	var out Waveform
	if size > WAVBytes {
		return out, errors.New("WAV exceeds 32 MiB byte budget")
	}
	if size < 12 {
		return out, errInvalidWAV
	}
	read := func(p []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := io.ReadFull(r, p)
		return err
	}
	var header [12]byte
	if err := read(header[:]); err != nil {
		return out, err
	}
	le := binary.LittleEndian
	if string(header[:4]) != "RIFF" || string(header[8:]) != "WAVE" || int64(le.Uint32(header[4:8]))+8 != size {
		return out, errInvalidWAV
	}

	scratch := make([]byte, wavReadBlock)
	var f wavFormat
	for remaining, chunks := size-12, 0; remaining > 0; chunks++ {
		if remaining < 8 || chunks >= 1024 {
			return Waveform{}, errInvalidWAV
		}
		if err := read(header[:8]); err != nil {
			return Waveform{}, err
		}
		n := int64(le.Uint32(header[4:8]))
		padded := n + n%2
		if padded > remaining-8 {
			return Waveform{}, errInvalidWAV
		}
		switch string(header[:4]) {
		case "fmt ":
			if f.align != 0 || (n != 16 && n != 18 && n != 40) {
				return Waveform{}, errInvalidWAV
			}
			if err := read(scratch[:n]); err != nil {
				return Waveform{}, err
			}
			var ok bool
			f, ok = parseWAVFormat(scratch[:n])
			if !ok {
				return Waveform{}, errInvalidWAV
			}
		case "data":
			if f.align == 0 || out.Frames != 0 || n == 0 || n%int64(f.align) != 0 {
				return Waveform{}, errInvalidWAV
			}
			frames := int(n) / f.align
			if frames > f.rate*600 {
				return Waveform{}, errors.New("WAV duration exceeds 600 seconds")
			}
			if sampleIndex != nil && (*sampleIndex < 0 || *sampleIndex >= frames) {
				return Waveform{}, errors.New("sample_index is outside the WAV sample frames")
			}
			out = Waveform{SampleRate: f.rate, Channels: f.channels, Frames: frames, BitsPerSample: f.bits, Bins: make([][2]int32, min(frames, WaveformBins))}
			if sampleIndex != nil {
				out.SelectedSample = &WAVSample{Index: *sampleIndex, Values: make([]int32, f.channels)}
			}
			if err := readWAVPeaks(&out, f, scratch, read); err != nil {
				return Waveform{}, err
			}
			if n%2 != 0 {
				if err := read(scratch[:1]); err != nil {
					return Waveform{}, err
				}
			}
		default:
			// Don't load, interpret or expose ancillary metadata (e.g. bext).
			for left := padded; left > 0; {
				block := min(left, int64(len(scratch)))
				if err := read(scratch[:block]); err != nil {
					return Waveform{}, err
				}
				left -= block
			}
		}
		remaining -= 8 + padded
	}
	if out.Frames == 0 {
		return Waveform{}, errInvalidWAV
	}
	if err := ctx.Err(); err != nil {
		return Waveform{}, err
	}
	return out, nil
}

type wavFormat struct{ rate, channels, bits, align int }

func parseWAVFormat(b []byte) (wavFormat, bool) {
	le := binary.LittleEndian
	f := wavFormat{rate: int(le.Uint32(b[4:8])), channels: int(le.Uint16(b[2:4])), bits: int(le.Uint16(b[14:16])), align: int(le.Uint16(b[12:14]))}
	if f.channels < 1 || f.channels > 2 || f.rate < 8000 || f.rate > 192000 || (f.bits != 16 && f.bits != 24) ||
		f.align != f.channels*(f.bits/8) || le.Uint32(b[8:12]) != uint32(f.rate*f.align) {
		return f, false
	}
	switch le.Uint16(b[:2]) {
	case 1:
		return f, len(b) == 16 || (len(b) == 18 && le.Uint16(b[16:18]) == 0)
	case 0xfffe:
		const pcmGUID = "\x01\x00\x00\x00\x00\x00\x10\x00\x80\x00\x00\xaa\x00\x38\x9b\x71"
		if len(b) != 40 || le.Uint16(b[16:18]) != 22 || int(le.Uint16(b[18:20])) != f.bits || !bytes.Equal(b[24:40], []byte(pcmGUID)) {
			return f, false
		}
		mask := le.Uint32(b[20:24])
		return f, mask == 0 || (f.channels == 1 && mask == 4) || (f.channels == 2 && mask == 3)
	default:
		return f, false
	}
}

func readWAVPeaks(out *Waveform, f wavFormat, scratch []byte, read func([]byte) error) error {
	width := f.bits / 8
	var frame int
	for i := range out.Bins {
		// Use 64-bit arithmetic at the byte budget even on 32-bit systems.
		end := int(int64(i+1) * int64(out.Frames) / int64(len(out.Bins)))
		full := int32(1) << (f.bits - 1)
		lo, hi := full-1, -full
		for frame < end {
			n := min(end-frame, len(scratch)/f.align)
			block := scratch[:n*f.align]
			if err := read(block); err != nil {
				return err
			}
			for p := 0; p < len(block); p += f.align {
				for channel := 0; channel < f.channels; channel++ {
					pos := p + channel*width
					value := int32(int16(binary.LittleEndian.Uint16(block[pos : pos+2])))
					if width == 3 {
						value = int32(block[pos]) | int32(block[pos+1])<<8 | int32(int8(block[pos+2]))<<16
					}
					lo, hi = min(lo, value), max(hi, value)
					if out.SelectedSample != nil && frame == out.SelectedSample.Index {
						out.SelectedSample.Values[channel] = value
					}
				}
				frame++
			}
		}
		out.Bins[i] = [2]int32{lo, hi}
	}
	return nil
}
