package mp4

import (
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/stretchr/testify/require"
)

func TestTimelineKeepsADeclaredGapBetweenPlaybackPeriods(t *testing.T) {
	// Two one-second periods of a 48 kHz track whose decode times restart, with a declared
	// five-second gap between them (and one before the first, which is not kept).
	period := func(discontinuity bool, gap time.Duration) Batch {
		b := Batch{Discontinuity: discontinuity, GapBefore: gap}
		for i := uint64(0); i < 48; i++ {
			packet := &core.Packet{}
			core.SetSampleTiming(packet, core.SampleTiming{DecodeTime: i * 1000, Duration: 1000})
			b.Samples = append(b.Samples, Sample{TrackID: 1, Packet: packet, DecodeTime: i * 1000, Duration: 1000, TimeScale: 48000})
		}
		return b
	}
	for _, tc := range []struct {
		playback bool
		second   uint64
	}{{true, 6 * 48000}, {false, 48000}} {
		timeline := NewTimeline(testDemuxer(), core.NewID())
		timeline.Playback = tc.playback
		var decodes []uint64
		timeline.Write = func(_ uint32, packet *core.Packet) {
			timing, _ := core.GetSampleTiming(packet)
			decodes = append(decodes, timing.DecodeTime)
		}
		require.NoError(t, timeline.Push(period(false, 3*time.Second)))
		require.NoError(t, timeline.Push(period(true, 5*time.Second)))
		require.Len(t, decodes, 96)
		require.Zero(t, decodes[0], "a gap before the recording is not kept")
		// Within a tick: the period offset is carried in nanoseconds.
		require.InDelta(t, tc.second, decodes[48], 1, "playback=%v", tc.playback)
	}
}

func TestTimelineTakesAnOverlapButNotAJumpBack(t *testing.T) {
	sample := func(at uint64) Sample {
		packet := &core.Packet{}
		core.SetSampleTiming(packet, core.SampleTiming{DecodeTime: at, Duration: 1024})
		return Sample{TrackID: 1, Packet: packet, DecodeTime: at, Duration: 1024, TimeScale: 48000}
	}
	timeline := NewTimeline(testDemuxer(), core.NewID())
	timeline.Write = func(uint32, *core.Packet) {}
	require.NoError(t, timeline.Push(Batch{Samples: []Sample{sample(2048)}}))
	// A sample whose guessed duration was too long (ffmpeg's frag_every_frame).
	require.NoError(t, timeline.Push(Batch{Samples: []Sample{sample(2048)}}))
	require.NoError(t, timeline.Push(Batch{Samples: []Sample{sample(3000)}}))
	require.ErrorContains(t, timeline.Push(Batch{Samples: []Sample{sample(1000)}}), "moved backwards")
}

func TestTimelineStartsALateTrackWithItsPeriod(t *testing.T) {
	// Video at 0.5 s arrives first; audio of the same period, at 0 s, only after it.
	sample := func(track uint32, at, scale uint64) Sample {
		packet := &core.Packet{}
		core.SetSampleTiming(packet, core.SampleTiming{DecodeTime: at * 48000 / scale, Duration: 1024})
		return Sample{TrackID: track, Packet: packet, DecodeTime: at, Duration: 1024, TimeScale: uint32(scale)}
	}
	timeline := NewTimeline(testDemuxer(), core.NewID())
	timeline.Playback = true
	got := map[uint32]uint64{}
	timeline.Write = func(track uint32, packet *core.Packet) {
		if _, ok := got[track]; !ok {
			timing, _ := core.GetSampleTiming(packet)
			got[track] = timing.DecodeTime
		}
	}
	require.NoError(t, timeline.Push(Batch{Samples: []Sample{sample(1, 24000, 48000)}}))
	require.NoError(t, timeline.Push(Batch{Samples: []Sample{sample(2, 0, 48000)}}), "an early track is held back, not a failure")
	require.Equal(t, got[1], got[2], "it starts with the period")
}

func TestTimelineNextPeriodStartsAfterWhatWasPlayed(t *testing.T) {
	// 170 samples of 100 ns, each played for one tick of a 48 kHz clock.
	timeline := NewTimeline(testDemuxer(), core.NewID())
	timeline.Playback = true
	var decodes []uint64
	timeline.Write = func(_ uint32, packet *core.Packet) {
		timing, _ := core.GetSampleTiming(packet)
		decodes = append(decodes, timing.DecodeTime)
	}
	var first []Sample
	for i := uint64(0); i < 170; i++ {
		packet := &core.Packet{}
		core.SetSampleTiming(packet, core.SampleTiming{DecodeTime: i, Duration: 1})
		first = append(first, Sample{TrackID: 1, Packet: packet, DecodeTime: i, Duration: 1, TimeScale: 10_000_000})
	}
	require.NoError(t, timeline.Push(Batch{Samples: first}))
	packet := &core.Packet{}
	core.SetSampleTiming(packet, core.SampleTiming{DecodeTime: 0, Duration: 1024})
	require.NoError(t, timeline.Push(Batch{Discontinuity: true, Samples: []Sample{{TrackID: 1, Packet: packet, DecodeTime: 0, Duration: 1024, TimeScale: 48000}}}))
	require.GreaterOrEqual(t, decodes[170], decodes[169]+1, "the next period starts after the last packet played")
}

func TestTimelineLagKeepsPresentationOrder(t *testing.T) {
	sample := func(track uint32, ms uint64) Sample {
		packet := &core.Packet{}
		core.SetSampleTiming(packet, core.SampleTiming{DecodeTime: ms * 48, Duration: 48})
		return Sample{TrackID: track, Packet: packet, DecodeTime: ms * 48, Duration: 48, TimeScale: 48000}
	}
	timeline := NewTimeline(testDemuxer(), core.NewID())
	var order []uint32
	timeline.Write = func(track uint32, _ *core.Packet) { order = append(order, track) }
	require.NoError(t, timeline.Push(Batch{Samples: []Sample{sample(1, 500)}}))
	require.NoError(t, timeline.Push(Batch{Samples: []Sample{sample(2, 0)}})) // held back 500 ms
	order = nil
	// Track 2 at 600 ms plays at 600 ms; track 1 at 700 ms plays at 200 ms, first.
	require.NoError(t, timeline.Push(Batch{Samples: []Sample{sample(2, 600), sample(1, 700)}}))
	require.Equal(t, []uint32{1, 2}, order)
}

func TestTimelinePeriodsDoNotOverlapInPresentation(t *testing.T) {
	// The first period's frame decodes in its first 0.1 s but presents until 0.3 s; the next
	// period's first frame presents as it decodes.
	frame := func(offset uint32) Sample {
		packet := &core.Packet{}
		core.SetSampleTiming(packet, core.SampleTiming{DecodeTime: 0, Duration: 4800, CompositionOffset: offset})
		return Sample{TrackID: 1, Packet: packet, DecodeTime: 0, Duration: 4800, TimeScale: 48000}
	}
	timeline := NewTimeline(testDemuxer(), core.NewID())
	var presented []uint64
	timeline.Write = func(_ uint32, packet *core.Packet) {
		timing, _ := core.GetSampleTiming(packet)
		presented = append(presented, timing.DecodeTime+uint64(timing.CompositionOffset))
	}
	require.NoError(t, timeline.Push(Batch{Samples: []Sample{frame(9600)}}))
	require.NoError(t, timeline.Push(Batch{Discontinuity: true, Samples: []Sample{frame(0)}}))
	require.GreaterOrEqual(t, presented[1], presented[0]+4800, "the next period presents after the last frame has finished")
}

func TestTimelineLaterFramesOfAPeriodDoNotPresentInTheLast(t *testing.T) {
	frame := func(decode uint64, offset uint32) Sample {
		packet := &core.Packet{}
		core.SetSampleTiming(packet, core.SampleTiming{DecodeTime: decode, Duration: 4800, CompositionOffset: offset})
		return Sample{TrackID: 1, Packet: packet, DecodeTime: decode, Duration: 4800, TimeScale: 48000}
	}
	timeline := NewTimeline(testDemuxer(), core.NewID())
	var presented []uint64
	timeline.Write = func(_ uint32, packet *core.Packet) {
		timing, _ := core.GetSampleTiming(packet)
		presented = append(presented, timing.DecodeTime+uint64(timing.CompositionOffset))
	}
	require.NoError(t, timeline.Push(Batch{Samples: []Sample{frame(0, 9600)}})) // presents 0.2 to 0.3 s
	// The next period, a frame per fragment: its second frame presents before its first.
	require.NoError(t, timeline.Push(Batch{Discontinuity: true, Samples: []Sample{frame(0, 9600)}}))
	require.NoError(t, timeline.Push(Batch{Samples: []Sample{frame(4800, 0)}}))
	require.GreaterOrEqual(t, presented[2], presented[0]+4800)
}

func TestTimelineWaitsOutAShortGapAfterAPresentationTail(t *testing.T) {
	// A frame presenting 0.4 s past its decode end, then a declared 0.8 s gap: under a
	// second, so playback waits it out.
	frame := func(offset uint32) Sample {
		packet := &core.Packet{}
		core.SetSampleTiming(packet, core.SampleTiming{DecodeTime: 0, Duration: 4800, CompositionOffset: offset})
		return Sample{TrackID: 1, Packet: packet, DecodeTime: 0, Duration: 4800, TimeScale: 48000}
	}
	timeline := NewTimeline(testDemuxer(), core.NewID())
	timeline.Pace, timeline.Playback = true, true
	var longest time.Duration
	timeline.Wait = func(d time.Duration) error { longest = max(longest, d); return nil }
	timeline.Write = func(uint32, *core.Packet) {}
	require.NoError(t, timeline.Push(Batch{Samples: []Sample{frame(19200)}}))
	require.NoError(t, timeline.Push(Batch{Discontinuity: true, GapBefore: 800 * time.Millisecond, Samples: []Sample{frame(0)}}))
	require.Greater(t, longest, 700*time.Millisecond, "the gap was waited out, not skipped")
}
