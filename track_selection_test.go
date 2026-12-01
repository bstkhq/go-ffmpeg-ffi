//go:build amd64 || arm64

package ffmpeg

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/bstkhq/go-ffmpeg-ffi/avformat"
	"github.com/bstkhq/go-ffmpeg-ffi/internal/handles"
)

func multilingualFixture(t *testing.T) string {
	t.Helper()
	if !ffmpegAvailable {
		t.Skip("FFmpeg libraries unavailable")
	}
	dir := t.TempDir()
	args := []string{"-v", "error", "-y", "-f", "lavfi", "-i", "color=size=64x64:rate=15:duration=2"}
	for i, rate := range []int{44100, 48000, 48000} {
		args = append(args, "-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d:sample_rate=%d:duration=2", 440*(i+1), rate))
	}
	for _, locale := range []string{"spa", "eng", "cat"} {
		path := filepath.Join(dir, locale+".srt")
		content := "1\n00:00:00,250 --> 00:00:01,250\n" + locale + ": àéíóú\nsecond line\n"
		if locale == "cat" {
			content += strings.Repeat("語", 1600) + "END_MARKER\n"
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-i", path)
	}
	for i := 0; i < 7; i++ {
		args = append(args, "-map", fmt.Sprint(i))
	}
	args = append(args, "-c:v", "mpeg4", "-g", "15", "-c:a", "aac", "-c:s", "mov_text")
	for i, locale := range []string{"spa", "eng", "cat"} {
		args = append(args, fmt.Sprintf("-metadata:s:a:%d", i), "language="+locale, fmt.Sprintf("-metadata:s:s:%d", i), "language="+locale)
	}
	path := filepath.Join(dir, "languages.mp4")
	args = append(args, path)
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, out)
	}
	return path
}

func openTrackFixture(t *testing.T, path string) *Decoder {
	t.Helper()
	d, err := NewDecoder(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Error(err)
		}
	})
	return d
}

func TestStreamsEnumeratesEveryLanguageAndRetainsSubtitleParameters(t *testing.T) {
	path := multilingualFixture(t)
	d := openTrackFixture(t, path)
	streams, err := d.Streams()
	if err != nil || len(streams) != 7 {
		t.Fatalf("streams=%v err=%v", streams, err)
	}
	for i, locale := range []string{"spa", "eng", "cat"} {
		for _, index := range []int{1 + i, 4 + i} {
			if d.GetStreamMetadata(index)["language"] != locale {
				t.Fatalf("wrong language for %d", index)
			}
		}
	}
	streams[1].Index = 99
	again, _ := d.Streams()
	if again[1].Index != 1 {
		t.Fatal("stream enumeration exposes mutable decoder state")
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	// Each unselected subtitle description owns its codec parameters, even after Close.
	for i, locale := range []string{"spa", "eng", "cat"} {
		info := streams[4+i]
		sub, err := NewSubtitleDecoder(&info)
		if err != nil {
			t.Fatal(err)
		}
		// Reusing caller storage must not alter an already-open decoder's clock.
		info = streams[2]
		sub.StreamInfo().TimeBase = info.TimeBase
		reader := openTrackFixture(t, path)
		found := false
		for {
			p, err := reader.ReadPacket()
			if err != nil {
				t.Fatal(err)
			}
			if p == nil {
				break
			}
			if p.StreamIndex() != 4+i {
				continue
			}
			decoded, err := sub.Decode(p)
			if err != nil {
				t.Fatal(err)
			}
			if decoded != nil && strings.Contains(decoded.Text, locale+": àéíóú") {
				if !utf8.ValidString(decoded.Text) || !strings.Contains(decoded.Text, "second line") ||
					(locale == "cat" && (strings.Count(decoded.Text, "語") != 1600 || !strings.HasSuffix(decoded.Text, "END_MARKER"))) {
					t.Fatalf("subtitle text was truncated for %s: %d bytes", locale, len(decoded.Text))
				}
				if decoded.PTS != 250000 || decoded.StartTime != 0 || decoded.EndTime != time.Second {
					t.Fatalf("subtitle times for %s: PTS=%d start=%s end=%s", locale, decoded.PTS, decoded.StartTime, decoded.EndTime)
				}
				found = true
			}
		}
		if err := sub.Close(); err != nil {
			t.Fatal(err)
		}
		if !found {
			t.Fatalf("missing decoded %s text", locale)
		}
	}
}

// Read through EOF to detect stale queued audio, missing tail frames, or lost video.
func verifySelectedTrack(t *testing.T, d *Decoder, index int, position time.Duration) {
	t.Helper()
	if err := d.SelectAudioStream(index, position); err != nil {
		t.Fatal(err)
	}
	if index < 0 && d.HasAudio() {
		t.Fatal("disabled audio remains selected")
	}
	if index >= 0 && (!d.HasAudio() || d.AudioStream().Index != index) {
		t.Fatal("wrong selected stream")
	}
	video, audio := 0, 0
	var samples []float32
	rate := 0
	var lastVideo, audioEnd time.Duration
	firstVideo := time.Duration(-1)
	for reads := 0; ; reads++ {
		if reads > 400 {
			t.Fatal("decoder failed to reach EOF within fixture bound")
		}
		f, err := d.ReadFrame()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if f.MediaType() == MediaTypeVideo {
			video++
			tb := d.VideoStream().TimeBase
			lastVideo = time.Duration(float64(f.PTS()) * float64(tb.Num) / float64(tb.Den) * float64(time.Second))
			if firstVideo < 0 {
				firstVideo = lastVideo
			}
			continue
		}
		audio++
		if index < 0 {
			t.Fatal("received disabled audio")
		}
		wantRate := 48000
		if index == 1 {
			wantRate = 44100
		}
		rate = f.SampleRate()
		if rate != wantRate {
			t.Fatalf("stale audio: %d Hz want %d", rate, wantRate)
		}
		if f.SampleFormat() != SampleFormatFLTP {
			t.Fatalf("unexpected AAC sample format %v", f.SampleFormat())
		}
		// Use a continuous interval away from AAC priming/padding.
		tb := d.AudioStream().TimeBase
		pts := time.Duration(float64(f.PTS()) * float64(tb.Num) / float64(tb.Den) * float64(time.Second))
		audioEnd = pts + time.Duration(f.NumSamples())*time.Second/time.Duration(rate)
		if pts >= time.Second && pts < 1500*time.Millisecond {
			data := f.Data(0)
			for j := 0; j+4 <= len(data); j += 4 {
				samples = append(samples, math.Float32frombits(binary.LittleEndian.Uint32(data[j:j+4])))
			}
		}
	}
	if position == 1200*time.Millisecond && (firstVideo < time.Second || firstVideo > position) {
		t.Fatalf("seek started at %s, expected preceding keyframe near %s", firstVideo, position)
	}
	if video == 0 || lastVideo < 1900*time.Millisecond {
		t.Fatalf("video tail lost: %d frames, last %s", video, lastVideo)
	}
	if index >= 0 {
		if audioEnd < 1990*time.Millisecond || audioEnd > 2050*time.Millisecond {
			t.Fatalf("selected audio tail missing or on wrong timeline: %s", audioEnd)
		}
		if audio == 0 || len(samples) < rate/4 {
			t.Fatal("audio missing or truncated")
		}
		crossings := 0
		for i := 1; i < len(samples); i++ {
			if samples[i-1] <= 0 && samples[i] > 0 {
				crossings++
			}
		}
		hz := float64(crossings) * float64(rate) / float64(len(samples))
		if math.Abs(hz-float64(index*440)) > 12 {
			t.Fatalf("decoded %.2f Hz, want track %d (%d Hz)", hz, index, index*440)
		}
	}
}

func TestAudioTrackSelectionIgnoresCallerMetadata(t *testing.T) {
	d := openTrackFixture(t, multilingualFixture(t))
	selected := d.AudioStream().Index
	d.VideoStream().Type = MediaTypeAudio
	if err := d.SelectAudioStream(0, 0); err == nil {
		t.Fatal("accepted video as audio after caller changed cached metadata")
	}
	if d.AudioStream().Index != selected {
		t.Fatal("failed selection replaced audio")
	}
	d.AudioStream().Type = MediaTypeVideo
	d.AudioStream().SampleRate = 1
	if err := d.SelectAudioStream(selected, 0); err != nil {
		t.Fatal(err)
	}
	if d.AudioStream().Type != MediaTypeAudio || d.AudioStream().SampleRate != 44100 {
		t.Fatal("selected description did not come from the container")
	}
}

func TestStreamsOwnIndependentCodecParameters(t *testing.T) {
	d := openTrackFixture(t, multilingualFixture(t))
	first, err := d.Streams()
	if err != nil {
		t.Fatal(err)
	}
	avformat.SetCodecParCodecID(first[4].CodecParameters(), 0)
	second, err := d.Streams()
	if err != nil {
		t.Fatal(err)
	}
	sub, err := NewSubtitleDecoder(&second[4])
	if err != nil {
		t.Fatalf("changing one catalog contaminated another: %v", err)
	}
	if err := sub.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestAudioTrackSelectionDiscardsBufferedOldAudio(t *testing.T) {
	d := openTrackFixture(t, multilingualFixture(t))
	for i := 0; i < 8; i++ {
		if _, err := d.DecodeVideo(); err != nil {
			t.Fatal(err)
		}
	}
	verifySelectedTrack(t, d, 3, 1200*time.Millisecond)
}

func TestAudioTrackSelectionPreservesTimeline(t *testing.T) {
	d := openTrackFixture(t, multilingualFixture(t))
	for _, index := range []int{1, 2, 3, -1, 1, 3} {
		verifySelectedTrack(t, d, index, 1200*time.Millisecond)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Streams(); !errors.Is(err, ErrClosed) {
		t.Fatal("closed enumeration succeeded")
	}
	if err := d.SelectAudioStream(1, 0); !errors.Is(err, ErrClosed) {
		t.Fatal("closed selection succeeded")
	}
}

func TestAudioTrackSelectionRejectsInvalidRequestsWithoutChangingSelection(t *testing.T) {
	d := openTrackFixture(t, multilingualFixture(t))
	if err := d.SelectAudioStream(2, time.Second); err != nil {
		t.Fatal(err)
	}
	for _, index := range []int{-2, 0, 4, 99} {
		if err := d.SelectAudioStream(index, time.Second); err == nil {
			t.Fatalf("accepted invalid audio index %d", index)
		}
		if d.AudioStream().Index != 2 {
			t.Fatal("invalid selection changed the active stream")
		}
	}
	if err := d.SelectAudioStream(1, -time.Second); err == nil {
		t.Fatal("accepted negative position")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := d.SelectAudioStreamContext(canceled, 1, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	if err := d.SelectAudioStreamContext(nil, 1, 0); err == nil { //nolint:staticcheck // Verify the API rejects an invalid nil context (SA1012).
		t.Fatal("accepted nil context")
	}
	if d.AudioStream().Index != 2 {
		t.Fatal("failed request changed selection")
	}
	f, err := d.DecodeAudio()
	if err != nil || f.SampleRate() != 48000 {
		t.Fatalf("old selection no longer usable: %v", err)
	}
}

func TestAudioTrackSelectionReleasesResourcesAndRetainsVideoCodec(t *testing.T) {
	path := multilingualFixture(t)
	debug.FreeOSMemory()
	before := handles.Count()
	fds := openFileDescriptors()
	iterations := 10
	rss := int64(-1)
	if os.Getenv("FFMPEG_STRESS") != "" {
		iterations = 200
		rss = residentMemoryBytes()
	}
	for n := 0; n < iterations; n++ {
		d, err := NewDecoder(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.DecodeVideo(); err != nil {
			d.Close()
			t.Fatal(err)
		}
		videoCodec := d.videoCodecCtx
		for i := 0; i < 12; i++ {
			if err := d.SelectAudioStream(1+i%3, time.Second); err != nil {
				d.Close()
				t.Fatal(err)
			}
			if _, err := d.DecodeAudio(); err != nil {
				d.Close()
				t.Fatal(err)
			}
			if videoCodec != d.videoCodecCtx {
				d.Close()
				t.Fatal("selection replaced video codec")
			}
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
	}
	debug.FreeOSMemory()
	if handles.Count() != before {
		t.Fatalf("callback handles leaked: %d -> %d", before, handles.Count())
	}
	if after := openFileDescriptors(); fds >= 0 && after > fds+1 {
		t.Fatalf("FD leak: %d -> %d", fds, after)
	}
	if after := residentMemoryBytes(); rss >= 0 && after >= 0 {
		t.Logf("%d audio selections: RSS %d -> %d bytes", iterations*12, rss, after)
		if after > rss+(64<<20) {
			t.Fatalf("resident memory grew more than 64 MiB: %d -> %d", rss, after)
		}
	}
}
