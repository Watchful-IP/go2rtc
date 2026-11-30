package h265

// Tests ported from upstream pkg/h265/rtp_test.go (7c3afb7b and
// c7d19ceb). Two deliberate differences from upstream:
//   - testNALU builds well-formed SEI so filterSEI keeps it.
//   - After loss or an interrupted fragment, this fork waits for a keyframe
//     instead of resuming on the next picture (see rtp_loss_test.go).

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/h264"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"
)

// Haima camera 1920x1080
const upFmtpLine = "profile-id=1;sprop-vps=QAEMAf//IUAAAAMAkAAAAwAAAwCWJQJA;sprop-sps=QgEBIUAAAAMAkAAAAwAAAwCWoAPAgBDlnruRKFzUBAQEEAAAAwAQAAADAUCA;sprop-pps=RAHA88Dm2Q=="

func TestRTPDepayUpstreamIgnoresFUContinuationWithoutStart(t *testing.T) {
	var output *rtp.Packet
	depay := RTPDepay(&core.Codec{FmtpLine: "sprop-vps=QAE="}, func(packet *rtp.Packet) {
		output = packet
	})

	// End an IDR FU without ending the access unit, leaving the prepended VPS
	// in the buffer. A later orphan continuation must not be treated as active.
	depay(&rtp.Packet{Header: rtp.Header{SequenceNumber: 1}, Payload: []byte{0x62, 1, 0x80 | NALUTypeIFrame, 0xAA}})
	depay(&rtp.Packet{Header: rtp.Header{SequenceNumber: 2}, Payload: []byte{0x62, 1, 0x40 | NALUTypeIFrame, 0xBB}})
	depay(&rtp.Packet{Header: rtp.Header{SequenceNumber: 3, Marker: true}, Payload: []byte{0x62, 1, NALUTypeIFrame, 0xCC}})

	require.Nil(t, output)
}

func TestRTPDepayUpstreamReassemblesFU(t *testing.T) {
	var output *rtp.Packet
	depay := RTPDepay(&core.Codec{}, func(packet *rtp.Packet) {
		output = packet
	})
	fragments := [][]byte{
		[]byte{0x62, 1, 0x80 | NALUTypeIFrame, 0xAA},
		[]byte{0x62, 1, 0x40 | NALUTypeIFrame, 0xBB, 0xCC},
	}
	for i, payload := range fragments {
		packet := &rtp.Packet{
			Header:  rtp.Header{SequenceNumber: uint16(10 + i)},
			Payload: payload,
		}
		packet.Marker = i == len(fragments)-1
		depay(packet)
	}

	require.NotNil(t, output)
	require.Equal(t, h264.JoinNALU([]byte{byte(NALUTypeIFrame << 1), 1, 0xAA, 0xBB, 0xCC}), output.Payload)
}

func TestRTPDepayUpstreamDropsShortFU(t *testing.T) {
	depay := RTPDepay(&core.Codec{}, func(*rtp.Packet) {
		t.Fatal("forwarded a short FU")
	})
	for _, payload := range [][]byte{{0x62, 1, 0x80}, {0x62, 1, 0x40}} {
		require.NotPanics(t, func() {
			depay(&rtp.Packet{Header: rtp.Header{Marker: true}, Payload: payload})
		})
	}
}

func TestRTPDepayUpstreamAggregationPacket(t *testing.T) {
	// ffmpeg and go2rtc RTSP output: AP(VPS, SPS, PPS), FU(IDR)...
	vps, sps, pps := GetParameterSet(upFmtpLine)
	idr := upNALU(NALUTypeIFrame, 300)
	pFrame := upNALU(NALUTypePFrame, 100)
	sei := upNALU(NALUTypePrefixSEI, 30)
	fu := upFU(idr, 120)

	aus := upDepay(&core.Codec{FmtpLine: upFmtpLine},
		upAU(upAP(vps, sps, pps), fu[0], fu[1], fu[2]),
		upAU(upAP(pFrame, sei)),
	)

	require.Len(t, aus, 2)
	// Parameter sets from the AP, without a second copy from the SDP.
	require.Equal(t, h264.JoinNALU(vps, sps, pps, idr), aus[0])
	require.True(t, IsKeyframe(aus[0]))
	require.Equal(t, h264.JoinNALU(pFrame, sei), aus[1])
}

func TestRTPDepayUpstreamMarkedSEI(t *testing.T) {
	// Haima cameras end access units with small marked SEI packets.
	vps, sps, pps := GetParameterSet(upFmtpLine)
	idr := upNALU(NALUTypeIFrame, 300)
	pFrame1 := upNALU(NALUTypePFrame, 300)
	pFrame2 := upNALU(NALUTypePFrame, 100)
	prefixSEI := upNALU(NALUTypePrefixSEI, 70)
	suffixSEI := upNALU(NALUTypeSuffixSEI, 20)
	fuI := upFU(idr, 120)
	fuP := upFU(pFrame1, 120)

	aus := upDepay(&core.Codec{},
		upAU(vps, sps, pps, fuI[0], fuI[1], fuI[2], prefixSEI),
		upAU(fuP[0], fuP[1], fuP[2], prefixSEI),
		upAU(pFrame2, suffixSEI),
		upAU(upAP(vps, sps, pps), fuI[0], fuI[1], fuI[2], prefixSEI),
	)

	require.Len(t, aus, 4)
	require.Equal(t, h264.JoinNALU(vps, sps, pps, idr, prefixSEI), aus[0])
	require.True(t, IsKeyframe(aus[0]))
	require.Equal(t, h264.JoinNALU(pFrame1, prefixSEI), aus[1])
	require.Equal(t, h264.JoinNALU(pFrame2, suffixSEI), aus[2])
	require.Equal(t, h264.JoinNALU(vps, sps, pps, idr, prefixSEI), aus[3])
}

func TestRTPDepayUpstreamMarkedNALUnits(t *testing.T) {
	// RtspServer https://github.com/AlexxIT/go2rtc/issues/244
	// sends marked VPS, marked SPS, marked PPS, marked SEI, marked IFrame.
	vps, sps, pps := GetParameterSet(upFmtpLine)
	idr := upNALU(NALUTypeIFrame, 300)
	sei := upNALU(NALUTypePrefixSEI, 30)
	fu := upFU(idr, 120)

	aus := upDepay(&core.Codec{},
		upAU(vps),
		upAU(sps),
		upAU(pps),
		upAU(sei),
		upAU(fu[0], fu[1], fu[2]),
	)

	// SEI before picture data is skipped without breaking the sequence.
	require.Len(t, aus, 1)
	require.Equal(t, h264.JoinNALU(vps, sps, pps, idr), aus[0])
}

func TestRTPDepayUpstreamKeepsCallerMarker(t *testing.T) {
	// The same *rtp.Packet goes to every consumer of a track, so the
	// depacketizer must not clear the marker on a marked parameter set.
	vps, _, _ := GetParameterSet(upFmtpLine)
	packet := &rtp.Packet{Header: rtp.Header{Version: 2, Marker: true}, Payload: vps}

	RTPDepay(&core.Codec{}, func(*rtp.Packet) {})(packet)

	require.True(t, packet.Marker)
}

func TestRTPDepayUpstreamInterruptedFU(t *testing.T) {
	vps, sps, pps := GetParameterSet(upFmtpLine)
	idr := upNALU(NALUTypeIFrame, 300)
	pFrame := upNALU(NALUTypePFrame, 100)
	sei := upNALU(NALUTypePrefixSEI, 30)
	fu := upFU(idr, 120)

	for _, tt := range []struct {
		name    string
		payload []byte
	}{
		{"AP", upAP(pFrame, sei)},
		{"SEI", sei},
		{"VPS", upNALU(NALUTypeVPS, 20)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			aus := upDepay(&core.Codec{},
				upAU(fu[0], tt.payload),
				upAU(fu[1], fu[2]),
				upAU(pFrame),
				upAU(vps, sps, pps, fu[0], fu[1], fu[2]),
			)

			// A non-FU packet interrupts the unfinished NALU and its remaining
			// fragments are discarded. Upstream resumes on the P-frame; this
			// fork holds dependent pictures until the next keyframe.
			require.Len(t, aus, 1)
			require.Equal(t, h264.JoinNALU(vps, sps, pps, idr), aus[0])
		})
	}
}

func TestRTPDepayUpstreamMarkedSEIAfterPacketLoss(t *testing.T) {
	vps, sps, pps := GetParameterSet(upFmtpLine)
	idr := upNALU(NALUTypeIFrame, 100)
	sei := upNALU(NALUTypePrefixSEI, 30)
	pFrame := upNALU(NALUTypePFrame, 100)

	var aus [][]byte
	depay := RTPDepay(&core.Codec{}, func(packet *rtp.Packet) {
		aus = append(aus, bytes.Clone(packet.Payload))
	})
	send := func(seq uint16, marker bool, payload []byte) {
		depay(&rtp.Packet{Header: rtp.Header{SequenceNumber: seq, Marker: marker}, Payload: payload})
	}

	send(1, false, idr)
	// Packet 2 is lost. The SEI must not complete a broken access unit.
	send(3, true, sei)
	require.Empty(t, aus)

	// Upstream resumes here; this fork waits for the next keyframe.
	send(4, true, pFrame)
	require.Empty(t, aus)

	send(5, false, vps)
	send(6, false, sps)
	send(7, false, pps)
	send(8, false, idr)
	send(9, true, sei)
	require.Len(t, aus, 1)
	require.Equal(t, h264.JoinNALU(vps, sps, pps, idr, sei), aus[0])
}

func TestRTPDepayUpstreamPayDepayAggregation(t *testing.T) {
	vps, sps, pps := GetParameterSet(upFmtpLine)
	idr := upNALU(NALUTypeIFrame, 100)
	sei := upNALU(NALUTypePrefixSEI, 30)
	payload := h264.JoinNALU(vps, sps, pps, idr, sei)

	var aus [][]byte
	depay := RTPDepay(&core.Codec{}, func(packet *rtp.Packet) {
		aus = append(aus, bytes.Clone(packet.Payload))
	})
	pay := RTPPay(1472, depay)

	pay(&rtp.Packet{Header: rtp.Header{Version: h264.RTPPacketVersionAVC}, Payload: payload})

	require.Len(t, aus, 1)
	require.Equal(t, payload, aus[0])
}

// upNALU returns a NAL unit of 2+size bytes. SEI units get one well-formed
// message (type 5) so filterSEI keeps them.
func upNALU(nuType byte, size int) []byte {
	b := make([]byte, 2+size)
	b[0] = nuType << 1
	b[1] = 1 // TID

	for i := 2; i < len(b); i++ {
		b[i] = byte(i)
	}

	if nuType == NALUTypePrefixSEI || nuType == NALUTypeSuffixSEI {
		b[2] = 5              // payloadType
		b[3] = byte(size - 3) // payloadSize
		b[len(b)-1] = 0x80    // rbsp_trailing_bits
	}

	return b
}

// upAP joins NAL units into one Aggregation Packet (RFC 7798 4.4.2).
func upAP(nalus ...[]byte) []byte {
	b := []byte{NALUTypeAP << 1, 1}

	for _, nalu := range nalus {
		b = binary.BigEndian.AppendUint16(b, uint16(len(nalu)))
		b = append(b, nalu...)
	}

	return b
}

// upFU splits a NAL unit into Fragmentation Units (RFC 7798 4.4.3).
func upFU(nalu []byte, size int) (payloads [][]byte) {
	nuType := (nalu[0] >> 1) & 0x3F

	for b := nalu[2:]; len(b) > 0; {
		n := min(size, len(b))
		header := nuType

		if len(payloads) == 0 {
			header |= 0x80 // start
		}
		if n == len(b) {
			header |= 0x40 // end
		}

		payload := []byte{nalu[0]&0x81 | NALUTypeFU<<1, nalu[1], header}
		payloads = append(payloads, append(payload, b[:n]...))
		b = b[n:]
	}

	return
}

// upAU returns RTP packets with the marker on the last packet.
func upAU(payloads ...[]byte) []*rtp.Packet {
	packets := make([]*rtp.Packet, len(payloads))

	for i, payload := range payloads {
		packets[i] = &rtp.Packet{Payload: payload}
	}

	packets[len(packets)-1].Marker = true

	return packets
}

// upDepay returns AVCC access units from consecutive RTP packets.
func upDepay(codec *core.Codec, aus ...[]*rtp.Packet) (payloads [][]byte) {
	depay := RTPDepay(codec, func(packet *rtp.Packet) {
		// RTPDepay reuses its buffer for the next access unit.
		payloads = append(payloads, bytes.Clone(packet.Payload))
	})

	var seq uint16 = 65530 // check rollover

	for _, au := range aus {
		for _, packet := range au {
			packet.Version = 2
			packet.SequenceNumber = seq
			seq++
			depay(packet)
		}
	}

	return
}
