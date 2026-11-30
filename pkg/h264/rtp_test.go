package h264

import (
	"testing"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"
)

func TestRTPDepayFUA(t *testing.T) {
	// Create a FU-A fragment. The FU header contains the NAL unit
	// type and the Start (0x80) and End (0x40) bits.
	fu := func(seq uint16, ts uint32, header byte, data ...byte) *rtp.Packet {
		return &rtp.Packet{
			Header: rtp.Header{
				SequenceNumber: seq,
				Timestamp:      ts,
				Marker:         header&0x40 != 0,
			},
			Payload: append([]byte{0x60 | fuaNALUType, header}, data...),
		}
	}

	// Create a non-fragmented NAL unit.
	nal := func(seq uint16, ts uint32, marker bool, data ...byte) *rtp.Packet {
		return &rtp.Packet{
			Header: rtp.Header{
				SequenceNumber: seq,
				Timestamp:      ts,
				Marker:         marker,
			},
			Payload: data,
		}
	}

	tests := []struct {
		name    string
		packets []*rtp.Packet
		want    [][]byte
	}{
		{
			name: "valid_fragments",
			packets: []*rtp.Packet{
				fu(10, 100, 0x81, 0x11), // start
				fu(11, 100, 0x01, 0x22), // middle
				fu(12, 100, 0x41, 0x33), // end
			},
			want: [][]byte{
				{0, 0, 0, 4, 0x61, 0x11, 0x22, 0x33},
			},
		},
		{
			name: "missing_start",
			packets: []*rtp.Packet{
				// A consumer joins in the middle of an IDR.
				fu(10, 100, 0x05, 0x11),
				fu(11, 100, 0x45, 0x22),
			},
			want: nil,
		},
		{
			name: "missing_start_recovery",
			packets: []*rtp.Packet{
				// Ignore the incomplete IDR.
				fu(10, 100, 0x05, 0x11),
				fu(11, 100, 0x45, 0x22),

				// Accept the next complete NAL unit.
				fu(12, 200, 0x81, 0x33),
				fu(13, 200, 0x41, 0x44),
			},
			want: [][]byte{
				{0, 0, 0, 3, 0x61, 0x33, 0x44},
			},
		},
		{
			name: "missing_end",
			packets: []*rtp.Packet{
				fu(10, 100, 0x81, 0x11),

				// A new start must discard the unfinished NAL
				// even if sequence numbers are continuous.
				fu(11, 200, 0x81, 0x22),
				fu(12, 200, 0x41, 0x33),
			},
			want: [][]byte{
				{0, 0, 0, 3, 0x61, 0x22, 0x33},
			},
		},
		{
			name: "missing_middle",
			packets: []*rtp.Packet{
				fu(10, 100, 0x81, 0x11),
				// Sequence number 11 is missing.
				fu(12, 100, 0x41, 0x33),
			},
			want: nil,
		},
		{
			name: "missing_middle_recovery",
			packets: []*rtp.Packet{
				fu(10, 100, 0x81, 0x11),
				fu(12, 100, 0x41, 0x33),

				// The next NAL must not contain stale fragments.
				fu(13, 200, 0x81, 0x44),
				fu(14, 200, 0x41, 0x55),
			},
			want: [][]byte{
				{0, 0, 0, 3, 0x61, 0x44, 0x55},
			},
		},
		{
			name: "out_of_order",
			packets: []*rtp.Packet{
				fu(10, 100, 0x81, 0x11),
				fu(12, 100, 0x01, 0x33),
				fu(11, 100, 0x01, 0x22),
				fu(13, 100, 0x41, 0x44),
			},
			want: nil,
		},
		{
			name: "duplicate_fragment",
			packets: []*rtp.Packet{
				fu(10, 100, 0x81, 0x11),
				fu(11, 100, 0x01, 0x22),
				fu(11, 100, 0x01, 0x22),
				fu(12, 100, 0x41, 0x33),
			},
			want: nil,
		},
		{
			name: "sequence_number_wraparound",
			packets: []*rtp.Packet{
				fu(65534, 100, 0x81, 0x11),
				fu(65535, 100, 0x01, 0x22),
				fu(0, 100, 0x41, 0x33),
			},
			want: [][]byte{
				{0, 0, 0, 4, 0x61, 0x11, 0x22, 0x33},
			},
		},
		{
			name: "interrupted_by_single_nal",
			packets: []*rtp.Packet{
				fu(10, 100, 0x81, 0x11),

				// A non-fragmented NAL interrupts the FU-A.
				nal(11, 200, true, 0x61, 0x22),

				// The old FU-A must no longer be active.
				fu(12, 100, 0x41, 0x33),

				// Verify that fragmentation still works.
				fu(13, 300, 0x81, 0x44),
				fu(14, 300, 0x41, 0x55),
			},
			want: [][]byte{
				{0, 0, 0, 2, 0x61, 0x22},
				{0, 0, 0, 3, 0x61, 0x44, 0x55},
			},
		},
		{
			name: "discard_incomplete_access_unit",
			packets: []*rtp.Packet{
				// Buffer a NAL without the marker bit.
				nal(10, 100, false, 0x61, 0x11),

				// The next NAL is fragmented and damaged.
				fu(11, 100, 0x81, 0x22),
				fu(13, 100, 0x41, 0x33),

				// The previous access unit must be discarded.
				nal(14, 200, true, 0x61, 0x44),
			},
			want: [][]byte{
				{0, 0, 0, 2, 0x61, 0x44},
			},
		},
		{
			name: "single_nal",
			packets: []*rtp.Packet{
				nal(10, 100, true, 0x61, 0x11),
				nal(11, 200, true, 0x61, 0x22),
			},
			want: [][]byte{
				{0, 0, 0, 2, 0x61, 0x11},
				{0, 0, 0, 2, 0x61, 0x22},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got [][]byte

			handler := RTPDepay(
				&core.Codec{
					Name:      core.CodecH264,
					ClockRate: 90000,
				},
				func(packet *core.Packet) {
					require.Equal(t, uint8(RTPPacketVersionAVC), packet.Version)

					// Copy the payload because RTPDepay may reuse its buffer.
					got = append(got, append([]byte(nil), packet.Payload...))
				},
			)

			for _, packet := range tt.packets {
				handler(packet)
			}

			require.Equal(t, tt.want, got)
		})
	}
}

// fuA builds an FU-A packet carrying one fragment of a fragmented NAL unit.
func fuA(naluType byte, start, end bool, seq uint16, payload []byte) *rtp.Packet {
	const fuAType = 28
	indicator := byte(0x60) | fuAType // nri=3, type=FU-A
	header := naluType
	if start {
		header |= 0x80
	}
	if end {
		header |= 0x40
	}
	return &rtp.Packet{
		Header:  rtp.Header{SequenceNumber: seq, Marker: end},
		Payload: append([]byte{indicator, header}, payload...),
	}
}

// A depayloader that attaches mid-way through a fragmented IDR must not emit a
// NAL assembled from the leftover fragments. Without a partition-head gate,
// codecs.H264Packet appends the tail fragments and synthesizes a NAL header,
// producing a keyframe-shaped NAL whose slice header is missing - undecodable,
// but indistinguishable from a real keyframe to IsKeyframe.
func TestRTPDepay_SkipsNALUStartedBeforeAttach(t *testing.T) {
	codec := &core.Codec{Name: core.CodecH264}

	var got [][]byte
	depay := RTPDepay(codec, func(packet *core.Packet) {
		got = append(got, append([]byte(nil), packet.Payload...))
	})

	// Attach mid-NAL: the start fragment (and everything before it) was never
	// seen. Only the tail of a fragmented IDR arrives.
	depay(fuA(NALUTypeIFrame, false, false, 100, []byte{0xaa, 0xbb}))
	depay(fuA(NALUTypeIFrame, false, true, 101, []byte{0xcc, 0xdd}))

	require.Empty(t, got, "must not emit a NAL whose start fragment was never received")

	// A complete NAL that begins after we attached must still be delivered.
	depay(fuA(NALUTypeIFrame, true, false, 102, []byte{0x01, 0x02}))
	depay(fuA(NALUTypeIFrame, false, true, 103, []byte{0x03, 0x04}))

	require.Len(t, got, 1, "a NAL received in full must be emitted")
}

// An empty RTP packet inside a fragmented NAL unit is not a fragment, so it
// must not abort the FU-A (Pion ignored it before the depacketizer tracked FU-A).
func TestRTPDepayIgnoresEmptyPacketInsideFUA(t *testing.T) {
	var got [][]byte
	depay := RTPDepay(&core.Codec{}, func(p *rtp.Packet) { got = append(got, p.Payload) })

	// An empty packet that reuses the last sequence number.
	depay(fuA(5, true, false, 10, []byte{0xAA}))
	depay(&rtp.Packet{Header: rtp.Header{SequenceNumber: 10}})
	depay(fuA(5, false, true, 11, []byte{0xBB}))

	// A padding-only packet that consumes the next sequence number.
	depay(fuA(5, true, false, 20, []byte{0xCC}))
	depay(&rtp.Packet{Header: rtp.Header{SequenceNumber: 21, Padding: true}})
	depay(fuA(5, false, true, 22, []byte{0xDD}))

	// An unpadded empty packet that reuses the next fragment's sequence number.
	depay(fuA(5, true, false, 30, []byte{0xEE}))
	depay(&rtp.Packet{Header: rtp.Header{SequenceNumber: 31}})
	depay(fuA(5, false, true, 31, []byte{0xFF}))

	require.Len(t, got, 3)
	require.Equal(t, JoinNALU([]byte{0x65, 0xAA, 0xBB}), got[0])
	require.Equal(t, JoinNALU([]byte{0x65, 0xCC, 0xDD}), got[1])
	require.Equal(t, JoinNALU([]byte{0x65, 0xEE, 0xFF}), got[2])
}
