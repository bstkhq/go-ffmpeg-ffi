//go:build amd64 || arm64

package ffmpeg

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"github.com/bstkhq/go-ffmpeg-ffi/avcodec"
	"github.com/bstkhq/go-ffmpeg-ffi/avformat"
	"github.com/bstkhq/go-ffmpeg-ffi/avutil"
	"github.com/bstkhq/go-ffmpeg-ffi/internal/bindings"
	"github.com/bstkhq/go-ffmpeg-ffi/internal/cstr"
)

// SubtitleType represents the type of subtitle content.
type SubtitleType int

const (
	// SubtitleTypeNone indicates no subtitle data.
	SubtitleTypeNone SubtitleType = iota
	// SubtitleTypeBitmap indicates a graphical/bitmap subtitle (e.g., DVD subtitles).
	SubtitleTypeBitmap
	// SubtitleTypeText indicates plain text subtitles.
	SubtitleTypeText
	// SubtitleTypeASS indicates Advanced SubStation Alpha formatted text.
	SubtitleTypeASS
)

// SubtitleEndTimeUntilNext means the subtitle remains visible until a later
// subtitle replaces or clears it. It is FFmpeg's UINT32_MAX millisecond marker,
// not a finite display duration. Bitmap subtitles such as PGS can use it.
const SubtitleEndTimeUntilNext time.Duration = math.MaxUint32 * time.Millisecond

// Subtitle represents a decoded subtitle.
type Subtitle struct {
	// StartTime is the display start offset relative to PTS.
	// Plain-text subtitles (SubtitleTypeText) use a zero offset.
	StartTime time.Duration
	// EndTime is the display end offset relative to PTS.
	// SubtitleEndTimeUntilNext means to wait for a replacement or clear event.
	EndTime time.Duration
	// PTS is the presentation timestamp in microseconds (AV_TIME_BASE), or
	// AV_NOPTS_VALUE when neither the codec nor the packet supplies a timestamp.
	PTS int64
	// Type indicates the subtitle format.
	Type SubtitleType
	// Text is the subtitle text (for text/ASS subtitles).
	Text string
	// Rects contains subtitle rectangles for bitmap subtitles.
	Rects []SubtitleRect
}

// SubtitleRect represents a rectangular area for bitmap subtitles.
type SubtitleRect struct {
	X, Y          int
	Width, Height int
	// Data contains bitmap indices for SubtitleTypeBitmap (palette-based).
	// Length is LineSize*Height.
	Data []byte
	// LineSize is the number of bytes per row in Data.
	LineSize int
	// Palette contains BGRA palette entries (4 bytes per color), if available.
	Palette []byte
}

// SubtitleDecoder decodes subtitles from a media file.
type SubtitleDecoder struct {
	mu sync.Mutex

	codecCtx            avcodec.Context
	subtitleStreamIdx   int
	streamInfo          *StreamInfo
	packetDurationLimit int64

	// AVSubtitle struct for decoding
	subtitle unsafe.Pointer

	closed bool
}

// NewSubtitleDecoder creates a decoder for subtitle streams.
//
// The stream should come from Decoder.SubtitleStream() or Decoder.Streams().
func NewSubtitleDecoder(stream *StreamInfo) (*SubtitleDecoder, error) {
	if err := bindings.Load(); err != nil {
		return nil, err
	}

	if stream == nil {
		return nil, errors.New("ffmpeg: subtitle stream cannot be nil")
	}
	if stream.Type != MediaTypeSubtitle {
		return nil, errors.New("ffmpeg: stream is not a subtitle stream")
	}
	codecPar := stream.CodecParameters()
	if codecPar == nil {
		return nil, errors.New("ffmpeg: subtitle stream codec parameters are not available")
	}
	codecID := avformat.GetCodecParCodecID(codecPar)

	// Find decoder
	decoder := avcodec.FindDecoder(codecID)
	if decoder == nil {
		return nil, errors.New("ffmpeg: subtitle decoder not found")
	}

	// Allocate codec context
	codecCtx := avcodec.AllocContext3(decoder)
	if codecCtx == nil {
		return nil, errors.New("ffmpeg: failed to allocate codec context")
	}

	// Copy parameters
	err := avcodec.ParametersToContext(codecCtx, codecPar)
	runtime.KeepAlive(stream)
	if err != nil {
		avcodec.FreeContext(&codecCtx)
		return nil, err
	}

	// Give FFmpeg the packet clock before opening the codec. The native subtitle
	// decoder derives PTS and missing display durations from this time base.
	timeBase := fmt.Sprintf("%d/%d", stream.TimeBase.Num, stream.TimeBase.Den)
	if err := avutil.OptSet(codecCtx, "pkt_timebase", timeBase, 0); err != nil {
		avcodec.FreeContext(&codecCtx)
		return nil, fmt.Errorf("ffmpeg: subtitle packet time base: %w", err)
	}

	// Open decoder
	if err := avcodec.Open2(codecCtx, decoder, nil); err != nil {
		avcodec.FreeContext(&codecCtx)
		return nil, err
	}

	// AVSubtitle is allocated by the caller for avcodec_decode_subtitle2.
	subtitle := avutil.Malloc(bindings.ABI().Subtitle.Size)
	if subtitle == nil {
		avcodec.Close(codecCtx)
		avcodec.FreeContext(&codecCtx)
		return nil, errors.New("ffmpeg: failed to allocate subtitle struct")
	}
	clearSubtitle(subtitle)

	// Native display duration is uint32 milliseconds. Reserve UINT32_MAX for
	// sticky cues and reject finite packet durations that would round to it or
	// wrap. Compute ceil((UINT32_MAX - 0.5) * den / (1000 * num)) in ticks.
	// Positive AVRational fields are int32, so the numerator fits uint64.
	var packetDurationLimit int64
	if stream.TimeBase.Num > 0 && stream.TimeBase.Den > 0 {
		numerator := (2*uint64(math.MaxUint32) - 1) * uint64(stream.TimeBase.Den)
		denominator := 2000 * uint64(stream.TimeBase.Num)
		limit := numerator / denominator
		if numerator%denominator != 0 {
			limit++
		}
		packetDurationLimit = int64(limit)
	}
	info := *stream
	return &SubtitleDecoder{
		codecCtx:            codecCtx,
		subtitleStreamIdx:   stream.Index,
		streamInfo:          &info,
		packetDurationLimit: packetDurationLimit,
		subtitle:            subtitle,
	}, nil
}

// StreamInfo returns information about the subtitle stream.
func (d *SubtitleDecoder) StreamInfo() *StreamInfo {
	return d.streamInfo
}

// Decode decodes a subtitle from a packet.
// Returns (nil, nil) if no subtitle was decoded from this packet.
// Text or ASS strings larger than 1 MiB return an error rather than truncated text.
// A finite packet duration that rounds to UINT32_MAX milliseconds or more is
// rejected: the native field cannot distinguish it from persistence or overflow.
func (d *SubtitleDecoder) Decode(packet *Packet) (*Subtitle, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closed {
		return nil, errDecoderClosed
	}

	if packet == nil || packet.ptr == nil {
		return nil, nil
	}
	if packet.StreamIndex() != d.subtitleStreamIdx {
		return nil, nil
	}

	if d.packetDurationLimit > 0 && avcodec.GetPacketDuration(packet.ptr) >= d.packetDurationLimit {
		return nil, errors.New("ffmpeg: finite subtitle duration exceeds native display range")
	}

	// Clear the subtitle struct
	clearSubtitle(d.subtitle)
	defer avcodec.SubtitleFree(d.subtitle)

	// Decode subtitle using avcodec_decode_subtitle2
	gotSub, err := avcodec.DecodeSubtitle2(d.codecCtx, d.subtitle, packet.ptr)
	if err != nil {
		return nil, err
	}
	if !gotSub {
		return nil, nil
	}

	return parseSubtitle(d.subtitle)
}

// Close releases all resources.
func (d *SubtitleDecoder) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closed {
		return nil
	}
	d.closed = true

	if d.subtitle != nil {
		avcodec.SubtitleFree(d.subtitle)
		avutil.Free(d.subtitle)
		d.subtitle = nil
	}
	if d.codecCtx != nil {
		avcodec.Close(d.codecCtx)
		avcodec.FreeContext(&d.codecCtx)
	}

	return nil
}

// AVSubtitleType constants
const (
	subtitleTypeNone   = 0
	subtitleTypeBitmap = 1
	subtitleTypeText   = 2
	subtitleTypeASS    = 3
)

// clearSubtitle zeroes out the AVSubtitle struct.
func clearSubtitle(sub unsafe.Pointer) {
	clear(unsafe.Slice((*byte)(sub), bindings.ABI().Subtitle.Size))
}

// parseSubtitle extracts data from AVSubtitle into our Subtitle type.
func parseSubtitle(sub unsafe.Pointer) (*Subtitle, error) {
	subtitleLayout := bindings.ABI().Subtitle
	rectLayout := bindings.ABI().SubtitleRect
	startTime := *(*uint32)(unsafe.Pointer(uintptr(sub) + subtitleLayout.StartDisplayTime))
	endTime := *(*uint32)(unsafe.Pointer(uintptr(sub) + subtitleLayout.EndDisplayTime))
	pts := *(*int64)(unsafe.Pointer(uintptr(sub) + subtitleLayout.PTS))
	numRects := *(*uint32)(unsafe.Pointer(uintptr(sub) + subtitleLayout.NumRects))

	result := &Subtitle{
		StartTime: time.Duration(startTime) * time.Millisecond,
		EndTime:   time.Duration(endTime) * time.Millisecond,
		PTS:       pts,
	}

	if numRects == 0 {
		return result, nil
	}

	// Get rectangles
	rectsPtr := *(*unsafe.Pointer)(unsafe.Pointer(uintptr(sub) + subtitleLayout.Rects))
	if rectsPtr == nil {
		return result, nil
	}

	rectsArray := (*[1024]unsafe.Pointer)(rectsPtr)
	for i := uint32(0); i < numRects && i < 1024; i++ {
		rectPtr := rectsArray[i]
		if rectPtr == nil {
			continue
		}

		rectType := *(*int32)(unsafe.Pointer(uintptr(rectPtr) + rectLayout.Type))

		switch rectType {
		case subtitleTypeText:
			result.Type = SubtitleTypeText
			textPtr := *(*unsafe.Pointer)(unsafe.Pointer(uintptr(rectPtr) + rectLayout.Text))
			if textPtr != nil {
				text, err := subtitleText(textPtr)
				if err != nil {
					return nil, err
				}
				result.Text = text
			}
		case subtitleTypeASS:
			result.Type = SubtitleTypeASS
			assPtr := *(*unsafe.Pointer)(unsafe.Pointer(uintptr(rectPtr) + rectLayout.ASS))
			if assPtr != nil {
				text, err := subtitleText(assPtr)
				if err != nil {
					return nil, err
				}
				result.Text = text
			}
		case subtitleTypeBitmap:
			result.Type = SubtitleTypeBitmap
			x := *(*int32)(unsafe.Pointer(uintptr(rectPtr) + rectLayout.X))
			y := *(*int32)(unsafe.Pointer(uintptr(rectPtr) + rectLayout.Y))
			w := *(*int32)(unsafe.Pointer(uintptr(rectPtr) + rectLayout.Width))
			h := *(*int32)(unsafe.Pointer(uintptr(rectPtr) + rectLayout.Height))
			ls0 := *(*int32)(unsafe.Pointer(uintptr(rectPtr) + rectLayout.Linesize))

			var data []byte
			if w > 0 && h > 0 && ls0 > 0 {
				dataPtr := *(*unsafe.Pointer)(unsafe.Pointer(uintptr(rectPtr) + rectLayout.Data))
				// Copy bitmap indices: linesize*height bytes
				if dataPtr != nil {
					n := int(ls0) * int(h)
					// Safety cap to avoid runaway allocations on corrupt files.
					if n > 0 && n <= 64*1024*1024 {
						data = make([]byte, n)
						copy(data, unsafe.Slice((*byte)(dataPtr), n))
					}
				}
			}

			var palette []byte
			palPtr := *(*unsafe.Pointer)(unsafe.Pointer(uintptr(rectPtr) + rectLayout.Data + unsafe.Sizeof(uintptr(0))))
			nbColors := *(*int32)(unsafe.Pointer(uintptr(rectPtr) + rectLayout.NumColors))
			if palPtr != nil && nbColors > 0 && nbColors <= 256 {
				n := int(nbColors) * 4
				palette = make([]byte, n)
				copy(palette, unsafe.Slice((*byte)(palPtr), n))
			}

			result.Rects = append(result.Rects, SubtitleRect{
				X:        int(x),
				Y:        int(y),
				Width:    int(w),
				Height:   int(h),
				Data:     data,
				LineSize: int(ls0),
				Palette:  palette,
			})
		}
	}

	return result, nil
}

const maxSubtitleTextBytes = 1 << 20

func subtitleText(ptr unsafe.Pointer) (string, error) {
	text := cstr.String(ptr, maxSubtitleTextBytes+1)
	if len(text) > maxSubtitleTextBytes {
		return "", errors.New("ffmpeg: subtitle text exceeds 1 MiB")
	}
	return text, nil
}

// HasSubtitle returns true if the decoder has a subtitle stream.
func (d *Decoder) HasSubtitle() bool {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.formatCtx == nil {
		return false
	}
	numStreams := avformat.GetNbStreams(d.formatCtx)
	for i := 0; i < numStreams; i++ {
		stream := avformat.GetStream(d.formatCtx, i)
		codecPar := avformat.GetStreamCodecPar(stream)
		mediaType := avformat.GetCodecParType(codecPar)
		if mediaType == avutil.MediaTypeSubtitle {
			return true
		}
	}
	return false
}

// SubtitleStream returns information about the first subtitle stream, or nil if none.
func (d *Decoder) SubtitleStream() *StreamInfo {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.formatCtx == nil {
		return nil
	}
	numStreams := avformat.GetNbStreams(d.formatCtx)
	for i := 0; i < numStreams; i++ {
		stream := avformat.GetStream(d.formatCtx, i)
		codecPar := avformat.GetStreamCodecPar(stream)
		mediaType := avformat.GetCodecParType(codecPar)
		if mediaType == avutil.MediaTypeSubtitle {
			// Use the shared stream info extractor to ensure codec parameters are present.
			info, err := d.getStreamInfo(i)
			if err != nil {
				return nil
			}
			return info
		}
	}
	return nil
}

// SubtitleStreamIndex returns the index of the first subtitle stream, or -1 if none.
func (d *Decoder) SubtitleStreamIndex() int {
	s := d.SubtitleStream()
	if s == nil {
		return -1
	}
	return s.Index
}
