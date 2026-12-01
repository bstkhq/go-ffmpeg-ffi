//go:build amd64 || arm64

package ffmpeg

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func defaultSecondFixture(t *testing.T, audio bool) string {
	t.Helper()
	input := multilingualFixture(t)
	path := filepath.Join(t.TempDir(), "default.mp4")
	args := []string{"-v", "error", "-y", "-i", input, "-map", "0:v:0"}
	if audio {
		// The preferred second audio has native index 3, with a subtitle in between.
		args = append(args, "-map", "0:a:0", "-map", "0:s:0", "-map", "0:a:1", "-disposition:a:0", "0", "-disposition:a:1", "default")
	}
	args = append(args, "-c", "copy", "-movflags", "+faststart", path)
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, out)
	}
	return path
}

func TestBestStreamUsesOpenInputWithoutChangingSelection(t *testing.T) {
	path := defaultSecondFixture(t, true)
	normal := openTrackFixture(t, path)
	if normal.AudioStream().Index != 3 {
		t.Fatalf("wrong fixture default: %d", normal.AudioStream().Index)
	}
	d, err := NewDecoder(path, &DecoderOptions{Streams: []MediaType{MediaTypeVideo}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, selection := range []int{-1, 1, -1} {
		if selection >= 0 || d.HasAudio() {
			if err := d.SelectAudioStream(selection, 0); err != nil {
				t.Fatal(err)
			}
		}
		audioCodec, videoCodec := d.audioCodecCtx, d.videoCodecCtx
		for i := 0; i < 3; i++ {
			index, err := d.BestStream(MediaTypeAudio)
			if err != nil || index != 3 {
				t.Fatalf("best=%d err=%v", index, err)
			}
		}
		if d.audioStreamIdx != selection || d.audioCodecCtx != audioCodec || d.videoCodecCtx != videoCodec {
			t.Fatal("query modified active streams/codecs")
		}
	}
	if err := normal.Seek(0); err != nil {
		t.Fatal(err)
	}
	// Querying between every packet must not consume input or reset its position.
	for {
		expected, err := normal.ReadPacket()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.BestStream(MediaTypeAudio); err != nil {
			t.Fatal(err)
		}
		actual, err := d.ReadPacket()
		if err != nil {
			t.Fatal(err)
		}
		if expected == nil || actual == nil {
			if (expected == nil) != (actual == nil) {
				t.Fatal("query changed EOF")
			}
			break
		}
		if expected.StreamIndex() != actual.StreamIndex() || expected.PTS() != actual.PTS() || expected.DTS() != actual.DTS() || expected.Size() != actual.Size() {
			t.Fatal("query changed packet sequence")
		}
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := d.BestStream(MediaTypeAudio); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed: %v", err)
	}
}

func TestBestStreamDoesNotReadCustomInput(t *testing.T) {
	path := defaultSecondFixture(t, true)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, seekable := range []bool{false, true} {
		t.Run(map[bool]string{false: "reader", true: "seeker"}[seekable], func(t *testing.T) {
			source := bytes.NewReader(data)
			reads, seeks := 0, 0
			callbacks := &IOCallbacks{Read: func(p []byte) (int, error) { reads++; return source.Read(p) }}
			if seekable {
				callbacks.Seek = func(off int64, whence int) (int64, error) { seeks++; return source.Seek(off, whence) }
			}
			d, err := NewDecoderFromIO(callbacks, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := d.Close(); err != nil {
					t.Error(err)
				}
			})
			beforeReads, beforeSeeks := reads, seeks
			index, err := d.BestStream(MediaTypeAudio)
			if err != nil || index != 3 || reads != beforeReads || seeks != beforeSeeks {
				t.Fatalf("best=%d err=%v reads=%d/%d seeks=%d/%d", index, err, reads, beforeReads, seeks, beforeSeeks)
			}
		})
	}
}

func TestBestStreamAbsentInvalidAndUnopened(t *testing.T) {
	d := openTrackFixture(t, defaultSecondFixture(t, false))
	if index, err := d.BestStream(MediaTypeAudio); err != nil || index != -1 {
		t.Fatalf("absent: %d %v", index, err)
	}
	if index, err := d.BestStream(MediaTypeVideo); err != nil || index != 0 {
		t.Fatalf("video: %d %v", index, err)
	}
	if _, err := d.BestStream(MediaTypeUnknown); ErrorCode(err) != AVERROR_EINVAL {
		t.Fatalf("invalid: %v", err)
	}
	for _, d := range []*Decoder{nil, {}} {
		if _, err := d.BestStream(MediaTypeAudio); !errors.Is(err, ErrDecoderNotOpened) {
			t.Fatalf("unopened: %v", err)
		}
	}
}
