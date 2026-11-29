package assettools

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
)

const WAVBytes = 16 << 20
const WaveformBins = 256
const GLBBytes = 8 << 20
const glbJSONBytes = 256 << 10

type Waveform struct {
	SampleRate int        `json:"sample_rate"`
	Channels   int        `json:"channels"`
	Frames     int        `json:"frames"`
	Bins       [][2]int16 `json:"bins"`
}

// PCM16Waveform reads only bounded uncompressed RIFF/WAVE PCM16. Each bin
// records the minimum and maximum across all interleaved channels.
func PCM16Waveform(ctx context.Context, raw []byte) (Waveform, error) {
	var out Waveform
	bad := errors.New("invalid or unsupported PCM16 WAV")
	if len(raw) < 12 || len(raw) > WAVBytes || string(raw[:4]) != "RIFF" || string(raw[8:12]) != "WAVE" ||
		uint64(binary.LittleEndian.Uint32(raw[4:8]))+8 != uint64(len(raw)) {
		return out, bad
	}
	var pcm []byte
	var rate, channels, align int
	seenFmt, seenData := false, false
	for off, chunks := 12, 0; off < len(raw); chunks++ {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if chunks >= 1024 || len(raw)-off < 8 {
			return out, bad
		}
		n := int64(binary.LittleEndian.Uint32(raw[off+4 : off+8]))
		if n > int64(len(raw)-off-8) || n+(n&1) > int64(len(raw)-off-8) {
			return out, bad
		}
		chunk := raw[off+8 : off+8+int(n)]
		switch string(raw[off : off+4]) {
		case "fmt ":
			if seenFmt || len(chunk) != 16 || binary.LittleEndian.Uint16(chunk[:2]) != 1 || binary.LittleEndian.Uint16(chunk[14:16]) != 16 {
				return out, bad
			}
			seenFmt = true
			channels = int(binary.LittleEndian.Uint16(chunk[2:4]))
			rate = int(binary.LittleEndian.Uint32(chunk[4:8]))
			align = int(binary.LittleEndian.Uint16(chunk[12:14]))
			if channels < 1 || channels > 2 || rate < 8000 || rate > 192000 || align != channels*2 ||
				uint32(rate*align) != binary.LittleEndian.Uint32(chunk[8:12]) {
				return out, bad
			}
		case "data":
			if seenData {
				return out, bad
			}
			seenData = true
			pcm = chunk
		}
		off += 8 + int(n) + int(n&1)
	}
	if !seenFmt || !seenData || len(pcm) == 0 || len(pcm)%align != 0 {
		return out, bad
	}
	frames := len(pcm) / align
	if frames > rate*600 {
		return out, errors.New("WAV duration exceeds 600 seconds")
	}
	out = Waveform{SampleRate: rate, Channels: channels, Frames: frames, Bins: make([][2]int16, min(frames, WaveformBins))}
	for i := range out.Bins {
		if err := ctx.Err(); err != nil {
			return Waveform{}, err
		}
		a, b := i*frames/len(out.Bins), (i+1)*frames/len(out.Bins)
		lo, hi := int16(32767), int16(-32768)
		for p := a * align; p < b*align; p += 2 {
			s := int16(binary.LittleEndian.Uint16(pcm[p : p+2]))
			lo = min(lo, s)
			hi = max(hi, s)
		}
		out.Bins[i] = [2]int16{lo, hi}
	}
	return out, nil
}

type glbAccessor struct {
	BufferView    *int            `json:"bufferView"`
	ByteOffset    int64           `json:"byteOffset"`
	ComponentType int             `json:"componentType"`
	Count         int             `json:"count"`
	Type          string          `json:"type"`
	Normalized    bool            `json:"normalized"`
	Sparse        json.RawMessage `json:"sparse"`
}
type glbView struct {
	Buffer     int   `json:"buffer"`
	ByteOffset int64 `json:"byteOffset"`
	ByteLength int64 `json:"byteLength"`
	ByteStride int64 `json:"byteStride"`
}
type glbPrimitive struct {
	Attributes map[string]int             `json:"attributes"`
	Indices    *int                       `json:"indices"`
	Mode       *int                       `json:"mode"`
	Targets    []json.RawMessage          `json:"targets"`
	Extensions map[string]json.RawMessage `json:"extensions"`
}
type glbDocument struct {
	Asset struct {
		Version string `json:"version"`
	} `json:"asset"`
	Buffers []struct {
		ByteLength int64  `json:"byteLength"`
		URI        string `json:"uri"`
	} `json:"buffers"`
	BufferViews []glbView     `json:"bufferViews"`
	Accessors   []glbAccessor `json:"accessors"`
	Meshes      []struct {
		Primitives []glbPrimitive `json:"primitives"`
	} `json:"meshes"`
	ExtensionsRequired []string `json:"extensionsRequired"`
}

// ParseGLBWireframe supports just the raw coordinate-space triangle geometry
// of one embedded, uncompressed GLB mesh/primitive. It does not interpret
// nodes, transformations, materials, animation, textures or any URI.
func ParseGLBWireframe(ctx context.Context, raw []byte) (Wireframe, error) {
	empty := Wireframe{}
	bad := errors.New("invalid or unsupported embedded GLB triangle mesh")
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if len(raw) < 28 || len(raw) > GLBBytes || string(raw[:4]) != "glTF" || binary.LittleEndian.Uint32(raw[4:8]) != 2 ||
		uint64(binary.LittleEndian.Uint32(raw[8:12])) != uint64(len(raw)) {
		return empty, bad
	}
	j := int64(binary.LittleEndian.Uint32(raw[12:16]))
	if j < 1 || j > glbJSONBytes || j%4 != 0 || j > int64(len(raw)-28) || string(raw[16:20]) != "JSON" {
		return empty, bad
	}
	b := 20 + int(j)
	n := int64(binary.LittleEndian.Uint32(raw[b : b+4]))
	if n < 1 || n%4 != 0 || n != int64(len(raw)-b-8) || !bytes.Equal(raw[b+4:b+8], []byte{'B', 'I', 'N', 0}) {
		return empty, bad
	}
	var doc glbDocument
	if err := json.Unmarshal(raw[20:b], &doc); err != nil {
		return empty, bad
	}
	if doc.Asset.Version != "2.0" || len(doc.Buffers) != 1 || doc.Buffers[0].URI != "" || doc.Buffers[0].ByteLength < 1 ||
		doc.Buffers[0].ByteLength > n || n-doc.Buffers[0].ByteLength > 3 || len(doc.Meshes) != 1 || len(doc.Meshes[0].Primitives) != 1 ||
		len(doc.ExtensionsRequired) != 0 {
		return empty, bad
	}
	bin := raw[b+8 : b+8+int(doc.Buffers[0].ByteLength)]
	p := doc.Meshes[0].Primitives[0]
	if (p.Mode != nil && *p.Mode != 4) || len(p.Extensions) != 0 || len(p.Targets) != 0 {
		return empty, bad
	}
	position, ok := p.Attributes["POSITION"]
	if !ok {
		return empty, bad
	}
	get := func(index, components, componentType, maxCount int, typ string) (glbAccessor, []byte, int, error) {
		if index < 0 || index >= len(doc.Accessors) {
			return glbAccessor{}, nil, 0, bad
		}
		a := doc.Accessors[index]
		if a.BufferView == nil || *a.BufferView < 0 || *a.BufferView >= len(doc.BufferViews) || a.ByteOffset < 0 || a.Count < 1 || a.Count > maxCount ||
			a.Type != typ || a.ComponentType != componentType || a.Normalized || len(a.Sparse) != 0 {
			return a, nil, 0, bad
		}
		v := doc.BufferViews[*a.BufferView]
		unit := map[int]int{5121: 1, 5123: 2, 5125: 4, 5126: 4}[componentType]
		size := unit * components
		if v.Buffer != 0 || v.ByteOffset < 0 || v.ByteLength < 1 || v.ByteOffset > int64(len(bin)) || v.ByteLength > int64(len(bin))-v.ByteOffset ||
			a.ByteOffset > v.ByteLength || a.ByteOffset%int64(unit) != 0 || v.ByteOffset%int64(unit) != 0 ||
			(v.ByteStride != 0 && v.ByteStride != int64(size)) || int64(a.Count*size) > v.ByteLength-a.ByteOffset {
			return a, nil, 0, bad
		}
		start := v.ByteOffset + a.ByteOffset
		return a, bin[int(start) : int(start)+a.Count*size], unit, nil
	}
	a, positions, _, err := get(position, 3, 5126, MaxVertices, "VEC3")
	if err != nil {
		return empty, err
	}
	out := Wireframe{Vertices: make([][3]float64, a.Count), Edges: [][2]int{}, MaterialLibraries: []string{}}
	for i := range out.Vertices {
		if err := ctx.Err(); err != nil {
			return empty, err
		}
		for j := range 3 {
			x := float64(math.Float32frombits(binary.LittleEndian.Uint32(positions[12*i+4*j:])))
			if math.IsNaN(x) || math.IsInf(x, 0) || math.Abs(x) > 1e9 {
				return empty, bad
			}
			out.Vertices[i][j] = x
		}
	}
	count := a.Count
	at := func(i int) int { return i }
	if p.Indices != nil {
		i := *p.Indices
		if i < 0 || i >= len(doc.Accessors) {
			return empty, bad
		}
		ct := doc.Accessors[i].ComponentType
		if ct != 5121 && ct != 5123 && ct != 5125 {
			return empty, bad
		}
		ix, data, unit, err := get(i, 1, ct, MaxFaces*3, "SCALAR")
		if err != nil {
			return empty, err
		}
		count = ix.Count
		at = func(i int) int {
			switch unit {
			case 1:
				return int(data[i])
			case 2:
				return int(binary.LittleEndian.Uint16(data[i*2:]))
			default:
				return int(binary.LittleEndian.Uint32(data[i*4:]))
			}
		}
	}
	if count%3 != 0 || count/3 > MaxFaces {
		return empty, bad
	}
	seen := map[[2]int]bool{}
	for i := 0; i < count; i += 3 {
		if err := ctx.Err(); err != nil {
			return empty, err
		}
		triangle := [3]int{at(i), at(i + 1), at(i + 2)}
		for j := range 3 {
			a, b := triangle[j], triangle[(j+1)%3]
			if a < 0 || a >= len(out.Vertices) || b < 0 || b >= len(out.Vertices) {
				return empty, bad
			}
			if a == b {
				continue
			}
			key := [2]int{min(a, b), max(a, b)}
			if !seen[key] {
				if len(out.Edges) >= MaxEdges {
					return empty, errors.New("GLB edge budget exceeded")
				}
				seen[key] = true
				out.Edges = append(out.Edges, key)
			}
		}
		out.Faces++
	}
	if len(out.Edges) == 0 {
		return empty, bad
	}
	return out, nil
}

// ImagePair creates a deterministic side-by-side, independently bounded
// thumbnail comparison. The left is the baseline, right is the other version.
// It is not a pixel-registration or semantic difference measurement.
func ImagePair(ctx context.Context, before, after []byte, edge int) ([]byte, [2]ImageInfo, error) {
	var info [2]ImageInfo
	left, li, err := ImageProxy(ctx, before, edge)
	if err != nil {
		return nil, info, err
	}
	right, ri, err := ImageProxy(ctx, after, edge)
	if err != nil {
		return nil, info, err
	}
	l, err := png.Decode(bytes.NewReader(left))
	if err != nil {
		return nil, info, err
	}
	r, err := png.Decode(bytes.NewReader(right))
	if err != nil {
		return nil, info, err
	}
	height := max(li.Height, ri.Height)
	canvas := image.NewNRGBA(image.Rect(0, 0, li.Width+ri.Width+8, height))
	draw.Draw(canvas, canvas.Bounds(), image.NewUniform(color.NRGBA{R: 240, G: 244, B: 242, A: 255}), image.Point{}, draw.Src)
	draw.Draw(canvas, image.Rect(0, (height-li.Height)/2, li.Width, (height+li.Height)/2), l, l.Bounds().Min, draw.Over)
	draw.Draw(canvas, image.Rect(li.Width+8, (height-ri.Height)/2, li.Width+8+ri.Width, (height+ri.Height)/2), r, r.Bounds().Min, draw.Over)
	if err := ctx.Err(); err != nil {
		return nil, info, err
	}
	var out bytes.Buffer
	if err := png.Encode(&out, canvas); err != nil {
		return nil, info, err
	}
	return out.Bytes(), [2]ImageInfo{li, ri}, ctx.Err()
}
