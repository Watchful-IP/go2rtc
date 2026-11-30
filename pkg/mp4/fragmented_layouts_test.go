package mp4

import (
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
	}{
		{"absolute base offsets", "h264", []string{"-c", "copy", "-movflags", "frag_keyframe+empty_moov"}, false, 0},
		{"separate moof per track", "h264", []string{"-c", "copy", "-movflags", "frag_keyframe+empty_moov+separate_moof"}, false, 0},
		{"implicit base offsets", "h264", []string{"-c", "copy", "-movflags", "frag_keyframe+empty_moov+omit_tfhd_offset"}, false, 0},
		{"first fragment in moov", "h264", []string{"-c", "copy", "-movflags", "frag_keyframe"}, false, 0},
		{"fragment per frame", "h264", []string{"-c", "copy", "-movflags", "frag_every_frame+empty_moov+default_base_moof"}, false, 0.001},
		{"fragments not on keyframes", "h264", []string{"-c", "copy", "-movflags", "empty_moov+default_base_moof", "-frag_duration", "250000"}, false, 0},
		{"cmaf", "h264", []string{"-c", "copy", "-movflags", "cmaf"}, true, 0},
		{"global sidx", "h264", []string{"-c", "copy", "-movflags", frag + "+global_sidx"}, false, 0},
		{"negative composition offsets", "h264", []string{"-c", "copy", "-movflags", frag + "+negative_cts_offsets"}, true, 0},
		{"avc3", "h264", []string{"-c", "copy", "-tag:v", "avc3", "-movflags", frag}, false, 0},
		{"64-bit decode times", "h264", []string{"-c", "copy", "-output_ts_offset", "1800000000", "-movflags", frag}, false, 0},
		{"video only", "h265", []string{"-c", "copy", "-an", "-movflags", frag}, false, 0},
		{"audio only", "h264", []string{"-c", "copy", "-vn", "-movflags", "empty_moov+default_base_moof", "-frag_duration", "500000"}, false, 0},
		{"smooth streaming", "h265", []string{"-c", "copy", "-f", "ismv"}, false, 0},
		{"smooth streaming with B-frames", "h264", []string{"-c", "copy", "-f", "ismv"}, false, 0},
		{"smooth streaming with AAC priming", "h264", []string{"-c:v", "copy", "-c:a", "aac", "-f", "ismv"}, false, 0},
		{"G.711 A-law", "h264", []string{"-c:v", "copy", "-c:a", "pcm_alaw", "-ar", "8000", "-f", "mov", "-movflags", frag}, false, 0},
		{"G.711 µ-law", "h264", []string{"-c:v", "copy", "-c:a", "pcm_mulaw", "-ar", "8000", "-f", "mov", "-movflags", frag}, false, 0},
		{"Opus", "h265", []string{"-c:v", "copy", "-c:a", "libopus", "-movflags", frag}, false, 0},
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
			compareWithFFprobe(t, path, starts, tc.slack)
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
func compareWithFFprobe(t *testing.T, path, starts string, slack float64) {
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
			require.InDelta(t, float64(want[i].pts-want[i].dts)*timeBase, float64(have[i].offset)/clock, tick, "%s packet %d composition offset", s.CodecName, i)
		}
		first[name] = float64(have[0].decode+uint64(have[0].offset)) / clock
	}
	if len(first) == 2 {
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
