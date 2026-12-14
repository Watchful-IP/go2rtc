package mp4

import (
	"bytes"
	"io"
	"testing"

	"github.com/AlexxIT/go2rtc/pkg/core"
	ff "github.com/Eyevinn/mp4ff/mp4"
	"github.com/stretchr/testify/require"
)

func changeIndex(t *testing.T, edit func(*ff.MoovBox)) []byte {
	t.Helper()
	data := fixture(t, "progressive")
	bs, err := boxes(data, 0, len(data))
	require.NoError(t, err)
	for _, b := range bs {
		if b.name == "moov" {
			parsed, err := ff.DecodeBox(uint64(b.start), bytes.NewReader(data[b.start:b.end]))
			require.NoError(t, err)
			movie := parsed.(*ff.MoovBox)
			edit(movie)
			out := bytes.NewBuffer(bytes.Clone(data[:b.start]))
			require.NoError(t, movie.Encode(out))
			return out.Bytes()
		}
	}
	t.Fatal("no moov")
	return nil
}

func TestProgressiveRejectsInvalidTables(t *testing.T) {
	cases := map[string]func(*ff.MoovBox){
		"sample outside mdat": func(m *ff.MoovBox) { m.Traks[0].Mdia.Minf.Stbl.Stco.ChunkOffset[0] = 0 },
		"short stts":          func(m *ff.MoovBox) { m.Traks[0].Mdia.Minf.Stbl.Stts.SampleCount[0]-- },
		"zero duration":       func(m *ff.MoovBox) { m.Traks[0].Mdia.Minf.Stbl.Stts.SampleTimeDelta[0] = 0 },
		"chunk count":         func(m *ff.MoovBox) { m.Traks[0].Mdia.Minf.Stbl.Stsc.Entries[0].SamplesPerChunk = 1000 },
		"description change":  func(m *ff.MoovBox) { m.Traks[0].Mdia.Minf.Stbl.Stsc.SetSingleSampleDescriptionID(2) },
		"negative cts":        func(m *ff.MoovBox) { c := m.Traks[0].Mdia.Minf.Stbl.Ctts; c.Version = 1; c.SampleOffset[0] = -1 },
		"missing keyframe":    func(m *ff.MoovBox) { m.Traks[0].Mdia.Minf.Stbl.Stss.SampleNumber[0] = 2 },
		"trim edit": func(m *ff.MoovBox) {
			e := &ff.EdtsBox{}
			e.AddChild(&ff.ElstBox{Entries: []ff.ElstEntry{{MediaTime: 100, SegmentDuration: 1000, MediaRateInteger: 1}}})
			m.Traks[0].AddChild(e)
		},
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			data := changeIndex(t, edit)
			_, err := OpenFile(bytes.NewReader(data), int64(len(data)))
			require.Error(t, err)
		})
	}
}

// FFmpeg gives a last sample of unknown duration one tick in stts but leaves that tick out
// of the edit, so a Milesight camera's SD card clips have an edit 1 ms short of the track.
func TestProgressiveEditDuration(t *testing.T) {
	for name, tc := range map[string]struct {
		off int64
		ok  bool
	}{
		"exact":           {0, true},
		"one tick short":  {-1, true},
		"one tick long":   {1, true},
		"two ticks short": {-2, false},
		"two ticks long":  {2, false},
	} {
		t.Run(name, func(t *testing.T) {
			var samples int
			data := changeIndex(t, func(m *ff.MoovBox) {
				tr := m.Traks[0]
				stts := tr.Mdia.Minf.Stbl.Stts
				var end uint64
				for i, n := range stts.SampleCount {
					samples += int(n)
					end += uint64(n) * uint64(stts.SampleTimeDelta[i])
				}
				full, ok := rescaleTime(end, tr.Mdia.Mdhd.Timescale, m.Mvhd.Timescale)
				require.True(t, ok)
				e := &ff.EdtsBox{}
				e.AddChild(&ff.ElstBox{Entries: []ff.ElstEntry{{SegmentDuration: uint64(int64(full) + tc.off), MediaRateInteger: 1}}})
				tr.AddChild(e)
			})
			p, err := OpenFile(bytes.NewReader(data), int64(len(data)))
			if !tc.ok {
				require.ErrorContains(t, err, "edit duration does not cover the full track")
				return
			}
			require.NoError(t, err)
			defer p.Stop()
			require.Len(t, p.tracks[0].samples, samples, "every sample plays")
			require.Zero(t, p.tracks[0].samples[0].timing.DecodeTime)
		})
	}
}

// One tick of a slow movie clock spans many samples, so an edit that short would trim them.
func TestProgressiveShortEditReachesLastSample(t *testing.T) {
	const scale = 90000
	samples := make([]fileSample, 30) // 3 s at 10 fps
	for i := range samples {
		samples[i].timing = core.SampleTiming{DecodeTime: uint64(i) * scale / 10, Duration: scale / 10}
	}
	lead := func(movieScale uint32, duration uint64) error {
		elst := &ff.ElstBox{Entries: []ff.ElstEntry{{SegmentDuration: duration, MediaRateInteger: 1}}}
		trak := &ff.TrakBox{Edts: &ff.EdtsBox{Elst: []*ff.ElstBox{elst}}}
		_, err := editLead(trak, movieScale, samples, scale)
		return err
	}
	require.NoError(t, lead(1, 3))
	require.Error(t, lead(1, 2), "cuts the last second")
	require.NoError(t, lead(10, 29), "ends as the last sample starts")
	require.NoError(t, lead(1000, 2999))
}

func TestProgressiveCo64(t *testing.T) {
	data := changeIndex(t, func(m *ff.MoovBox) {
		for _, tr := range m.Traks {
			st := tr.Mdia.Minf.Stbl
			co := &ff.Co64Box{}
			for _, o := range st.Stco.ChunkOffset {
				co.ChunkOffset = append(co.ChunkOffset, uint64(o))
			}
			for i, c := range st.Children {
				if c.Type() == "stco" {
					st.Children[i] = co
				}
			}
			st.Stco = nil
			st.Co64 = co
		}
	})
	p, err := OpenFile(bytes.NewReader(data), int64(len(data)))
	require.NoError(t, err)
	defer p.Stop()
	require.Len(t, p.tracks, 2)
}

func TestProgressiveFragmentedRejected(t *testing.T) {
	data := fixture(t, "h264")
	_, err := OpenFile(bytes.NewReader(data), int64(len(data)))
	require.ErrorContains(t, err, "fragmented")
}

func TestProgressiveTruncatedPayloadFails(t *testing.T) {
	data := fixture(t, "progressive")
	p, err := OpenFile(bytes.NewReader(data), int64(len(data)))
	require.NoError(t, err)
	defer p.Stop()
	// Metadata was complete, but the backing file disappears before playback.
	p.reader = bytes.NewReader(nil)
	require.ErrorIs(t, p.Start(), io.ErrUnexpectedEOF)
}
