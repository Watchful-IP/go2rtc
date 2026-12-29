package mp4

import (
	"testing"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"
)

const second = 90000

func muxedTimes(t *testing.T, codec *core.Codec, start uint32, gaps ...uint32) (starts []uint64, end uint64) {
	m := &Muxer{}
	m.AddTrack(codec)
	d := &Demuxer{tracks: map[uint32]*track{1: {codec: codec, scale: codec.ClockRate, description: 1}}}
	stamp := start
	for _, gap := range append([]uint32{0}, gaps...) {
		stamp += gap
		samples, err := d.Demux(m.GetPayload(0, &rtp.Packet{Header: rtp.Header{Timestamp: stamp}, Payload: []byte{0, 0, 0, 1, 0x65}}))
		require.NoError(t, err)
		require.Len(t, samples, 1)
		starts = append(starts, samples[0].DecodeTime)
		end = samples[0].DecodeTime + uint64(samples[0].Duration)
	}
	return starts, end
}

func video(name string) *core.Codec {
	return &core.Codec{Name: name, ClockRate: second}
}

func TestACameraOfOneFrameASecondKeepsRealTime(t *testing.T) {
	jitter := []uint32{second, second - 900, second + 900, second, second + 900, second - 900}
	var gaps []uint32
	var total uint64
	for i := 0; i < 120; i++ {
		gaps = append(gaps, jitter[i%len(jitter)])
		total += uint64(jitter[i%len(jitter)])
	}
	for _, codec := range []string{core.CodecH264, core.CodecH265} {
		_, end := muxedTimes(t, video(codec), 1<<31, gaps...)
		require.InDelta(t, total, end, second/100, codec)
	}
}

func TestAFrameGapOfSeveralSecondsIsKept(t *testing.T) {
	_, end := muxedTimes(t, video(core.CodecH264), 1<<31, 3600, 4*second, 3600)
	require.InDelta(t, 4*second+7200, end, second/100)
}

func TestAFrameGapIsKeptAcrossTheClockWrapping(t *testing.T) {
	_, end := muxedTimes(t, video(core.CodecH264), 1<<32-1000, 2*second)
	require.InDelta(t, 2*second, end, second/100)
}

func TestAResetOrBackwardsSourceClockAddsNoTime(t *testing.T) {
	for name, jump := range map[string]uint32{"reset": 1 << 30, "backwards": 1<<32 - 3600, "repeated": 0, "outage": 11 * second} {
		_, end := muxedTimes(t, video(core.CodecH264), 1<<31, 3600, jump, 3600)
		require.InDelta(t, 7200, end, 300, name)
	}
}

func TestAViewerJoiningEarlyInAStreamStartsAtZero(t *testing.T) {
	starts, _ := muxedTimes(t, video(core.CodecH264), 5*second, 3600, 3600)
	require.InDelta(t, 0, starts[1], 100)

	m := &Muxer{}
	m.AddTrack(video(core.CodecH264))
	m.GetPayload(0, &rtp.Packet{Header: rtp.Header{Timestamp: 1 << 31}, Payload: []byte{0, 0, 0, 1, 0x65}})
	m.Reset()
	m.GetPayload(0, &rtp.Packet{Header: rtp.Header{Timestamp: 5 * second}, Payload: []byte{0, 0, 0, 1, 0x65}})
	require.Less(t, m.dts[0], uint64(100))
}

func TestAnAudioGapIsStillClosed(t *testing.T) {
	_, end := muxedTimes(t, &core.Codec{Name: core.CodecPCMA, ClockRate: 8000}, 1<<31, 160, 3*8000, 160)
	require.InDelta(t, 320, end, 30)
}
