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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/tcp"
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
	ids map[*core.Codec]uint32
	// deadline closes the body if opening finds nothing playable in time.
	deadline *time.Timer
	// receivers maps track IDs to the tracks asked for, under tracksMu, which GetTrack
	// also holds while it adds one.
	tracksMu  sync.Mutex
	stopped   bool
	ended     bool
	receivers map[uint32]*core.Receiver
	// clocks are the tracks' codec clocks, taken before the reading goroutine owns dem.
	clocks map[uint32]uint32
	first  Batch
	// tracks counts the medias; batches carries what the reading goroutine reads, one
	// fragment ahead of the timeline; pending is what reading on past the first batch
	// found: a new period, or the end.
	tracks   int
	batches  chan fragmentResult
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
	// The open deadline starts before sniffing: a source that trickles its initialization
	// must not hold the opening either. A progressive file leaves it for the file reader's
	// own limits.
	deadline := time.AfterFunc(openTimeout, func() { _ = body.Close() })
	if !sniff(r, res) {
		if !deadline.Stop() {
			_ = body.Close()
			return nil, errors.New("mp4: no playable fragment in time")
		}
		res.Body = readCloser{r, body}
		return OpenFileResponse(res)
	}
	p, err := openFragmented(r, body, playback, deadline)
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

// openTimeout: a stream that sends nothing playable for this long after it is asked fails
// to open.
var openTimeout = 30 * time.Second

// sniffWait bounds how long a file that can be read by byte range waits on its full GET
// before being read that way, as it was before fragmented streams were sniffed.
var sniffWait = 5 * time.Second

func sniff(r *bufio.Reader, res *http.Response) bool {
	if res.ContentLength <= 0 || res.ContentLength > 64<<30 || !strings.EqualFold(res.Header.Get("Accept-Ranges"), "bytes") {
		return sniffFragmented(r)
	}
	done := make(chan bool, 1)
	go func() { done <- sniffFragmented(r) }()
	timer := time.NewTimer(sniffWait)
	defer timer.Stop()
	select {
	case fragmented := <-done:
		return fragmented
	case <-timer.C:
	}
	// The full GET is slow: look at the file's start by range as well, and take whichever
	// answers first. Only a range probe that finds a progressive file sends it to
	// OpenFileResponse's range reader, which never reads r: the abandoned peek ends when
	// it closes the body. A fragmented stream, or a probe that fails, waits for the body.
	probe := make(chan bool, 1)
	go func() {
		fragmented, ok := rangeSniff(res)
		if ok && !fragmented {
			probe <- false
		}
	}()
	select {
	case fragmented := <-done:
		return fragmented
	case <-probe:
		return false
	}
}

// rangeSniff reports whether the first megabyte of a file, fetched by range, starts a
// fragmented MP4; ok is false when it could not be fetched.
func rangeSniff(res *http.Response) (fragmented, ok bool) {
	ctx, cancel := context.WithTimeout(res.Request.Context(), 15*time.Second)
	defer cancel()
	req := res.Request.Clone(ctx)
	req.Header = res.Request.Header.Clone()
	// The file reader's own block size, no further than the file's end, as it asks.
	size := int64(rangeBlock)
	if res.ContentLength > 0 {
		size = min(size, res.ContentLength)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", size-1))
	req.Header.Set("Accept-Encoding", "identity")
	head, err := tcp.Do(req)
	if err != nil {
		return false, false
	}
	defer head.Body.Close()
	if head.StatusCode != http.StatusPartialContent || !strings.HasPrefix(head.Header.Get("Content-Range"), "bytes 0-") {
		return false, false
	}
	// Decided as soon as a deciding box arrives; a short answer that ends before one
	// decides nothing.
	return sniffBoxes(bufio.NewReaderSize(io.LimitReader(head.Body, size), rangeBlock))
}

// sniffFragmented peeks at the top-level boxes without consuming them. A fragmented
// stream's moov is small and has mvex; a progressive file's moov holds its sample tables,
// so one too large to peek is progressive. styp, sidx, emsg and prft can lead either.
func sniffFragmented(r *bufio.Reader) bool {
	fragmented, _ := sniffBoxes(r)
	return fragmented
}

// sniffBoxes also reports whether the boxes it saw decide the question, rather than the
// data running out first.
func sniffBoxes(r *bufio.Reader) (fragmented, decided bool) {
	for off, count := 0, 0; count < 16; count++ {
		header, err := r.Peek(off + 16)
		if err != nil && len(header) < off+8 {
			return false, false
		}
		size := uint64(binary.BigEndian.Uint32(header[off:]))
		if size == 1 {
			if len(header) < off+16 {
				return false, false
			}
			size = binary.BigEndian.Uint64(header[off+8:])
		}
		if size < 8 || size > uint64(r.Size()-off) {
			// Malformed, or a box too large to peek: a progressive file's sample tables.
			return false, true
		}
		switch string(header[off+4 : off+8]) {
		case "moof":
			return true, true
		case "mdat":
			return false, true
		case "moov":
			data, err := r.Peek(off + int(size))
			if err != nil {
				return false, false
			}
			bs, err := boxes(data, off, off+int(size))
			if err != nil || len(bs) != 1 {
				return false, true
			}
			_, err = child(data, bs[0], "mvex")
			return err == nil, true
		}
		off += int(size)
	}
	return false, false
}

// OpenFragmented reads the initialization and first fragment before returning, so a
// stream it cannot read fails here rather than once started. It takes ownership of body.
func OpenFragmented(r *bufio.Reader, body io.Closer, playback bool) (*FragmentedProducer, error) {
	return openFragmented(r, body, playback, time.AfterFunc(openTimeout, func() { _ = body.Close() }))
}

// openFragmented: a source that keeps sending but never anything playable must not hold
// the stream's opening forever; deadline closes body unless the first playable batch
// stops it first.
func openFragmented(r *bufio.Reader, body io.Closer, playback bool, deadline *time.Timer) (*FragmentedProducer, error) {
	ctx, cancel := context.WithCancel(context.Background())
	p := &FragmentedProducer{r: r, body: body, playback: playback, ctx: ctx, cancel: cancel, deadline: deadline}
	medias, err := p.open()
	p.deadline.Stop()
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
			// A video codec it cannot play fails the stream rather than leave it audio
			// only, so the caller can fall back to ffmpeg (MPEG-4 Part 2, MJPEG).
			if name := unsupportedVideo(p.dem.tracks); name != "" {
				return nil, fmt.Errorf("mp4: unsupported video codec %q requires ffmpeg", name)
			}
			p.clocks = p.dem.clocks()
			p.ids = make(map[*core.Codec]uint32, len(medias))
			for _, media := range medias {
				p.ids[media.Codecs[0]] = p.dem.GetTrackID(media.Codecs[0])
			}
			if hasMovieSamples(data) {
				if p.first, err = p.movieBatch(data); err != nil {
					return nil, err
				}
				if len(p.first.Samples) > 0 {
					return medias, p.startReading(len(medias))
				}
			}
			if p.first, err = p.next(); err != nil {
				if errors.Is(err, io.EOF) {
					return nil, errors.New("mp4: stream ended before its first fragment")
				}
				return nil, err
			}
			return medias, p.startReading(len(medias))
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

// startReading starts the goroutine that reads ahead, then gathers the opening fragments.
func (p *FragmentedProducer) startReading(tracks int) error {
	if !p.deadline.Stop() {
		return errors.New("mp4: no playable fragment in time")
	}
	p.tracks = tracks
	p.batches = make(chan fragmentResult)
	p.reading.Add(1)
	go func() {
		defer p.reading.Done()
		for {
			batch, err := p.next()
			select {
			case <-p.ctx.Done():
				return
			case p.batches <- fragmentResult{batch, err}:
			}
			if err != nil {
				return
			}
		}
	}()
	p.pending = p.gather(&p.first)
	return nil
}

// gather merges the fragments after a period's first into it until it has every track. A
// stream that puts each track in its own moof (Smooth Streaming, separate_moof, Nx Witness)
// starts each period at the earliest first sample of any track, which need not be in its
// first fragment: an AAC track starts before video that is held back for B-frames. A track
// that sends nothing (audio declared but muted) holds a period back by at most a second of
// media, two seconds of waiting, eight fragments or 16 MB; a read still under way then is
// the next batch. It returns what ended the period early: a new period, or the end.
func (p *FragmentedProducer) gather(b *Batch) *fragmentResult {
	start := earliest(b.Samples)
	ids := make(map[uint32]bool)
	size := 0
	add := func(samples []Sample) {
		for _, s := range samples {
			ids[s.TrackID] = true
			size += len(s.Packet.Payload)
		}
	}
	add(b.Samples)
	wait := time.NewTimer(2 * time.Second)
	defer wait.Stop()
	for fragments := 0; len(ids) < p.tracks && fragments < 8 && size < 16<<20; fragments++ {
		select {
		case <-wait.C:
			return nil
		case <-p.ctx.Done():
			return nil
		case result := <-p.batches:
			if result.err != nil || result.batch.Discontinuity {
				return &result
			}
			b.Samples = append(b.Samples, result.batch.Samples...)
			add(result.batch.Samples)
			if earliest(result.batch.Samples)-start >= time.Second {
				return nil
			}
		}
	}
	return nil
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
			// A moof may spread its samples over several mdats (a track in each), with
			// other boxes between them.
			for extra := 0; errors.Is(err, errSampleOutsideMdat) && extra < 8; extra++ {
				name, size, headerErr := p.header()
				if headerErr != nil || name == "moof" || name == "moov" || uint64(len(data))+size > maxFragment {
					break
				}
				box, boxErr := p.box(size, maxFragment)
				if boxErr != nil {
					return Batch{}, boxErr
				}
				data = append(data, box...)
				samples, err = p.dem.DemuxAt(data, start-p.origin)
			}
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
	p.tracksMu.Lock()
	defer p.tracksMu.Unlock()
	if p.stopped {
		return nil, errors.New("mp4: stream stopped")
	}
	if p.ended {
		// A finished recording has nothing more to give a new track.
		return nil, errors.New("mp4: recording ended")
	}
	for _, r := range p.Receivers {
		if r.Codec == codec {
			return r, nil
		}
	}
	r, err := p.Connection.GetTrack(media, codec)
	if err != nil {
		return nil, err
	}
	if p.playback {
		// A recording holds its consumers back rather than drop frames.
		r.Lossless = true
	}
	// A track asked for while the stream runs (a second viewer wanting audio) is found by
	// the next packet of it.
	if p.receivers == nil {
		p.receivers = make(map[uint32]*core.Receiver)
	}
	p.receivers[p.ids[codec]] = r
	return r, nil
}

func (p *FragmentedProducer) receiver(trackID uint32) *core.Receiver {
	p.tracksMu.Lock()
	defer p.tracksMu.Unlock()
	return p.receivers[trackID]
}

// IsFinite: a recording is read once; a live stream that ends is reconnected.
func (p *FragmentedProducer) IsFinite() bool { return p.playback }

func (p *FragmentedProducer) Start() (err error) {
	timeline := newTimeline(p.clocks, p.ID)
	timeline.Pace = !p.playback
	timeline.Wait = p.wait
	timeline.Write = func(trackID uint32, packet *core.Packet) {
		p.Recv += len(packet.Payload)
		if r := p.receiver(trackID); r != nil {
			r.WriteRTP(packet)
		}
	}
	defer func() {
		p.close()
		p.reading.Wait()
		if p.playback {
			// A recording's end is its tracks' end, for consumers that play it directly
			// rather than through a stream.
			p.endTracks(result(err))
		}
	}()
	batch, pending := p.first, p.pending
	p.first, p.pending = Batch{}, nil
	for {
		if err := timeline.Push(batch); err != nil {
			return err
		}
		var result fragmentResult
		if pending != nil {
			result, pending = *pending, nil
		} else {
			select {
			case <-p.ctx.Done():
				return p.ctx.Err()
			case result = <-p.batches:
			}
		}
		if result.err != nil {
			return result.err
		}
		batch = result.batch
		if batch.Discontinuity {
			pending = p.gather(&batch)
		} else if !p.playback && p.tracks > 1 {
			pending = p.overlap(&batch)
		}
	}
}

// overlap merges into a live batch the fragments after it that start before it ends: a
// stream with a track per moof (Smooth Streaming, Nx Witness) would otherwise pace a whole
// video fragment before releasing the audio beside it. It waits a quarter second at most
// in all, so a silent track holds nothing back, and returns what did not belong.
func (p *FragmentedProducer) overlap(b *Batch) *fragmentResult {
	ids := make(map[uint32]bool)
	for _, s := range b.Samples {
		ids[s.TrackID] = true
	}
	if len(ids) >= p.tracks {
		// It has every track already (CMAF chunks): nothing to wait for.
		return nil
	}
	end := latest(b.Samples)
	// A quarter second for all of them together, not each.
	wait := time.NewTimer(250 * time.Millisecond)
	defer wait.Stop()
	for i := 0; i < 4; i++ {
		select {
		case <-wait.C:
			return nil
		case <-p.ctx.Done():
			return nil
		case result := <-p.batches:
			if result.err != nil || result.batch.Discontinuity || earliest(result.batch.Samples) >= end {
				return &result
			}
			b.Samples = append(b.Samples, result.batch.Samples...)
		}
	}
	return nil
}

// latest is when the last of samples ends.
func latest(samples []Sample) time.Duration {
	var end time.Duration
	for _, s := range samples {
		at := s.DecodeTime + uint64(s.Duration)
		end = max(end, time.Duration(at/uint64(s.TimeScale))*time.Second+time.Duration(at%uint64(s.TimeScale))*time.Second/time.Duration(s.TimeScale))
	}
	return end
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
	if p.playback {
		// Wake lossless consumers before the graph closes, so Start is not left blocked.
		p.endTracks(context.Canceled)
	}
	p.close()
	// Under the lock GetTrack adds tracks under; none are added once it stops.
	p.tracksMu.Lock()
	defer p.tracksMu.Unlock()
	p.stopped = true
	return p.Connection.Stop()
}

func (p *FragmentedProducer) endTracks(err error) {
	p.tracksMu.Lock()
	p.ended = true
	receivers := append([]*core.Receiver(nil), p.Receivers...)
	p.tracksMu.Unlock()
	for _, r := range receivers {
		r.End(err)
	}
}

// result is a recording's end as its tracks see it: reaching the end is no error.
func result(err error) error {
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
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
