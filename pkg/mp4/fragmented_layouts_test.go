package mp4

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/stretchr/testify/require"
)

// Optional: every fragmented layout ffmpeg writes, streamed through the reader and checked
// packet by packet against ffprobe (payload, decode time and composition offset on each
// track's clock, and the offset between tracks).
func TestFragmentedLayoutsAgainstFFprobe(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err = exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	frag := "frag_keyframe+empty_moov+default_base_moof"
	for _, tc := range []struct {
		name, source string
		args         []string
		// Where tracks start: the source, as ffprobe ignores Smooth Streaming's tfxd; or the
		// output, when ffmpeg's own rewrite moves them (negative composition offsets
		// without an edit list).
		startsInOutput bool
		// Slack on decode times: ffmpeg's frag_every_frame repeats a DTS, which comes out
		// moved apart by a tick of the source clock.
		slack float64
		// Composition offsets aren't compared: a negative one first seen after the opening
		// fragment presents the rest of the track later than ffprobe, which looks ahead.
		looseCTS bool
	}{
		{"absolute base offsets", "h264", []string{"-c", "copy", "-movflags", "frag_keyframe+empty_moov"}, false, 0, false},
		{"separate moof per track", "h264", []string{"-c", "copy", "-movflags", "frag_keyframe+empty_moov+separate_moof"}, false, 0, false},
		{"implicit base offsets", "h264", []string{"-c", "copy", "-movflags", "frag_keyframe+empty_moov+omit_tfhd_offset"}, false, 0, false},
		{"first fragment in moov", "h264", []string{"-c", "copy", "-movflags", "frag_keyframe"}, false, 0, false},
		{"fragment per frame", "h264", []string{"-c", "copy", "-movflags", "frag_every_frame+empty_moov+default_base_moof"}, false, 0.001, false},
		{"fragments not on keyframes", "h264", []string{"-c", "copy", "-movflags", "empty_moov+default_base_moof", "-frag_duration", "250000"}, false, 0, false},
		{"cmaf", "h264", []string{"-c", "copy", "-movflags", "cmaf"}, true, 0, false},
		{"global sidx", "h264", []string{"-c", "copy", "-movflags", frag + "+global_sidx"}, false, 0, false},
		{"negative composition offsets", "h264", []string{"-c", "copy", "-movflags", frag + "+negative_cts_offsets"}, true, 0, false},
		{"negative composition offsets, fragment per frame", "h264", []string{"-c", "copy", "-movflags", "frag_every_frame+empty_moov+default_base_moof+negative_cts_offsets"}, true, 0.001, true},
		{"delay_moov (an empty edit and a media start)", "h264", []string{"-c", "copy", "-movflags", "frag_keyframe+empty_moov+default_base_moof+delay_moov"}, false, 0, false},
		{"QuickTime MOV with AAC (esds inside wave)", "h264", []string{"-c", "copy", "-f", "mov", "-movflags", "frag_keyframe+empty_moov"}, false, 0, false},
		{"QuickTime MOV with MP3 (.mp3 entry)", "h264", []string{"-c:v", "copy", "-c:a", "libmp3lame", "-f", "mov", "-movflags", frag}, false, 0, false},
		{"avc3", "h264", []string{"-c", "copy", "-tag:v", "avc3", "-movflags", frag}, false, 0, false},
		{"64-bit decode times", "h264", []string{"-c", "copy", "-output_ts_offset", "1800000000", "-movflags", frag}, false, 0, false},
		{"video only", "h265", []string{"-c", "copy", "-an", "-movflags", frag}, false, 0, false},
		{"audio only", "h264", []string{"-c", "copy", "-vn", "-movflags", "empty_moov+default_base_moof", "-frag_duration", "500000"}, false, 0, false},
		{"smooth streaming", "h265", []string{"-c", "copy", "-f", "ismv"}, false, 0, false},
		{"smooth streaming with B-frames", "h264", []string{"-c", "copy", "-f", "ismv"}, false, 0, false},
		{"smooth streaming with AAC priming", "h264", []string{"-c:v", "copy", "-c:a", "aac", "-f", "ismv"}, false, 0, false},
		{"G.711 A-law", "h264", []string{"-c:v", "copy", "-c:a", "pcm_alaw", "-ar", "8000", "-f", "mov", "-movflags", frag}, false, 0, false},
		{"G.711 µ-law", "h264", []string{"-c:v", "copy", "-c:a", "pcm_mulaw", "-ar", "8000", "-f", "mov", "-movflags", frag}, false, 0, false},
		{"Opus", "h265", []string{"-c:v", "copy", "-c:a", "libopus", "-movflags", frag}, false, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "out.mp4")
			args := append([]string{"-v", "error", "-y", "-i", "testdata/" + tc.source + ".mp4"}, tc.args...)
			if out, err := exec.Command(ffmpeg, append(args, path)...).CombinedOutput(); err != nil {
				t.Skipf("this ffmpeg cannot write it: %s", out)
			}
			starts := "testdata/" + tc.source + ".mp4"
			if tc.startsInOutput {
				starts = path
			}
			compareWithFFprobe(t, path, starts, tc.slack, tc.looseCTS)
		})
	}
	t.Run("two periods with the first fragment in each moov", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "period.mp4")
		out, err := exec.Command(ffmpeg, "-v", "error", "-y", "-i", "testdata/h264.mp4", "-c", "copy", "-movflags", "frag_keyframe", path).CombinedOutput()
		require.NoError(t, err, string(out))
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		played := func(data []byte) map[string]int {
			p := openStream(t, data, true)
			got := record(t, p)
			require.ErrorIs(t, p.Start(), io.EOF)
			return counts(got)
		}
		once := played(data)
		require.Equal(t, map[string]int{core.CodecH264: 2 * once[core.CodecH264], core.CodecAAC: 2 * once[core.CodecAAC]}, played(append(append([]byte{}, data...), data...)))
	})
	t.Run("negative composition offsets, first fragment in moov", func(t *testing.T) {
		// ffprobe moves only the moov's samples earlier by the largest negative offset,
		// leaving a hole before the first moof; the decode times ffmpeg wrote run on
		// without one, a frame every 0.1 s.
		path := filepath.Join(t.TempDir(), "out.mp4")
		out, err := exec.Command(ffmpeg, "-v", "error", "-y", "-i", "testdata/h264.mp4", "-c", "copy", "-movflags", "frag_keyframe+negative_cts_offsets", path).CombinedOutput()
		require.NoError(t, err, string(out))
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		p := openStream(t, data, true)
		got := record(t, p)
		require.ErrorIs(t, p.Start(), io.EOF)
		video := got[core.CodecH264]
		require.Len(t, video, 11)
		for i := 1; i < len(video); i++ {
			require.Equal(t, uint64(9000), video[i].DecodeTime-video[i-1].DecodeTime, "frame %d", i)
		}
	})
	t.Run("two smooth streaming periods back to back", func(t *testing.T) {
		// Each track in its own moof, the audio of each period ahead of its video.
		path := filepath.Join(t.TempDir(), "period.mp4")
		out, err := exec.Command(ffmpeg, "-v", "error", "-y", "-i", "testdata/h264.mp4", "-c", "copy", "-f", "ismv", path).CombinedOutput()
		require.NoError(t, err, string(out))
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		p := openStream(t, append(append([]byte{}, data...), data...), true)
		got := record(t, p)
		require.ErrorIs(t, p.Start(), io.EOF)
		requireIncreasing(t, got)
		require.Len(t, got[core.CodecH264], 22)
	})
	t.Run("progressive file with Opus keeps its video", func(t *testing.T) {
		// ffmpeg's Opus has a priming edit the file reader cannot play: the track is left
		// out, as it was before Opus was read, and the video still plays.
		path := filepath.Join(t.TempDir(), "opus.mp4")
		out, err := exec.Command(ffmpeg, "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=128x96:rate=10", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
			"-t", "1", "-c:v", "libx264", "-preset", "ultrafast", "-bf", "0", "-c:a", "libopus", path).CombinedOutput()
		if err != nil {
			t.Skipf("this ffmpeg cannot write it: %s", out)
		}
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		p, err := OpenFile(bytes.NewReader(data), int64(len(data)))
		require.NoError(t, err)
		defer p.Stop()
		require.NotEmpty(t, p.Medias)
		require.Equal(t, core.CodecH264, p.Medias[0].Codecs[0].Name)
	})
	t.Run("long progressive file with G.711 keeps its video", func(t *testing.T) {
		// QuickTime G.711 counts every byte as a sample: 130 s is over the file reader's
		// sample budget, so the track is left out of files as it always was.
		path := filepath.Join(t.TempDir(), "alaw.mov")
		out, err := exec.Command(ffmpeg, "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=64x48:rate=5", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=8000",
			"-t", "130", "-c:v", "libx264", "-preset", "ultrafast", "-bf", "0", "-c:a", "pcm_alaw", "-f", "mov", path).CombinedOutput()
		if err != nil {
			t.Skipf("this ffmpeg cannot write it: %s", out)
		}
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		p, err := OpenFile(bytes.NewReader(data), int64(len(data)))
		require.NoError(t, err)
		defer p.Stop()
		require.Len(t, p.Medias, 1)
		require.Equal(t, core.CodecH264, p.Medias[0].Codecs[0].Name)
	})
	t.Run("G.711 with the first fragment in the moov", func(t *testing.T) {
		// QuickTime tables hold a G.711 sample per byte: the opening audio is read whole,
		// in packets of at most 1024 bytes, and the video plays whole.
		path := filepath.Join(t.TempDir(), "alaw.mov")
		out, err := exec.Command(ffmpeg, "-v", "error", "-y", "-i", "testdata/h264.mp4", "-c:v", "copy", "-c:a", "pcm_alaw", "-ar", "8000", "-f", "mov", "-movflags", "frag_keyframe", path).CombinedOutput()
		require.NoError(t, err, string(out))
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		p := openStream(t, data, true)
		var bytes, largest int
		media := p.Medias[1]
		require.Equal(t, core.CodecPCMA, media.Codecs[0].Name)
		r, err := p.GetTrack(media, media.Codecs[0])
		require.NoError(t, err)
		r.Input = func(packet *core.Packet) { bytes += len(packet.Payload); largest = max(largest, len(packet.Payload)) }
		video := p.Medias[0]
		vr, err := p.GetTrack(video, video.Codecs[0])
		require.NoError(t, err)
		frames := 0
		vr.Input = func(*core.Packet) { frames++ }
		require.ErrorIs(t, p.Start(), io.EOF)
		require.Equal(t, 11, frames)
		b, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a", "-show_entries", "packet=size", "-of", "csv=p=0", path).Output()
		require.NoError(t, err)
		want := 0
		for _, line := range strings.Fields(string(b)) {
			var n int
			_, _ = fmt.Sscan(line, &n)
			want += n
		}
		require.Equal(t, want, bytes, "every byte of the audio, the opening fragment's included")
		require.LessOrEqual(t, largest, 1024)
	})
	t.Run("ffmpeg HLS fMP4 init and segments", func(t *testing.T) {
		// The hls muxer pairs an empty edit with a media start for B-frames; tracks start
		// where they did in the source.
		dir := t.TempDir()
		source, err := filepath.Abs("testdata/h264.mp4")
		require.NoError(t, err)
		cmd := exec.Command(ffmpeg, "-v", "error", "-y", "-i", source, "-c", "copy", "-f", "hls", "-hls_segment_type", "fmp4",
			"-hls_flags", "single_file", "-hls_time", "1", "-hls_segment_filename", "all.m4s", "index.m3u8")
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		// A single file holds the init and every segment, as a stream would.
		compareWithFFprobe(t, filepath.Join(dir, "all.m4s"), "testdata/h264.mp4", 0, false)
	})
	t.Run("stereo G.711 through stream.mp4 keeps its length", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "stereo.mov")
		out, err := exec.Command(ffmpeg, "-v", "error", "-y", "-i", "testdata/h264.mp4", "-c:v", "copy", "-c:a", "pcm_alaw", "-ar", "8000", "-ac", "2", "-f", "mov",
			"-movflags", "frag_keyframe+empty_moov+default_base_moof", path).CombinedOutput()
		require.NoError(t, err, string(out))
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		p := openStream(t, data, true)
		consumer := NewConsumer(nil)
		defer consumer.Stop()
		for _, media := range p.GetMedias() {
			codec := media.Codecs[0]
			track, err := p.GetTrack(media, codec)
			require.NoError(t, err)
			require.NoError(t, consumer.AddTrack(media, codec, track))
		}
		var output bytes.Buffer
		var mu sync.Mutex
		writer := writerFunc(func(b []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return output.Write(b) })
		written := make(chan struct{})
		go func() { defer close(written); _, _ = consumer.WriteTo(writer) }()
		require.ErrorIs(t, p.Start(), io.EOF)
		// Drain the senders before closing the writer.
		for _, sender := range consumer.Senders {
			sender.Close()
			sender.Wait()
		}
		require.NoError(t, consumer.Stop())
		<-written
		remux := filepath.Join(t.TempDir(), "remux.mp4")
		mu.Lock()
		require.NoError(t, os.WriteFile(remux, output.Bytes(), 0600))
		mu.Unlock()
		duration := func(path string) float64 {
			b, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a", "-show_entries", "stream=duration", "-of", "csv=p=0", path).Output()
			require.NoError(t, err)
			var d float64
			_, err = fmt.Sscan(strings.TrimSpace(string(b)), &d)
			require.NoError(t, err, string(b))
			return d
		}
		require.InDelta(t, duration(path), duration(remux), 0.05, "the audio lasts as long as the source's")
	})
	t.Run("2 fps H.264 with B-frames", func(t *testing.T) {
		// Composition offsets past 16 bits of the 90 kHz clock.
		path := filepath.Join(t.TempDir(), "slow.mp4")
		out, err := exec.Command(ffmpeg, "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=64x48:rate=2", "-t", "6",
			"-c:v", "libx264", "-preset", "ultrafast", "-bf", "3", "-g", "6", "-movflags", frag, path).CombinedOutput()
		if err != nil {
			t.Skipf("this ffmpeg cannot write it: %s", out)
		}
		compareWithFFprobe(t, path, path, 0, false)
	})
	t.Run("QuickTime version 2 G.711", func(t *testing.T) {
		probe := func(args ...string) []*core.Media {
			path := filepath.Join(t.TempDir(), "v2.mov")
			out, err := exec.Command(ffmpeg, append(append([]string{"-v", "error", "-y", "-i", "testdata/h264.mp4", "-c:v", "copy", "-c:a", "pcm_alaw"}, args...), "-f", "mov", "-movflags", frag, path)...).CombinedOutput()
			require.NoError(t, err, string(out))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			return openStream(t, data, true).Medias
		}
		medias := probe("-ar", "96000", "-ac", "1")
		require.Len(t, medias, 2)
		require.Equal(t, &core.Codec{Name: core.CodecPCMA, ClockRate: 96000, Channels: 1}, medias[1].Codecs[0], "the version 2 rate, not its placeholder")
		require.Len(t, probe("-ar", "8000", "-ac", "3"), 1, "three channels drop the track, not the video")
	})
	t.Run("audio-only QuickTime MP3", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "mp3.mov")
		out, err := exec.Command(ffmpeg, "-v", "error", "-y", "-i", "testdata/h264.mp4", "-vn", "-c:a", "libmp3lame", "-f", "mov", "-movflags", frag, path).CombinedOutput()
		if err != nil {
			t.Skipf("this ffmpeg cannot write it: %s", out)
		}
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		p := openStream(t, data, true)
		require.Equal(t, core.CodecMP3, p.Medias[0].Codecs[0].Name)
	})
	t.Run("progressive MOV with MP3 keeps its video", func(t *testing.T) {
		// libmp3lame's priming edit trims its start, which the file reader cannot play.
		path := filepath.Join(t.TempDir(), "mp3.mov")
		out, err := exec.Command(ffmpeg, "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=64x48:rate=10", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100",
			"-t", "1", "-c:v", "libx264", "-preset", "ultrafast", "-bf", "0", "-c:a", "libmp3lame", "-f", "mov", path).CombinedOutput()
		if err != nil {
			t.Skipf("this ffmpeg cannot write it: %s", out)
		}
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		p, err := OpenFile(bytes.NewReader(data), int64(len(data)))
		require.NoError(t, err)
		defer p.Stop()
		require.Equal(t, core.CodecH264, p.Medias[0].Codecs[0].Name)
	})
	t.Run("unsupported video is refused, not dropped", func(t *testing.T) {
		for _, codec := range []string{"mpeg4", "mjpeg"} {
			path := filepath.Join(t.TempDir(), codec+".mp4")
			out, err := exec.Command(ffmpeg, "-v", "error", "-y", "-i", "testdata/h264.mp4", "-c:v", codec, "-c:a", "copy", "-movflags", frag, path).CombinedOutput()
			require.NoError(t, err, string(out))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			_, err = OpenResponse(stream(t, data), true)
			require.ErrorContains(t, err, "requires ffmpeg", codec)
		}
	})
}

// compareWithFFprobe also checks the offset between the tracks' first presentation times
// against the file starts.
func compareWithFFprobe(t *testing.T, path, starts string, slack float64, looseCTS bool) {
	t.Helper()
	var oracle struct {
		Packets []struct {
			StreamIndex int    `json:"stream_index"`
			DTS         *int64 `json:"dts"`
			PTS         *int64 `json:"pts"`
			DataHash    string `json:"data_hash"`
		}
		Streams []struct {
			Index     int
			TimeBase  string `json:"time_base"`
			CodecName string `json:"codec_name"`
		}
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-show_packets", "-show_streams", "-show_data_hash", "sha256",
		"-show_entries", "packet=stream_index,dts,pts,data_hash:stream=index,time_base,codec_name", "-of", "json", path).Output()
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(out, &oracle))
	data, err := os.ReadFile(path)
	require.NoError(t, err)

	p := openStream(t, data, true)
	type packet struct {
		decode uint64
		offset uint32
		hash   string
	}
	got := map[string][]packet{}
	clocks := map[string]uint32{}
	for _, media := range p.GetMedias() {
		codec := media.Codecs[0]
		clocks[codec.Name] = codec.ClockRate
		r, err := p.GetTrack(media, codec)
		require.NoError(t, err)
		name := codec.Name
		r.Input = func(pkt *core.Packet) {
			timing, _ := core.GetSampleTiming(pkt)
			hash := sha256.Sum256(pkt.Payload)
			got[name] = append(got[name], packet{timing.DecodeTime, timing.CompositionOffset, hex.EncodeToString(hash[:])})
		}
	}
	require.ErrorIs(t, p.Start(), io.EOF)

	names := map[string]string{"h264": core.CodecH264, "hevc": core.CodecH265, "aac": core.CodecAAC, "mp3": core.CodecMP3,
		"pcm_alaw": core.CodecPCMA, "pcm_mulaw": core.CodecPCMU, "opus": core.CodecOpus}
	first := map[string]float64{}
	for _, s := range oracle.Streams {
		name := names[s.CodecName]
		require.NotEmpty(t, name, "unexpected stream %s", s.CodecName)
		base, ok := new(big.Rat).SetString(s.TimeBase)
		require.True(t, ok)
		timeBase, _ := base.Float64()
		have := got[name]
		var want []struct {
			dts, pts int64
			hash     string
		}
		for _, op := range oracle.Packets {
			if op.StreamIndex != s.Index || op.DTS == nil {
				continue
			}
			pts := *op.DTS
			if op.PTS != nil {
				pts = *op.PTS
			}
			want = append(want, struct {
				dts, pts int64
				hash     string
			}{*op.DTS, pts, strings.TrimPrefix(strings.ToLower(op.DataHash), "sha256:")})
		}
		require.Len(t, have, len(want), s.CodecName)
		clock := float64(clocks[name])
		tick := max(1.01/clock+1e-9, slack)
		for i := range want {
			require.Equal(t, want[i].hash, have[i].hash, "%s packet %d payload", s.CodecName, i)
			require.InDelta(t, float64(want[i].dts-want[0].dts)*timeBase, float64(have[i].decode-have[0].decode)/clock, tick, "%s packet %d decode time", s.CodecName, i)
			if !looseCTS {
				require.InDelta(t, float64(want[i].pts-want[i].dts)*timeBase, float64(have[i].offset)/clock, tick, "%s packet %d composition offset", s.CodecName, i)
			}
		}
		first[name] = float64(have[0].decode+uint64(have[0].offset)) / clock
	}
	if len(first) == 2 && !looseCTS {
		oracle := map[string]float64{}
		out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "packet=stream_index,pts_time:stream=index,codec_name", "-of", "json", starts).Output()
		require.NoError(t, err)
		var probe struct {
			Packets []struct {
				StreamIndex int    `json:"stream_index"`
				PTS         string `json:"pts_time"`
			}
			Streams []struct {
				Index     int
				CodecName string `json:"codec_name"`
			}
		}
		require.NoError(t, json.Unmarshal(out, &probe))
		for _, s := range probe.Streams {
			for _, p := range probe.Packets {
				if p.StreamIndex == s.Index {
					var at float64
					_, _ = fmt.Sscan(p.PTS, &at)
					if v, ok := oracle[names[s.CodecName]]; !ok || at < v {
						oracle[names[s.CodecName]] = at
					}
				}
			}
		}
		var gotGap, wantGap []float64
		for name := range first {
			gotGap = append(gotGap, first[name])
			wantGap = append(wantGap, oracle[name])
		}
		// AAC priming before zero starts at zero instead, up to one frame late.
		require.InDelta(t, wantGap[0]-wantGap[1], gotGap[0]-gotGap[1], 0.025, "offset between tracks")
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }
