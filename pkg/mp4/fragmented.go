package mp4

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
)

const (
	maxInit       = 8 << 20
	maxFragment   = 64 << 20
	maxSkippedBox = 64 << 20
	// A stream that sends nothing for this long has stalled.
	streamIdle = 30 * time.Second
)

// FragmentedProducer reads a fragmented MP4 stream box by box as it arrives: an
// initialization moov, then moof+mdat fragments, skipping styp, sidx, emsg, prft and other
// boxes it does not need. Nothing is spooled or requested by range, so a live stream or a
// long recording costs one fragment of memory. A later moov is a discontinuity when its
// tracks are compatible and an error otherwise.
//
// A live stream is paced to real time and ends with io.EOF, for the caller to reconnect.
// A playback stream is a recording: it is finite, its tracks are lossless, and it is read
// as fast as its consumers take it, because a recording server can drop a reader that
// waits out real time (Nx Witness 6.0 does after 10–20 s).
type FragmentedProducer struct {
	core.Connection
	r    *bufio.Reader
	body io.Closer
	dem  *Demuxer
	// ids maps each media's codec to its track; a later compatible moov replaces dem, whose
	// codecs are not the ones the receivers hold.
	ids   map[*core.Codec]uint32
	first Batch
	// pending is what reading on past the first batch found: a new period, or the end.
	pending  *fragmentResult
	playback bool
	// pos counts the bytes read from the stream, and origin is where the file it is in
	// began (its ftyp): absolute data offsets count from there, so streams that are files
	// back to back still resolve.
	pos     uint64
	origin  uint64
	ctx     context.Context
	cancel  context.CancelFunc
	reading sync.WaitGroup
}

// OpenResponse reads an MP4 over HTTP. A fragmented MP4 (a moov with mvex, or a stream
// that starts with fragments) is read as a stream by FragmentedProducer; any other MP4 is
// a progressive file for OpenFileResponse. playback marks a fragmented stream as a
// recording rather than live; a progressive file is always finite.
func OpenResponse(res *http.Response, playback bool) (core.Producer, error) {
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, errors.New("mp4: HTTP status " + strconv.Itoa(res.StatusCode))
	}
	if enc := res.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
		res.Body.Close()
		return nil, errors.New("mp4: compressed HTTP file unsupported")
	}
	body := newIdleReader(res.Body, streamIdle)
	r := bufio.NewReaderSize(body, 1<<20)
	if !sniffFragmented(r) {
		res.Body = readCloser{r, body}
		return OpenFileResponse(res)
	}
	p, err := OpenFragmented(r, body, playback)
	if err != nil {
		return nil, err
	}
	p.RemoteAddr = res.Request.URL.Host
	return p, nil
}

type readCloser struct {
	io.Reader
	io.Closer
}

// sniffFragmented peeks at the top-level boxes without consuming them. A fragmented
// stream's moov is small and has mvex; a progressive file's moov holds its sample tables,
// so one too large to peek is progressive. styp, sidx, emsg and prft can lead either.
func sniffFragmented(r *bufio.Reader) bool {
	for off, count := 0, 0; count < 16; count++ {
		header, err := r.Peek(off + 16)
		if err != nil && len(header) < off+8 {
			return false
		}
		size := uint64(binary.BigEndian.Uint32(header[off:]))
		if size == 1 && len(header) >= off+16 {
			size = binary.BigEndian.Uint64(header[off+8:])
		}
		if size < 8 || size > uint64(r.Size()-off) {
			return false
		}
		switch string(header[off+4 : off+8]) {
		case "moof":
			return true
		case "mdat":
			return false
		case "moov":
			data, err := r.Peek(off + int(size))
			if err != nil {
				return false
			}
			bs, err := boxes(data, off, off+int(size))
			if err != nil || len(bs) != 1 {
				return false
			}
			_, err = child(data, bs[0], "mvex")
			return err == nil
		}
		off += int(size)
	}
	return false
}

// OpenFragmented reads the initialization and first fragment before returning, so a
// stream it cannot read fails here rather than once started. It takes ownership of body.
func OpenFragmented(r *bufio.Reader, body io.Closer, playback bool) (*FragmentedProducer, error) {
	ctx, cancel := context.WithCancel(context.Background())
	p := &FragmentedProducer{r: r, body: body, playback: playback, ctx: ctx, cancel: cancel}
	medias, err := p.open()
	if err != nil {
		p.close()
		return nil, err
	}
	p.Connection = core.Connection{ID: core.NewID(), FormatName: "mp4/fragmented", Medias: medias, Transport: body}
	return p, nil
}

func (p *FragmentedProducer) open() ([]*core.Media, error) {
	for {
		name, size, err := p.header()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, errors.New("mp4: stream ended before its initialization")
			}
			return nil, err
		}
		switch name {
		case "moov":
			data, err := p.box(size, maxInit)
			if err != nil {
				return nil, err
			}
			p.dem = &Demuxer{}
			medias, err := p.dem.Probe(data)
			if err != nil {
				return nil, err
			}
			p.ids = make(map[*core.Codec]uint32, len(medias))
			for _, media := range medias {
				p.ids[media.Codecs[0]] = p.dem.GetTrackID(media.Codecs[0])
			}
			if hasMovieSamples(data) {
				if p.first, err = p.movieBatch(data); err != nil {
					return nil, err
				}
				if len(p.first.Samples) > 0 {
					p.gather(len(medias))
					return medias, nil
				}
			}
			if p.first, err = p.next(); err != nil {
				if errors.Is(err, io.EOF) {
					return nil, errors.New("mp4: stream ended before its first fragment")
				}
				return nil, err
			}
			p.gather(len(medias))
			return medias, nil
		case "moof":
			return nil, errors.New("mp4: fragment before initialization")
		default:
			if name == "ftyp" {
				p.origin = p.pos
			}
			if err = p.skip(size); err != nil {
				return nil, err
			}
		}
	}
}

// gather reads on until the first batch has every track. A stream that puts each track in
// its own moof (Smooth Streaming, separate_moof, Nx Witness) starts its timeline at the
// earliest first sample of any track, which need not be in the first fragment: an AAC
// track starts before video that is held back for B-frames.
func (p *FragmentedProducer) gather(tracks int) {
	start := earliest(p.first.Samples)
	ids := make(map[uint32]bool)
	size := 0
	for _, s := range p.first.Samples {
		ids[s.TrackID] = true
		size += len(s.Packet.Payload)
	}
	// A track that sends nothing (audio declared but muted) holds a stream back by at most
	// a second of media, eight fragments or 16 MB, whichever comes first.
	for fragments := 0; len(ids) < tracks && fragments < 8 && size < 16<<20; fragments++ {
		batch, err := p.next()
		if err != nil || batch.Discontinuity {
			p.pending = &fragmentResult{batch, err}
			return
		}
		p.first.Samples = append(p.first.Samples, batch.Samples...)
		for _, s := range batch.Samples {
			ids[s.TrackID] = true
			size += len(s.Packet.Payload)
		}
		if earliest(batch.Samples)-start >= time.Second {
			return
		}
	}
}

func earliest(samples []Sample) time.Duration {
	first := time.Duration(math.MaxInt64)
	for _, s := range samples {
		at := time.Duration(s.DecodeTime/uint64(s.TimeScale))*time.Second + time.Duration(s.DecodeTime%uint64(s.TimeScale))*time.Second/time.Duration(s.TimeScale)
		first = min(first, at)
	}
	return first
}

// movieBatch reads the samples a moov lists in its own tables from the mdat after it.
func (p *FragmentedProducer) movieBatch(moov []byte) (Batch, error) {
	for {
		name, size, err := p.header()
		if err != nil {
			return Batch{}, truncated(err)
		}
		switch name {
		case "mdat":
			pos := p.pos
			data, err := p.box(size, maxFragment)
			if err != nil {
				return Batch{}, err
			}
			samples, err := p.dem.movieSamples(moov, data, pos-p.origin)
			return Batch{Samples: samples}, err
		case "moof", "moov":
			// Its data is not where a stream can reach it; start at the first fragment.
			return Batch{}, nil
		default:
			if err = p.skip(size); err != nil {
				return Batch{}, err
			}
		}
	}
}

// next reads up to and including the next fragment with supported samples.
func (p *FragmentedProducer) next() (Batch, error) {
	var discontinuity bool
	for {
		name, size, err := p.header()
		if err != nil {
			return Batch{}, err
		}
		switch name {
		case "moov":
			data, err := p.box(size, maxInit)
			if err != nil {
				return Batch{}, err
			}
			next := &Demuxer{}
			if _, err = next.Probe(data); err != nil {
				return Batch{}, err
			}
			if !p.dem.Compatible(next) {
				return Batch{}, errors.New("mp4: track configuration changed; reconnect required")
			}
			p.dem = next
			discontinuity = true
			if hasMovieSamples(data) {
				batch, err := p.movieBatch(data)
				if err != nil {
					return Batch{}, err
				}
				if len(batch.Samples) > 0 {
					batch.Discontinuity = true
					return batch, nil
				}
			}
		case "moof":
			start := p.pos
			data, err := p.fragment(size)
			if err != nil {
				return Batch{}, err
			}
			samples, err := p.dem.DemuxAt(data, start-p.origin)
			if errors.Is(err, errNoSupportedSamples) {
				// A fragment of a track it cannot play, such as an unsupported audio codec.
				continue
			}
			if err != nil {
				return Batch{}, err
			}
			return Batch{Samples: samples, Discontinuity: discontinuity}, nil
		default:
			if name == "ftyp" {
				p.origin = p.pos
			}
			if err = p.skip(size); err != nil {
				return Batch{}, err
			}
		}
	}
}

// header reads the next box header, leaving the reader at the start of the box; it
// returns io.EOF only at a box boundary.
func (p *FragmentedProducer) header() (string, uint64, error) {
	header, err := p.r.Peek(8)
	if err != nil {
		if errors.Is(err, io.EOF) && len(header) == 0 {
			return "", 0, io.EOF
		}
		return "", 0, truncated(err)
	}
	size := uint64(binary.BigEndian.Uint32(header))
	name := string(header[4:8])
	if size == 1 {
		if header, err = p.r.Peek(16); err != nil {
			return "", 0, truncated(err)
		}
		size = binary.BigEndian.Uint64(header[8:])
		if size < 16 {
			return "", 0, errInvalidMP4
		}
	} else if size == 0 {
		return "", 0, fmt.Errorf("mp4: unbounded %s box in a stream", name)
	} else if size < 8 {
		return "", 0, errInvalidMP4
	}
	return name, size, nil
}

func (p *FragmentedProducer) box(size, limit uint64) ([]byte, error) {
	if size > limit {
		return nil, errors.New("mp4: box exceeds size limit")
	}
	// Grow with what arrives rather than trusting the header's size up front.
	var buf bytes.Buffer
	buf.Grow(int(min(size, 1<<20)))
	n, err := buf.ReadFrom(io.LimitReader(p.r, int64(size)))
	if err != nil {
		return nil, truncated(err)
	}
	if uint64(n) != size {
		return nil, truncated(io.ErrUnexpectedEOF)
	}
	p.pos += size
	return buf.Bytes(), nil
}

func (p *FragmentedProducer) skip(size uint64) error {
	if size > maxSkippedBox {
		return errors.New("mp4: box exceeds size limit")
	}
	if _, err := p.r.Discard(int(size)); err != nil {
		return truncated(err)
	}
	p.pos += size
	return nil
}

// fragment reads a moof and the boxes after it up to its mdat, keeping them contiguous
// because sample offsets are relative to the moof.
func (p *FragmentedProducer) fragment(size uint64) ([]byte, error) {
	data, err := p.box(size, maxFragment)
	if err != nil {
		return nil, err
	}
	for {
		name, size, err := p.header()
		if err != nil {
			return nil, truncated(err)
		}
		if name == "moof" || name == "moov" {
			return nil, errors.New("mp4: fragment without media data")
		}
		if uint64(len(data))+size > maxFragment {
			return nil, errors.New("mp4: fragment exceeds size limit")
		}
		box, err := p.box(size, maxFragment)
		if err != nil {
			return nil, err
		}
		data = append(data, box...)
		if name == "mdat" {
			return data, nil
		}
	}
}

func truncated(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return errors.New("mp4: truncated fragment")
	}
	return err
}

func (p *FragmentedProducer) GetTrack(media *core.Media, codec *core.Codec) (*core.Receiver, error) {
	for _, r := range p.Receivers {
		if r.Codec == codec {
			return r, nil
		}
	}
	r, err := p.Connection.GetTrack(media, codec)
	if err == nil && p.playback {
		// A recording holds its consumers back rather than drop frames.
		r.Lossless = true
	}
	return r, err
}

// IsFinite: a recording is read once; a live stream that ends is reconnected.
func (p *FragmentedProducer) IsFinite() bool { return p.playback }

func (p *FragmentedProducer) Start() error {
	receivers := make(map[uint32]*core.Receiver)
	for _, r := range p.Receivers {
		receivers[p.ids[r.Codec]] = r
	}
	timeline := NewTimeline(p.dem, p.ID)
	timeline.Pace = !p.playback
	timeline.Wait = p.wait
	timeline.Write = func(trackID uint32, packet *core.Packet) {
		p.Recv += len(packet.Payload)
		if r := receivers[trackID]; r != nil {
			r.WriteRTP(packet)
		}
	}
	// One fragment is prefetched while the current one is written, and no more.
	next := make(chan fragmentResult)
	p.reading.Add(1)
	go func() {
		defer p.reading.Done()
		for {
			batch, err := p.next()
			select {
			case <-p.ctx.Done():
				return
			case next <- fragmentResult{batch, err}:
			}
			if err != nil {
				return
			}
		}
	}()
	defer func() { p.close(); p.reading.Wait() }()
	batch, pending := p.first, p.pending
	p.first, p.pending = Batch{}, nil
	for {
		if err := timeline.Push(batch); err != nil {
			return err
		}
		if pending != nil {
			if pending.err != nil {
				return pending.err
			}
			batch, pending = pending.batch, nil
			continue
		}
		select {
		case <-p.ctx.Done():
			return p.ctx.Err()
		case result := <-next:
			if result.err != nil {
				return result.err
			}
			batch = result.batch
		}
	}
}

type fragmentResult struct {
	batch Batch
	err   error
}

func (p *FragmentedProducer) wait(d time.Duration) error {
	if d <= 0 {
		return p.ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-p.ctx.Done():
		return p.ctx.Err()
	}
}

func (p *FragmentedProducer) close() {
	p.cancel()
	_ = p.body.Close()
}

func (p *FragmentedProducer) Stop() error {
	p.close()
	return p.Connection.Stop()
}

// idleReader closes a stream that sends nothing for too long. Only time spent inside Read
// counts, so consumers holding a lossless reader back are not mistaken for a stall.
type idleReader struct {
	io.ReadCloser
	idle    time.Duration
	timer   *time.Timer
	stalled atomic.Bool
}

func newIdleReader(rc io.ReadCloser, idle time.Duration) *idleReader {
	r := &idleReader{ReadCloser: rc, idle: idle}
	r.timer = time.AfterFunc(time.Hour, func() {
		r.stalled.Store(true)
		_ = rc.Close()
	})
	r.timer.Stop()
	return r
}

func (r *idleReader) Read(b []byte) (int, error) {
	r.timer.Reset(r.idle)
	n, err := r.ReadCloser.Read(b)
	r.timer.Stop()
	if err != nil && r.stalled.Load() {
		err = errors.New("mp4: stream stalled")
	}
	return n, err
}

func (r *idleReader) Close() error {
	r.timer.Stop()
	return r.ReadCloser.Close()
}
