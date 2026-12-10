package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

// adtsFrame builds one AAC LC frame at 16 kHz (rate index 8), mono, without CRC.
func adtsFrame(payload []byte) []byte {
	n := adtsHeaderLen + len(payload)
	h := []byte{0xFF, 0xF1, 1<<6 | 8<<2, 1<<6 | byte(n>>11), byte(n >> 3), byte(n<<5) | 0x1F, 0xFC}
	return append(h, payload...)
}

// payloads gives each frame distinct content and size.
func payloads(count int) [][]byte {
	out := make([][]byte, count)
	for i := range out {
		out[i] = bytes.Repeat([]byte{byte(i), byte(i >> 8)}, 3+i%100)
	}
	return out
}

func adtsStream(frames [][]byte) []byte {
	var out []byte
	for _, f := range frames {
		out = append(out, adtsFrame(f)...)
	}
	return out
}

// m4aSamples checks the structure of an m4a chunk and returns its samples.
func m4aSamples(t *testing.T, data []byte) [][]byte {
	t.Helper()
	children := func(b []byte) map[string][]byte {
		boxes := map[string][]byte{}
		for len(b) >= 8 {
			size := int(binary.BigEndian.Uint32(b))
			if size < 8 || size > len(b) {
				t.Fatalf("bad box size %d of %d bytes", size, len(b))
			}
			boxes[string(b[4:8])] = b[8:size]
			b = b[size:]
		}
		if len(b) != 0 {
			t.Fatalf("%d trailing bytes", len(b))
		}
		return boxes
	}
	top := children(data)
	if !bytes.HasPrefix(top["ftyp"], []byte("M4A ")) {
		t.Fatalf("ftyp %q", top["ftyp"])
	}
	stbl := children(children(children(children(children(top["moov"])["trak"])["mdia"])["minf"])["stbl"])
	stsd := stbl["stsd"]
	if !bytes.Contains(stsd, []byte("mp4a")) || !bytes.Contains(stsd, []byte{0x05, 0x02, 0x14, 0x08}) {
		t.Fatalf("sample description lacks AAC LC 16 kHz mono config: %x", stsd)
	}
	stsz, stco := stbl["stsz"], stbl["stco"]
	count := int(binary.BigEndian.Uint32(stsz[8:]))
	offset := int(binary.BigEndian.Uint32(stco[8:]))
	if stts := stbl["stts"]; binary.BigEndian.Uint32(stts[8:]) != uint32(count) || binary.BigEndian.Uint32(stts[12:]) != aacFrameSamples {
		t.Fatalf("stts %x for %d samples", stts, count)
	}
	samples := make([][]byte, count)
	for i := range samples {
		size := int(binary.BigEndian.Uint32(stsz[12+4*i:]))
		samples[i], offset = data[offset:offset+size], offset+size
	}
	if offset != len(data) || len(top["mdat"]) != len(bytes.Join(samples, nil)) {
		t.Fatalf("samples end at %d of %d bytes", offset, len(data))
	}
	return samples
}

func TestSplitADTS(t *testing.T) {
	for _, tt := range []struct {
		name   string
		frames int
		want   []int // frames per chunk; 4 s at 16 kHz are 62 frames
	}{
		{"remainder", 100, []int{62, 38}},
		{"exact limit needs no split", 62, []int{62}},
		{"two full chunks", 124, []int{62, 62}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			frames := payloads(tt.frames)
			stream := append([]byte("ID3\x03\x00\x00\x00\x00\x00\x02xx"), adtsStream(frames)...)
			stream = append(stream, "TAG trailing ID3v1 junk"...)
			var got []int
			var samples [][]byte
			err := splitADTS(t.Context(), bytes.NewReader(stream), 4*time.Second, func(r io.Reader) error {
				data, err := io.ReadAll(r)
				if err != nil {
					return err
				}
				chunk := m4aSamples(t, data)
				got = append(got, len(chunk))
				samples = append(samples, chunk...)
				return nil
			})
			if err != nil || !slices.Equal(got, tt.want) || !slices.EqualFunc(samples, frames, bytes.Equal) {
				t.Fatalf("chunks %v, want %v; %d samples, err %v", got, tt.want, len(samples), err)
			}
		})
	}
}

func TestSplitADTSSkipsJunkAndTruncation(t *testing.T) {
	frames := payloads(5)
	stream := adtsStream(frames[:2])
	stream = append(stream, "\xFF\xF1junk between frames"...)
	stream = append(stream, adtsStream(frames[2:])...)
	stream = append(stream, adtsFrame([]byte("cut short"))[:10]...)
	var samples [][]byte
	err := splitADTS(t.Context(), bytes.NewReader(stream), time.Minute, func(r io.Reader) error {
		data, _ := io.ReadAll(r)
		samples = m4aSamples(t, data)
		return nil
	})
	if err != nil || !slices.EqualFunc(samples, frames, bytes.Equal) {
		t.Fatalf("%d samples, err %v", len(samples), err)
	}
}

func TestSplitADTSRejectsOtherData(t *testing.T) {
	for name, data := range map[string][]byte{
		"empty":          nil,
		"lone syncword":  append(adtsFrame(make([]byte, 50)), strings.Repeat("x", 100)...),
		"zeros":          make([]byte, adtsFirstFrameSearch*2),
		"truncated only": adtsFrame(make([]byte, 50))[:20],
	} {
		t.Run(name, func(t *testing.T) {
			err := NewAACSplitter().Split(t.Context(), bytes.NewReader(data), func(io.Reader) error {
				t.Fatal("emitted a chunk")
				return nil
			})
			if !errors.Is(err, ErrNotADTS) {
				t.Fatalf("err %v", err)
			}
		})
	}
}

func TestAACSplitterSendsMP4ContainersWhole(t *testing.T) {
	data := []byte("\x00\x00\x00\x18ftypM4A \x00\x00\x00\x00M4A isom")
	err := NewAACSplitter().Split(t.Context(), bytes.NewReader(data), func(io.Reader) error {
		t.Fatal("emitted a chunk")
		return nil
	})
	var whole *WholeFileError
	if !errors.As(err, &whole) || whole.Ext != ".m4a" {
		t.Fatalf("err %v", err)
	}
}
