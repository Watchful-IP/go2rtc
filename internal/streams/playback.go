package streams

import (
	"errors"
	"io"
	"strings"

	"github.com/AlexxIT/go2rtc/pkg/core"
)

// Watchful: a source marked `#playback` is a recording, whatever protocol carries it
// (RTSP playback, a recorded HLS playlist, an ffmpeg input). It is read once: its tracks
// are lossless, so nothing is dropped from a recording, and when the source ends they end
// too instead of the stream dialling it again, which would replay the recording from its
// start into whatever is recording it. Sources that know they are finite say so
// themselves through core.FiniteProducer.

// IsPlayback reports whether a source carries the `#playback` option.
func IsPlayback(source string) bool {
	_, options, ok := strings.Cut(source, "#")
	return ok && ParseQuery(options).Has("playback")
}

// ErrPlaybackStarted refuses a new track once a recording plays: it could never learn of
// an end already sent, and RTSP would set it up by reconnecting, restarting the recording.
var ErrPlaybackStarted = errors.New("streams: a playback cannot add a track once it has started")

// setConn makes conn the producer's connection, dialled from url. Called with p.mu held.
func (p *Producer) setConn(conn core.Producer, url string) {
	p.conn = conn
	p.playback = IsPlayback(url)
}

// end handles conn stopping, and reports whether that was the stream's end rather than a
// reason to reconnect. A recording that stopped is over: its tracks end, cleanly when it
// ran out and with its error when it failed part way. A retired connection does nothing:
// its replacement has a worker of its own.
func (p *Producer) end(conn core.Producer, err error) bool {
	source, ok := conn.(core.FiniteProducer)
	finite := ok && source.IsFinite()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn != conn || p.state != stateStart {
		return true
	}
	if !finite && !p.playback {
		return false
	}
	if errors.Is(err, io.EOF) {
		err = nil
	}
	// Under the lock, so a swap committing meanwhile cannot have its new tracks ended.
	for _, receiver := range p.receivers {
		receiver.End(err)
	}
	proto, host := sourceHost(p.url)
	if err != nil {
		log.Warn().Err(err).Str("proto", proto).Str("host", host).Msg("[streams] playback failed")
	} else {
		log.Info().Str("proto", proto).Str("host", host).Msg("[streams] playback ended")
	}
	return true
}
