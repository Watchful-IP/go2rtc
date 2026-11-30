package mp4

import (
	"errors"
	"math"

	"github.com/AlexxIT/go2rtc/pkg/core"
)

// movieSamples returns the samples a fragmented movie keeps in its moov's own sample tables
// (ffmpeg with frag_keyframe but without empty_moov puts its first fragment there), whose
// data is mdat, a box that starts pos bytes into the stream. It returns nothing when the
// tables are empty, as they are for an empty_moov or CMAF stream.
func (d *Demuxer) movieSamples(moov, mdat []byte, pos uint64) (out []Sample, err error) {
	defer func() {
		if recover() != nil {
			out, err = nil, errors.New("mp4: malformed sample tables")
		}
	}()
	movie, err := decodeMovie(withoutBox(moov, "mvex"))
	if err != nil {
		return nil, err
	}
	header := int64(8)
	if len(mdat) >= 4 && mdat[0]|mdat[1]|mdat[2] == 0 && mdat[3] == 1 {
		header = 16
	}
	extent := fileExtent{int64(pos) + header, int64(pos) + int64(len(mdat))}
	total := 0
	d.worked, d.declared = 0, 0
	for _, trak := range movie.Traks {
		if trak.Tkhd == nil || trak.Mdia == nil || trak.Mdia.Minf == nil || trak.Mdia.Minf.Stbl == nil {
			continue
		}
		t := d.tracks[trak.Tkhd.TrackID]
		stbl := trak.Mdia.Minf.Stbl
		if t == nil || t.codec == nil || stbl.Stsz == nil || stbl.Stsz.GetNrSamples() == 0 {
			continue
		}
		samples, err := tableSamples(stbl, []fileExtent{extent}, true)
		if err != nil {
			return nil, err
		}
		// One budget across every track, as the file reader has.
		if total += len(samples); total > maxFileSamples {
			return nil, errors.New("mp4: too many file samples")
		}
		// The track starts here: lift negative composition offsets as its first fragment
		// would have.
		var low int64
		for _, s := range samples {
			low = min(low, int64(int32(s.timing.CompositionOffset)))
		}
		t.ctsShift = -low
		t.timeShift = startShift(samples[0].timing.DecodeTime+t.lead, uint64(t.ctsShift))
		if t.codec.Name == core.CodecPCMA || t.codec.Name == core.CodecPCMU {
			// QuickTime tables count a G.711 sample per byte: runs of them, contiguous in
			// the file and in time, are read as one sample and split into packets.
			samples = joinRuns(samples)
		}
		for _, s := range samples {
			at := s.offset - int64(pos)
			ts := s.timing.DecodeTime + t.lead + t.timeShift
			read, err := d.samples(trak.Tkhd.TrackID, t, mdat[at:at+int64(s.size)], ts, s.timing.Duration, int64(int32(s.timing.CompositionOffset))+t.ctsShift)
			if err != nil {
				return nil, err
			}
			out = append(out, read...)
			if len(out) > maxFileSamples {
				return nil, errors.New("mp4: too many file samples")
			}
		}
		t.seen = true
	}
	return out, nil
}

// hasMovieSamples reports whether any track of a moov lists samples in its own tables.
func hasMovieSamples(moov []byte) bool {
	bs, err := boxes(moov, 0, len(moov))
	if err != nil || len(bs) != 1 {
		return false
	}
	traks, err := children(moov, bs[0])
	if err != nil {
		return false
	}
	for _, trak := range traks {
		b := trak
		for _, name := range []string{"mdia", "minf", "stbl", "stsz"} {
			if b, err = child(moov, b, name); err != nil {
				break
			}
		}
		// stsz: version and flags, a default size, then the sample count.
		if err == nil && len(b.data) >= 12 && b.data[8]|b.data[9]|b.data[10]|b.data[11] != 0 {
			return true
		}
	}
	return false
}

// withoutBox copies a single top-level box without its children called name.
func withoutBox(data []byte, name string) []byte {
	bs, err := boxes(data, 0, len(data))
	if err != nil || len(bs) != 1 {
		return data
	}
	cs, err := children(data, bs[0])
	if err != nil {
		return data
	}
	var parts [][]byte
	for _, c := range cs {
		if c.name != name {
			parts = append(parts, data[c.start:c.end])
		}
	}
	out := make([]byte, 8)
	copy(out[4:], bs[0].name)
	for _, p := range parts {
		out = append(out, p...)
	}
	out[0], out[1], out[2], out[3] = byte(len(out)>>24), byte(len(out)>>16), byte(len(out)>>8), byte(len(out))
	return out
}

// joinRuns merges samples that follow on from each other in the file and in time.
func joinRuns(samples []fileSample) []fileSample {
	var out []fileSample
	for _, s := range samples {
		if n := len(out); n > 0 {
			last := &out[n-1]
			if last.offset+int64(last.size) == s.offset && last.timing.DecodeTime+uint64(last.timing.Duration) == s.timing.DecodeTime &&
				uint64(last.size)+uint64(s.size) <= maxFileSampleSize && uint64(last.timing.Duration)+uint64(s.timing.Duration) <= math.MaxUint32 {
				last.size += s.size
				last.timing.Duration += s.timing.Duration
				continue
			}
		}
		out = append(out, s)
	}
	return out
}
