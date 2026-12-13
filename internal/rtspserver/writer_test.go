package rtspserver

import (
	"bytes"
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	rtsp "github.com/tphakala/go-audio-stream/rtsp"
	"github.com/tphakala/go-audio-stream/rtsp/rtp"

	"github.com/tphakala/birdnet-go-remote-mic/internal/pipeline"
)

// payloadOf returns n bytes counting up from 0, so a misplaced slice of it
// shows in a comparison.
func payloadOf(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i)
	}
	return b
}

// TestAppendFrame pins how the writer turns one frame into interleaved RTP
// packets: an unbatched frame is one packet at the frame's position, and a
// batch is consecutive packets of PacketBytes (the last shorter) PacketTicks
// apart, with per-packet length prefixes.
func TestAppendFrame(t *testing.T) {
	t.Parallel()
	const startTS, startSeq = 1000, 65534 // the sequence wraps inside a batch
	type pkt struct {
		ts      uint32
		payload []byte
	}
	batch := payloadOf(2*320 + 100)
	full := payloadOf(4 * 15360)
	cases := []struct {
		name  string
		frame pipeline.Frame
		want  []pkt
	}{
		{"opus frame is one packet", pipeline.Frame{Payload: payloadOf(959), Duration: 2880, Pos: 7}, []pkt{{startTS, payloadOf(959)}}},
		{"empty payload is one empty packet", pipeline.Frame{Pos: 7}, []pkt{{startTS, nil}}},
		{"batch with a shorter last packet", pipeline.Frame{Payload: batch, Duration: 370, Pos: 7, PacketBytes: 320, PacketTicks: 160}, []pkt{
			{startTS, batch[:320]}, {startTS + 160, batch[320:640]}, {startTS + 320, batch[640:]},
		}},
		{"payload no longer than PacketBytes is one packet", pipeline.Frame{Payload: payloadOf(320), Pos: 7, PacketBytes: 320, PacketTicks: 160}, []pkt{{startTS, payloadOf(320)}}},
		{"batch of exactly MaxBatchPackets", pipeline.Frame{Payload: full, Pos: 7, PacketBytes: 15360, PacketTicks: 3840}, []pkt{
			{startTS, full[:15360]}, {startTS + 3840, full[15360:30720]}, {startTS + 7680, full[30720:46080]}, {startTS + 11520, full[46080:]},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := rtpSender{pt: 96, ssrc: 42, ch: 3, seq: startSeq, startTS: startTS}
			prefix := []byte("keep")
			out, firstTS, ok := s.appendFrame(prefix, &tc.frame)
			if !ok {
				t.Fatal("got rejected, want accepted")
			}
			if firstTS != startTS {
				t.Errorf("got first timestamp %d, want %d", firstTS, startTS)
			}
			data := out[len(prefix):]
			for k, w := range tc.want {
				f, used, err := rtsp.ParseInterleaved(data)
				if err != nil {
					t.Fatalf("packet %d: ParseInterleaved: %v", k, err)
				}
				data = data[used:]
				if f.Channel != 3 {
					t.Errorf("packet %d: got channel %d, want 3", k, f.Channel)
				}
				p, err := rtp.ParsePacket(f.Payload)
				if err != nil {
					t.Fatalf("packet %d: ParsePacket: %v", k, err)
				}
				if want := uint16(startSeq + k); p.Header.SequenceNumber != want {
					t.Errorf("packet %d: got seq %d, want %d", k, p.Header.SequenceNumber, want)
				}
				if p.Header.Timestamp != w.ts || p.Header.SSRC != 42 || p.Header.PayloadType != 96 {
					t.Errorf("packet %d: got ts %d ssrc %d pt %d, want ts %d ssrc 42 pt 96", k, p.Header.Timestamp, p.Header.SSRC, p.Header.PayloadType, w.ts)
				}
				if !bytes.Equal(p.Payload, w.payload) {
					t.Errorf("packet %d: got %d payload bytes, want %d (or wrong slice)", k, len(p.Payload), len(w.payload))
				}
			}
			if len(data) != 0 {
				t.Errorf("got %d bytes after the last packet, want 0", len(data))
			}
			if want := uint16(startSeq + len(tc.want)); s.seq != want {
				t.Errorf("got next seq %d, want %d", s.seq, want)
			}
			if s.packetCount != uint32(len(tc.want)) || s.octetCount != uint32(len(tc.frame.Payload)) {
				t.Errorf("got packetCount %d octetCount %d, want %d and %d", s.packetCount, s.octetCount, len(tc.want), len(tc.frame.Payload))
			}
		})
	}
}

// TestAppendFrameRejectsOutOfContract pins that a frame the writer cannot send
// as described appends nothing and leaves the send state alone, so the writer
// tears the session down rather than corrupt the stream, whatever the payload
// length.
func TestAppendFrameRejectsOutOfContract(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		frame pipeline.Frame
	}{
		{"PacketBytes above the payload cap with a short payload", pipeline.Frame{Payload: payloadOf(10), PacketBytes: 15361, PacketTicks: 5}},
		{"PacketBytes without PacketTicks and a short payload", pipeline.Frame{Payload: payloadOf(10), PacketBytes: 320}},
		{"more than MaxBatchPackets packets", pipeline.Frame{Payload: payloadOf(4*320 + 1), PacketBytes: 320, PacketTicks: 160}},
		{"single payload above the payload cap", pipeline.Frame{Payload: payloadOf(15361)}},
	} {
		s := rtpSender{pt: 96, ssrc: 42, ch: 3, seq: 9, startTS: 1000}
		before := s
		prefix := []byte("keep")
		out, _, ok := s.appendFrame(prefix, &tc.frame)
		if ok || len(out) != len(prefix) || s != before {
			t.Errorf("%s: got ok %v, %d bytes appended, state changed %v; want rejected with nothing appended", tc.name, ok, len(out)-len(prefix), s != before)
		}
	}
}

// TestAppendFrameAllocs pins that the writer's buffer, starting at the size
// runWriter gives it, grows once for a stream's batches and then allocates
// nothing, even when the first frame is a period's short trailing batch (a
// client that joined mid-period). Not parallel: AllocsPerRun counts
// allocations process-wide.
func TestAppendFrameAllocs(t *testing.T) {
	s := rtpSender{pt: 96, ssrc: 42, startTS: 1000}
	buf := make([]byte, 0, writerBufInit)
	short := pipeline.Frame{Payload: payloadOf(2 * 15360), PacketBytes: 15360, PacketTicks: 3840}
	out, _, ok := s.appendFrame(buf, &short)
	if !ok {
		t.Fatal("short batch rejected")
	}
	buf = out
	grown := cap(buf)
	f := pipeline.Frame{Payload: payloadOf(4 * 15360), Pos: 7680, PacketBytes: 15360, PacketTicks: 3840}
	allocs := testing.AllocsPerRun(100, func() {
		out, _, ok := s.appendFrame(buf[:0], &f)
		if !ok {
			t.Fatal("frame rejected")
		}
		buf = out
		f.Pos += 15360
	})
	if allocs != 0 || cap(buf) != grown {
		t.Errorf("got %v allocations per frame and capacity %d after the first full batch, want 0 and %d (no growth after the first batch)", allocs, cap(buf), grown)
	}
}

// countingConn counts Write calls on the connection it wraps.
type countingConn struct {
	net.Conn
	writes atomic.Int32
}

func (c *countingConn) Write(b []byte) (int, error) {
	c.writes.Add(1)
	return c.Conn.Write(b)
}

// TestWriterSendsBatchInOneWrite pins the point of batch frames: the writer
// sends all packets of one frame in a single network write.
func TestWriterSendsBatchInOneWrite(t *testing.T) {
	t.Parallel()
	serverConn, clientConn := net.Pipe()
	conn := &countingConn{Conn: serverConn}
	frames := NewFeed()
	sub := mustSubscribe(t, frames)
	frames.Push(pipeline.Frame{Payload: make([]byte, 2*1920+640), Duration: 2240, Captured: time.Now(), PacketBytes: 1920, PacketTicks: 960})
	track := &Track{Path: testPath, PayloadType: 96, Feed: frames}
	srv := New(Config{SRInterval: time.Hour}, track)
	ctx, cancel := context.WithCancel(t.Context())
	cs := &connSession{srv: srv, track: track, conn: conn, ctx: ctx, cancel: cancel, rtpCh: 0, rtcpCh: 1, startSeq: 1, writerDone: make(chan struct{})}

	var wg sync.WaitGroup
	wg.Go(func() { cs.runWriter(sub) })
	defer func() {
		cancel()
		_ = clientConn.Close()
		wg.Wait()
	}()

	// SRInterval fires the first sender report right after the first frame, so
	// the frame is one write and the report a second.
	pkts, srs := readWriterOutput(t, clientConn, func(p, r int) bool { return p >= 3 && r > 0 }, nil)
	if len(pkts) != 3 || len(srs) != 1 {
		t.Fatalf("got %d packets and %d sender reports, want 3 and 1", len(pkts), len(srs))
	}
	if got := conn.writes.Load(); got != 2 {
		t.Errorf("got %d writes, want 2 (one for the 3-packet frame, one for the sender report)", got)
	}
}

// TestWriterTearsDownOnOutOfContractFrame pins that a frame the writer cannot
// send as described ends the session with nothing of it written, rather than
// being skipped or sent corrupted.
func TestWriterTearsDownOnOutOfContractFrame(t *testing.T) {
	t.Parallel()
	serverConn, clientConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()
	frames := NewFeed()
	sub := mustSubscribe(t, frames)
	defer sub.Close()
	frames.Push(pipeline.Frame{Payload: make([]byte, pipeline.MaxPacketBytes+1), Captured: time.Now()})
	track := &Track{Path: testPath, PayloadType: 96, Feed: frames}
	srv := New(Config{SRInterval: time.Hour}, track)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cs := &connSession{srv: srv, track: track, conn: serverConn, ctx: ctx, cancel: cancel, rtpCh: 0, rtcpCh: 1, writerDone: make(chan struct{})}

	go cs.runWriter(sub)
	read := make(chan int, 1)
	go func() {
		n, _ := clientConn.Read(make([]byte, 64))
		read <- n
	}()
	// The bound only stops a hang (a writer that skips the frame waits for the
	// next one forever); teardown itself takes microseconds.
	select {
	case <-cs.writerDone:
	case <-time.After(10 * time.Second):
		t.Fatal("writer did not tear down on an out-of-contract frame")
	}
	if ctx.Err() == nil {
		t.Error("teardown did not cancel the connection context")
	}
	if n := <-read; n != 0 {
		t.Errorf("client read %d bytes, want 0 (nothing of the frame written)", n)
	}
}
