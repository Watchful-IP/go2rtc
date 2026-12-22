package h265

import (
	"encoding/binary"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/h264"
	"github.com/AlexxIT/go2rtc/pkg/h264/annexb"
	"github.com/pion/rtp"
)

// With H265ConservativeRecovery, non-keyframes wait for the next RTP packet.
// Stopping without another packet leaves the final pending non-keyframe unsent.
func RTPDepay(codec *core.Codec, handler core.HandlerFunc) core.HandlerFunc {
	vps, sps, pps := GetParameterSet(codec.FmtpLine)
	ps := h264.JoinNALU(vps, sps, pps)

	buf := make([]byte, 0, 512*1024) // 512K
	var spare []byte
	var pending *rtp.Packet
	var nuStart int
	var seqNum uint16
	var timestamp uint32
	var seen, fragmented, waitKeyframe bool
	reset := func() {
		buf = buf[:0]
		fragmented = false
		waitKeyframe = true
	}

	return func(packet *rtp.Packet) {
		// Uniview NVRs put a vendor packet (reserved NAL type 10) between video
		// pictures and reuse its sequence number for the next real packet. Decoders
		// must ignore reserved types, so drop it before it can count as a step.
		if len(packet.Payload) >= 2 && isReservedType((packet.Payload[0]>>1)&0x3F) {
			return
		}
		// Hikvision NVR playback wraps each keyframe in empty packets numbered from
		// their own counter. They carry no data, so drop them before the step too.
		if len(packet.Payload) == 0 {
			return
		}
		lost := seen && (packet.SequenceNumber-seqNum != 1 || (fragmented && packet.Timestamp != timestamp))
		if pending != nil {
			// Some cameras mark a damaged picture complete just before an RTP gap.
			// One-packet lookahead keeps that picture out of hardware decoders.
			if !lost {
				handler(pending)
			}
			spare, pending = pending.Payload[:0], nil
		}
		if lost {
			// Lost fragments invalidate dependent pictures until a complete keyframe arrives.
			reset()
		}
		seen, seqNum, timestamp = true, packet.SequenceNumber, packet.Timestamp
		data := packet.Payload
		if len(data) < 3 {
			reset()
			return
		}

		nuType := (data[0] >> 1) & 0x3F
		//log.Printf("[RTP] codec: %s, nalu: %2d, size: %6d, ts: %10d, pt: %2d, ssrc: %d, seq: %d, %v", track.Codec.Name, nuType, len(packet.Payload), packet.Timestamp, packet.PayloadType, packet.SSRC, packet.SequenceNumber, packet.Marker)

		// Keep the marker local: other consumers receive this same packet.
		marker := packet.Marker

		// Fix for RtspServer https://github.com/AlexxIT/go2rtc/issues/244
		if marker && len(data) < h264.PSMaxSize {
			switch nuType {
			case NALUTypeVPS, NALUTypeSPS, NALUTypePPS:
				// Keep parameter sets for the next access unit.
				marker = false
			case NALUTypePrefixSEI, NALUTypeSuffixSEI:
				// Skip a standalone SEI before picture data, but keep one that
				// ends an access unit (Haima cameras, upstream 7c3afb7b). Dropping
				// it there loses the marker and merges pictures together.
				if !hasVCL(buf) {
					return
				}
			}
		}

		if nuType == NALUTypeFU {
			switch data[2] >> 6 {
			case 0b10: // begin
				if fragmented {
					reset()
				}
				fragmented = true
				nuType = data[2] & 0x3F

				// push PS data before keyframe
				if len(buf) == 0 && nuType >= 19 && nuType <= 21 {
					buf = append(buf, ps...)
				}

				nuStart = len(buf)
				buf = append(buf, 0, 0, 0, 0) // NAL unit size
				buf = append(buf, (data[0]&0x81)|(nuType<<1), data[1])
				buf = append(buf, data[3:]...)
				return
			case 0b00: // continue
				if !fragmented {
					reset()
					return
				}

				buf = append(buf, data[3:]...)
				return
			case 0b01: // end
				if !fragmented {
					reset()
					return
				}
				fragmented = false
				buf = append(buf, data[3:]...)
				binary.BigEndian.PutUint32(buf[nuStart:], uint32(len(buf)-nuStart-4))
			case 0b11: // wrong RFC 7798 realisation from OpenIPC project
				if fragmented {
					reset()
				}
				// A non-fragmented NAL unit MUST NOT be transmitted in one FU; i.e.,
				// the Start bit and End bit must not both be set to 1 in the same FU
				// header.
				nuType = data[2] & 0x3F
				buf = binary.BigEndian.AppendUint32(buf, uint32(len(data))-1) // NAL unit size
				buf = append(buf, (data[0]&0x81)|(nuType<<1), data[1])
				buf = append(buf, data[3:]...)
			}
		} else if nuType == NALUTypeAP {
			if fragmented {
				reset()
			}
			// RFC 7798 §4.4.2 Aggregation Packet: [PayloadHdr][2-byte size + NALU]*
			// (no DONL — sprop-max-don-diff=0). Emitted by libavformat's HEVC RTP
			// packetizer (e.g. exec/ffmpeg sources), which bundles VPS+SPS+PPS into
			// one packet. Split it into individual AVCC length-prefixed NAL units.
			// The AP already carries parameter sets in-band — don't prepend ps.
			for i := 2; i < len(data); {
				if i+2 > len(data) {
					reset() // truncated AP: treat as loss, wait for a keyframe
					return
				}
				size := int(binary.BigEndian.Uint16(data[i:]))
				i += 2
				if size < 2 || i+size > len(data) {
					reset() // corrupted AP
					return
				}
				buf = binary.BigEndian.AppendUint32(buf, uint32(size)) // NAL unit size
				buf = append(buf, data[i:i+size]...)
				i += size
			}
		} else {
			if fragmented {
				reset()
			}
			buf = binary.BigEndian.AppendUint32(buf, uint32(len(data))) // NAL unit size
			buf = append(buf, data...)
		}

		// collect all NAL Units for Access Unit
		if !marker {
			return
		}

		// Some Dahua cameras send all slices of a picture as one NAL unit,
		// separated by 00 00 00 01. VideoToolbox in Firefox rejects that.
		buf = filterSEI(annexb.SplitAVCC(buf))
		if len(buf) == 0 {
			return
		}

		if waitKeyframe {
			if !IsKeyframe(buf) {
				buf = buf[:0]
				return
			}
			waitKeyframe = false
		}

		//log.Printf("[HEVC] %v, len: %d", Types(buf), len(buf))

		clone := *packet
		clone.Version = h264.RTPPacketVersionAVC
		clone.Payload = buf

		if codec.H265ConservativeRecovery && !IsKeyframe(buf) {
			pending = &clone
			buf, spare = spare, nil
			if buf == nil {
				buf = make([]byte, 0, 512*1024)
			}
			return
		}

		buf = buf[:0]

		handler(&clone)
	}
}

// hasVCL reports whether an AVCC access unit holds picture data. A fragment
// still being assembled has a zero size prefix but counts by its NAL header.
func hasVCL(avcc []byte) bool {
	for len(avcc) > 4 {
		// VCL NAL unit types are 0..31.
		if (avcc[4]>>1)&0x3F < 32 {
			return true
		}
		size := 4 + int(binary.BigEndian.Uint32(avcc))
		if size <= 4 || size > len(avcc) {
			return false
		}
		avcc = avcc[size:]
	}
	return false
}

// isReservedType reports the RSV_VCL and RSV_NVCL ranges of H.265 Table 7-1.
func isReservedType(t byte) bool {
	return (t >= 10 && t <= 15) || (t >= 22 && t <= 31) || (t >= 41 && t <= 47)
}

func RTPPay(mtu uint16, handler core.HandlerFunc) core.HandlerFunc {
	if mtu == 0 {
		mtu = 1472
	}

	payloader := &Payloader{}
	sequencer := rtp.NewRandomSequencer()
	mtu -= 12 // rtp.Header size

	return func(packet *rtp.Packet) {
		if packet.Version != h264.RTPPacketVersionAVC {
			handler(packet)
			return
		}

		payloads := payloader.Payload(mtu, packet.Payload)
		last := len(payloads) - 1
		for i, payload := range payloads {
			clone := rtp.Packet{
				Header: rtp.Header{
					Version:        2,
					Marker:         i == last,
					SequenceNumber: sequencer.NextSequenceNumber(),
					Timestamp:      packet.Timestamp,
				},
				Payload: payload,
			}
			handler(&clone)
		}
	}
}

// SafariPay - generate Safari friendly payload for H265
// https://github.com/AlexxIT/Blog/issues/5
func SafariPay(mtu uint16, handler core.HandlerFunc) core.HandlerFunc {
	sequencer := rtp.NewRandomSequencer()
	size := int(mtu - 12) // rtp.Header size

	return func(packet *rtp.Packet) {
		if packet.Version != h264.RTPPacketVersionAVC {
			handler(packet)
			return
		}

		// protect original packets from modification
		au := annexb.NormalizeAVCC(packet.Payload, h265NaluHeaderSize)
		if len(au) == 0 {
			return
		}
		au = append([]byte(nil), au...)

		var start byte

		for i := 0; i < len(au); {
			size := annexb.AVCCNALUSize(au[i:])
			if size == 0 {
				return
			}

			// convert AVC to Annex-B
			au[i] = 0
			au[i+1] = 0
			au[i+2] = 0
			au[i+3] = 1

			switch NALUType(au[i:]) {
			case NALUTypeIFrame, NALUTypeIFrame2, NALUTypeIFrame3:
				start = 3
			default:
				if start == 0 {
					start = 2
				}
			}

			i += size
		}

		// rtp.Packet payload
		b := make([]byte, 1, size)
		size-- // minus header byte

		for au != nil {
			b[0] = start

			if start > 1 {
				start -= 2
			}

			if len(au) > size {
				b = append(b, au[:size]...)
				au = au[size:]
			} else {
				b = append(b, au...)
				au = nil
			}

			clone := rtp.Packet{
				Header: rtp.Header{
					Version:        2,
					Marker:         au == nil,
					SequenceNumber: sequencer.NextSequenceNumber(),
					Timestamp:      packet.Timestamp,
				},
				Payload: b,
			}
			handler(&clone)

			b = b[:1] // clear buffer
		}
	}
}
