package rtspserver

import (
	"encoding/binary"
	"slices"
	"time"

	rtsp "github.com/tphakala/go-audio-stream/rtsp"
	"github.com/tphakala/go-audio-stream/rtsp/rtp"

	"github.com/tphakala/birdnet-go-remote-mic/internal/pipeline"
)

// writerBufInit is the writer's starting buffer: one packet of the largest
// payload, which every unbatched frame fits.
const writerBufInit = 4 + rtp.HeaderSize + pipeline.MaxPacketBytes

// rtpSender is one connection's RTP send state: its SSRC, sequence and
// timestamp origin, and the counts its sender reports carry.
type rtpSender struct {
	pt      uint8
	ssrc    uint32
	ch      byte // interleaved channel
	seq     uint16
	startTS uint32
	// basePos is the stream position of the first frame sent, which gets
	// startTS. It is a flag, not packetCount == 0, because packetCount wraps.
	basePos                 uint64
	based                   bool
	packetCount, octetCount uint32
}

// appendFrame appends f to dst as interleaved RTP packets ('$', channel,
// length, packet), one per packet of the frame (see pipeline.Frame.PacketBytes),
// and returns the extended slice and the RTP timestamp of the frame's first
// packet. dst grows at most once, before the first packet, and for a batch
// to hold a full batch of its packet size, so a caller that keeps the
// returned slice grows it once per connection. A frame outside the contract
// (a bad PacketBytes or PacketTicks, a packet above pipeline.MaxPacketBytes, more
// than pipeline.MaxBatchPackets packets) reports !ok with dst and the send
// state untouched.
func (s *rtpSender) appendFrame(dst []byte, f *pipeline.Frame) (out []byte, firstTS uint32, ok bool) {
	pb := int(f.PacketBytes)
	if pb > pipeline.MaxPacketBytes || (pb > 0 && f.PacketTicks == 0) {
		return dst, 0, false
	}
	n := 1
	if pb == 0 || len(f.Payload) <= pb {
		if len(f.Payload) > pipeline.MaxPacketBytes {
			return dst, 0, false
		}
		pb = len(f.Payload)
	} else {
		// pb is bounded above, so this product cannot overflow.
		if len(f.Payload) > pipeline.MaxBatchPackets*pb {
			return dst, 0, false
		}
		n = (len(f.Payload) + pb - 1) / pb
	}
	need := n*(4+rtp.HeaderSize) + len(f.Payload)
	if f.PacketBytes > 0 {
		// Room for a full batch at this packet size, so a stream whose first
		// frame is a short batch (a client that joined mid-period) grows the
		// buffer once, not again on its first full batch.
		need = max(need, pipeline.MaxBatchPackets*(4+rtp.HeaderSize+int(f.PacketBytes)))
	}
	dst = slices.Grow(dst, need)

	basePos := s.basePos
	if !s.based {
		basePos = f.Pos
	}
	// The truncation is the intended 32-bit RTP timestamp wraparound (RFC 3550).
	// A frame lost upstream or in this subscriber's queue leaves a gap of its
	// length, since the timestamp follows the audio and not the frames received.
	firstTS = s.startTS + uint32(f.Pos-basePos)
	hdr := rtp.Header{Version: 2, PayloadType: s.pt, SequenceNumber: s.seq, Timestamp: firstTS, SSRC: s.ssrc}
	start := len(dst)
	rest := f.Payload
	for range n {
		chunk := rest[:min(pb, len(rest))]
		rest = rest[len(chunk):]
		off := len(dst)
		dst = append(dst, '$', s.ch, 0, 0)
		var err error
		if dst, err = rtp.AppendPacket(dst, hdr, chunk); err != nil {
			return dst[:start], 0, false
		}
		binary.BigEndian.PutUint16(dst[off+2:off+4], uint16(len(dst)-off-4))
		hdr.SequenceNumber++                   // intended 16-bit wraparound
		hdr.Timestamp += uint32(f.PacketTicks) // intended 32-bit wraparound
	}
	s.basePos, s.based = basePos, true
	s.seq = hdr.SequenceNumber
	s.packetCount += uint32(n)
	s.octetCount += uint32(len(f.Payload))
	return dst, firstTS, true
}

// runWriter is the playing session's single writer: it drains frames from the
// connection's subscription and writes each frame's RTP packets (one, or a
// PCM batch of several) in one network write, then emits an RTCP sender
// report every SRInterval. It owns the reused packet buffer, which starts at
// one packet and, for a PCM stream (its frames carry PacketBytes), grows once
// to a full batch when that is larger, and every write goes through writeRaw
// so it never interleaves with an RTSP response. Each connection has its own
// SSRC, sequence and timestamp state, so clients of one stream are
// independent.
// Timestamps follow the frames' stream position (pipeline.Frame.Pos) from the
// first frame sent, so a dropped frame leaves a gap; sequence numbers count
// packets sent.
func (cs *connSession) runWriter(sub Subscription) {
	// Declared first so it runs last (LIFO): cs.close() cancels the context and drops
	// the socket, then this signals serveConn's join that the writer has fully exited.
	defer close(cs.writerDone)
	defer cs.close()

	snd := rtpSender{pt: uint8(cs.track.PayloadType), ssrc: randU32(), ch: byte(cs.rtpCh), seq: cs.startSeq, startTS: cs.startTS}
	buf := make([]byte, 0, writerBufInit)
	// Fire the first sender report right after the first frame (early clock
	// sync for the receiver), then every SRInterval.
	lastSR := time.Now().Add(-cs.srv.cfg.SRInterval)
	var lastCaptured time.Time
	var lastTS uint32

	for {
		frame, err := sub.Next(cs.ctx)
		if err != nil {
			return
		}
		// Proactive eviction: stop streaming the moment this connection is no
		// longer authorized under the guard's current generation (the token was
		// rotated past the one it authenticated under, or, for an open-access
		// session that never authenticated, a token was just enabled). handle()
		// only re-challenges when the client sends a request, but live555/VLC
		// keepalive with OPTIONS and other clients send only RTCP, so a
		// request-driven check alone would let such a session stream on
		// indefinitely after the token changed. The enabled state and generation
		// are read as one Snapshot so a rotation cannot split them. Returning here
		// runs the same teardown as any other writer exit: defer cs.close()
		// cancels the context and closes the socket, and serveConn's deferred
		// cleanup unsubscribes. It runs once per frame, before any of its packets
		// is built.
		if enabled, gen := cs.srv.cfg.Auth.Snapshot(); shouldEvict(enabled, gen, cs.authed.Load(), cs.authGen.Load()) {
			// Record why this session ends so serveConn's cleanup reports an
			// eviction rather than a plain dropped connection.
			cs.evictReason.Store(int32(DisconnectEvicted))
			return
		}
		out, firstTS, ok := snd.appendFrame(buf[:0], &frame)
		if !ok {
			return // out-of-contract frame: tear down rather than corrupt the stream
		}
		buf = out
		if !cs.writeRaw(buf) {
			return
		}
		// frame.Captured is the capture time of the frame's first sample, the
		// instant its first packet's timestamp names; pair it with that, not with
		// a later packet's.
		lastCaptured = frame.Captured
		lastTS = firstTS

		if time.Since(lastSR) >= cs.srv.cfg.SRInterval && !lastCaptured.IsZero() {
			sr := rtp.SenderReport{
				SSRC:         snd.ssrc,
				NTPTimestamp: rtp.NTPFromTime(lastCaptured),
				RTPTimestamp: lastTS,
				PacketCount:  snd.packetCount,
				OctetCount:   snd.octetCount,
			}
			// MarshalInterleaved allocates, which is fine at one SR per interval.
			if raw, merr := rtsp.MarshalInterleaved(cs.rtcpCh, sr.Marshal()); merr == nil {
				if !cs.writeRaw(raw) {
					return
				}
			}
			lastSR = time.Now()
		}
	}
}
