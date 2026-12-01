//go:build amd64 || arm64

package ffmpeg

import (
	"math"
	"testing"
	"time"

	"github.com/bstkhq/go-ffmpeg-ffi/avutil"
)

func TestSubtitlePacketTiming(t *testing.T) {
	for _, tc := range []struct {
		name          string
		input         Subtitle
		pts, duration int64
		tb            Rational
		wantPTS       int64
		wantEnd       time.Duration
	}{
		{"mp4", Subtitle{PTS: avutil.AV_NOPTS_VALUE}, 250, 1000, NewRational(1, 1000), 250000, time.Second},
		{"transport", Subtitle{PTS: avutil.AV_NOPTS_VALUE}, 90000, 45000, NewRational(1, 90000), 1000000, time.Second / 2},
		{"negative", Subtitle{PTS: avutil.AV_NOPTS_VALUE}, -250, 1000, NewRational(1, 1000), -250000, time.Second},
		{"codec timing", Subtitle{PTS: 42, StartTime: time.Second, EndTime: 3 * time.Second}, 250, 1000, NewRational(1, 1000), 42, 3 * time.Second},
		{"unknown", Subtitle{PTS: avutil.AV_NOPTS_VALUE}, avutil.AV_NOPTS_VALUE, 0, NewRational(1, 1000), avutil.AV_NOPTS_VALUE, 0},
		{"bad timebase", Subtitle{PTS: avutil.AV_NOPTS_VALUE}, 250, 1000, NewRational(1, 0), avutil.AV_NOPTS_VALUE, 0},
		{"overflow", Subtitle{PTS: avutil.AV_NOPTS_VALUE}, math.MaxInt64, math.MaxInt64, NewRational(math.MaxInt32, 1), avutil.AV_NOPTS_VALUE, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := tc.input
			completeSubtitleTiming(&sub, tc.pts, tc.duration, tc.tb)
			if sub.PTS != tc.wantPTS || sub.EndTime != tc.wantEnd || sub.StartTime != tc.input.StartTime {
				t.Fatalf("timing: %+v", sub)
			}
		})
	}
}
