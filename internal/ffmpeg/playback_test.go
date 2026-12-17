package ffmpeg

import (
	"testing"

	"github.com/AlexxIT/go2rtc/pkg/ffmpeg"
	"github.com/stretchr/testify/require"
)

func TestParseArgsHTTPPlayback(t *testing.T) {
	origHTTP := defaults["http"]
	origPlayback := defaults["http/playback"]
	origVer := verAV
	t.Cleanup(func() {
		defaults["http"] = origHTTP
		defaults["http/playback"] = origPlayback
		verAV = origVer
	})

	// Simulate production go2rtc.yaml where live HTTP carries -re for HLS pacing.
	defaults["http"] = "-re -fflags nobuffer -flags low_delay -i {input}"
	verAV = ffmpeg.Version90

	// Live HTTPS keeps the live template (with -re) and -tls_verify 0.
	live := parseArgs("https://example.com/live.mp4#video=copy")
	require.Equal(
		t,
		"ffmpeg -hide_banner -tls_verify 0 -re -fflags nobuffer -flags low_delay -i https://example.com/live.mp4 -c:v copy -an -user_agent ffmpeg/go2rtc -rtsp_transport tcp -f rtsp {output}",
		live.String(),
	)

	// Recorded HTTPS (#playback) selects http/playback (no -re, no nobuffer) and keeps -tls_verify 0.
	pb := parseArgs("https://example.com/clip.mp4#video=copy#playback")
	require.Equal(
		t,
		"ffmpeg -hide_banner -tls_verify 0 -i https://example.com/clip.mp4 -c:v copy -an -user_agent ffmpeg/go2rtc -rtsp_transport tcp -f rtsp {output}",
		pb.String(),
	)

	// Plain HTTP #playback has no -tls_verify 0 and no -re.
	pbHTTP := parseArgs("http://example.com/clip.mp4#video=copy#playback")
	require.Equal(
		t,
		"ffmpeg -hide_banner -i http://example.com/clip.mp4 -c:v copy -an -user_agent ffmpeg/go2rtc -rtsp_transport tcp -f rtsp {output}",
		pbHTTP.String(),
	)

	// Explicit #input= override wins over http/playback.
	override := parseArgs("https://example.com/clip.mp4#input=http#video=copy#playback")
	require.Equal(
		t,
		"ffmpeg -hide_banner -tls_verify 0 -re -fflags nobuffer -flags low_delay -i https://example.com/clip.mp4 -c:v copy -an -user_agent ffmpeg/go2rtc -rtsp_transport tcp -f rtsp {output}",
		override.String(),
	)
}
