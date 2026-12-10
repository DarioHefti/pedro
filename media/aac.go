package media

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	aacFrameSamples = 1024
	adtsHeaderLen   = 7
	adtsBufferSize  = 32 << 10 // holds two maximal ADTS frames (13-bit length)
	// adtsFirstFrameSearch bounds the junk skipped before the first frame, so
	// a file that is not ADTS fails fast instead of being scanned to the end.
	adtsFirstFrameSearch = 64 << 10
)

// ErrNotADTS means a .aac file holds neither a raw AAC (ADTS) stream nor an
// MP4 container.
var ErrNotADTS = errors.New("no AAC audio found: the file is neither a raw AAC (ADTS) stream nor an M4A/MP4 file")

var aacSampleRates = [...]int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}

// NewAACSplitter remuxes raw AAC (ADTS), which transcription APIs do not
// accept, into M4A chunks of at most maxChunkDuration. The audio is copied
// frame by frame, never re-encoded. Without decoding there is no reliable
// way to find pauses (frame sizes barely change in silence with constant
// bitrate encoders), so chunks end at the duration limit. A .aac file that
// is really an MP4 container yields a *WholeFileError for ".m4a".
func NewAACSplitter() AudioSplitter { return aacSplitter{} }

type aacSplitter struct{}

func (aacSplitter) ChunkExt() string { return ".m4a" }

func (aacSplitter) Split(ctx context.Context, audio io.Reader, emit func(io.Reader) error) error {
	return splitADTS(ctx, audio, maxChunkDuration, emit)
}

func splitADTS(ctx context.Context, audio io.Reader, limit time.Duration, emit func(io.Reader) error) error {
	stream := bufio.NewReaderSize(contextReader{ctx, audio}, adtsBufferSize)
	if head, _ := stream.Peek(8); len(head) == 8 && string(head[4:]) == "ftyp" {
		return &WholeFileError{Ext: ".m4a", Err: errors.New("the .aac file is an MP4 container")}
	}
	if err := skipID3v2(stream); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read AAC: %w", err)
	}
	frames := adtsReader{r: stream}
	first, err := frames.next()
	if errors.Is(err, io.EOF) {
		return ErrNotADTS
	}
	if err != nil {
		return err
	}
	rate := time.Duration(aacSampleRates[frames.config.rateIndex])
	limitFrames := max(1, int(limit*rate/(time.Second*aacFrameSamples)))

	chunk := [][]byte{first}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		payload, err := frames.next()
		if errors.Is(err, io.EOF) {
			return emit(bytes.NewReader(m4a(frames.config, chunk)))
		}
		if err != nil {
			return err
		}
		if len(chunk) == limitFrames {
			if err := emit(bytes.NewReader(m4a(frames.config, chunk))); err != nil {
				return err
			}
			chunk = chunk[:0]
		}
		chunk = append(chunk, payload)
	}
}

// aacConfig is what every frame of one ADTS stream shares.
type aacConfig struct {
	objectType int // MPEG-4 audio object type, e.g. 2 for AAC LC
	rateIndex  int
	channels   int // channel configuration; 0 means a PCE inside the frame
	crc        bool
}

type adtsHeader struct {
	aacConfig
	frameLen int // including the header
	blocks   int // raw data blocks in the frame
}

func (h adtsHeader) headerLen() int {
	if h.crc {
		return adtsHeaderLen + 2
	}
	return adtsHeaderLen
}

func parseADTSHeader(h []byte) (adtsHeader, bool) {
	// 12-bit syncword and a zero layer; the MPEG version bit may be either.
	if len(h) < adtsHeaderLen || h[0] != 0xFF || h[1]&0xF6 != 0xF0 {
		return adtsHeader{}, false
	}
	hdr := adtsHeader{
		aacConfig: aacConfig{
			objectType: int(h[2]>>6) + 1,
			rateIndex:  int(h[2]>>2) & 0xF,
			channels:   int(h[2]&1)<<2 | int(h[3]>>6),
			crc:        h[1]&1 == 0,
		},
		frameLen: int(h[3]&3)<<11 | int(h[4])<<3 | int(h[5]>>5),
		blocks:   int(h[6]&3) + 1,
	}
	return hdr, hdr.rateIndex < len(aacSampleRates) && hdr.frameLen > hdr.headerLen()
}

// adtsReader yields the payloads of the frames of one ADTS stream, skipping
// junk such as embedded or trailing tags.
type adtsReader struct {
	r      *bufio.Reader
	config aacConfig
	locked bool // config holds the first frame's
}

// next returns the next frame's payload, or io.EOF at the end of the stream.
func (a *adtsReader) next() ([]byte, error) {
	for skipped := 0; ; skipped++ {
		if !a.locked && skipped > adtsFirstFrameSearch {
			return nil, ErrNotADTS
		}
		h, err := a.r.Peek(adtsHeaderLen)
		if err != nil {
			return nil, err
		}
		if hdr, ok := parseADTSHeader(h); ok && a.accepts(hdr) {
			if hdr.blocks != 1 || hdr.channels == 0 {
				return nil, errors.New("unsupported AAC stream: several raw data blocks per ADTS frame or a program config element")
			}
			frame, err := a.r.Peek(hdr.frameLen)
			if errors.Is(err, io.EOF) {
				return nil, io.EOF // truncated final frame
			}
			if err != nil {
				return nil, err
			}
			payload := bytes.Clone(frame[hdr.headerLen():])
			a.config, a.locked = hdr.aacConfig, true
			_, err = a.r.Discard(hdr.frameLen)
			return payload, err
		}
		if _, err := a.r.Discard(1); err != nil {
			return nil, err
		}
	}
}

// accepts reports whether hdr starts a frame of this stream. The first frame
// must be followed by a matching header or the end of the stream, so a stray
// syncword in other data is not mistaken for audio.
func (a *adtsReader) accepts(hdr adtsHeader) bool {
	if a.locked {
		return hdr.aacConfig == a.config
	}
	following, _ := a.r.Peek(hdr.frameLen + adtsHeaderLen)
	if len(following) == hdr.frameLen {
		return true
	}
	next, ok := parseADTSHeader(following[min(hdr.frameLen, len(following)):])
	return ok && next.aacConfig == hdr.aacConfig
}

// m4a wraps AAC frame payloads in a minimal MP4 audio file: one track whose
// samples are the frames, stored as a single chunk after the metadata.
func m4a(cfg aacConfig, frames [][]byte) []byte {
	rate := uint32(aacSampleRates[cfg.rateIndex])
	count := uint32(len(frames))
	duration := count * aacFrameSamples
	sizes := make([]byte, 0, 4*len(frames))
	dataLen, maxFrame := 0, 0
	for _, f := range frames {
		sizes = binary.BigEndian.AppendUint32(sizes, uint32(len(f)))
		dataLen += len(f)
		maxFrame = max(maxFrame, len(f))
	}
	avgBitrate := uint32(uint64(dataLen) * 8 * uint64(rate) / uint64(duration))
	maxBitrate := uint32(uint64(maxFrame) * 8 * uint64(rate) / aacFrameSamples)
	channels := uint16(cfg.channels)
	if channels == 7 {
		channels = 8 // configuration 7 is 7.1
	}
	entryRate := rate << 16 // 16.16 fixed point; rates above 65535 do not fit
	if rate > 0xFFFF {
		entryRate = 0
	}
	matrix := cat(u32(0x10000), u32(0), u32(0), u32(0), u32(0x10000), u32(0), u32(0), u32(0), u32(0x40000000))
	audioConfig := u16(uint16(cfg.objectType)<<11 | uint16(cfg.rateIndex)<<7 | uint16(cfg.channels)<<3)
	esds := fullBox("esds", 0, descriptor(0x03, u16(1), []byte{0},
		descriptor(0x04, []byte{0x40, 0x15}, u32(uint32(maxFrame))[1:], u32(maxBitrate), u32(avgBitrate),
			descriptor(0x05, audioConfig)),
		descriptor(0x06, []byte{0x02})))
	mp4a := box("mp4a", make([]byte, 6), u16(1), make([]byte, 8), u16(channels), u16(16), make([]byte, 4), u32(entryRate), esds)

	ftyp := box("ftyp", []byte("M4A "), u32(0), []byte("M4A isommp42"))
	moov := box("moov",
		fullBox("mvhd", 0, u32(0), u32(0), u32(rate), u32(duration), u32(0x10000), u16(0x100), make([]byte, 10), matrix, make([]byte, 24), u32(2)),
		box("trak",
			fullBox("tkhd", 3, u32(0), u32(0), u32(1), u32(0), u32(duration), make([]byte, 8), u16(0), u16(0), u16(0x100), u16(0), matrix, u32(0), u32(0)),
			box("mdia",
				fullBox("mdhd", 0, u32(0), u32(0), u32(rate), u32(duration), u16(0x55C4), u16(0)), // language "und"
				fullBox("hdlr", 0, u32(0), []byte("soun"), make([]byte, 12), []byte("SoundHandler\x00")),
				box("minf",
					fullBox("smhd", 0, u16(0), u16(0)),
					box("dinf", fullBox("dref", 0, u32(1), fullBox("url ", 1))),
					box("stbl",
						fullBox("stsd", 0, u32(1), mp4a),
						fullBox("stts", 0, u32(1), u32(count), u32(aacFrameSamples)),
						fullBox("stsc", 0, u32(1), u32(1), u32(count), u32(1)),
						fullBox("stsz", 0, u32(0), u32(count), sizes),
						fullBox("stco", 0, u32(1), u32(0)))))))
	// stco ends every enclosing box, so its single chunk offset is moov's last field.
	binary.BigEndian.PutUint32(moov[len(moov)-4:], uint32(len(ftyp)+len(moov)+8))

	out := make([]byte, 0, len(ftyp)+len(moov)+8+dataLen)
	out = append(append(out, ftyp...), moov...)
	out = append(append(out, u32(uint32(8+dataLen))...), "mdat"...)
	for _, f := range frames {
		out = append(out, f...)
	}
	return out
}

func box(kind string, fields ...[]byte) []byte {
	payload := cat(fields...)
	return cat(u32(uint32(8+len(payload))), []byte(kind), payload)
}

func fullBox(kind string, flags uint32, fields ...[]byte) []byte {
	return box(kind, append(u32(flags&0xFFFFFF), cat(fields...)...)) // version 0
}

// descriptor encodes an MPEG-4 descriptor; every one written here is shorter than 128 bytes.
func descriptor(tag byte, fields ...[]byte) []byte {
	payload := cat(fields...)
	return cat([]byte{tag, byte(len(payload))}, payload)
}

func u16(v uint16) []byte { return binary.BigEndian.AppendUint16(nil, v) }
func u32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }

func cat(parts ...[]byte) []byte {
	return bytes.Join(parts, nil)
}
