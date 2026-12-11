package assettools

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"image/png"
	"os"
	"testing"
)

func mediaFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../tests/fixtures/media/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func TestPCM16WaveformBounds(t *testing.T) {
	raw := mediaFixture(t, "sample.wav")
	w, err := PCMWaveform(t.Context(), bytes.NewReader(raw), int64(len(raw)), nil)
	if err != nil || w.SampleRate != 8000 || w.Channels != 1 || w.BitsPerSample != 16 || len(w.Bins) != WaveformBins || w.Frames < WaveformBins {
		t.Fatal(w.SampleRate, w.Channels, w.Frames, err)
	}
	var dynamic bool
	for _, b := range w.Bins {
		if b[0] > b[1] {
			t.Fatal("invalid peaks")
		}
		if b[0] != b[1] {
			dynamic = true
		}
	}
	if !dynamic {
		t.Fatal("fixture should produce actual varying peaks")
	}
	for _, bad := range [][]byte{raw[:len(raw)-1], append([]byte("not WAV"), raw...)} {
		if _, err := PCMWaveform(t.Context(), bytes.NewReader(bad), int64(len(bad)), nil); err == nil {
			t.Fatal("accepted invalid WAV")
		}
	}
	copyRaw := bytes.Clone(raw)
	binary.LittleEndian.PutUint16(copyRaw[20:22], 3)
	if _, err = PCMWaveform(t.Context(), bytes.NewReader(copyRaw), int64(len(copyRaw)), nil); err == nil {
		t.Fatal("accepted non-PCM input")
	}
}
func TestGLBWireframeBounds(t *testing.T) {
	raw := mediaFixture(t, "triangle.glb")
	w, err := ParseGLBWireframe(t.Context(), raw)
	if err != nil || len(w.Vertices) != 3 || len(w.Edges) != 3 || w.Faces != 1 {
		t.Fatal(w, err)
	}
	if w.Vertices[1] != [3]float64{1, 0, 0} {
		t.Fatal("wrong geometry")
	}
	bad := bytes.Clone(raw)
	binary.LittleEndian.PutUint16(bad[len(bad)-4:len(bad)-2], 99)
	if _, err = ParseGLBWireframe(t.Context(), bad); err == nil {
		t.Fatal("accepted out-of-bounds index")
	}
	if _, err = ParseGLBWireframe(t.Context(), raw[:len(raw)-1]); err == nil {
		t.Fatal("accepted truncated GLB")
	}
	j := int(binary.LittleEndian.Uint32(raw[12:16]))
	var doc map[string]any
	if err = json.Unmarshal(raw[20:20+j], &doc); err != nil {
		t.Fatal(err)
	}
	doc["buffers"] = []map[string]any{{"byteLength": 42, "uri": "https://example.invalid/external.bin"}}
	p, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	for len(p)%4 != 0 {
		p = append(p, ' ')
	}
	external := make([]byte, 20+len(p)+len(raw)-20-j)
	copy(external, raw[:20])
	copy(external[20:], p)
	copy(external[20+len(p):], raw[20+j:])
	binary.LittleEndian.PutUint32(external[8:12], uint32(len(external)))
	binary.LittleEndian.PutUint32(external[12:16], uint32(len(p)))
	if _, err = ParseGLBWireframe(t.Context(), external); err == nil {
		t.Fatal("accepted nonembedded buffer")
	}
}
func TestImagePairFixedOrder(t *testing.T) {
	before, after := mediaFixture(t, "sample.png"), mediaFixture(t, "wide.png")
	b, info, err := ImagePair(t.Context(), before, after, 320)
	if err != nil {
		t.Fatal(err)
	}
	im, err := png.Decode(bytes.NewReader(b))
	if err != nil || im.Bounds().Dx() != info[0].Width+info[1].Width+8 || im.Bounds().Dy() != max(info[0].Height, info[1].Height) {
		t.Fatal("wrong layout", err)
	}
	repeat, _, err := ImagePair(t.Context(), before, after, 320)
	if err != nil || !bytes.Equal(b, repeat) {
		t.Fatal("nondeterministic preview")
	}
	if _, _, err = ImagePair(t.Context(), before, []byte("not image"), 320); err == nil {
		t.Fatal("accepted invalid second image")
	}
}
