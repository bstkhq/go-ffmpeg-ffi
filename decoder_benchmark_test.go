//go:build amd64 || arm64

package ffmpeg

import (
	"errors"
	"io"
	"os"
	"strconv"
	"testing"
)

// BenchmarkDecoderReadFrame measures software decode, including audio and EOF
// draining. It does not measure color conversion, rendering or audio playback.
// Supply the same fixture and expected video frame count for comparisons.
func BenchmarkDecoderReadFrame(b *testing.B) {
	path := os.Getenv("FFMPEG_BENCH_MEDIA")
	if path == "" {
		b.Skip("set FFMPEG_BENCH_MEDIA and FFMPEG_BENCH_FRAMES")
	}
	expected, err := strconv.Atoi(os.Getenv("FFMPEG_BENCH_FRAMES"))
	if err != nil || expected <= 0 {
		b.Fatal("FFMPEG_BENCH_FRAMES must be a positive video frame count")
	}
	if err := Init(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	var audioTotal int
	for i := 0; i < b.N; i++ {
		decoder, err := NewDecoder(path, nil)
		if err != nil {
			b.Fatal(err)
		}
		video, audio := 0, 0
		for {
			frame, readErr := decoder.ReadFrame()
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				_ = decoder.Close()
				b.Fatal(readErr)
			}
			if frame == nil {
				break
			}
			switch frame.MediaType() {
			case MediaTypeVideo:
				video++
			case MediaTypeAudio:
				audio++
			}
		}
		if err := decoder.Close(); err != nil {
			b.Fatal(err)
		}
		if video != expected || audio == 0 {
			b.Fatalf("decoded video=%d (want %d), audio=%d (want >0)", video, expected, audio)
		}
		audioTotal += audio
	}
	b.StopTimer()
	b.ReportMetric(float64(expected*b.N)/b.Elapsed().Seconds(), "video-fps")
	b.ReportMetric(float64(expected), "video-frames/op")
	b.ReportMetric(float64(audioTotal)/float64(b.N), "audio-frames/op")
}
