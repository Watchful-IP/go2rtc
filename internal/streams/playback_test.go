package streams

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/stretchr/testify/require"
)

// endingProducer is a source that has already run out, or failed, when started.
type endingProducer struct {
	core.Connection
	err error
}

func (p *endingProducer) Start() error { return p.err }

func newEndingProducer(err error) *endingProducer {
	video := &core.Media{Kind: core.KindVideo, Direction: core.DirectionRecvonly, Codecs: []*core.Codec{{Name: core.CodecH264, ClockRate: 90000}}}
	audio := &core.Media{Kind: core.KindAudio, Direction: core.DirectionRecvonly, Codecs: []*core.Codec{{Name: core.CodecAAC, ClockRate: 48000}}}
	return &endingProducer{Connection: core.Connection{ID: core.NewID(), Medias: []*core.Media{video, audio}}, err: err}
}

func dialEnding(t *testing.T, source string, err error) (*Producer, *core.Receiver, *atomic.Int32) {
	t.Helper()
	opens := &atomic.Int32{}
	HandleFunc("ending", func(string) (core.Producer, error) { opens.Add(1); return newEndingProducer(err), nil })
	t.Cleanup(func() { delete(handlers, "ending") })
	p := NewProducer(source)
	require.NoError(t, p.Dial())
	media := p.GetMedias()[0]
	track, getErr := p.GetTrack(media, media.Codecs[0])
	require.NoError(t, getErr)
	return p, track, opens
}

func TestIsPlayback(t *testing.T) {
	require.True(t, IsPlayback("https://host/vod.m3u8#playback"))
	require.True(t, IsPlayback("ffmpeg:rtsp://host/x#video=copy#audio=copy#playback"))
	require.True(t, IsPlayback("rtsp://host/x#timeout=30#playback=1"))
	require.False(t, IsPlayback("https://host/vod.m3u8"))
	require.False(t, IsPlayback("rtsp://host/x#playbackx"))
	require.False(t, IsPlayback("rtsp://host/playback"))
}

func TestAPlaybackSourceEndsItsTracksInsteadOfReplaying(t *testing.T) {
	failed := errors.New("recorder hung up")
	for _, tc := range []struct {
		name     string
		err, end error
	}{{"ran out", io.EOF, nil}, {"returned", nil, nil}, {"failed part way", failed, failed}} {
		t.Run(tc.name, func(t *testing.T) {
			p, track, opens := dialEnding(t, "ending:clip#playback", tc.err)
			require.True(t, track.Lossless, "a recording holds consumers back rather than drop frames")

			p.start()
			select {
			case <-track.Done():
			case <-time.After(time.Second):
				t.Fatal("the track did not end with its source")
			}
			if tc.end == nil {
				require.NoError(t, track.EndError())
			} else {
				require.ErrorIs(t, track.EndError(), tc.end)
			}
			require.EqualValues(t, 1, opens.Load(), "dialled again, which replays the recording")
		})
	}
}

func TestALiveSourceStillReconnects(t *testing.T) {
	p, track, opens := dialEnding(t, "ending:camera", io.EOF)
	require.False(t, track.Lossless)

	p.start()
	require.Eventually(t, func() bool { return opens.Load() > 1 }, time.Second, 5*time.Millisecond)
	p.stop()
	select {
	case <-track.Done():
		t.Fatal("a live track never ends")
	default:
	}
}

func TestStoppingAPlaybackWakesItsTracks(t *testing.T) {
	p, track, _ := dialEnding(t, "ending:clip#playback", nil)

	p.stop()
	select {
	case <-track.Done():
		require.ErrorIs(t, track.EndError(), context.Canceled)
	default:
		t.Fatal("a lossless consumer would stay blocked on a stopped recording")
	}
}

func waitEnded(t *testing.T, track *core.Receiver) {
	t.Helper()
	select {
	case <-track.Done():
	case <-time.After(time.Second):
		t.Fatal("the track did not end with its source")
	}
}

func TestAnEndedPlaybackRefusesTracksThatCouldNeverEnd(t *testing.T) {
	p, track, _ := dialEnding(t, "ending:clip#playback", io.EOF)
	p.start()
	waitEnded(t, track)

	audio := p.GetMedias()[1]
	_, err := p.GetTrack(audio, audio.Codecs[0])
	require.ErrorIs(t, err, ErrPlaybackStarted, "a late subscriber would wait forever for an end already sent")
	same, err := p.GetTrack(p.GetMedias()[0], track.Codec)
	require.NoError(t, err)
	require.Same(t, track, same, "a track already ended still tells its consumer so")

	p.stop()
	require.NoError(t, p.Dial())
	_, err = p.GetTrack(audio, audio.Codecs[0])
	require.NoError(t, err, "a stopped producer may be read again")
}

func TestARetiredConnectionDoesNotEndItsReplacement(t *testing.T) {
	p, track, _ := dialEnding(t, "ending:clip#playback", nil)
	retired := p.conn
	p.mu.Lock()
	p.state = stateStart
	p.conn = newEndingProducer(nil)
	p.mu.Unlock()

	p.end(retired, nil)
	select {
	case <-track.Done():
		t.Fatal("the old connection's end ended the tracks its replacement feeds")
	default:
	}
}

func TestAPlayingRecordingIsNotSwapped(t *testing.T) {
	for _, tc := range []struct{ from, to string }{
		{"ending:clip#playback", "ending:clip2#playback"},
		{"ending:clip#playback", "ending:camera"},
		{"ending:camera", "ending:clip#playback"},
	} {
		p, _, _ := dialEnding(t, tc.from, nil)
		p.mu.Lock()
		p.state = stateStart
		p.mu.Unlock()
		require.ErrorIs(t, p.Swap(tc.to, time.Second), ErrSwapPlayback, tc.from+" -> "+tc.to)
		require.ErrorIs(t, p.SwapBreakFirst(tc.to, time.Second), ErrSwapPlayback, tc.from+" -> "+tc.to)
		require.Equal(t, tc.from, p.url, "the recording keeps playing")
	}
	require.Equal(t, http.StatusConflict, swapStatus(ErrSwapPlayback))
}

func TestALiveReplacementDoesNotInheritAnEndedPlayback(t *testing.T) {
	p, track, _ := dialEnding(t, "ending:clip#playback", io.EOF)
	p.start()
	waitEnded(t, track)

	p.mu.Lock()
	p.setConn(newEndingProducer(nil), "ending:camera")
	p.mu.Unlock()
	audio := p.GetMedias()[1]
	_, err := p.GetTrack(audio, audio.Codecs[0])
	require.NoError(t, err, "the live connection's tracks are not the ended recording's")
}

func TestAConnectionIsTreatedAsWhatItWasDialledAs(t *testing.T) {
	// The configured source changes to a recording while a live connection is up: the live
	// connection dropping is still a reason to reconnect, rather than the recording's end.
	// (Consumers moved across such a reconnect keep the live track's behaviour; Watchful
	// never re-points a live stream at a recording.)
	p, _, opens := dialEnding(t, "ending:camera", io.EOF)
	p.mu.Lock()
	p.url = "ending:clip#playback"
	p.mu.Unlock()

	p.start()
	// Polled, not awaited under p.mu: ending the recording's track takes the lock.
	require.Eventually(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		select {
		case <-p.receivers[0].Done():
			return p.playback
		default:
			return false
		}
	}, time.Second, 5*time.Millisecond, "the redial is the recording, and its own track ends")
	require.EqualValues(t, 2, opens.Load())
}

func TestAPlayingRecordingTakesNoNewTrack(t *testing.T) {
	p, _, _ := dialEnding(t, "ending:clip#playback", nil)
	p.mu.Lock()
	p.state = stateStart
	p.mu.Unlock()

	audio := p.GetMedias()[1]
	_, err := p.GetTrack(audio, audio.Codecs[0])
	require.ErrorIs(t, err, ErrPlaybackStarted, "RTSP would reconnect to add it, restarting the recording")
}
