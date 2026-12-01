//go:build amd64 || arm64

package ffmpeg

import (
	"context"
	"fmt"
	"time"

	"github.com/bstkhq/go-ffmpeg-ffi/avcodec"
	"github.com/bstkhq/go-ffmpeg-ffi/avformat"
	"github.com/bstkhq/go-ffmpeg-ffi/avutil"
)

// Streams returns independent descriptions of all container streams, including
// unselected audio and subtitle streams. Codec parameters remain valid while a
// returned description is reachable, including after the decoder is closed.
// Use GetStreamMetadata with Index to obtain language and title metadata.
func (d *Decoder) Streams() ([]StreamInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, errDecoderClosed
	}
	if d.formatCtx == nil {
		return nil, ErrDecoderNotOpened
	}
	streams := make([]StreamInfo, 0, avformat.GetNbStreams(d.formatCtx))
	for i := 0; i < avformat.GetNbStreams(d.formatCtx); i++ {
		info, err := d.readStreamInfo(i)
		if err != nil {
			return nil, err
		}
		if info != nil {
			streams = append(streams, *info)
		}
	}
	return streams, nil
}

// BestStream returns FFmpeg's preferred absolute stream index for mediaType
// in the open input, or -1 with no error when FFmpeg finds no eligible stream.
// This query inspects existing stream metadata: it does not read or seek the
// input, open a codec, or change the selected streams. It searches the entire
// input, independently of DecoderOptions.Streams and ProgramID.
func (d *Decoder) BestStream(mediaType MediaType) (int, error) {
	if d == nil {
		return -1, ErrDecoderNotOpened
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return -1, errDecoderClosed
	}
	if d.formatCtx == nil {
		return -1, ErrDecoderNotOpened
	}
	if mediaType < MediaTypeVideo || mediaType > MediaTypeAttachment {
		return -1, NewError(AVERROR_EINVAL, "av_find_best_stream")
	}
	index := avformat.FindBestStream(d.formatCtx, mediaType, -1, -1, nil, 0)
	if index == avutil.AVERROR_STREAM_NOT_FOUND {
		return -1, nil
	}
	if index < 0 {
		return -1, NewError(index, "av_find_best_stream")
	}
	return int(index), nil
}

// SelectAudioStream selects an absolute container stream index and seeks to a
// keyframe at or before position. Index -1 disables audio. The video codec and
// hardware device are retained; queued frames and packets are discarded.
// Consumers must discard preroll as after Seek. This requires a seekable input.
// Invalid selections and codec-open failures leave the active stream unchanged.
// A demuxer I/O failure has the same recovery requirements as a failed Seek.
func (d *Decoder) SelectAudioStream(index int, position time.Duration) error {
	return d.SelectAudioStreamContext(context.Background(), index, position)
}

// SelectAudioStreamContext is SelectAudioStream with cancellable seek I/O.
func (d *Decoder) SelectAudioStreamContext(ctx context.Context, index int, position time.Duration) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return errDecoderClosed
	}
	if d.formatCtx == nil {
		return ErrDecoderNotOpened
	}
	if index < -1 || index >= avformat.GetNbStreams(d.formatCtx) || position < 0 {
		return fmt.Errorf("ffmpeg: invalid audio selection index=%d position=%s", index, position)
	}
	if err := d.beginInterrupt(ctx); err != nil {
		return err
	}
	defer d.clearInterrupt()

	info, candidate, err := d.prepareAudioSelectionLocked(index)
	if err != nil {
		return err
	}
	defer func() { avcodec.FreeContext(&candidate) }()
	if err := d.seekInputLocked(-1, position.Microseconds(), avformat.SeekFlagBackward); err != nil {
		return d.finishInterrupt(err)
	}

	d.clearDecodeStateLocked()
	if d.videoCodecCtx != nil {
		avcodec.FlushBuffers(d.videoCodecCtx)
	}
	avcodec.FreeContext(&d.audioCodecCtx)
	d.audioCodecCtx, candidate = candidate, nil
	d.audioStreamIdx, d.audioInfo = index, info
	d.audioDecoderOpen = index >= 0
	return nil
}

func (d *Decoder) prepareAudioSelectionLocked(index int) (*StreamInfo, avcodec.Context, error) {
	if index == -1 {
		return nil, nil, nil
	}
	info, err := d.readStreamInfo(index)
	if err != nil {
		return nil, nil, err
	}
	if info == nil || info.Type != MediaTypeAudio {
		return nil, nil, fmt.Errorf("ffmpeg: stream %d is not audio", index)
	}
	codec, err := d.createAudioCodecLocked(index)
	return info, codec, err
}

func (d *Decoder) createAudioCodecLocked(index int) (avcodec.Context, error) {
	stream := avformat.GetStream(d.formatCtx, index)
	parameters := avformat.GetStreamCodecPar(stream)
	codec := avcodec.FindDecoder(avformat.GetCodecParCodecID(parameters))
	if codec == nil {
		return nil, fmt.Errorf("ffmpeg: audio decoder not found for stream %d", index)
	}
	ctx := avcodec.AllocContext3(codec)
	if ctx == nil {
		return nil, fmt.Errorf("ffmpeg: allocate audio codec for stream %d", index)
	}
	if err := avcodec.ParametersToContext(ctx, parameters); err != nil {
		avcodec.FreeContext(&ctx)
		return nil, err
	}
	if err := avcodec.Open2(ctx, codec, nil); err != nil {
		avcodec.FreeContext(&ctx)
		return nil, err
	}
	return ctx, nil
}
