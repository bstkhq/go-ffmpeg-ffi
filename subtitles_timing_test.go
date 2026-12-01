//go:build amd64 || arm64

package ffmpeg

import (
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
	}{
		{"milliseconds", NewRational(1, 1000), 250, 1000, 250000, time.Second},
		{"transport clock", NewRational(1, 90000), 90000, 45000, 1000000, time.Second / 2},
		{"audio clock", NewRational(1, 44100), 11025, 22050, 250000, time.Second / 2},
		{"native millisecond precision", NewRational(1, 3), 1, 1, 333333, 333 * time.Millisecond},
		{"negative timestamp", NewRational(1, 1000), -250, 1000, -250000, time.Second},
		{"unknown timestamp", NewRational(1, 1000), avutil.AV_NOPTS_VALUE, 1000, avutil.AV_NOPTS_VALUE, time.Second},
		{"missing duration", NewRational(1, 1000), 250, 0, 250000, 0},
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
