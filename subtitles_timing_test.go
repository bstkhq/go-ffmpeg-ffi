//go:build amd64 || arm64

package ffmpeg

import (
	"encoding/binary"
	"encoding/hex"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"github.com/bstkhq/go-ffmpeg-ffi/avcodec"
	"github.com/bstkhq/go-ffmpeg-ffi/avutil"
	"github.com/bstkhq/go-ffmpeg-ffi/internal/bindings"
)

func TestSubtitleNativePacketTimeBase(t *testing.T) {
	reader := openTrackFixture(t, multilingualFixture(t))
	streams, err := reader.Streams()
	if err != nil {
		t.Fatal(err)
	}
	info := streams[4]
	var source *Packet
	for {
		packet, err := reader.ReadPacket()
		if err != nil || packet == nil {
			t.Fatalf("no subtitle text packet: %v", err)
		}
		if packet.StreamIndex() == info.Index && avcodec.GetPacketSize(packet.ptr) > 2 {
			source, err = PacketClone(packet)
			if err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	t.Cleanup(func() {
		if err := source.Free(); err != nil {
			t.Error(err)
		}
	})
	for _, tc := range []struct {
		name          string
		tb            Rational
		pts, duration int64
		wantPTS       int64
		wantEnd       time.Duration
		wantError     bool
	}{
		{"milliseconds", NewRational(1, 1000), 250, 1000, 250000, time.Second, false},
		{"transport clock", NewRational(1, 90000), 90000, 45000, 1000000, time.Second / 2, false},
		{"audio clock", NewRational(1, 44100), 11025, 22050, 250000, time.Second / 2, false},
		{"native millisecond precision", NewRational(1, 3), 1, 1, 333333, 333 * time.Millisecond, false},
		{"negative timestamp", NewRational(1, 1000), -250, 1000, -250000, time.Second, false},
		{"unknown timestamp", NewRational(1, 1000), avutil.AV_NOPTS_VALUE, 1000, avutil.AV_NOPTS_VALUE, time.Second, false},
		{"missing duration", NewRational(1, 1000), 250, 0, 250000, 0, false},
		{"largest finite milliseconds", NewRational(1, 1000), 250, math.MaxUint32 - 1, 250000, (math.MaxUint32 - 1) * time.Millisecond, false},
		{"reserved marker collision", NewRational(1, 1000), 250, math.MaxUint32, 0, 0, true},
		{"native zero wrap", NewRational(1, 1000), 250, math.MaxUint32 + 1, 0, 0, true},
		{"native one wrap", NewRational(1, 1000), 250, math.MaxUint32 + 2, 0, 0, true},
		{"rounding below marker", NewRational(1, 2000), 0, 2*math.MaxUint32 - 2, 0, (math.MaxUint32 - 1) * time.Millisecond, false},
		{"rounding to marker", NewRational(1, 2000), 0, 2*math.MaxUint32 - 1, 0, 0, true},
		{"maximum native rational", NewRational(math.MaxInt32, math.MaxInt32), 0, 4294967, 0, 4294967000 * time.Millisecond, false},
		{"maximum packet duration", NewRational(1, math.MaxInt32), 0, math.MaxInt64, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := info
			stream.TimeBase = tc.tb
			decoder, err := NewSubtitleDecoder(&stream)
			if err != nil {
				t.Fatal(err)
			}
			defer decoder.Close()
			// Neither caller storage nor the returned description owns the clock.
			stream.TimeBase = NewRational(1, 17)
			decoder.StreamInfo().TimeBase = NewRational(1, 19)
			packet, err := PacketClone(source)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := packet.Free(); err != nil {
					t.Error(err)
				}
			})
			avcodec.SetPacketPTS(packet.ptr, tc.pts)
			avcodec.SetPacketDTS(packet.ptr, tc.pts)
			avcodec.SetPacketDuration(packet.ptr, tc.duration)
			sub, err := decoder.Decode(packet)
			if tc.wantError {
				if err == nil || sub != nil {
					t.Fatalf("accepted unrepresentable finite duration: %+v / %v", sub, err)
				}
				return
			}
			if err != nil || sub == nil {
				t.Fatalf("decode: subtitle=%v error=%v", sub, err)
			}
			if sub.PTS != tc.wantPTS || sub.StartTime != 0 || sub.EndTime != tc.wantEnd {
				t.Fatalf("PTS=%d start=%s end=%s, want %d / 0 / %s", sub.PTS, sub.StartTime, sub.EndTime, tc.wantPTS, tc.wantEnd)
			}
		})
	}
	info.TimeBase = NewRational(1, 0)
	if decoder, err := NewSubtitleDecoder(&info); err == nil {
		decoder.Close()
		t.Fatal("accepted an invalid packet time base")
	}
}

func TestSubtitleDisplayOffsetsAndUntilNextMarker(t *testing.T) {
	if !requireFFmpeg(t) {
		return
	}
	layout := bindings.ABI().Subtitle
	for _, end := range []uint32{3000, ^uint32(0)} {
		raw := make([]byte, layout.Size)
		ptr := unsafe.Pointer(&raw[0])
		*(*uint32)(unsafe.Add(ptr, layout.StartDisplayTime)) = 1000
		*(*uint32)(unsafe.Add(ptr, layout.EndDisplayTime)) = end
		*(*int64)(unsafe.Add(ptr, layout.PTS)) = 250000
		sub, err := parseSubtitle(ptr)
		if err != nil {
			t.Fatal(err)
		}
		if sub.PTS != 250000 || sub.StartTime != time.Second || sub.EndTime != time.Duration(end)*time.Millisecond {
			t.Fatalf("changed native display offsets: %+v", sub)
		}
		if end == ^uint32(0) && sub.EndTime != SubtitleEndTimeUntilNext {
			t.Fatalf("lost until-next marker: %s", sub.EndTime)
		}
	}
}

func TestSubtitlePGSPersistsUntilClear(t *testing.T) {
	if !requireFFmpeg(t) {
		return
	}
	// Synthetic SUP: one palette pixel at (8,8), displayed at 1s, cleared at 2s.
	var data []byte
	for _, segment := range []struct {
		pts     uint32
		kind    byte
		payload string
	}{
		{90000, 0x16, "050002d0100001800000010000000000080008"},
		{90000, 0x17, "010000000000050002d0"},
		{90000, 0x14, "000001eb8080ff"},
		{90000, 0x15, "000000c000000700010001010000"},
		{90000, 0x80, ""},
		{180000, 0x16, "050002d010000200000000"},
		{180000, 0x80, ""},
	} {
		payload, err := hex.DecodeString(segment.payload)
		if err != nil {
			t.Fatal(err)
		}
		header := make([]byte, 13)
		copy(header, "PG")
		binary.BigEndian.PutUint32(header[2:6], segment.pts)
		header[10] = segment.kind
		binary.BigEndian.PutUint16(header[11:13], uint16(len(payload)))
		data = append(data, header...)
		data = append(data, payload...)
	}
	path := filepath.Join(t.TempDir(), "display-clear.sup")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	d, err := NewDecoder(path, &DecoderOptions{Streams: []MediaType{MediaTypeSubtitle}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Error(err)
		}
	})
	streams, err := d.Streams()
	if err != nil || len(streams) != 1 {
		t.Fatalf("streams: %+v / %v", streams, err)
	}
	decoder, err := NewSubtitleDecoder(&streams[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := decoder.Close(); err != nil {
			t.Error(err)
		}
	})
	events := 0
	for {
		packet, err := d.ReadPacket()
		if err != nil {
			t.Fatal(err)
		}
		if packet == nil {
			break
		}
		// ReadPacket borrows storage owned and reused by the demuxer.
		sub, decodeErr := decoder.Decode(packet)
		if decodeErr != nil {
			t.Fatal(decodeErr)
		}
		if sub == nil {
			continue
		}
		events++
		if sub.PTS != int64(events)*1000000 || sub.StartTime != 0 || sub.EndTime != SubtitleEndTimeUntilNext {
			t.Fatalf("event%d: %+v", events, sub)
		}
		switch events {
		case 1:
			if sub.Type != SubtitleTypeBitmap || len(sub.Rects) != 1 {
				t.Fatal("missing displayed bitmap")
			}
			r := sub.Rects[0]
			if r.X != 8 || r.Y != 8 || r.Width != 1 || r.Height != 1 || len(r.Data) == 0 || r.Data[0] != 1 {
				t.Fatalf("bitmap=%+v", r)
			}
		case 2:
			if len(sub.Rects) != 0 {
				t.Fatal("clear event still displays a bitmap")
			}
		default:
			t.Fatal("unexpected third event")
		}
	}
	if events != 2 {
		t.Fatalf("display and clear events=%d", events)
	}
}
