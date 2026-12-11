package assettools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/oujinhaoai/lantai/tests/fixtures/media"
)

func TestPCM24WaveformReadbackAndBounds(t *testing.T) {
	for _, tc := range []struct {
		name       string
		frames     int
		extensible bool
		pulseBin   int
	}{
		{"review", media.PCM24ReviewFrames, false, 32},
		{"stem", media.PCM24StemFrames, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := media.PCM24Stereo(tc.frames, tc.extensible)
			before := sha256.Sum256(raw)
			r := &wavObservedReader{Reader: bytes.NewReader(raw)}
			idx := media.PCM24Pulse
			w, err := PCMWaveform(t.Context(), r, int64(len(raw)), &idx)
			if err != nil || w.SampleRate != 48000 || w.Channels != 2 || w.BitsPerSample != 24 || w.Frames != tc.frames || len(w.Bins) != 256 {
				t.Fatalf("bad WAV metadata: %+v %v", w, err)
			}
			if w.SelectedSample == nil || w.SelectedSample.Index != idx || !slices.Equal(w.SelectedSample.Values, []int32{8388607, -8388608}) {
				t.Fatalf("bad pulse readback: %+v", w.SelectedSample)
			}
			for i, bin := range w.Bins {
				want := [2]int32{}
				if i == tc.pulseBin {
					want = [2]int32{-8388608, 8388607}
				}
				if bin != want {
					t.Fatalf("bin %d: got %v want %v", i, bin, want)
				}
			}
			if r.total != len(raw) || r.maxRead > 48<<10 || sha256.Sum256(raw) != before {
				t.Fatalf("unbounded, incomplete or mutating review: read=%d of %d, max=%d", r.total, len(raw), r.maxRead)
			}
			t.Logf("source: %d bytes sha256=%x, max read request=%d, pulse bin=%d, sample=%+v", len(raw), before, r.maxRead, tc.pulseBin, w.SelectedSample)
		})
	}
}

func TestPCM24WaveformRejectsBadInputs(t *testing.T) {
	le := binary.LittleEndian
	good := media.PCM24Stereo(2, true)
	cases := map[string]func([]byte) []byte{
		"RF64":              func(b []byte) []byte { copy(b, "RF64"); return b },
		"float GUID":        func(b []byte) []byte { b[44] = 3; return b },
		"sample width":      func(b []byte) []byte { b[34] = 32; return b },
		"valid bits":        func(b []byte) []byte { b[38] = 23; return b },
		"channel mask":      func(b []byte) []byte { b[40] = 4; return b },
		"block alignment":   func(b []byte) []byte { b[32] = 5; return b },
		"byte rate":         func(b []byte) []byte { b[28]++; return b },
		"partial frame":     func(b []byte) []byte { le.PutUint32(b[64:], 11); return b },
		"claimed huge data": func(b []byte) []byte { le.PutUint32(b[64:], ^uint32(0)); return b },
		"duplicate data":    func(b []byte) []byte { return fixRIFFSize(append(b, b[60:]...)) },
		"duplicate fmt":     func(b []byte) []byte { return fixRIFFSize(append(b, b[12:60]...)) },
		"data before fmt":   func(b []byte) []byte { return bytes.Join([][]byte{b[:12], b[60:], b[12:60]}, nil) },
		"truncated data":    func(b []byte) []byte { return b[:len(b)-1] },
		"trailing garbage":  func(b []byte) []byte { return fixRIFFSize(append(b, 'x')) },
		"too many chunks": func(b []byte) []byte {
			return fixRIFFSize(append(b, bytes.Repeat([]byte("JUNK\x00\x00\x00\x00"), 1023)...))
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			bad := mutate(bytes.Clone(good))
			if w, err := PCMWaveform(t.Context(), bytes.NewReader(bad), int64(len(bad)), nil); err == nil || w.Frames != 0 {
				t.Fatalf("accepted malformed waveform: %+v, %v", w, err)
			}
		})
	}
	for _, idx := range []int{-1, 2} {
		if _, err := PCMWaveform(t.Context(), bytes.NewReader(good), int64(len(good)), &idx); err == nil {
			t.Fatalf("accepted invalid index %d", idx)
		}
	}
	if _, err := PCMWaveform(t.Context(), bytes.NewReader(good[:len(good)-1]), int64(len(good)), nil); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated stream not detected: %v", err)
	}
	unread := &wavObservedReader{Reader: bytes.NewReader(good)}
	if _, err := PCMWaveform(t.Context(), unread, WAVBytes+1, nil); err == nil || unread.total != 0 {
		t.Fatalf("over-budget read was not refused at preflight: %d %v", unread.total, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := PCMWaveform(ctx, unread, int64(len(good)), nil); !errors.Is(err, context.Canceled) || unread.total != 0 {
		t.Fatalf("cancelled read proceeded: %d %v", unread.total, err)
	}
}

func TestPCM24MonoPaddingAndAncillaryBytes(t *testing.T) {
	b := media.PCM24Stereo(1, false)
	le := binary.LittleEndian
	le.PutUint16(b[22:], 1)
	le.PutUint32(b[28:], media.PCM24Rate*3)
	le.PutUint16(b[32:], 3)
	le.PutUint32(b[40:], 3)
	b[44] = 0xff
	b[45] = 0xff
	b[46] = 0xff // -1, not just a full-scale negative that could mask bad sign extension
	b = fixRIFFSize(append(b[:47], []byte("\x00JUNK\x01\x00\x00\x00x\x00")...))
	i := 0
	r := &wavObservedReader{Reader: bytes.NewReader(b)}
	w, err := PCMWaveform(t.Context(), r, int64(len(b)), &i)
	if err != nil || w.Channels != 1 || !slices.Equal(w.Bins, [][2]int32{{-1, -1}}) || w.SelectedSample == nil || !slices.Equal(w.SelectedSample.Values, []int32{-1}) || r.total != len(b) {
		t.Fatalf("mono sample/metadata read incorrect: %+v %v (%d bytes read)", w, err, r.total)
	}
	if w, err = PCMWaveform(t.Context(), bytes.NewReader(b[:len(b)-1]), int64(len(b)), nil); err == nil || w.Frames != 0 {
		t.Fatal("accepted truncated trailing pad after valid data")
	}
}

func BenchmarkPCM24StemWaveform(b *testing.B) {
	raw := media.PCM24Stereo(media.PCM24StemFrames, true)
	idx := media.PCM24Pulse
	b.ReportAllocs()
	b.SetBytes(int64(len(raw)))
	for b.Loop() {
		if _, err := PCMWaveform(b.Context(), bytes.NewReader(raw), int64(len(raw)), &idx); err != nil {
			b.Fatal(err)
		}
	}
}

func fixRIFFSize(b []byte) []byte {
	binary.LittleEndian.PutUint32(b[4:], uint32(len(b)-8))
	return b
}

type wavObservedReader struct {
	io.Reader
	total   int
	maxRead int
}

func (r *wavObservedReader) Read(p []byte) (int, error) {
	r.maxRead = max(r.maxRead, len(p))
	n, err := r.Reader.Read(p)
	r.total += n
	return n, err
}
