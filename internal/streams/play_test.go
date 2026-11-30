package streams

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/stretchr/testify/require"
)

// stopCounter is a connection that records how often it is stopped.
type stopCounter struct {
	core.Connection
	stops atomic.Int32
}

func (c *stopCounter) Start() error { return nil }
func (c *stopCounter) Stop() error  { c.stops.Add(1); return nil }

// mismatchedConsumer is a destination whose only media is one no audio source can feed.
type mismatchedConsumer struct{ stopCounter }

func (c *mismatchedConsumer) AddTrack(*core.Media, *core.Codec, *core.Receiver) error {
	return errors.New("unexpected track")
}

func newAudioSource() *stopCounter {
	return &stopCounter{Connection: core.Connection{Medias: []*core.Media{{
		Kind: core.KindAudio, Direction: core.DirectionRecvonly,
		Codecs: []*core.Codec{{Name: core.CodecPCMA, ClockRate: 8000}},
	}}}}
}

func newVideoDestination() *mismatchedConsumer {
	return &mismatchedConsumer{stopCounter{Connection: core.Connection{Medias: []*core.Media{{
		Kind: core.KindVideo, Direction: core.DirectionSendonly,
		Codecs: []*core.Codec{{Name: core.CodecH264, ClockRate: 90000}},
	}}}}}
}

func TestPlayStopsWhatItOpenedWhenNothingMatches(t *testing.T) {
	var src *stopCounter
	var dst *mismatchedConsumer
	HandleFunc("playsrc", func(string) (core.Producer, error) { src = newAudioSource(); return src, nil })
	HandleFunc("playdst", func(string) (core.Producer, error) { dst = newVideoDestination(); return dst, nil })
	HandleFunc("playfail", func(string) (core.Producer, error) { return nil, errors.New("unreachable") })
	t.Cleanup(func() { delete(handlers, "playsrc"); delete(handlers, "playdst"); delete(handlers, "playfail") })

	t.Run("a source it opened", func(t *testing.T) {
		require.Error(t, NewStream("playdst:speaker").Play("playsrc:clip"))
		require.EqualValues(t, 1, src.stops.Load(), "the source's connection was left open")
		require.EqualValues(t, 1, dst.stops.Load())
	})

	t.Run("a source handed in", func(t *testing.T) {
		prod := newAudioSource()
		require.Error(t, NewStream("playdst:speaker").Play(prod))
		require.EqualValues(t, 1, prod.stops.Load(), "the source's connection was left open")
		require.EqualValues(t, 1, dst.stops.Load())
	})

	t.Run("a source that fails to open", func(t *testing.T) {
		require.Error(t, NewStream("playdst:speaker").Play("playfail:clip"))
		require.EqualValues(t, 1, dst.stops.Load(), "the destination's connection was left open")
	})
}
