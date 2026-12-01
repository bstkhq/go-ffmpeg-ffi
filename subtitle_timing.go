//go:build amd64 || arm64

package ffmpeg

import (
	"math/big"
	"time"

	"github.com/bstkhq/go-ffmpeg-ffi/avutil"
)

// Some text codecs (notably mov_text) return text without display timing.
// Preserve codec timing when present and complete missing values from the
// container packet. EndTime, like StartTime, is an offset from PTS.
func completeSubtitleTiming(sub *Subtitle, pts, duration int64, tb Rational) {
	if sub.PTS == avutil.AV_NOPTS_VALUE {
		if scaled, ok := rescaleSubtitleTime(pts, tb, 1_000_000); ok {
			sub.PTS = scaled
		}
	}
	if sub.EndTime <= sub.StartTime && duration > 0 {
		if scaled, ok := rescaleSubtitleTime(duration, tb, int64(time.Second)); ok && time.Duration(scaled) > sub.StartTime {
			sub.EndTime = time.Duration(scaled)
		}
	}
}

// Subtitle timestamps are sparse; exact arithmetic avoids native ABI changes
// and prevents malformed or extreme packet timestamps from wrapping int64.
func rescaleSubtitleTime(value int64, tb Rational, units int64) (int64, bool) {
	if value == avutil.AV_NOPTS_VALUE || tb.Num <= 0 || tb.Den <= 0 {
		return 0, false
	}
	var result, factor big.Int
	result.SetInt64(value)
	result.Mul(&result, factor.SetInt64(int64(tb.Num)))
	result.Mul(&result, factor.SetInt64(units))
	result.Quo(&result, factor.SetInt64(int64(tb.Den)))
	return result.Int64(), result.IsInt64()
}
