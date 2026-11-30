package mp4

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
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
	// one tick.
	samples, err = d.Demux(fragment(atom("trun", words(0x201, 1, 0, 2)), atom("uuid", tfxd(5300))))
	require.NoError(t, err)
	require.Len(t, samples, 1)
	require.Equal(t, uint64(5300), samples[0].DecodeTime)
	require.Equal(t, uint32(1), samples[0].Duration)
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
	// 170 consecutive 100 ns frames carry their rounding debt rather than step back.
	entries := []uint32{0x301, 172, 0, 360000, 1}
	for i := 0; i < 170; i++ {
		entries = append(entries, 1, 1)
	}
	entries = append(entries, 360000, 1)
	trun := atom("trun", words(entries...))
	moof := atom("moof", atom("traf", atom("tfhd", words(0, 1)), atom("tfdt", words(0, 49249390)), trun))
	at := bytes.Index(moof, []byte("trun")) + 12
	binary.BigEndian.PutUint32(moof[at:], uint32(len(moof)+8))
	samples, err := d.Demux(append(moof, atom("mdat", make([]byte, 172))...))
	require.NoError(t, err)
	require.Len(t, samples, 172)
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
	require.ErrorContains(t, err, "sample outside mdat", "read as an offset into this segment alone")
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
	init, fragments := fragmentedParts(t, "piff")
	mp4v := bytes.Replace(init, []byte("hev1"), []byte("mp4v"), 1)
	// The stream reader refuses it: audio only would hide that the video needs ffmpeg.
	_, err := OpenResponse(stream(t, append(mp4v, bytes.Join(fragments, nil)...)), true)
	require.ErrorContains(t, err, `unsupported video codec "mp4v" requires ffmpeg`)
	// Probe itself still offers the audio, as HLS and progressive files always had it.
	medias, err := (&Demuxer{}).Probe(mp4v)
	require.NoError(t, err)
	require.Len(t, medias, 1)
	// With no other track there is nothing to offer, and the error says why.
	_, err = (&Demuxer{}).Probe(bytes.Replace(mp4v, []byte("mp4a"), []byte("fLaC"), 1))
	require.ErrorContains(t, err, "requires ffmpeg")
	for entry, want := range map[string]*core.Codec{
		"alaw": {Name: core.CodecPCMA, ClockRate: 16000, Channels: 1},
		"ulaw": {Name: core.CodecPCMU, ClockRate: 16000, Channels: 1},
	} {
		medias, err := (&Demuxer{}).Probe(bytes.Replace(init, []byte("mp4a"), []byte(entry), 1))
		require.NoError(t, err, entry)
		require.Equal(t, want, medias[1].Codecs[0], entry)
	}
	// Opus: the esds becomes a dOps (version, channels, pre-skip, rate, gain, mapping family).
	opus := func(channels, family byte) []byte {
		b := bytes.Replace(init, []byte("mp4a"), []byte("Opus"), 1)
		at := bytes.Index(b, []byte("esds"))
		copy(b[at:], "dOps")
		copy(b[at+4:], []byte{0, channels, 0x01, 0x38, 0, 0, 0xbb, 0x80, 0, 0, family})
		return b
	}
	medias, err = (&Demuxer{}).Probe(opus(2, 0))
	require.NoError(t, err)
	require.Equal(t, &core.Codec{Name: core.CodecOpus, ClockRate: 48000, Channels: 2}, medias[1].Codecs[0])
	// 16 channels (ambisonics) in the sample entry itself.
	ambisonic := opus(2, 0)
	at := bytes.Index(ambisonic, []byte("Opus")) + 4 + 16
	binary.BigEndian.PutUint16(ambisonic[at:], 16)
	// Output gain the muxer cannot carry (-6 dB).
	gain := opus(2, 0)
	at = bytes.Index(gain, []byte("dOps")) + 4 + 8
	binary.BigEndian.PutUint16(gain[at:], uint16(0xfa00))
	for _, b := range [][]byte{opus(6, 1), ambisonic, gain, bytes.Replace(init, []byte("mp4a"), []byte("Opus"), 1)} {
		medias, err = (&Demuxer{}).Probe(b)
		require.NoError(t, err)
		require.Len(t, medias, 1, "surround Opus, or Opus without dOps, drops the track rather than pass as stereo")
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

// withAudioLeadIn gives the h264 fixture's audio track an edit list that holds it back.
func withAudioLeadIn(t *testing.T, init []byte, seconds uint32) []byte {
	t.Helper()
	bs, err := boxes(init, 0, len(init))
	require.NoError(t, err)
	var out []byte
	for _, b := range bs {
		if b.name != "moov" {
			out = append(out, init[b.start:b.end]...)
			continue
		}
		cs, err := children(init, b)
		require.NoError(t, err)
		var scale uint32
		var parts [][]byte
		for _, c := range cs {
			if c.name == "mvhd" {
				scale, err = timedField(c.data)
				require.NoError(t, err)
			}
		}
		for _, c := range cs {
			box := init[c.start:c.end]
			if c.name == "trak" && bytes.Contains(box, []byte("soun")) {
				tc, err := children(init, c)
				require.NoError(t, err)
				var kids [][]byte
				for _, k := range tc {
					kids = append(kids, init[k.start:k.end])
				}
				// One empty edit, then the media from its start.
				elst := atom("elst", words(0, 2, seconds*scale, 0xffffffff, 1<<16, 0, 0, 1<<16))
				box = atom("trak", append(kids, atom("edts", elst))...)
			}
			parts = append(parts, box)
		}
		out = append(out, atom("moov", parts...)...)
	}
	return out
}

func TestEditListLeadInHoldsATrackBack(t *testing.T) {
	init, fragments := fragmentedParts(t, "h264")
	p := openStream(t, append(withAudioLeadIn(t, init, 1), bytes.Join(fragments, nil)...), true)
	got := record(t, p)
	require.ErrorIs(t, p.Start(), io.EOF)
	video := float64(got[core.CodecH264][0].DecodeTime) / 90000
	audio := float64(got[core.CodecAAC][0].DecodeTime) / 48000
	require.InDelta(t, 1.0, audio-video, 0.001, "audio starts a second after video, as its edit list says")
}

func TestOpeningFragmentsAreBounded(t *testing.T) {
	// Audio declared but never sent, and video whose times don't advance: opening still
	// stops after a few fragments instead of holding the whole stream.
	init, fragments := fragmentedParts(t, "piff")
	var data [][]byte
	data = append(data, init)
	for i := 0; i < 40; i++ {
		data = append(data, fragments[0])
	}
	p := openStream(t, bytes.Join(data, nil), true)
	require.LessOrEqual(t, len(p.first.Samples), 9*10)
}

func TestANewMoovWhileOpeningKeepsTheTracks(t *testing.T) {
	init, fragments := fragmentedParts(t, "piff")
	p := openStream(t, bytes.Join([][]byte{init, fragments[0], init, fragments[1], fragments[2], fragments[3]}, nil), true)
	got := record(t, p)
	require.ErrorIs(t, p.Start(), io.EOF)
	require.NotEmpty(t, got[core.CodecH265])
	require.NotEmpty(t, got[core.CodecMP3], "a compatible moov must not leave the receivers on the old demuxer's codecs")
}

func TestATruncatedLargeBoxHeaderDecidesNothing(t *testing.T) {
	ftyp := atom("ftyp", []byte("isom"))
	large := []byte{0, 0, 0, 1, 'm', 'o', 'o', 'v'} // its 64-bit size cut off
	_, decided := sniffBoxes(bufio.NewReader(bytes.NewReader(append(ftyp, large...))))
	require.False(t, decided)
}

func TestALeadingSidxDecidesNothing(t *testing.T) {
	sniff := func(data []byte) bool { return sniffFragmented(bufio.NewReaderSize(bytes.NewReader(data), 1<<20)) }
	sidx := atom("sidx", make([]byte, 24))
	require.False(t, sniff(append(sidx, fixture(t, "progressive")...)), "a progressive file may carry a sidx")
	require.True(t, sniff(append(sidx, fixture(t, "h264")...)))
	_, fragments := fragmentedParts(t, "h264")
	require.True(t, sniff(append(append(atom("styp", []byte("msdh")), sidx...), fragments[0]...)), "a DASH media segment")
}

func TestNegativeCompositionOffsetsAcrossRuns(t *testing.T) {
	traf := func(tfdt uint32, runs ...[]byte) []byte {
		parts := [][]byte{atom("tfhd", words(0x020000, 1)), atom("tfdt", words(0, tfdt))}
		parts = append(parts, runs...)
		moof := atom("moof", atom("traf", parts...))
		return append(moof, atom("mdat", make([]byte, 8))...)
	}
	// Data offsets point into the mdat after the moof; samples are 2 bytes (trex default).
	fix := func(b []byte) []byte {
		moofSize := binary.BigEndian.Uint32(b)
		offset := moofSize + 8
		for at := 0; ; {
			i := bytes.Index(b[at:], []byte("trun"))
			if i < 0 || at+i > int(moofSize) {
				return b
			}
			at += i
			count := binary.BigEndian.Uint32(b[at+8:])
			binary.BigEndian.PutUint32(b[at+12:], offset)
			offset += 2 * count
			at += 4
		}
	}
	timing := func(s Sample) core.SampleTiming { v, _ := core.GetSampleTiming(s.Packet); return v }
	// A first DTS of 20 under a lift of 100 starts at zero; a run with no offsets is lifted
	// too; and the most negative offset may sit in the second run.
	d := testDemuxer()
	samples, err := d.Demux(fix(traf(20, atom("trun", words(1<<24|0x001, 1, 0)), atom("trun", words(1<<24|0x801, 1, 0, uint32(0xffffff9c)))))) // -100
	require.NoError(t, err)
	require.Len(t, samples, 2)
	require.Zero(t, timing(samples[0]).DecodeTime, "clamped to zero, not to the lift")
	require.Equal(t, uint32(100), timing(samples[0]).CompositionOffset, "a run without offsets is lifted too")
	require.Zero(t, timing(samples[1]).CompositionOffset)
}

func TestAbsoluteBaseBeforeTheRange(t *testing.T) {
	// A byte-range segment 5000 bytes into its file whose tfhd base is the file's start and
	// whose trun displacement reaches the samples.
	tfhd := atom("tfhd", words(1, 1, 0, 0))
	moof := atom("moof", atom("traf", tfhd, atom("tfdt", words(0, 0)), atom("trun", words(1, 1, 0))))
	binary.BigEndian.PutUint32(moof[len(moof)-4:], uint32(5000+len(moof)+8))
	samples, err := testDemuxer().DemuxAt(append(moof, atom("mdat", []byte{7, 8})...), 5000)
	require.NoError(t, err)
	require.Equal(t, []byte{7, 8}, samples[0].Packet.Payload)
}

func TestOpeningWaitsBoundedTimeForAMissingTrack(t *testing.T) {
	// Audio declared, one video fragment sent, then nothing for a while.
	init, fragments := fragmentedParts(t, "piff")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(append(init, fragments[0]...))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	res, err := http.Get(server.URL)
	require.NoError(t, err)
	started := time.Now()
	p, err := OpenResponse(res, false)
	require.NoError(t, err)
	defer p.Stop()
	require.Less(t, time.Since(started), 5*time.Second)
}

func TestRangeFileIsNotHeldBackByItsFullGET(t *testing.T) {
	data := fixture(t, "progressive")
	defer func(wait time.Duration) { sniffWait = wait }(sniffWait)
	sniffWait = 200 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "" {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			select { // a full GET that stalls
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		http.ServeContent(w, r, "clip.mp4", time.Time{}, bytes.NewReader(data))
	}))
	defer server.Close()
	res, err := http.Get(server.URL)
	require.NoError(t, err)
	started := time.Now()
	p, err := OpenResponse(res, false)
	require.NoError(t, err)
	defer p.Stop()
	require.IsType(t, &FileProducer{}, p)
	require.Less(t, time.Since(started), 3*time.Second)
}

func TestSlowFullGETOfAFragmentedRangeFileStillStreams(t *testing.T) {
	data := fixture(t, "h264")
	defer func(wait time.Duration) { sniffWait = wait }(sniffWait)
	sniffWait = 100 * time.Millisecond
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "" {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			time.Sleep(500 * time.Millisecond) // the full GET is slow to start
			_, _ = w.Write(data)
			return
		}
		http.ServeContent(w, r, "clip.mp4", time.Time{}, bytes.NewReader(data))
	}))
	defer server.Close()
	res, err := http.Get(server.URL)
	require.NoError(t, err)
	p, err := OpenResponse(res, true)
	require.NoError(t, err)
	defer p.Stop()
	require.IsType(t, &FragmentedProducer{}, p)
	got := record(t, p)
	require.ErrorIs(t, p.Start(), io.EOF)
	require.Equal(t, demuxed(t, data), counts(got))
}

func TestOneFragmentPeriodsBackToBack(t *testing.T) {
	// Each period one fragment, so the reader meets the next moov while Start begins
	// (run with -race).
	init, fragments := fragmentedParts(t, "h265")
	var data [][]byte
	for i := 0; i < 4; i++ {
		data = append(data, init, fragments[0])
	}
	p := openStream(t, bytes.Join(data, nil), true)
	got := record(t, p)
	require.ErrorIs(t, p.Start(), io.EOF)
	requireIncreasing(t, got)
}

func TestFailedRangeProbeWaitsForTheFullGET(t *testing.T) {
	data := fixture(t, "h264")
	defer func(wait time.Duration) { sniffWait = wait }(sniffWait)
	sniffWait = 100 * time.Millisecond
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(400 * time.Millisecond)
		_, _ = w.Write(data)
	}))
	defer server.Close()
	res, err := http.Get(server.URL)
	require.NoError(t, err)
	p, err := OpenResponse(res, true)
	require.NoError(t, err)
	defer p.Stop()
	require.IsType(t, &FragmentedProducer{}, p, "a range probe that fails decides nothing")
}

func TestShortRangeProbeDecidesNothing(t *testing.T) {
	// The range probe answers with the ftyp alone, which says nothing about the rest.
	data := fixture(t, "h264")
	defer func(wait time.Duration) { sniffWait = wait }(sniffWait)
	sniffWait = 100 * time.Millisecond
	ftyp := int(binary.BigEndian.Uint32(data))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", ftyp-1, len(data)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(data[:ftyp])
			return
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(400 * time.Millisecond)
		_, _ = w.Write(data)
	}))
	defer server.Close()
	res, err := http.Get(server.URL)
	require.NoError(t, err)
	p, err := OpenResponse(res, true)
	require.NoError(t, err)
	defer p.Stop()
	require.IsType(t, &FragmentedProducer{}, p)
}

func TestFragmentSpreadOverTwoMdats(t *testing.T) {
	// One moof whose video samples are in a first mdat and its audio in a second, with or
	// without a free box between them.
	for _, between := range [][]byte{nil, atom("free", make([]byte, 12))} {
		spreadOverTwoMdats(t, between)
	}
}

func spreadOverTwoMdats(t *testing.T, between []byte) {
	init, fragments := fragmentedParts(t, "h264")
	split := func(fragment []byte) []byte {
		bs, err := boxes(fragment, 0, len(fragment))
		require.NoError(t, err)
		moof := append([]byte{}, fragment[bs[0].start:bs[0].end]...)
		payload := fragment[bs[1].payload:bs[1].end]
		trafs, err := children(moof, box{start: 0, end: len(moof), payload: 8})
		require.NoError(t, err)
		var offsets []int
		for _, traf := range trafs {
			if traf.name != "traf" {
				continue
			}
			trun, err := child(moof, traf, "trun")
			require.NoError(t, err)
			offsets = append(offsets, trun.payload+8)
		}
		if len(offsets) != 2 {
			return fragment
		}
		first := int(binary.BigEndian.Uint32(moof[offsets[0]:]))
		second := int(binary.BigEndian.Uint32(moof[offsets[1]:]))
		binary.BigEndian.PutUint32(moof[offsets[1]:], uint32(second+8+len(between)))
		at := second - first
		return bytes.Join([][]byte{moof, atom("mdat", payload[:at]), between, atom("mdat", payload[at:])}, nil)
	}
	data := append([]byte{}, init...)
	for _, fragment := range fragments {
		data = append(data, split(fragment)...)
	}
	p := openStream(t, data, true)
	got := record(t, p)
	require.ErrorIs(t, p.Start(), io.EOF)
	require.Equal(t, demuxed(t, fixture(t, "h264")), counts(got))
}

func TestOpeningASourceThatSendsNothingPlayableTimesOut(t *testing.T) {
	defer func(d time.Duration) { openTimeout = d }(openTimeout)
	openTimeout = 300 * time.Millisecond
	// Audio it cannot play, and no video fragments: data keeps arriving, none of it playable.
	init, fragments := fragmentedParts(t, "piff")
	init = bytes.Replace(init, []byte("mp4a"), []byte("fLaC"), 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(init)
		for r.Context().Err() == nil {
			_, _ = w.Write(fragments[1]) // an audio fragment
			w.(http.Flusher).Flush()
			time.Sleep(20 * time.Millisecond)
		}
	}))
	defer server.Close()
	res, err := http.Get(server.URL)
	require.NoError(t, err)
	opened := make(chan error, 1)
	go func() { _, err := OpenResponse(res, false); opened <- err }()
	select {
	case err := <-opened:
		require.Error(t, err)
	case <-time.After(3 * time.Second):
		_ = res.Body.Close()
		t.Fatal("opening waited on a source that sends nothing playable")
	}
}

func TestMdatRetriesAreBounded(t *testing.T) {
	// A sample that never resolves, followed by boxes that are not its data.
	init, fragments := fragmentedParts(t, "h264")
	bs, err := boxes(fragments[0], 0, len(fragments[0]))
	require.NoError(t, err)
	moof := fragments[0][bs[0].start:bs[0].end]
	mdat := atom("mdat", fragments[0][bs[1].payload:bs[1].end-1]) // one byte short
	data := append(append(append([]byte{}, init...), moof...), mdat...)
	for i := 0; i < 50; i++ {
		data = append(data, atom("free", make([]byte, 8))...)
	}
	_, err = OpenResponse(stream(t, data), true)
	require.ErrorContains(t, err, "sample outside mdat")
}

func TestLiveTrackPerFragmentPlaysTogether(t *testing.T) {
	// Smooth Streaming live: a second of video, then the audio beside it. Audio after the
	// opening second must not wait for the whole video fragment to be paced out.
	p := openStream(t, fixture(t, "piff"), false)
	type arrival struct {
		at  time.Duration
		pts float64
	}
	var start time.Time
	got := map[string][]arrival{}
	for _, media := range p.Medias {
		codec := media.Codecs[0]
		r, err := p.GetTrack(media, codec)
		require.NoError(t, err)
		r.Input = func(packet *core.Packet) {
			if start.IsZero() {
				start = time.Now()
			}
			timing, _ := core.GetSampleTiming(packet)
			got[codec.Name] = append(got[codec.Name], arrival{time.Since(start), float64(timing.DecodeTime) / float64(codec.ClockRate)})
		}
	}
	require.ErrorIs(t, p.Start(), io.EOF)
	var late time.Duration
	for _, a := range got[core.CodecMP3] {
		if a.pts > 1.1 {
			late = max(late, a.at-time.Duration(a.pts*float64(time.Second)))
		}
	}
	require.NotEmpty(t, got[core.CodecMP3])
	require.Less(t, late, 300*time.Millisecond, "audio arrives with its video, not a fragment later")
}

func TestLiveChunksWithEveryTrackAreNotHeldBack(t *testing.T) {
	// CMAF-style live: each fragment has both tracks, sent as it is made (0.1 s apart).
	init, fragments := fragmentedParts(t, "h264")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(init)
		for _, fragment := range fragments {
			_, _ = w.Write(fragment)
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond)
		}
	}))
	defer server.Close()
	res, err := http.Get(server.URL)
	require.NoError(t, err)
	p, err := OpenResponse(res, false)
	require.NoError(t, err)
	defer p.Stop()
	var start time.Time
	var late time.Duration
	for _, media := range p.GetMedias() {
		codec := media.Codecs[0]
		r, err := p.GetTrack(media, codec)
		require.NoError(t, err)
		r.Input = func(packet *core.Packet) {
			timing, _ := core.GetSampleTiming(packet)
			at := time.Duration(float64(timing.DecodeTime) / float64(codec.ClockRate) * float64(time.Second))
			if start.IsZero() {
				start = time.Now().Add(-at)
			}
			late = max(late, time.Since(start)-at)
		}
	}
	require.ErrorIs(t, p.Start(), io.EOF)
	// Held back, it runs about 120 ms late here; released at once, under 10 ms.
	require.Less(t, late, 60*time.Millisecond, "a chunk with every track waits for nothing")
}

func TestPlayableVideoNearTheOpenDeadlineStillOpens(t *testing.T) {
	defer func(d time.Duration) { openTimeout = d }(openTimeout)
	openTimeout = 300 * time.Millisecond
	// Video just before the deadline, audio never.
	init, fragments := fragmentedParts(t, "piff")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(init)
		w.(http.Flusher).Flush()
		time.Sleep(200 * time.Millisecond)
		_, _ = w.Write(fragments[0])
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	res, err := http.Get(server.URL)
	require.NoError(t, err)
	p, err := OpenResponse(res, false)
	require.NoError(t, err, "the video arrived in time; waiting for audio is gathering's to bound")
	_ = p.Stop()
}

func TestATrickledInitializationMeetsTheOpenDeadline(t *testing.T) {
	defer func(d time.Duration) { openTimeout = d }(openTimeout)
	openTimeout = 150 * time.Millisecond
	// A byte at a time: never idle long enough to stall, never done in time.
	init, _ := fragmentedParts(t, "piff")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		for i := 0; i < len(init) && r.Context().Err() == nil; i++ {
			_, _ = w.Write(init[i : i+1])
			w.(http.Flusher).Flush()
			time.Sleep(5 * time.Millisecond)
		}
	}))
	defer server.Close()
	res, err := http.Get(server.URL)
	require.NoError(t, err)
	opened := make(chan error, 1)
	go func() { _, err := OpenResponse(res, false); opened <- err }()
	select {
	case err := <-opened:
		require.ErrorContains(t, err, "in time")
	case <-time.After(5 * time.Second):
		_ = res.Body.Close()
		t.Fatal("a trickled initialization held the opening")
	}
}

func TestLargeG711SamplesAreSplit(t *testing.T) {
	// A 40,000-byte A-law sample (5 s at 8 kHz), too large for a FLAC frame.
	d := &Demuxer{tracks: map[uint32]*track{1: {codec: &core.Codec{Name: core.CodecPCMA, ClockRate: 8000, Channels: 1}, scale: 8000, description: 1}}}
	samples, err := d.samples(1, d.tracks[1], make([]byte, 40000), 8000, 40000, 0)
	require.NoError(t, err)
	require.Len(t, samples, 40)
	next := uint64(8000)
	for _, s := range samples {
		require.LessOrEqual(t, len(s.Packet.Payload), 1024)
		require.Equal(t, next, s.DecodeTime, "chunks follow on")
		next += uint64(s.Duration)
	}
	require.Equal(t, uint64(48000), next, "and keep the sample's duration")
}

func TestSlowRangeProbeDecidesAtTheFirstDecidingBox(t *testing.T) {
	// The progressive file's mdat header arrives at once, the rest of the probe never.
	data := fixture(t, "progressive")
	defer func(wait time.Duration) { sniffWait = wait }(sniffWait)
	sniffWait = 100 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Range") {
		case "":
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
		case "bytes=0-1048575":
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(data)-1, len(data)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(data[:64])
			w.(http.Flusher).Flush()
		default:
			http.ServeContent(w, r, "clip.mp4", time.Time{}, bytes.NewReader(data))
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	res, err := http.Get(server.URL)
	require.NoError(t, err)
	started := time.Now()
	p, err := OpenResponse(res, false)
	require.NoError(t, err)
	defer p.Stop()
	require.IsType(t, &FileProducer{}, p)
	require.Less(t, time.Since(started), 3*time.Second)
}

func TestRangeProbeAsksForWhatTheFileReaderReads(t *testing.T) {
	// A server that serves ranges of up to 256 KiB, as the file reader asks for, and stalls
	// the full GET.
	data := fixture(t, "progressive")
	defer func(wait time.Duration) { sniffWait = wait }(sniffWait)
	sniffWait = 100 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rng := r.Header.Get("Range"); rng != "" {
			var from, to int
			_, _ = fmt.Sscanf(rng, "bytes=%d-%d", &from, &to)
			if to-from+1 > rangeBlock {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			http.ServeContent(w, r, "clip.mp4", time.Time{}, bytes.NewReader(data))
			return
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	res, err := http.Get(server.URL)
	require.NoError(t, err)
	opened := make(chan error, 1)
	var p core.Producer
	go func() { var err error; p, err = OpenResponse(res, false); opened <- err }()
	select {
	case err := <-opened:
		require.NoError(t, err)
		defer p.Stop()
		require.IsType(t, &FileProducer{}, p)
	case <-time.After(5 * time.Second):
		_ = res.Body.Close()
		t.Fatal("a range probe larger than the server serves held the opening")
	}
}

func TestALiveTrackAskedForWhilePlayingGetsPackets(t *testing.T) {
	// A first viewer wants video; a second, joining later, wants the audio as well.
	p := openStream(t, fixture(t, "piff"), false)
	video, err := p.GetTrack(p.Medias[0], p.Medias[0].Codecs[0])
	require.NoError(t, err)
	first := make(chan struct{})
	var once sync.Once
	video.Input = func(*core.Packet) { once.Do(func() { close(first) }) }
	done := make(chan error, 1)
	go func() { done <- p.Start() }()
	<-first
	audio, err := p.GetTrack(p.Medias[1], p.Medias[1].Codecs[0])
	require.NoError(t, err)
	// Attached as a consumer attaches, through the receiver's own child list.
	var got atomic.Int32
	sender := core.NewSender(p.Medias[1], p.Medias[1].Codecs[0])
	sender.Handler = func(*core.Packet) { got.Add(1) }
	sender.HandleRTP(audio)
	require.ErrorIs(t, <-done, io.EOF)
	sender.Close()
	sender.Wait()
	require.Positive(t, got.Load())
}

func TestARecordingPlayedDirectlyEndsItsTracks(t *testing.T) {
	// Played without a stream around it, the recording still ends its tracks at its end.
	p := openStream(t, fixture(t, "piff"), true)
	r, err := p.GetTrack(p.Medias[0], p.Medias[0].Codecs[0])
	require.NoError(t, err)
	require.ErrorIs(t, p.Start(), io.EOF)
	select {
	case <-r.Done():
		require.NoError(t, r.EndError())
	default:
		t.Fatal("the track did not end with the recording")
	}
	_, err = p.GetTrack(p.Medias[1], p.Medias[1].Codecs[0])
	require.Error(t, err, "a track asked for after the end would never end")
}

func TestRangeProbeStaysWithinASmallFile(t *testing.T) {
	// An origin that refuses ranges past the end of the file, and stalls the full GET.
	data := fixture(t, "progressive")
	require.Less(t, len(data), rangeBlock)
	defer func(wait time.Duration) { sniffWait = wait }(sniffWait)
	sniffWait = 100 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rng := r.Header.Get("Range"); rng != "" {
			var from, to int
			_, _ = fmt.Sscanf(rng, "bytes=%d-%d", &from, &to)
			if to >= len(data) {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			http.ServeContent(w, r, "clip.mp4", time.Time{}, bytes.NewReader(data))
			return
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	res, err := http.Get(server.URL)
	require.NoError(t, err)
	opened := make(chan error, 1)
	var p core.Producer
	go func() { var err error; p, err = OpenResponse(res, false); opened <- err }()
	select {
	case err := <-opened:
		require.NoError(t, err)
		defer p.Stop()
		require.IsType(t, &FileProducer{}, p)
	case <-time.After(5 * time.Second):
		_ = res.Body.Close()
		t.Fatal("a range probe past the file's end held the opening")
	}
}

func TestStopAndALateTrackDoNotRace(t *testing.T) {
	// A viewer asking for audio while the stream is torn down (run with -race).
	p := openStream(t, fixture(t, "piff"), false)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			_, _ = p.GetTrack(p.Medias[1], p.Medias[1].Codecs[0])
		}
	}()
	require.NoError(t, p.Stop())
	<-done
	_, err := p.GetTrack(p.Medias[0], p.Medias[0].Codecs[0])
	require.Error(t, err, "a stopped stream takes no new track")
}

func TestOverlappingSamplesAreBoundedByWork(t *testing.T) {
	// 200 runs that each point at the same 1 MB H.264 sample: 200 MB of NAL scanning
	// from 1 MB of media, past the per-segment work budget.
	d := &Demuxer{tracks: map[uint32]*track{1: {codec: &core.Codec{Name: core.CodecH264, ClockRate: 90000}, scale: 90000, description: 1, duration: 3000, size: 1 << 20, nalLength: 4}}}
	nal := make([]byte, 1<<20)
	binary.BigEndian.PutUint32(nal, 1<<20-4)
	nal[4] = 0x65
	parts := [][]byte{atom("tfhd", words(0x020000, 1)), atom("tfdt", words(0, 0))}
	for i := 0; i < 200; i++ {
		parts = append(parts, atom("trun", words(1, 1, 0)))
	}
	moof := atom("moof", atom("traf", parts...))
	for at := 0; ; {
		i := bytes.Index(moof[at:], []byte("trun"))
		if i < 0 {
			break
		}
		at += i
		binary.BigEndian.PutUint32(moof[at+12:], uint32(len(moof)+8))
		at += 4
	}
	_, err := d.Demux(append(moof, atom("mdat", nal)...))
	require.ErrorContains(t, err, "size limit")
}

func TestLiveMergeWaitsAQuarterSecondInAll(t *testing.T) {
	// A second of video, then short audio fragments arriving 180 ms apart, each overlapping.
	sample := func(track uint32, at uint64) Sample {
		return Sample{TrackID: track, Packet: &core.Packet{}, DecodeTime: at, Duration: 4800, TimeScale: 48000}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &FragmentedProducer{tracks: 2, batches: make(chan fragmentResult), ctx: ctx}
	go func() {
		for i := uint64(0); i < 4; i++ {
			time.Sleep(180 * time.Millisecond)
			select {
			case p.batches <- fragmentResult{batch: Batch{Samples: []Sample{sample(2, i*4800)}}}:
			case <-ctx.Done():
				return
			}
		}
	}()
	b := Batch{Samples: []Sample{sample(1, 0), sample(1, 43200)}}
	started := time.Now()
	p.overlap(&b)
	require.Less(t, time.Since(started), 350*time.Millisecond)
}
