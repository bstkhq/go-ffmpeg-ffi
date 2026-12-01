//go:build amd64 || arm64

package ffmpeg

import (
	"strings"
	"testing"
	"unsafe"
)

func TestSubtitleTextPreservesContentOrRejectsOversize(t *testing.T) {
	for _, text := range []string{"", "àéíóú\\Nsecond line", strings.Repeat("語", 1600), strings.Repeat("x", maxSubtitleTextBytes), strings.Repeat("x", maxSubtitleTextBytes+1)} {
		raw := append([]byte(text), 0)
		got, err := subtitleText(unsafe.Pointer(&raw[0]))
		if len(text) > maxSubtitleTextBytes {
			if err == nil || got != "" {
				t.Fatal("oversize event was silently truncated")
			}
		} else if err != nil || got != text {
			t.Fatalf("changed text of length %d: error=%v", len(text), err)
		}
	}
}
