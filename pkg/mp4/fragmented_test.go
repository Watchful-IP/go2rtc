package mp4

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/stretchr/testify/require"
)

// fragmentedParts splits a fragmented fixture into its initialization (everything up to
// and including moov) and its moof+mdat fragments.
func fragmentedParts(t *testing.T, name string) ([]byte, [][]byte) {
	t.Helper()
	data := fixture(t, name)
	bs, err := boxes(data, 0, len(data))
	require.NoError(t, err)
	var init []byte
	var fragments [][]byte
	for i, b := range bs {
		switch b.name {
		case "moov":
			init = data[:b.end]
		case "moof":
			require.Equal(t, "mdat", bs[i+1].name)
			fragments = append(fragments, data[b.start:bs[i+1].end])
		}
	}
	require.NotEmpty(t, init)
	require.NotEmpty(t, fragments)
	return init, fragments
}

// stream serves data chunked, without a length or byte ranges, like a live or recorded
// media.mp4 from a VMS.
func stream(t *testing.T, data []byte) *http.Response {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		for len(data) > 0 {
			n := min(len(data), 4096)
			_, _ = w.Write(data[:n])
			w.(http.Flusher).Flush()
			data = data[n:]
		}
	}))
	t.Cleanup(server.Close)
	res, err := http.Get(server.URL + "/media.mp4")
	require.NoError(t, err)
	return res
}

func openStream(t *testing.T, data []byte, playback bool) *FragmentedProducer {
	t.Helper()
	p, err := OpenResponse(stream(t, data), playback)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Stop() })
	require.IsType(t, &FragmentedProducer{}, p)
	return p.(*FragmentedProducer)
}

// record takes every track and collects each one's packet timings by codec name.
func record(t *testing.T, p core.Producer) map[string][]core.SampleTiming {
	t.Helper()
	got := make(map[string][]core.SampleTiming)
	for _, media := range p.GetMedias() {
		codec := media.Codecs[0]
		r, err := p.GetTrack(media, codec)
		require.NoError(t, err)
		r.Input = func(packet *core.Packet) {
			timing, ok := core.GetSampleTiming(packet)
			require.True(t, ok)
			got[codec.Name] = append(got[codec.Name], timing)
		}
	}
	return got
}

// demuxed counts the samples of each codec in a whole fixture.
func demuxed(t *testing.T, data []byte) map[string]int {
	t.Helper()
	d := &Demuxer{}
	_, err := d.Probe(data)
	require.NoError(t, err)
	samples, err := d.Demux(data)
	require.NoError(t, err)
	counts := make(map[string]int)
	for _, s := range samples {
		counts[d.tracks[s.TrackID].codec.Name]++
	}
	return counts
}

func counts(got map[string][]core.SampleTiming) map[string]int {
	out := make(map[string]int)
	for name, timings := range got {
		out[name] = len(timings)
	}
	return out
}

func requireIncreasing(t *testing.T, got map[string][]core.SampleTiming) {
	t.Helper()
	for name, timings := range got {
		for i := 1; i < len(timings); i++ {
			require.Greater(t, timings[i].DecodeTime, timings[i-1].DecodeTime, "%s sample %d", name, i)
		}
	}
}

func TestFragmentedStreamReadsInitThenFragments(t *testing.T) {
	// piff is Smooth Streaming fMP4 (tfxd times, one track per moof, MP3 audio), which is
	// how Nx Witness serves media.mp4; h264 and h265 carry both tracks in every moof.
	for _, name := range []string{"h264", "h265", "piff"} {
		t.Run(name, func(t *testing.T) {
			data := fixture(t, name)
			p := openStream(t, data, true)
			got := record(t, p)
			require.ErrorIs(t, p.Start(), io.EOF)
			require.Equal(t, demuxed(t, data), counts(got))
			requireIncreasing(t, got)
		})
	}
}

func TestFragmentedStreamProbesMP3(t *testing.T) {
	p := openStream(t, fixture(t, "piff"), true)
	require.Len(t, p.Medias, 2)
	require.Equal(t, core.CodecH265, p.Medias[0].Codecs[0].Name)
	require.Equal(t, &core.Codec{Name: core.CodecMP3, ClockRate: 16000, Channels: 1}, p.Medias[1].Codecs[0])
}

func TestFragmentedStreamWithByteRanges(t *testing.T) {
	// A fragmented file served statically is streamed too rather than rejected.
	data := fixture(t, "h264")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "h264.mp4", time.Time{}, bytes.NewReader(data))
	}))
	defer server.Close()
	res, err := http.Get(server.URL)
	require.NoError(t, err)
	require.Equal(t, "bytes", res.Header.Get("Accept-Ranges"))
	p, err := OpenResponse(res, true)
	require.NoError(t, err)
	defer p.Stop()
	got := record(t, p)
	require.ErrorIs(t, p.Start(), io.EOF)
	require.Equal(t, demuxed(t, data), counts(got))
}

func TestProgressiveMP4OpensAsAFile(t *testing.T) {
	for _, name := range []string{"progressive", "progressive-fast"} {
		p, err := OpenResponse(stream(t, fixture(t, name)), false)
		require.NoError(t, err, name)
		require.IsType(t, &FileProducer{}, p, name)
		_ = p.Stop()
	}
}

func TestFragmentedStreamSkipsBoxesItDoesNotNeed(t *testing.T) {
	init, fragments := fragmentedParts(t, "piff")
	data := append(atom("styp", []byte("msdh")), init...)
	data = append(data, atom("free")...)
	data = append(data, atom("uuid", make([]byte, 20))...)
	for _, fragment := range fragments {
		data = append(data, atom("sidx", make([]byte, 24))...)
		data = append(data, atom("emsg", make([]byte, 16))...)
		data = append(data, atom("prft", make([]byte, 16))...)
		data = append(data, fragment...)
	}
	data = append(data, atom("mfra", make([]byte, 8))...)
	p := openStream(t, data, true)
	got := record(t, p)
	require.ErrorIs(t, p.Start(), io.EOF)
	require.Equal(t, demuxed(t, fixture(t, "piff")), counts(got))
}

func TestFragmentedStreamSkipsTracksItCannotPlay(t *testing.T) {
	// An audio codec it does not support drops that track, not the stream.
	init, fragments := fragmentedParts(t, "piff")
	init = bytes.Replace(init, []byte("mp4a"), []byte("fLaC"), 1)
	p := openStream(t, append(init, bytes.Join(fragments, nil)...), true)
	require.Len(t, p.Medias, 1)
	got := record(t, p)
	require.ErrorIs(t, p.Start(), io.EOF)
	require.Equal(t, map[string]int{core.CodecH265: demuxed(t, fixture(t, "piff"))[core.CodecH265]}, counts(got))
}

func TestFragmentedStreamMoovMidStream(t *testing.T) {
	t.Run("compatible", func(t *testing.T) {
		// The same tracks again with their decode times restarting: a new period.
		init, fragments := fragmentedParts(t, "h264")
		body := bytes.Join(fragments, nil)
		p := openStream(t, bytes.Join([][]byte{init, body, init, body}, nil), true)
		got := record(t, p)
		require.ErrorIs(t, p.Start(), io.EOF)
		once := demuxed(t, fixture(t, "h264"))
		require.Equal(t, map[string]int{core.CodecH264: 2 * once[core.CodecH264], core.CodecAAC: 2 * once[core.CodecAAC]}, counts(got))
		requireIncreasing(t, got)
	})
	t.Run("incompatible", func(t *testing.T) {
		init, fragments := fragmentedParts(t, "h264")
		other, otherFragments := fragmentedParts(t, "h265")
		p := openStream(t, bytes.Join([][]byte{init, bytes.Join(fragments, nil), other, otherFragments[0]}, nil), true)
		got := record(t, p)
		require.ErrorContains(t, p.Start(), "track configuration changed")
		require.Equal(t, demuxed(t, fixture(t, "h264")), counts(got), "everything before the change is kept")
	})
}

func TestFragmentedStreamTruncatedFragment(t *testing.T) {
	init, fragments := fragmentedParts(t, "piff")
	t.Run("mid-stream", func(t *testing.T) {
		cut := fragments[1][:len(fragments[1])/2]
		p := openStream(t, bytes.Join([][]byte{init, fragments[0], cut}, nil), true)
		got := record(t, p)
		require.ErrorContains(t, p.Start(), "truncated fragment")
		require.Equal(t, map[string]int{core.CodecH265: 10}, counts(got), "the complete fragment before it is kept")
	})
	t.Run("before the first fragment", func(t *testing.T) {
		_, err := OpenResponse(stream(t, append(init, fragments[0][:100]...)), true)
		require.ErrorContains(t, err, "truncated fragment")
		_, err = OpenResponse(stream(t, init), true)
		require.ErrorContains(t, err, "before its first fragment")
	})
	t.Run("fragment before initialization", func(t *testing.T) {
		_, err := OpenResponse(stream(t, bytes.Join(fragments, nil)), true)
		require.ErrorContains(t, err, "before initialization")
	})
}

func TestFragmentedLiveIsPacedAndPlaybackIsNot(t *testing.T) {
	data := fixture(t, "h264") // 1.1 s
	t.Run("live", func(t *testing.T) {
		p := openStream(t, data, false)
		require.False(t, p.IsFinite(), "a live stream that ends is reconnected")
		media := p.Medias[0]
		r, err := p.GetTrack(media, media.Codecs[0])
		require.NoError(t, err)
		require.False(t, r.Lossless)
		started := time.Now()
		require.ErrorIs(t, p.Start(), io.EOF)
		require.Greater(t, time.Since(started), 900*time.Millisecond, "paced to real time")
	})
	t.Run("playback", func(t *testing.T) {
		p := openStream(t, data, true)
		require.True(t, p.IsFinite(), "a recording is read once")
		media := p.Medias[0]
		r, err := p.GetTrack(media, media.Codecs[0])
		require.NoError(t, err)
		require.True(t, r.Lossless)
		started := time.Now()
		require.ErrorIs(t, p.Start(), io.EOF)
		require.Less(t, time.Since(started), 500*time.Millisecond, "read as fast as it is taken")
	})
}

func TestFragmentedStopInterruptsALiveStream(t *testing.T) {
	init, fragments := fragmentedParts(t, "h264")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Join([][]byte{init, fragments[0], fragments[1]}, nil))
		w.(http.Flusher).Flush()
		<-r.Context().Done() // a live stream that never sends its next fragment
	}))
	defer server.Close()
	res, err := http.Get(server.URL)
	require.NoError(t, err)
	p, err := OpenResponse(res, false)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- p.Start() }()
	time.Sleep(50 * time.Millisecond)
	require.NoError(t, p.Stop())
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not interrupt a stream waiting for data")
	}
}

func TestFragmentedStreamStalls(t *testing.T) {
	init, fragments := fragmentedParts(t, "h264")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(append(init, fragments[0]...))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	res, err := http.Get(server.URL)
	require.NoError(t, err)
	body := newIdleReader(res.Body, 100*time.Millisecond)
	_, err = io.ReadAll(body)
	require.ErrorContains(t, err, "stalled")
}

func TestPIFFFragmentTimes(t *testing.T) {
	d := testDemuxer()
	d.tracks[1].duration = 0
	tfxd := func(at uint64) []byte {
		b := append([]byte{}, piffTfxd...)
		b = append(b, 1, 0, 0, 0)
		b = binary.BigEndian.AppendUint64(b, at)
		return binary.BigEndian.AppendUint64(b, 0)
	}
	fragment := func(trun []byte, extra ...[]byte) []byte {
		traf := atom("traf", append([][]byte{atom("tfhd", words(0, 1)), trun}, extra...)...)
		moof := atom("moof", traf)
		// The trun data offset is its first field after the sample count.
		at := bytes.Index(moof, []byte("trun")) + 12
		binary.BigEndian.PutUint32(moof[at:], uint32(len(moof)+8))
		return append(moof, atom("mdat", []byte{1, 2, 3, 4})...)
	}
	// Two samples with durations, their time from tfxd.
	samples, err := d.Demux(fragment(atom("trun", words(0x301, 2, 0, 100, 2, 200, 2)), atom("uuid", tfxd(5000))))
	require.NoError(t, err)
	require.Len(t, samples, 2)
	require.Equal(t, uint64(5000), samples[0].DecodeTime)
	require.Equal(t, uint64(5100), samples[1].DecodeTime)
	// A stream's final frame, which ffmpeg's ismv muxer leaves without a duration, lasts
	// as long as the frame before it.
	samples, err = d.Demux(fragment(atom("trun", words(0x201, 1, 0, 2)), atom("uuid", tfxd(5300))))
	require.NoError(t, err)
	require.Len(t, samples, 1)
	require.Equal(t, uint64(5300), samples[0].DecodeTime)
	require.Equal(t, uint32(200), samples[0].Duration)
	// tfdt wins when both are present.
	samples, err = d.Demux(fragment(atom("trun", words(0x301, 1, 0, 100, 2)), atom("uuid", tfxd(1)), atom("tfdt", words(0, 7000))))
	require.NoError(t, err)
	require.Equal(t, uint64(7000), samples[0].DecodeTime)
	// Another uuid box is not a time.
	_, err = d.Demux(fragment(atom("trun", words(0x301, 1, 0, 100, 2)), atom("uuid", make([]byte, 32))))
	require.ErrorContains(t, err, "missing tfhd or tfdt")
}

func FuzzFragmentedStream(f *testing.F) {
	f.Add(fixture(f, "piff"))
	f.Add(fixture(f, "h264"))
	f.Fuzz(func(t *testing.T, data []byte) {
		r := bufio.NewReader(bytes.NewReader(data))
		p, err := OpenFragmented(r, io.NopCloser(nil), true)
		if err != nil {
			return
		}
		for _, media := range p.Medias {
			_, _ = p.GetTrack(media, media.Codecs[0])
		}
		_ = p.Start()
	})
}

func TestSampleShorterThanAClockTick(t *testing.T) {
	// Nx Witness live: an MP3 frame lasting 100 ns on a 16 kHz track.
	d := &Demuxer{tracks: map[uint32]*track{1: {codec: &core.Codec{Name: core.CodecMP3, ClockRate: 16000, Channels: 1}, scale: 10_000_000, description: 1}}}
	trun := atom("trun", words(0x301, 3, 0, 360000, 1, 1, 1, 360000, 1))
	moof := atom("moof", atom("traf", atom("tfhd", words(0, 1)), atom("tfdt", words(0, 49249390)), trun))
	at := bytes.Index(moof, []byte("trun")) + 12
	binary.BigEndian.PutUint32(moof[at:], uint32(len(moof)+8))
	samples, err := d.Demux(append(moof, atom("mdat", []byte{1, 2, 3})...))
	require.NoError(t, err)
	require.Len(t, samples, 3)
	var end uint64
	for i, s := range samples {
		timing, _ := core.GetSampleTiming(s.Packet)
		require.GreaterOrEqual(t, timing.DecodeTime, end, "sample %d overlaps the one before", i)
		require.NotZero(t, timing.Duration, "sample %d", i)
		end = timing.DecodeTime + uint64(timing.Duration)
	}
}

func TestAbsoluteBaseDataOffset(t *testing.T) {
	// ffmpeg without default_base_moof: the tfhd base is the moof's offset in the stream.
	tfhd := atom("tfhd", words(1, 1, 0, 0))
	moof := atom("moof", atom("traf", tfhd, atom("tfdt", words(0, 0)), atom("trun", words(1, 1, 0))))
	binary.BigEndian.PutUint64(moof[32:], 5000)
	binary.BigEndian.PutUint32(moof[len(moof)-4:], uint32(len(moof)+8))
	data := append(moof, atom("mdat", []byte{7, 8})...)
	samples, err := testDemuxer().DemuxAt(data, 5000)
	require.NoError(t, err)
	require.Equal(t, []byte{7, 8}, samples[0].Packet.Payload)
	_, err = testDemuxer().Demux(data)
	require.ErrorContains(t, err, "base offset outside segment")
}

func TestNegativeFragmentTimeStartsAtZero(t *testing.T) {
	// ffmpeg's ismv muxer writes AAC priming as a negative tfxd time.
	d := testDemuxer()
	fragment := func(at uint64) []byte {
		tfxd := append(append([]byte{}, piffTfxd...), 1, 0, 0, 0)
		tfxd = binary.BigEndian.AppendUint64(tfxd, at)
		tfxd = binary.BigEndian.AppendUint64(tfxd, 0)
		moof := atom("moof", atom("traf", atom("tfhd", words(0, 1)), atom("trun", words(0x301, 1, 0, 1024, 2)), atom("uuid", tfxd)))
		at2 := bytes.Index(moof, []byte("trun")) + 12
		binary.BigEndian.PutUint32(moof[at2:], uint32(len(moof)+8))
		return append(moof, atom("mdat", []byte{1, 2})...)
	}
	priming := uint64(1024)
	samples, err := d.Demux(fragment(-priming))
	require.NoError(t, err)
	require.Zero(t, samples[0].DecodeTime)
	samples, err = d.Demux(fragment(0))
	require.NoError(t, err)
	require.Equal(t, uint64(1024), samples[0].DecodeTime, "the track keeps its shift")
}

func TestProbeRefusesUnsupportedVideoAndReadsG711AndOpus(t *testing.T) {
	init, _ := fragmentedParts(t, "piff")
	_, err := (&Demuxer{}).Probe(bytes.Replace(init, []byte("hev1"), []byte("mp4v"), 1))
	require.ErrorContains(t, err, `unsupported video codec "mp4v" requires ffmpeg`, "audio only would hide that the video needs ffmpeg")
	for entry, want := range map[string]*core.Codec{
		"alaw": {Name: core.CodecPCMA, ClockRate: 16000, Channels: 1},
		"ulaw": {Name: core.CodecPCMU, ClockRate: 16000, Channels: 1},
		"Opus": {Name: core.CodecOpus, ClockRate: 48000, Channels: 2},
	} {
		medias, err := (&Demuxer{}).Probe(bytes.Replace(init, []byte("mp4a"), []byte(entry), 1))
		require.NoError(t, err, entry)
		require.Equal(t, want, medias[1].Codecs[0], entry)
	}
}

func TestOneTrackPerFragmentStartsAtTheEarliestTrack(t *testing.T) {
	// Smooth Streaming puts each track in its own moof; video held back for B-frames starts
	// after the audio that follows it in the stream.
	init, fragments := fragmentedParts(t, "piff")
	video := append([]byte{}, fragments[0]...)
	at := bytes.Index(video, piffTfxd) + len(piffTfxd) + 4
	binary.BigEndian.PutUint64(video[at:], binary.BigEndian.Uint64(video[at:])+2_000_000)
	p := openStream(t, bytes.Join([][]byte{init, video, fragments[1]}, nil), true)
	got := record(t, p)
	require.ErrorIs(t, p.Start(), io.EOF)
	require.Equal(t, uint64(0), got[core.CodecMP3][0].DecodeTime)
	require.Equal(t, uint64(90000/5), got[core.CodecH265][0].DecodeTime, "video starts 0.2 s after audio")
}

func TestFragmentedStreamArrivingAByteAtATime(t *testing.T) {
	data := fixture(t, "piff")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		for i := range data {
			_, _ = w.Write(data[i : i+1])
			w.(http.Flusher).Flush()
		}
	}))
	defer server.Close()
	res, err := http.Get(server.URL)
	require.NoError(t, err)
	p, err := OpenResponse(res, true)
	require.NoError(t, err)
	defer p.Stop()
	got := record(t, p)
	require.ErrorIs(t, p.Start(), io.EOF)
	require.Equal(t, demuxed(t, data), counts(got))
}
