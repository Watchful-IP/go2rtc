package mp4

import (
	"errors"
	"math"
	"sort"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
)

// Timeline puts batches of demuxed fragment samples on one output clock: samples are
// ordered across tracks, each track is anchored once and then keeps its integer source
// clock deltas, and a discontinuity starts a new period where the last one ended.
// Producers that read fragments (HLS segments, a fragmented MP4 stream) feed it batches.
type Timeline struct {
	// Pace holds each sample until real time reaches it. Unpaced samples are written as
	// fast as the receivers take them.
	Pace bool
	// Playback reads a recording: a paced playback plays on across a gap longer than
	// PlaybackGap instead of waiting it out, and a period after a discontinuity starts when
	// it was captured (Batch.ProgramTime) rather than where the last one ended. Either way
	// the gap stays in the timestamps.
	Playback bool
	// Wait sleeps for a paced sample, returning early with an error when the reader stops.
	Wait func(time.Duration) error
	// Write hands one timed sample of a track to its receiver.
	Write func(trackID uint32, packet *core.Packet)

	clockID                          uint32
	clocks                           map[uint32]uint32
	started                          bool
	start                            time.Time
	epoch, periodOffset, timelineEnd time.Duration
	firstProgram                     time.Time
	reset                            bool
	lastDecode                       map[uint32]uint64
	origins                          map[uint32]trackOrigin
	// presentEnd is when the last packet played finishes presenting.
	presentEnd time.Duration
	// lags holds back, for the period, a track that started before it.
	lags map[uint32]time.Duration
}

// PlaybackGap: a recording resuming this long after its timeline ended has a gap. The gap
// stays in the timestamps, but playing on needn't wait it out.
const PlaybackGap = time.Second

// Batch is the samples of one fragment or segment.
type Batch struct {
	Samples []Sample
	// Discontinuity starts a new period: decode times may restart.
	Discontinuity bool
	// ProgramTime is when the batch's first sample was captured; zero when unknown.
	ProgramTime time.Time
	// GapBefore is a declared gap in a recording just before this batch, such as HLS
	// EXT-X-GAP segments. Within a period the decode clock already keeps it; a playback
	// period after a discontinuity starts at least this long after the last one ended. A
	// gap before the recording's first sample is not kept.
	GapBefore time.Duration
}

type trackOrigin struct{ input, output uint64 }

// NewTimeline times samples from dem's tracks with packets on clockID.
func NewTimeline(dem *Demuxer, clockID uint32) *Timeline {
	return newTimeline(dem.clocks(), clockID)
}

// clocks maps each playable track to its codec clock.
func (d *Demuxer) clocks() map[uint32]uint32 {
	clocks := make(map[uint32]uint32, len(d.tracks))
	for id, t := range d.tracks {
		if t.codec != nil {
			clocks[id] = t.codec.ClockRate
		}
	}
	return clocks
}

func newTimeline(clocks map[uint32]uint32, clockID uint32) *Timeline {
	return &Timeline{clockID: clockID, clocks: clocks, reset: true, lastDecode: map[uint32]uint64{}, origins: map[uint32]trackOrigin{}, lags: map[uint32]time.Duration{}}
}

func (t *Timeline) Push(b Batch) error {
	first := !t.started
	if first {
		t.started = true
		t.firstProgram = b.ProgramTime
	} else if b.Discontinuity {
		t.reset = true
		t.lastDecode = make(map[uint32]uint64)
		t.origins = make(map[uint32]trackOrigin)
		t.lags = make(map[uint32]time.Duration)
	}
	samples := b.Samples
	if len(samples) == 0 {
		return nil
	}
	times := make(map[*core.Packet]time.Duration, len(samples))
	for _, s := range samples {
		if last, ok := t.lastDecode[s.TrackID]; ok && s.DecodeTime < last {
			return errors.New("mp4: decode timeline moved backwards without discontinuity")
		}
		// Only a sample starting before the last one is a jump back. One that starts inside
		// it is a duration the muxer had to guess (a stream's last frame, or ffmpeg's
		// frag_every_frame writing a zero-duration audio frame), and plays on.
		t.lastDecode[s.TrackID] = s.DecodeTime
		seconds := s.DecodeTime / uint64(s.TimeScale)
		if seconds > uint64(math.MaxInt64/int64(time.Second))-1 {
			return errors.New("mp4: decode time out of range")
		}
		times[s.Packet] = time.Duration(seconds)*time.Second + time.Duration(s.DecodeTime%uint64(s.TimeScale))*time.Second/time.Duration(s.TimeScale)
	}
	sort.SliceStable(samples, func(i, j int) bool { return times[samples[i].Packet] < times[samples[j].Packet] })
	if t.start.IsZero() {
		t.start = time.Now()
	}
	if t.reset {
		t.epoch = times[samples[0].Packet]
		t.periodOffset = t.timelineEnd
		// Nor may it present anything before the last period finished presenting:
		// reordered frames show after their decode end.
		for _, s := range samples {
			timing, _ := core.GetSampleTiming(s.Packet)
			at := times[s.Packet] - t.epoch + clockEnd(uint64(timing.CompositionOffset), t.clocks[s.TrackID])
			t.periodOffset = max(t.periodOffset, t.presentEnd-at)
		}
		if t.Playback {
			// A recording's next period starts after any gap declared before it, and when it
			// was captured, not where the last one ended.
			if !first {
				t.periodOffset += b.GapBefore
			}
			if !t.firstProgram.IsZero() && !b.ProgramTime.IsZero() {
				t.periodOffset = max(t.periodOffset, b.ProgramTime.Sub(t.firstProgram))
			}
		}
		t.reset = false
	}
	// A track that turns up after the period started, at a time before it (a stream
	// sending each track in its own fragment), starts with the period rather than overlap
	// the last one or fail. Lags are settled first, and the batch played in the order
	// they leave.
	at := func(s Sample) time.Duration { return t.periodOffset + times[s.Packet] - t.epoch + t.lags[s.TrackID] }
	for _, s := range samples {
		if _, anchored := t.origins[s.TrackID]; !anchored && at(s) < t.periodOffset {
			t.lags[s.TrackID] += t.periodOffset - at(s)
		}
	}
	sort.SliceStable(samples, func(i, j int) bool { return at(samples[i]) < at(samples[j]) })
	for _, s := range samples {
		elapsed := at(s)
		if hole := elapsed - t.timelineEnd; t.Playback && hole > PlaybackGap {
			t.start = t.start.Add(-hole)
		}
		if elapsed < 0 {
			return errors.New("mp4: timestamp discontinuity; reconnect required")
		}
		if t.Pace {
			ahead := elapsed - time.Since(t.start)
			if ahead > time.Minute {
				return errors.New("mp4: timestamp discontinuity; reconnect required")
			}
			if err := t.Wait(ahead); err != nil {
				return err
			}
		}
		t.timelineEnd = max(t.timelineEnd, elapsed+time.Duration(s.Duration)*time.Second/time.Duration(s.TimeScale))
		// Anchor once per track, then retain integer source-clock deltas.
		timing, _ := core.GetSampleTiming(s.Packet)
		origin, ok := t.origins[s.TrackID]
		if !ok {
			clock := uint64(t.clocks[s.TrackID])
			origin = trackOrigin{timing.DecodeTime, uint64(elapsed)/uint64(time.Second)*clock + uint64(elapsed)%uint64(time.Second)*clock/uint64(time.Second)}
			t.origins[s.TrackID] = origin
		}
		timing.DecodeTime = origin.output + timing.DecodeTime - origin.input
		// The packet can last longer than its source sample (sub-tick rounding debt);
		// the next period starts after whichever ends later.
		t.timelineEnd = max(t.timelineEnd, clockEnd(timing.DecodeTime+uint64(timing.Duration), t.clocks[s.TrackID]))
		t.presentEnd = max(t.presentEnd, clockEnd(timing.DecodeTime+uint64(timing.CompositionOffset)+uint64(timing.Duration), t.clocks[s.TrackID]))
		timing.ClockID = t.clockID
		core.SetSampleTiming(s.Packet, timing)
		s.Packet.Timestamp = uint32(timing.DecodeTime) + timing.CompositionOffset
		t.Write(s.TrackID, s.Packet)
	}
	return nil
}

// clockEnd converts a time on a codec clock to a duration, rounding up.
func clockEnd(ticks uint64, clock uint32) time.Duration {
	if clock == 0 {
		return 0
	}
	c := uint64(clock)
	return time.Duration(ticks/c)*time.Second + time.Duration((ticks%c*uint64(time.Second)+c-1)/c)
}
