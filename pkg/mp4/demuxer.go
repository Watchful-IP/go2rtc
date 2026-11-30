package mp4

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/pion/rtp"
)

// The PIFF TfxdBox extended type; its body has tfdt's layout, a duration following the time.
var piffTfxd = []byte{0x6d, 0x1d, 0x9b, 0x05, 0x42, 0xd5, 0x44, 0xe6, 0x80, 0xe2, 0x14, 0x1d, 0xaf, 0xf7, 0x57, 0xb2}

var errNoSupportedSamples = errors.New("mp4: no supported samples")
var errSampleOutsideMdat = errors.New("mp4: sample outside mdat")

type track struct {
	codec                              *core.Codec
	scale, duration, size, description uint32
	nalLength                          int
	// unsupported names a video sample entry it cannot play.
	unsupported string
	// seen is set once the track's first fragment is read, which fixes its shifts.
	seen bool
	// timeShift moves a track whose first fragment starts before zero to zero, and
	// ctsShift delays presentation so that no composition offset is negative.
	timeShift uint64
	ctsShift  int64
	// lead is the track's edit list lead-in, added to every sample time.
	lead uint64
	// Where the track's last sample ended on the codec clock.
	nextDecode uint64
	// lastSource is the source time of the track's last sample.
	lastSource uint64
}

type Demuxer struct {
	// worked counts the sample bytes the current segment's NALs were scanned or copied
	// over, and declared its samples on every track: references may overlap, so the work
	// is bounded rather than the input alone.
	worked, declared int
	tracks           map[uint32]*track
	clockID          uint32
}

type Sample struct {
	TrackID             uint32
	Packet              *core.Packet
	DecodeTime          uint64
	Duration, TimeScale uint32
}

func (d *Demuxer) GetTrackID(codec *core.Codec) uint32 {
	for id, t := range d.tracks {
		if t.codec == codec {
			return id
		}
	}
	return 0
}

// Demux validates the complete segment before exposing any samples.
func (d *Demuxer) Demux(data []byte) ([]Sample, error) { return d.DemuxAt(data, 0) }

// DemuxAt demuxes a segment that starts offset bytes into its file or stream, for
// fragments whose tfhd gives an absolute base data offset (ffmpeg's default without
// default_base_moof, DASH single files).
func (d *Demuxer) DemuxAt(data []byte, offset uint64) (out []Sample, err error) {
	// A segment that fails leaves the tracks' timing as it found it.
	saved := make(map[uint32]track, len(d.tracks))
	for id, t := range d.tracks {
		saved[id] = *t
	}
	d.worked, d.declared = 0, 0
	defer func() {
		if err != nil {
			for id, t := range d.tracks {
				*t = saved[id]
			}
		}
	}()
	if len(data) > 64<<20 {
		return nil, errors.New("mp4: segment exceeds size limit")
	}
	bs, err := boxes(data, 0, len(data))
	if err != nil {
		return nil, err
	}
	var mdats []box
	for _, b := range bs {
		if b.name == "mdat" {
			mdats = append(mdats, b)
		}
	}
	for _, b := range bs {
		if b.name != "moof" {
			continue
		}
		trafs, err := children(data, b)
		if err != nil {
			return nil, err
		}
		base := int64(b.start)
		for _, traf := range trafs {
			if traf.name != "traf" {
				continue
			}
			samples, end, err := d.demuxTrack(data, traf, int64(b.start), base, mdats, offset)
			if err != nil {
				return nil, err
			}
			base = end
			out = append(out, samples...)
			if len(out) > 65536 {
				return nil, errors.New("mp4: too many samples")
			}
		}
	}
	if len(out) == 0 {
		return nil, errNoSupportedSamples
	}
	return out, nil
}

func (d *Demuxer) demuxTrack(data []byte, traf box, moof, implicitBase int64, mdats []box, offset uint64) ([]Sample, int64, error) {
	bs, err := children(data, traf)
	if err != nil {
		return nil, 0, err
	}
	var tfhd, tfdt, tfxd *box
	for i := range bs {
		switch bs[i].name {
		case "tfhd":
			if tfhd != nil {
				return nil, 0, errInvalidMP4
			}
			tfhd = &bs[i]
		case "tfdt":
			if tfdt != nil {
				return nil, 0, errInvalidMP4
			}
			tfdt = &bs[i]
		case "uuid":
			if bytes.HasPrefix(bs[i].data, piffTfxd) {
				if tfxd != nil {
					return nil, 0, errInvalidMP4
				}
				tfxd = &box{name: "tfxd", data: bs[i].data[len(piffTfxd):]}
			}
		case "senc", "saiz", "saio":
			return nil, 0, errors.New("mp4: encrypted fragments require ffmpeg")
		}
	}
	// Smooth Streaming (PIFF) fragments, which ffmpeg's ismv muxer writes and Nx Witness
	// serves as media.mp4, carry the fragment's start time in a tfxd box instead of tfdt.
	// ffmpeg writes it as the first sample's presentation time, which is later than its
	// decode time by that sample's composition offset.
	presentation := false
	if tfdt == nil {
		tfdt, presentation = tfxd, true
	}
	if tfhd == nil || tfdt == nil {
		return nil, 0, errors.New("mp4: missing tfhd or tfdt")
	}
	r := fields{data: tfhd.data}
	flags := r.u32()
	id := r.u32()
	t := d.tracks[id]
	if t == nil {
		return nil, 0, fmt.Errorf("mp4: unknown track %d", id)
	}
	if flags>>24 != 0 || flags & ^uint32(0x03003b) != 0 {
		return nil, 0, errors.New("mp4: unsupported tfhd flags")
	}
	base := implicitBase
	if flags&0x020000 != 0 {
		base = moof
	}
	if flags&1 != 0 {
		// An absolute file offset; a sample it leads to is checked against the mdats.
		v := r.u64()
		if v > math.MaxInt64 || offset > math.MaxInt64 {
			return nil, 0, errors.New("mp4: base offset outside segment")
		}
		base = int64(v) - int64(offset)
	}
	desc, duration, size := t.description, t.duration, t.size
	if flags&2 != 0 {
		desc = r.u32()
	}
	if desc != 1 {
		return nil, 0, errors.New("mp4: unsupported sample description")
	}
	if flags&8 != 0 {
		duration = r.u32()
	}
	if flags&16 != 0 {
		size = r.u32()
	}
	if flags&32 != 0 {
		r.u32()
	}
	if r.err != nil {
		return nil, 0, r.err
	}
	r = fields{data: tfdt.data}
	version := r.u32()
	var ts uint64
	switch version {
	case 0:
		ts = uint64(r.u32())
	case 1 << 24:
		ts = r.u64()
	default:
		return nil, 0, errors.New("mp4: unsupported tfdt version")
	}
	if r.err != nil {
		return nil, 0, r.err
	}
	if presentation {
		ts -= uint64(firstCompositionOffset(bs))
	}
	ts += t.lead
	if !t.seen {
		// Negative composition offsets (B-frames written with negative_cts_offsets, as CMAF
		// and ismv do) are lifted to zero, and decode times move that much earlier so
		// presentation times stay where they were, as an edit list would have it. A track
		// whose decode times would then start before zero (or whose first fragment time is
		// negative, as ffmpeg's ismv muxer writes AAC priming) starts at zero instead and
		// plays up to that much late.
		t.ctsShift = -minCompositionOffset(bs)
		t.timeShift = startShift(ts, uint64(t.ctsShift))
	} else if lift := -minCompositionOffset(bs); lift > t.ctsShift {
		// A larger negative offset later on (one frame per fragment) presents the rest of
		// the track that much later rather than fail it.
		t.ctsShift = lift
	}
	ts += t.timeShift
	if ts >= 1<<63 {
		return nil, 0, errors.New("mp4: negative fragment time")
	}
	pos := base
	var out []Sample
	for _, b := range bs {
		if b.name != "trun" {
			continue
		}
		r = fields{data: b.data}
		flags := r.u32()
		count := r.u32()
		version := flags >> 24
		flags &= 0xffffff
		if version > 1 || flags & ^uint32(0xf05) != 0 || flags&4 != 0 && flags&0x400 != 0 {
			return nil, 0, errors.New("mp4: unsupported trun flags")
		}
		if count > 65536 || len(out)+int(count) > 65536 {
			return nil, 0, errors.New("mp4: too many samples")
		}
		if d.declared += int(count); d.declared > 65536 {
			// Samples of tracks it cannot play count too.
			return nil, 0, errors.New("mp4: too many samples")
		}
		if flags&1 != 0 {
			pos = base + int64(int32(r.u32()))
		}
		if flags&4 != 0 {
			r.u32()
		}
		t.seen = true
		for i := uint32(0); i < count; i++ {
			dur, n := duration, size
			if flags&0x100 != 0 {
				dur = r.u32()
			}
			if flags&0x200 != 0 {
				n = r.u32()
			}
			if flags&0x400 != 0 {
				r.u32()
			}
			var cts int64
			if flags&0x800 != 0 {
				v := r.u32()
				cts = int64(v)
				if version == 1 {
					cts = int64(int32(v))
				}
			}
			cts += t.ctsShift
			if r.err != nil {
				return nil, 0, r.err
			}
			if dur == 0 {
				// A muxer that cannot know how long a sample lasts writes no duration: ffmpeg's
				// ismv muxer for a stream's final frame (Nx Witness archive), its
				// frag_every_frame for an audio frame whose successor starts at the same time.
				// It lasts one tick, so it neither overlaps what follows nor stretches the end.
				dur = 1
			}
			if dur == 0 || n == 0 || ts > math.MaxUint64-uint64(dur) {
				return nil, 0, errors.New("mp4: invalid sample duration or size")
			}
			end := pos + int64(n)
			index := sort.Search(len(mdats), func(i int) bool { return int64(mdats[i].end) > pos })
			valid := index < len(mdats) && pos >= int64(mdats[index].payload) && end <= int64(mdats[index].end)
			if !valid {
				return nil, 0, errSampleOutsideMdat
			}
			if t.codec != nil {
				samples, err := d.samples(id, t, data[pos:end], ts, dur, cts)
				if err != nil {
					return nil, 0, err
				}
				out = append(out, samples...)
				// G.711 splits one sample into many packets; the budget is on packets.
				if len(out) > 65536 {
					return nil, 0, errors.New("mp4: too many samples")
				}
			}
			pos = end
			ts += uint64(dur)
		}
		if r.err != nil {
			return nil, 0, r.err
		}
	}
	return out, pos, nil
}

// samples times one sample of track t, splitting G.711 into packets of at most 1024
// samples a channel: a muxer can put seconds of it in one sample, which FLAC (the MP4
// consumer's G.711 output) cannot frame.
func (d *Demuxer) samples(id uint32, t *track, raw []byte, ts uint64, dur uint32, cts int64) ([]Sample, error) {
	chunk := 0
	if t.codec.Name == core.CodecPCMA || t.codec.Name == core.CodecPCMU {
		chunk = 1024 * max(1, int(t.codec.Channels))
	}
	if chunk > 0 && len(raw)/chunk > 65536 {
		return nil, errors.New("mp4: too many samples")
	}
	if chunk == 0 || len(raw) <= chunk {
		sample, err := d.sample(id, t, raw, ts, dur, cts)
		if err != nil {
			return nil, err
		}
		return []Sample{sample}, nil
	}
	var out []Sample
	for at := 0; at < len(raw); at += chunk {
		end := min(at+chunk, len(raw))
		from := uint64(dur) * uint64(at) / uint64(len(raw))
		to := uint64(dur) * uint64(end) / uint64(len(raw))
		sample, err := d.sample(id, t, raw[at:end], ts+from, uint32(max(to-from, 1)), cts)
		if err != nil {
			return nil, err
		}
		out = append(out, sample)
	}
	return out, nil
}

// sample times one sample of track t from its raw payload and source times.
func (d *Demuxer) sample(id uint32, t *track, raw []byte, ts uint64, dur uint32, cts int64) (Sample, error) {
	// The sample timing, and the muxer writing it, carry a 32-bit composition offset.
	composition, ok := rescaleTime(uint64(max(cts, 0)), t.scale, t.codec.ClockRate)
	if cts < 0 || !ok || composition > math.MaxUint32 {
		return Sample{}, errors.New("mp4: composition offset requires ffmpeg")
	}
	minNAL := 1
	if t.codec.Name == core.CodecH265 {
		minNAL = 2
	}
	if t.nalLength != 0 {
		// Scanning (and for short lengths copying) NALs walks every byte of the sample;
		// samples may overlap, so the walking shares one budget a segment.
		if d.worked += len(raw); d.worked > 2*maxFragment {
			return Sample{}, errors.New("mp4: segment exceeds size limit")
		}
	}
	payload, err := normalizeNALs(raw, t.nalLength, minNAL)
	if err != nil {
		return Sample{}, err
	}
	offset := uint32(composition)
	if ts > math.MaxUint64-uint64(cts) {
		return Sample{}, errors.New("mp4: presentation time overflow")
	}
	timestamp := scaleTimestamp(ts+uint64(cts), t.codec.ClockRate, t.scale)
	decode, ok := rescaleTime(ts, t.scale, t.codec.ClockRate)
	if !ok {
		return Sample{}, errors.New("mp4: decode time overflow")
	}
	endTime, ok := rescaleTime(ts+uint64(dur), t.scale, t.codec.ClockRate)
	if !ok {
		return Sample{}, errors.New("mp4: decode time overflow")
	}
	// A sample shorter than one tick of the codec clock (Nx Witness writes MP3 frames
	// 100 ns long on a 16 kHz track) still lasts one tick, and the samples after it start
	// after it: the rounding debt is carried until real time catches up, for as long as
	// the source's own time moves forward.
	if decode < t.nextDecode && ts >= t.lastSource {
		decode = t.nextDecode
	}
	t.lastSource = ts
	endTime = max(endTime, decode+1)
	if endTime-decode > math.MaxUint32 {
		return Sample{}, errors.New("mp4: unrepresentable sample duration")
	}
	t.nextDecode = endTime
	packet := &rtp.Packet{Header: rtp.Header{Timestamp: timestamp}, Payload: payload}
	core.SetSampleTiming(packet, core.SampleTiming{ClockID: d.clockID, DecodeTime: decode, Duration: uint32(endTime - decode), CompositionOffset: offset})
	return Sample{id, packet, ts, dur, t.scale}, nil
}

// Divide before multiplying so long-running streams retain integer precision.
func scaleTimestamp(ts uint64, clock, scale uint32) uint32 {
	return uint32(ts/uint64(scale))*clock + uint32(ts%uint64(scale)*uint64(clock)/uint64(scale))
}

// Continue takes over the tracks' timing state from the demuxer this one replaces within
// a period (an HLS init refreshed under a new URL), so lifted composition offsets, start
// shifts and rounding go on as they were instead of starting over.
func (d *Demuxer) Continue(from *Demuxer) {
	for id, t := range d.tracks {
		if o := from.tracks[id]; o != nil {
			t.seen, t.timeShift, t.ctsShift, t.nextDecode, t.lastSource = o.seen, o.timeShift, o.ctsShift, o.nextDecode, o.lastSource
		}
	}
}

// Compatible permits refreshed initialization data without mutating receiver codecs.
func (d *Demuxer) Compatible(other *Demuxer) bool {
	if len(d.tracks) != len(other.tracks) {
		return false
	}
	for id, t := range d.tracks {
		o := other.tracks[id]
		if o == nil || t.scale != o.scale || (t.codec == nil) != (o.codec == nil) {
			return false
		}
		if t.codec != nil && *t.codec != *o.codec {
			return false
		}
	}
	return true
}

func rescaleTime(value uint64, from, to uint32) (uint64, bool) {
	whole := value / uint64(from)
	remainder := value % uint64(from) * uint64(to) / uint64(from)
	if whole > (math.MaxUint64-remainder)/uint64(to) {
		return 0, false
	}
	return whole*uint64(to) + remainder, true
}

// minCompositionOffset is the most negative composition offset of a traf's version 1
// truns, or zero.
func minCompositionOffset(bs []box) int64 {
	var low int64
	for _, b := range bs {
		if b.name != "trun" {
			continue
		}
		r := fields{data: b.data}
		flags := r.u32()
		count := r.u32()
		if flags>>24 != 1 || flags&0x800 == 0 {
			continue
		}
		for _, f := range []uint32{1, 4} {
			if flags&f != 0 {
				r.u32()
			}
		}
		for i := uint32(0); i < count && r.err == nil; i++ {
			for _, f := range []uint32{0x100, 0x200, 0x400} {
				if flags&f != 0 {
					r.u32()
				}
			}
			if cts := int64(int32(r.u32())); r.err == nil {
				low = min(low, cts)
			}
		}
	}
	return low
}

// firstCompositionOffset is the composition offset of a traf's first sample, or zero.
func firstCompositionOffset(bs []box) int64 {
	for _, b := range bs {
		if b.name != "trun" {
			continue
		}
		r := fields{data: b.data}
		flags := r.u32()
		if r.u32() == 0 || flags&0x800 == 0 {
			return 0
		}
		for _, f := range []uint32{1, 4, 0x100, 0x200, 0x400} {
			if flags&f != 0 {
				r.u32()
			}
		}
		v := r.u32()
		if r.err != nil {
			return 0
		}
		if flags>>24 == 1 {
			return int64(int32(v))
		}
		return int64(v)
	}
	return 0
}

// startShift moves a track's first fragment time ts so that lifting its composition
// offsets by lift leaves presentation times where they were, or, when that would start
// the track before zero, to zero (a negative ts included).
func startShift(ts, lift uint64) uint64 {
	if ts >= 1<<63 || ts < lift {
		return -ts
	}
	return -lift
}
