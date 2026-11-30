package hls

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/stretchr/testify/require"
)

func mp4Fixture(t *testing.T, name string) ([]byte, []byte) {
	t.Helper()
	b, err := os.ReadFile("../mp4/testdata/" + name + ".mp4")
	require.NoError(t, err)
	for p := 0; p+8 < len(b); {
		if string(b[p+4:p+8]) == "moof" {
			return b[:p], b[p:]
		}
		p += int(binary.BigEndian.Uint32(b[p:]))
	}
	t.Fatal("missing moof")
	return nil, nil
}

func encrypt(data, key, iv []byte) []byte {
	n := 16 - len(data)%16
	out := append(bytes.Clone(data), bytes.Repeat([]byte{byte(n)}, n)...)
	block, _ := aes.NewCipher(key)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, out)
	return out
}

func TestProducerNativeCodecsAndEncryption(t *testing.T) {
	for _, name := range []string{"h264", "h265"} {
		for _, encrypted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/encrypted=%v", name, encrypted), func(t *testing.T) {
				t.Parallel()
				init, segment := mp4Fixture(t, name)
				key := bytes.Repeat([]byte{0x19}, 16)
				iv := make([]byte, 16)
				iv[15] = 7
				manifest := "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:7\n"
				if encrypted {
					manifest += "#EXT-X-KEY:METHOD=AES-128,URI=\"key\",IV=0x7\n"
					init = encrypt(init, key, iv)
					segment = encrypt(segment, key, iv)
				}
				manifest += "#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:1.1,\nsegment.m4s\n#EXT-X-ENDLIST"
				var keyRequests atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/index":
						io.WriteString(w, manifest)
					case "/init.mp4":
						w.Write(init)
					case "/segment.m4s":
						w.Write(segment)
					case "/key":
						keyRequests.Add(1)
						w.Write(key)
					default:
						w.WriteHeader(404)
					}
				}))
				defer server.Close()
				res, err := http.Get(server.URL + "/index")
				require.NoError(t, err)
				prod, err := OpenResponse(res)
				require.NoError(t, err)
				defer prod.Stop()
				require.Equal(t, "hls/fmp4", prod.(*Producer).FormatName)
				var count int
				for _, media := range prod.GetMedias() {
					r, err := prod.GetTrack(media, media.Codecs[0])
					require.NoError(t, err)
					r.Input = func(packet *core.Packet) { count++; require.NotEmpty(t, packet.Payload) }
				}
				start := time.Now()
				require.ErrorIs(t, prod.Start(), io.EOF)
				require.GreaterOrEqual(t, count, 60)
				require.Greater(t, time.Since(start), 900*time.Millisecond)
				if encrypted {
					require.Equal(t, int32(2), keyRequests.Load())
				}
			})
		}
	}
}

func TestAESSequenceIVAndRotation(t *testing.T) {
	keys := [][]byte{bytes.Repeat([]byte{1}, 16), bytes.Repeat([]byte{2}, 16)}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index" {
			io.WriteString(w, "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:42\n#EXT-X-KEY:METHOD=AES-128,URI=\"key\"\n#EXTINF:1,\nfirst\n#EXTINF:1,\nsecond\n#EXT-X-ENDLIST")
			return
		}
		if r.URL.Path == "/key" {
			w.Write(keys[calls.Add(1)-1])
			return
		}
		idx := 0
		if r.URL.Path == "/second" {
			idx = 1
		}
		iv := make([]byte, 16)
		binary.BigEndian.PutUint64(iv[8:], uint64(42+idx))
		w.Write(encrypt([]byte("packet"), keys[idx], iv))
	}))
	defer server.Close()
	rd := openReader(t, server.URL+"/index")
	b, err := io.ReadAll(rd)
	require.NoError(t, err)
	require.Equal(t, "packetpacket", string(b))
	require.Equal(t, int32(2), calls.Load())
}

func TestAESRejectsInvalidCiphertext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(make([]byte, 16)) }))
	defer server.Close()
	req, _ := http.NewRequest("GET", server.URL, nil)
	rd, err := newReader(req, io.NopCloser(bytes.NewBufferString("#EXTM3U\n#EXT-X-ENDLIST")), false)
	require.NoError(t, err)
	defer rd.Close()
	for _, b := range [][]byte{{1}, make([]byte, 16)} {
		_, err = rd.decrypt(b, encryption{uri: server.URL}, 0)
		require.Error(t, err)
	}
}

func TestProducerStopInterruptsPacing(t *testing.T) {
	init, segment := mp4Fixture(t, "h264")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/init":
			w.Write(init)
		case "/seg":
			w.Write(segment)
		default:
			io.WriteString(w, "#EXTM3U\n#EXT-X-MAP:URI=\"init\"\n#EXTINF:1.1,\nseg\n#EXT-X-ENDLIST")
		}
	}))
	defer server.Close()
	res, err := http.Get(server.URL + "/index")
	require.NoError(t, err)
	p, err := OpenResponse(res)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- p.Start() }()
	require.NoError(t, p.Stop())
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("Stop did not interrupt pacing")
	}
}

func TestProducerDiscontinuityAndMapRefresh(t *testing.T) {
	init, segment := mp4Fixture(t, "h264")
	var inits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/init":
			inits.Add(1)
			w.Write(init)
		case "/seg":
			w.Write(segment)
		default:
			io.WriteString(w, "#EXTM3U\n#EXT-X-MAP:URI=\"init\"\n#EXTINF:1.1,\nseg\n#EXT-X-DISCONTINUITY\n#EXTINF:1.1,\nseg\n#EXT-X-ENDLIST")
		}
	}))
	defer server.Close()
	res, err := http.Get(server.URL + "/index")
	require.NoError(t, err)
	p, err := OpenResponse(res)
	require.NoError(t, err)
	defer p.Stop()
	media := p.GetMedias()[1]
	r, err := p.GetTrack(media, media.Codecs[0])
	require.NoError(t, err)
	count := 0
	var last uint32
	r.Input = func(packet *core.Packet) {
		if count > 0 {
			require.Greater(t, packet.Timestamp, last)
		}
		last = packet.Timestamp
		count++
	}
	require.ErrorIs(t, p.Start(), io.EOF)
	require.Equal(t, int32(2), inits.Load())
	require.Greater(t, count, 100)
}

func TestMPEGTSRegression(t *testing.T) {
	data, err := os.ReadFile("../mp4/testdata/h264.ts")
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/segment.ts" {
			w.Write(data)
			return
		}
		io.WriteString(w, "#EXTM3U\n#EXTINF:1.1,\nsegment.ts\n#EXT-X-ENDLIST")
	}))
	defer server.Close()
	res, err := http.Get(server.URL + "/index")
	require.NoError(t, err)
	p, err := OpenResponse(res)
	require.NoError(t, err)
	defer p.Stop()
	require.Len(t, p.GetMedias(), 2)
	count := 0
	for _, m := range p.GetMedias() {
		r, err := p.GetTrack(m, m.Codecs[0])
		require.NoError(t, err)
		r.Input = func(packet *core.Packet) { count++ }
	}
	require.ErrorIs(t, p.Start(), io.EOF)
	require.Greater(t, count, 10)
}

func TestProducerPrefetchOverlapsPlayback(t *testing.T) {
	init, segment := mp4Fixture(t, "h264")
	prefetched := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/init":
			w.Write(init)
		case "/first":
			w.Write(segment)
		case "/second":
			close(prefetched)
			w.Write(segment)
		default:
			io.WriteString(w, "#EXTM3U\n#EXT-X-MAP:URI=\"init\"\n#EXTINF:1.1,\nfirst\n#EXT-X-DISCONTINUITY\n#EXTINF:1.1,\nsecond\n#EXT-X-ENDLIST")
		}
	}))
	defer server.Close()
	res, err := http.Get(server.URL + "/index")
	require.NoError(t, err)
	p, err := OpenResponse(res)
	require.NoError(t, err)
	defer p.Stop()
	done := make(chan error, 1)
	go func() { done <- p.Start() }()
	select {
	case <-prefetched:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("next download waited for playback")
	}
	p.Stop()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("prefetch did not stop")
	}
}

func TestPlaybackKeepsAGapBetweenPeriodsWithoutWaitingItOut(t *testing.T) {
	init, segment := mp4Fixture(t, "h264")
	// A long gap, and one shorter than a segment, which must not be waited out either.
	for _, tc := range []struct{ target, resume string }{{"2", "20:23:30"}, {"10", "20:23:05"}} {
		t.Run(tc.resume, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/init":
					w.Write(init)
				case "/seg":
					w.Write(segment)
				default:
					io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:"+tc.target+"\n#EXT-X-MAP:URI=\"init\"\n#EXT-X-PROGRAM-DATE-TIME:2026-11-24T20:23:00Z\n#EXTINF:1.1,\nseg\n"+
						"#EXT-X-DISCONTINUITY\n#EXT-X-PROGRAM-DATE-TIME:2026-11-24T"+tc.resume+"Z\n#EXTINF:1.1,\nseg\n#EXT-X-ENDLIST")
				}
			}))
			defer server.Close()
			resume, _ := time.Parse(time.RFC3339, "2026-11-24T"+tc.resume+"Z")
			want := resume.Sub(time.Date(2026, 11, 24, 20, 23, 0, 0, time.UTC)) - 1100*time.Millisecond

			jump := func(open func(*http.Response) (core.Producer, error)) (time.Duration, time.Duration) {
				res, err := http.Get(server.URL + "/index")
				require.NoError(t, err)
				p, err := open(res)
				require.NoError(t, err)
				defer p.Stop()
				media := p.GetMedias()[1]
				clock := media.Codecs[0].ClockRate
				r, err := p.GetTrack(media, media.Codecs[0])
				require.NoError(t, err)
				var last, widest uint32
				first := true
				r.Input = func(packet *core.Packet) {
					if !first {
						widest = max(widest, packet.Timestamp-last)
					}
					first, last = false, packet.Timestamp
				}
				started := time.Now()
				require.ErrorIs(t, p.Start(), io.EOF)
				return time.Duration(widest) * time.Second / time.Duration(clock), time.Since(started)
			}

			gap, took := jump(OpenPlayback)
			require.InDelta(t, want.Seconds(), gap.Seconds(), 0.5, "the recording's next period starts when it was captured")
			require.Less(t, took, 3500*time.Millisecond, "the gap is not waited out")

			gap, _ = jump(OpenResponse)
			require.Less(t, gap, time.Second, "live closes the gap up, as before")
		})
	}
}

func TestPlaybackKeepsADeclaredGapAcrossADiscontinuity(t *testing.T) {
	// EXT-X-GAP segments with no PROGRAM-DATE-TIME, then a discontinuity: their EXTINF
	// is all that says how long the recording was missing.
	init, segment := mp4Fixture(t, "h264")
	for name, gap := range map[string]string{
		"discontinuity on the gap":    "#EXT-X-DISCONTINUITY\n#EXT-X-GAP\n#EXTINF:3,\ngap\n#EXT-X-GAP\n#EXTINF:2,\ngap\n#EXTINF:1.1,\nseg\n",
		"discontinuity after the gap": "#EXT-X-GAP\n#EXTINF:3,\ngap\n#EXT-X-GAP\n#EXTINF:2,\ngap\n#EXT-X-DISCONTINUITY\n#EXTINF:1.1,\nseg\n",
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/init":
					w.Write(init)
				case "/seg":
					w.Write(segment)
				default:
					io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MAP:URI=\"init\"\n#EXTINF:1.1,\nseg\n"+gap+"#EXT-X-ENDLIST")
				}
			}))
			defer server.Close()
			open := func(open func(*http.Response) (core.Producer, error)) (core.Producer, *core.Receiver, uint32) {
				res, err := http.Get(server.URL + "/index")
				require.NoError(t, err)
				p, err := open(res)
				require.NoError(t, err)
				media := p.GetMedias()[1]
				r, err := p.GetTrack(media, media.Codecs[0])
				require.NoError(t, err)
				return p, r, media.Codecs[0].ClockRate
			}

			p, r, clock := open(OpenPlayback)
			defer p.Stop()
			var last, widest uint32
			first := true
			r.Input = func(packet *core.Packet) {
				if !first {
					widest = max(widest, packet.Timestamp-last)
				}
				first, last = false, packet.Timestamp
			}
			started := time.Now()
			require.ErrorIs(t, p.Start(), io.EOF)
			jump := time.Duration(widest) * time.Second / time.Duration(clock)
			require.InDelta(t, 5, jump.Seconds(), 0.3, "the next period starts after the declared gap")
			require.Less(t, time.Since(started), 3500*time.Millisecond, "the gap is not waited out")

			live, _, _ := open(OpenResponse)
			defer live.Stop()
			require.ErrorContains(t, live.Start(), "segment gap", "live is unchanged")
		})
	}
}

func TestByteRangesOfASingleFileWithAbsoluteOffsets(t *testing.T) {
	// One file, fragments addressed by byte range, written by ffmpeg without
	// default_base_moof: each tfhd base is an offset into the whole file.
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	path := filepath.Join(t.TempDir(), "all.mp4")
	out, err := exec.Command(ffmpeg, "-v", "error", "-y", "-i", "../mp4/testdata/h264.mp4", "-c", "copy", "-movflags", "frag_keyframe+empty_moov", path).CombinedOutput()
	require.NoError(t, err, string(out))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	playlist := "#EXTM3U\n#EXT-X-TARGETDURATION:2\n"
	var moofs []int
	for p := 0; p+8 <= len(data); p += int(binary.BigEndian.Uint32(data[p:])) {
		switch string(data[p+4 : p+8]) {
		case "moov":
			playlist += fmt.Sprintf("#EXT-X-MAP:URI=\"all.mp4\",BYTERANGE=\"%d@0\"\n", p+int(binary.BigEndian.Uint32(data[p:])))
		case "moof":
			moofs = append(moofs, p)
		case "mfra":
			moofs = append(moofs, p)
		}
	}
	if string(data[moofs[len(moofs)-1]+4:moofs[len(moofs)-1]+8]) != "mfra" {
		moofs = append(moofs, len(data))
	}
	for i := 0; i+1 < len(moofs); i++ {
		playlist += fmt.Sprintf("#EXTINF:0.1,\n#EXT-X-BYTERANGE:%d@%d\nall.mp4\n", moofs[i+1]-moofs[i], moofs[i])
	}
	playlist += "#EXT-X-ENDLIST\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/all.mp4" {
			http.ServeContent(w, r, "all.mp4", time.Time{}, bytes.NewReader(data))
			return
		}
		io.WriteString(w, playlist)
	}))
	defer server.Close()
	res, err := http.Get(server.URL + "/index.m3u8")
	require.NoError(t, err)
	p, err := OpenPlayback(res)
	require.NoError(t, err, "the first segment's absolute offsets too")
	defer p.Stop()
	media := p.GetMedias()[0]
	r, err := p.GetTrack(media, media.Codecs[0])
	require.NoError(t, err)
	count := 0
	r.Input = func(*core.Packet) { count++ }
	require.ErrorIs(t, p.Start(), io.EOF)
	require.Equal(t, 11, count)
}

func TestInitRefreshedUnderANewURLKeepsTheTimeline(t *testing.T) {
	// CMAF with negative composition offsets whose EXT-X-MAP changes only its URL partway:
	// the same period, so decode times go on rather than restart their lift.
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	path := filepath.Join(t.TempDir(), "cmaf.mp4")
	out, err := exec.Command(ffmpeg, "-v", "error", "-y", "-i", "../mp4/testdata/h264.mp4", "-c", "copy", "-movflags", "frag_keyframe+empty_moov+default_base_moof+negative_cts_offsets", "-frag_duration", "300000", path).CombinedOutput()
	require.NoError(t, err, string(out))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var init []byte
	var fragments [][]byte
	for p := 0; p+8 <= len(data); {
		size := int(binary.BigEndian.Uint32(data[p:]))
		switch string(data[p+4 : p+8]) {
		case "moov":
			init = data[:p+size]
		case "moof":
			fragments = append(fragments, data[p:p+size])
		case "mdat":
			fragments[len(fragments)-1] = append(fragments[len(fragments)-1], data[p:p+size]...)
		}
		p += size
	}
	require.Greater(t, len(fragments), 2)
	playlist := "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MAP:URI=\"init?v=1\"\n"
	for i := range fragments {
		if i == len(fragments)/2 {
			playlist += "#EXT-X-MAP:URI=\"init?v=2\"\n"
		}
		playlist += fmt.Sprintf("#EXTINF:0.1,\nseg%d\n", i)
	}
	playlist += "#EXT-X-ENDLIST\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/init":
			w.Write(init)
		case strings.HasPrefix(r.URL.Path, "/seg"):
			var i int
			fmt.Sscanf(r.URL.Path, "/seg%d", &i)
			w.Write(fragments[i])
		default:
			io.WriteString(w, playlist)
		}
	}))
	defer server.Close()
	res, err := http.Get(server.URL + "/index")
	require.NoError(t, err)
	p, err := OpenPlayback(res)
	require.NoError(t, err)
	defer p.Stop()
	media := p.GetMedias()[0]
	r, err := p.GetTrack(media, media.Codecs[0])
	require.NoError(t, err)
	var last uint64
	frames := 0
	r.Input = func(packet *core.Packet) {
		timing, _ := core.GetSampleTiming(packet)
		if frames > 0 {
			require.Greater(t, timing.DecodeTime, last, "frame %d", frames)
		}
		last = timing.DecodeTime
		frames++
	}
	require.ErrorIs(t, p.Start(), io.EOF)
	require.Equal(t, 11, frames)
}

func TestATrackAskedForAfterStartGetsPackets(t *testing.T) {
	init, segment := mp4Fixture(t, "h264")
	reading, attached := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/init":
			w.Write(init)
		case "/first":
			w.Write(segment)
		case "/second":
			// Start is running: the next segment is being prefetched. It is held until the
			// viewer has joined, so all of it plays to the new track.
			close(reading)
			select {
			case <-attached:
			case <-r.Context().Done():
				return
			}
			w.Write(segment)
		default:
			io.WriteString(w, "#EXTM3U\n#EXT-X-MAP:URI=\"init\"\n#EXTINF:1.1,\nfirst\n#EXT-X-DISCONTINUITY\n#EXTINF:1.1,\nsecond\n#EXT-X-ENDLIST")
		}
	}))
	defer server.Close()
	res, err := http.Get(server.URL + "/index")
	require.NoError(t, err)
	p, err := OpenResponse(res)
	require.NoError(t, err)
	defer p.Stop()
	done := make(chan error, 1)
	go func() { done <- p.Start() }()
	select {
	case <-reading:
	case <-time.After(time.Second):
		t.Fatal("Start did not read on")
	}

	// A viewer joins the running stream.
	media := p.GetMedias()[0]
	r, err := p.GetTrack(media, media.Codecs[0])
	require.NoError(t, err)
	var count atomic.Int32
	s := core.NewSender(media, media.Codecs[0])
	s.Handler = func(*core.Packet) { count.Add(1) }
	s.HandleRTP(r)
	defer s.Close()
	close(attached)
	select {
	case err := <-done:
		require.ErrorIs(t, err, io.EOF)
	case <-time.After(5 * time.Second):
		t.Fatal("the stream did not end")
	}
	// Drain what the sender has queued before counting.
	s.Close()
	s.Wait()
	require.Greater(t, count.Load(), int32(10), "a track asked for after Start gets no packets until a reconnect")
}
