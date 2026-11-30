package hls

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"sync"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/mp4"
	"github.com/AlexxIT/go2rtc/pkg/mpegts"
)

func OpenURL(u *url.URL, body io.ReadCloser) (core.Producer, error) {
	req, err := http.NewRequest("GET", u.String(), nil)
	if err != nil {
		body.Close()
		return nil, err
	}
	return open(req, body, false)
}

// OpenResponse preserves request headers and the final redirected playlist URL.
func OpenResponse(res *http.Response) (core.Producer, error) {
	return open(res.Request, res.Body, false)
}

// OpenPlayback reads a recording rather than a live stream: from its first segment, to its
// ENDLIST or until the playlist stops growing, with gaps in the recording kept as gaps in
// the timestamps rather than waited out or closed up.
func OpenPlayback(res *http.Response) (core.Producer, error) {
	return open(res.Request, res.Body, true)
}

func open(req *http.Request, body io.ReadCloser, playback bool) (core.Producer, error) {
	rd, err := newReader(req, body, playback)
	if err != nil {
		return nil, err
	}
	seg, data, err := rd.nextSegment()
	if err != nil {
		rd.Close()
		return nil, err
	}
	if seg.init.uri == "" {
		if data[0] != 0x47 {
			rd.Close()
			return nil, errors.New("hls: non-TS segment without EXT-X-MAP")
		}
		rd.buf = data
		prod, err := mpegts.Open(rd)
		if err != nil {
			rd.Close()
			return nil, err
		}
		prod.FormatName = "hls/mpegts"
		prod.RemoteAddr = req.URL.Host
		return prod, nil
	}
	init, err := rd.initialization(seg)
	if err != nil {
		rd.Close()
		return nil, err
	}
	dem := &mp4.Demuxer{}
	medias, err := dem.Probe(init)
	if err != nil {
		rd.Close()
		return nil, err
	}
	samples, err := dem.DemuxAt(data, uint64(max(seg.offset, 0)))
	if err != nil {
		rd.Close()
		return nil, err
	}
	// Track IDs hold across compatible inits; the codecs the receivers hold are this init's.
	ids := make(map[*core.Codec]uint32)
	for _, media := range medias {
		for _, codec := range media.Codecs {
			ids[codec] = dem.GetTrackID(codec)
		}
	}
	return &Producer{Connection: core.Connection{ID: core.NewID(), FormatName: "hls/fmp4", RemoteAddr: req.URL.Host, Medias: medias, Transport: rd}, rd: rd, dem: dem, ids: ids, first: samples, segment: seg}, nil
}

type Producer struct {
	core.Connection
	rd *reader
	// dem is owned by the reading goroutine once Start runs; ids maps each media's codec to
	// its track, taken from the first init, since a later init's codecs are not the ones
	// the receivers hold.
	dem *mp4.Demuxer
	ids map[*core.Codec]uint32
	// receivers maps track IDs to the tracks asked for, under tracksMu, which GetTrack also
	// holds while it adds one, so a track asked for while the stream runs gets its packets.
	tracksMu  sync.Mutex
	receivers map[uint32]*core.Receiver
	first     []mp4.Sample
	segment   segment
}

func (p *Producer) GetTrack(media *core.Media, codec *core.Codec) (*core.Receiver, error) {
	p.tracksMu.Lock()
	defer p.tracksMu.Unlock()
	r, err := p.Connection.GetTrack(media, codec)
	if err != nil {
		return nil, err
	}
	if p.receivers == nil {
		p.receivers = make(map[uint32]*core.Receiver)
	}
	if id, ok := p.ids[codec]; ok {
		p.receivers[id] = r
	}
	return r, nil
}

func (p *Producer) receiver(trackID uint32) *core.Receiver {
	p.tracksMu.Lock()
	defer p.tracksMu.Unlock()
	return p.receivers[trackID]
}

func (p *Producer) Stop() error {
	p.tracksMu.Lock()
	defer p.tracksMu.Unlock()
	return p.Connection.Stop()
}

func (p *Producer) Start() error {
	timeline := mp4.NewTimeline(p.dem, p.ID)
	timeline.Pace = true
	timeline.Playback = p.rd.playback
	timeline.Wait = p.rd.wait
	timeline.Write = func(trackID uint32, packet *core.Packet) {
		p.Recv += len(packet.Payload)
		if r := p.receiver(trackID); r != nil {
			r.WriteRTP(packet)
		}
	}
	batch := mp4.Batch{Samples: p.first, ProgramTime: p.segment.programTime}
	p.first = nil
	next := make(chan sampleBatch)
	finished := make(chan struct{})
	go func() { defer close(finished); p.readSegments(next) }()
	defer func() { p.rd.Close(); <-finished }()
	for {
		if err := timeline.Push(batch); err != nil {
			return err
		}
		select {
		case <-p.rd.ctx.Done():
			return p.rd.ctx.Err()
		case next := <-next:
			if next.err != nil {
				return next.err
			}
			batch = next.Batch
		}
	}
}

type sampleBatch struct {
	mp4.Batch
	err error
}

// One segment is prefetched while the current one is paced. The unbuffered
// handoff bounds memory and prevents narrow live playlists outrunning playback.
func (p *Producer) readSegments(out chan<- sampleBatch) {
	for {
		batch := p.readSegment()
		select {
		case <-p.rd.ctx.Done():
			return
		case out <- batch:
		}
		if batch.err != nil {
			return
		}
	}
}

func (p *Producer) readSegment() sampleBatch {
	seg, data, err := p.rd.nextSegment()
	if err != nil {
		return sampleBatch{err: err}
	}
	discontinuity := seg.discontinuity != p.segment.discontinuity
	if discontinuity {
		p.rd.init = resource{}
	}
	if discontinuity || seg.init != p.segment.init || seg.initKey != p.segment.initKey {
		init, err := p.rd.initialization(seg)
		if err != nil {
			return sampleBatch{err: err}
		}
		next := &mp4.Demuxer{}
		if _, err = next.Probe(init); err != nil {
			return sampleBatch{err: err}
		}
		if !p.dem.Compatible(next) {
			return sampleBatch{err: errors.New("hls: track configuration changed; reconnect required")}
		}
		if !discontinuity {
			// The same period under a new init URL: its timing goes on where it was.
			next.Continue(p.dem)
		}
		p.dem = next
	}
	p.segment = seg
	// A byte range of a single-file recording may give absolute data offsets.
	samples, err := p.dem.DemuxAt(data, uint64(max(seg.offset, 0)))
	return sampleBatch{mp4.Batch{Samples: samples, Discontinuity: discontinuity, ProgramTime: seg.programTime, GapBefore: seg.gapBefore}, err}
}
