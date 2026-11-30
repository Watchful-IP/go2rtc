package mp4

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/AlexxIT/go2rtc/pkg/aac"
	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/h264"
	"github.com/AlexxIT/go2rtc/pkg/h265"
)

// Probe installs tracks atomically; malformed replacement init data cannot poison state.
func (d *Demuxer) Probe(init []byte) ([]*core.Media, error) {
	if len(init) > 8<<20 {
		return nil, errors.New("mp4: init exceeds size limit")
	}
	bs, err := boxes(init, 0, len(init))
	if err != nil {
		return nil, err
	}
	tracks := make(map[uint32]*track)
	var medias []*core.Media
	var trexs []box
	for _, moov := range bs {
		if moov.name != "moov" {
			continue
		}
		cs, err := children(init, moov)
		if err != nil {
			return nil, err
		}
		var movieScale uint32
		for _, b := range cs {
			if b.name == "mvhd" {
				movieScale, _ = timedField(b.data)
			}
		}
		for _, b := range cs {
			switch b.name {
			case "trak":
				id, t, err := probeTrack(init, b)
				if err != nil {
					return nil, err
				}
				t.lead = editLeadIn(init, b, movieScale, t.scale)
				if id == 0 || tracks[id] != nil {
					return nil, errors.New("mp4: invalid or duplicate track ID")
				}
				tracks[id] = t
				if len(tracks) > 32 {
					return nil, errors.New("mp4: too many tracks")
				}
				if t.codec != nil {
					medias = append(medias, &core.Media{Kind: t.codec.Kind(), Direction: core.DirectionRecvonly, Codecs: []*core.Codec{t.codec}})
				}
			case "mvex":
				v, err := children(init, b)
				if err != nil {
					return nil, err
				}
				trexs = append(trexs, v...)
			}
		}
	}
	for _, b := range trexs {
		if b.name != "trex" {
			continue
		}
		r := fields{data: b.data}
		if r.u32() != 0 {
			return nil, errInvalidMP4
		}
		id := r.u32()
		t := tracks[id]
		if t == nil {
			return nil, errors.New("mp4: trex references unknown track")
		}
		t.description = r.u32()
		t.duration = r.u32()
		t.size = r.u32()
		r.u32()
		if r.err != nil {
			return nil, r.err
		}
	}
	if len(medias) == 0 {
		if name := unsupportedVideo(tracks); name != "" {
			return nil, fmt.Errorf("mp4: unsupported video codec %q requires ffmpeg", name)
		}
		return nil, errors.New("mp4: no supported tracks")
	}
	d.tracks = tracks
	if d.clockID == 0 {
		d.clockID = core.NewID()
	}
	return medias, nil
}

func probeTrack(data []byte, b box) (uint32, *track, error) {
	tkhd, err := child(data, b, "tkhd")
	if err != nil {
		return 0, nil, err
	}
	id, err := timedField(tkhd.data)
	if err != nil {
		return 0, nil, err
	}
	mdia, err := child(data, b, "mdia")
	if err != nil {
		return 0, nil, err
	}
	handler, err := child(data, mdia, "hdlr")
	if err != nil || len(handler.data) < 12 {
		return 0, nil, errInvalidMP4
	}
	if kind := string(handler.data[8:12]); kind != "vide" && kind != "soun" {
		return id, &track{scale: 1, description: 1}, nil
	}
	mdhd, err := child(data, mdia, "mdhd")
	if err != nil {
		return 0, nil, err
	}
	scale, err := timedField(mdhd.data)
	if err != nil {
		return 0, nil, err
	}
	if scale == 0 {
		return 0, nil, errors.New("mp4: zero timescale")
	}
	t := &track{scale: scale, description: 1}
	stsd := mdia
	for _, name := range []string{"minf", "stbl", "stsd"} {
		stsd, err = child(data, stsd, name)
		if err != nil {
			return 0, nil, err
		}
	}
	if len(stsd.data) < 8 || binary.BigEndian.Uint32(stsd.data[4:]) != 1 {
		return 0, nil, errors.New("mp4: expected one sample description")
	}
	entries, err := boxes(data, stsd.payload+8, stsd.end)
	if err != nil || len(entries) != 1 {
		return 0, nil, errInvalidMP4
	}
	entry := entries[0]
	var skip int
	switch entry.name {
	case "avc1", "avc3", "hvc1", "hev1":
		skip = 78
	case "mp4a":
		// QuickTime sound entries (ffmpeg's -f mov) grow by version: 16 more bytes in
		// version 1, 36 in version 2.
		skip = 28
		if len(entry.data) >= 10 {
			switch binary.BigEndian.Uint16(entry.data[8:]) {
			case 1:
				skip = 44
			case 2:
				skip = 64
			}
		}
	case "encv", "enca":
		return 0, nil, errors.New("mp4: encrypted tracks require ffmpeg")
	case ".mp3":
		// QuickTime's MP3 entry (ffmpeg's -f mov); MP4 files carry MP3 in mp4a.
		if len(entry.data) < 28 {
			return 0, nil, errInvalidMP4
		}
		if channels, rate := soundLayout(entry.data); channels > 0 && channels <= 2 && rate > 0 {
			t.codec = &core.Codec{Name: core.CodecMP3, ClockRate: rate, Channels: uint8(channels)}
		}
		return id, t, nil
	case "alaw", "ulaw", "Opus":
		// G.711 (QuickTime sample entries) and Opus need nothing from their child boxes.
		if len(entry.data) < 28 {
			return 0, nil, errInvalidMP4
		}
		channels, rate := soundLayout(entry.data)
		if channels == 0 || channels > 8 || rate == 0 {
			// A layout it cannot pass through drops the track, never the file.
			return id, t, nil
		}
		switch entry.name {
		case "alaw", "ulaw":
			// Mono or stereo at a rate the MP4 consumer's FLAC can frame, stereo at twice it.
			if channels > 2 || !flacRate(rate) || !flacRate(rate*channels) {
				return id, t, nil
			}
			name := core.CodecPCMA
			if entry.name == "ulaw" {
				name = core.CodecPCMU
			}
			t.codec = &core.Codec{Name: name, ClockRate: rate, Channels: uint8(channels)}
		default:
			// Only mono and stereo Opus (channel mapping family 0) pass through as they
			// are; another layout drops the track. Opus always runs at 48 kHz and is
			// described in stereo whatever it carries.
			if !simpleOpus(data, entry) {
				return id, t, nil
			}
			t.codec = &core.Codec{Name: core.CodecOpus, ClockRate: 48000, Channels: 2}
		}
		return id, t, nil
	default:
		if handler := string(handler.data[8:12]); handler == "vide" {
			t.unsupported = entry.name
		}
		return id, t, nil
	}
	if len(entry.data) < skip {
		return 0, nil, errInvalidMP4
	}
	cs, err := boxes(data, entry.payload+skip, entry.end)
	if err != nil {
		return 0, nil, err
	}
	if entry.name == "mp4a" {
		// QuickTime keeps the esds inside a wave box.
		for _, c := range cs {
			if c.name == "wave" {
				if inner, err := children(data, c); err == nil {
					cs = append(cs, inner...)
				}
			}
		}
	}
	for _, c := range cs {
		switch {
		case (entry.name == "avc1" || entry.name == "avc3") && c.name == "avcC":
			conf, err := avcConfig(c.data)
			if err != nil {
				return 0, nil, err
			}
			t.codec = h264.ConfigToCodec(conf)
			t.nalLength = int(c.data[4]&3) + 1
		case (entry.name == "hvc1" || entry.name == "hev1") && c.name == "hvcC":
			conf, err := hevcConfig(c.data)
			if err != nil {
				return 0, nil, err
			}
			t.codec = h265.ConfigToCodec(conf)
			t.nalLength = int(c.data[21]&3) + 1
		case entry.name == "mp4a" && c.name == "esds":
			if len(c.data) < 4 {
				return 0, nil, errInvalidMP4
			}
			objectType, conf, err := audioConfig(c.data[4:], 0)
			if err != nil {
				return 0, nil, err
			}
			if objectType == 0x69 || objectType == 0x6b {
				// MPEG-2 or MPEG-1 audio: Nx Witness serves camera audio as MP3.
				channels, rate := binary.BigEndian.Uint16(entry.data[16:]), binary.BigEndian.Uint16(entry.data[24:])
				if channels > 255 {
					channels = 0
				}
				if channels == 0 || rate == 0 {
					return 0, nil, errors.New("mp4: invalid MP3 sample entry")
				}
				t.codec = &core.Codec{Name: core.CodecMP3, ClockRate: uint32(rate), Channels: uint8(channels)}
				break
			}
			// Limit to AAC-LC, whose sample duration and channel model the muxer supports.
			if len(conf) < 2 || conf[0]>>3 != 2 || (conf[0]&7)<<1|conf[1]>>7 >= 13 || conf[1]>>3&15 == 0 || conf[1]&7 != 0 {
				return 0, nil, errors.New("mp4: unsupported AAC configuration")
			}
			t.codec = aac.ConfigToCodec(conf)
		}
	}
	if t.codec == nil {
		return 0, nil, fmt.Errorf("mp4: missing codec configuration for %s", entry.name)
	}
	return id, t, nil
}

func timedField(data []byte) (uint32, error) {
	if len(data) < 4 {
		return 0, errInvalidMP4
	}
	offset := 12
	switch data[0] {
	case 0:
	case 1:
		offset = 20
	default:
		return 0, errInvalidMP4
	}
	if len(data) < offset+4 {
		return 0, errInvalidMP4
	}
	return binary.BigEndian.Uint32(data[offset:]), nil
}

func avcConfig(data []byte) ([]byte, error) {
	if len(data) < 7 || data[0] != 1 {
		return nil, errInvalidMP4
	}
	p := 6
	var sets [2][]byte
	counts := []int{int(data[5] & 31), 0}
	for k := 0; k < 2; k++ {
		if k == 1 {
			if p >= len(data) {
				return nil, errInvalidMP4
			}
			counts[k] = int(data[p])
			p++
		}
		for i := 0; i < counts[k]; i++ {
			if p+2 > len(data) {
				return nil, errInvalidMP4
			}
			n := int(binary.BigEndian.Uint16(data[p:]))
			p += 2
			if n == 0 || n > len(data)-p {
				return nil, errInvalidMP4
			}
			if sets[k] == nil {
				sets[k] = data[p : p+n]
			}
			p += n
		}
	}
	if len(sets[0]) < 4 || len(sets[1]) == 0 {
		return nil, errors.New("mp4: missing H264 parameter sets")
	}
	return h264.EncodeConfig(sets[0], sets[1]), nil
}

func hevcConfig(data []byte) ([]byte, error) {
	if len(data) < 23 || data[0] != 1 {
		return nil, errInvalidMP4
	}
	var sets [3][]byte
	p := 23
	for i := 0; i < int(data[22]); i++ {
		if p+3 > len(data) {
			return nil, errInvalidMP4
		}
		kind := int(data[p]&63) - 32
		n := int(binary.BigEndian.Uint16(data[p+1:]))
		p += 3
		for j := 0; j < n; j++ {
			if p+2 > len(data) {
				return nil, errInvalidMP4
			}
			size := int(binary.BigEndian.Uint16(data[p:]))
			p += 2
			if size == 0 || size > len(data)-p {
				return nil, errInvalidMP4
			}
			if kind >= 0 && kind < 3 && sets[kind] == nil {
				sets[kind] = data[p : p+size]
			}
			p += size
		}
	}
	conf := h265.EncodeConfig(sets[0], sets[1], sets[2])
	if conf == nil {
		return nil, errors.New("mp4: missing H265 parameter sets")
	}
	return conf, nil
}

// ISO 14496-1 descriptors have variable-length (1 to 4 byte) sizes. It returns the
// decoder's object type indication and its specific info, either of which may be absent.
func audioConfig(data []byte, depth int) (byte, []byte, error) {
	if depth > 3 {
		return 0, nil, errInvalidMP4
	}
	for len(data) > 0 {
		tag := data[0]
		data = data[1:]
		n := 0
		done := false
		for i := 0; i < 4 && len(data) > 0; i++ {
			v := data[0]
			data = data[1:]
			n = n<<7 | int(v&127)
			if v&128 == 0 {
				done = true
				break
			}
		}
		if !done || n > len(data) {
			return 0, nil, errInvalidMP4
		}
		body := data[:n]
		data = data[n:]
		skip := 0
		var objectType byte
		switch tag {
		case 5:
			return 0, body, nil
		case 3:
			if len(body) < 3 {
				return 0, nil, errInvalidMP4
			}
			flags := body[2]
			skip = 3
			if flags&128 != 0 {
				skip += 2
			}
			if flags&64 != 0 {
				if skip >= len(body) {
					return 0, nil, errInvalidMP4
				}
				skip += 1 + int(body[skip])
			}
			if flags&32 != 0 {
				skip += 2
			}
		case 4:
			skip = 13
			if len(body) > 0 {
				objectType = body[0]
			}
		default:
			continue
		}
		if skip > len(body) {
			return 0, nil, errInvalidMP4
		}
		inner, conf, err := audioConfig(body[skip:], depth+1)
		if err != nil {
			return 0, nil, err
		}
		if inner != 0 {
			objectType = inner
		}
		if conf != nil || objectType != 0 {
			return objectType, conf, nil
		}
	}
	return 0, nil, nil
}

func normalizeNALs(data []byte, length, minSize int) ([]byte, error) {
	if length == 0 {
		return data, nil
	}
	var out []byte
	for p := 0; p < len(data); {
		if len(data)-p < length {
			return nil, errors.New("mp4: truncated NAL length")
		}
		n := uint32(0)
		for _, v := range data[p : p+length] {
			n = n<<8 | uint32(v)
		}
		p += length
		if n < uint32(minSize) || uint64(n) > uint64(len(data)-p) {
			return nil, errors.New("mp4: invalid NAL size")
		}
		if length != 4 {
			if len(out)+4+int(n) > 64<<20 {
				return nil, errors.New("mp4: normalized sample exceeds size limit")
			}
			out = binary.BigEndian.AppendUint32(out, n)
			out = append(out, data[p:p+int(n)]...)
		}
		p += int(n)
	}
	if length == 4 {
		return data, nil
	}
	return out, nil
}

// editLeadIn is how long a track's edit list holds it back before its first sample, in
// its own timescale: the leading empty edits, less where the edit after them starts in the
// media (ffmpeg pairs an empty edit with a media start to cancel a B-frame delay). It
// applies to fragments as to the movie's own tables. A start beyond the lead-in (a trim)
// and other edits are ignored, as they always were here.
func editLeadIn(data []byte, trak box, movieScale, scale uint32) uint64 {
	edts, err := child(data, trak, "edts")
	if err != nil || movieScale == 0 {
		return 0
	}
	elst, err := child(data, edts, "elst")
	if err != nil {
		return 0
	}
	r := fields{data: elst.data}
	version := r.u32() >> 24
	count := r.u32()
	var lead, start uint64
	for i := uint32(0); i < count && i < 16 && r.err == nil; i++ {
		var duration uint64
		var media int64
		if version == 1 {
			duration, media = r.u64(), int64(r.u64())
		} else {
			duration, media = uint64(r.u32()), int64(int32(r.u32()))
		}
		rate := r.u32()
		if r.err != nil {
			break
		}
		if media != -1 {
			if media > 0 && rate == 1<<16 {
				start = uint64(media)
			}
			break
		}
		lead += duration
	}
	if lead > 24*60*60*uint64(movieScale) {
		return 0
	}
	ticks, ok := rescaleTime(lead, movieScale, scale)
	if !ok || ticks <= start {
		return 0
	}
	return ticks - start
}

// simpleOpus reports whether an Opus sample entry's dOps describes one or two channels with
// channel mapping family 0 and no output gain.
func simpleOpus(data []byte, entry box) bool {
	cs, err := boxes(data, entry.payload+28, entry.end)
	if err != nil {
		return false
	}
	for _, c := range cs {
		if c.name == "dOps" {
			// Version, OutputChannelCount, PreSkip, InputSampleRate, OutputGain, ChannelMappingFamily.
			// The muxer writes no gain, so a track that needs one is dropped, not played
			// at the wrong level.
			return len(c.data) >= 11 && c.data[1] >= 1 && c.data[1] <= 2 && c.data[8] == 0 && c.data[9] == 0 && c.data[10] == 0
		}
	}
	return false
}

// unsupportedVideo names a video codec of the movie it cannot play when no video track can
// be played, or is empty.
func unsupportedVideo(tracks map[uint32]*track) string {
	var unsupported string
	for _, t := range tracks {
		if t.codec != nil && t.codec.Kind() == core.KindVideo {
			return ""
		}
		if t.unsupported != "" {
			unsupported = t.unsupported
		}
	}
	return unsupported
}

// soundLayout reads a sound sample entry's channels and rate, from the QuickTime version 2
// fields when it has them (more than two channels, or rates over 65535 Hz).
func soundLayout(data []byte) (channels, rate uint32) {
	if binary.BigEndian.Uint16(data[8:]) == 2 {
		if len(data) < 44 {
			return 0, 0
		}
		r := math.Float64frombits(binary.BigEndian.Uint64(data[32:]))
		if r < 1 || r > 1<<20 || r != math.Trunc(r) {
			return 0, 0
		}
		return binary.BigEndian.Uint32(data[40:]), uint32(r)
	}
	return uint32(binary.BigEndian.Uint16(data[16:])), uint32(binary.BigEndian.Uint16(data[24:]))
}

func flacRate(rate uint32) bool {
	switch rate {
	case 8000, 16000, 22050, 24000, 32000, 44100, 48000, 96000:
		return true
	}
	return false
}
