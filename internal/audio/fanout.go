package audio

import (
	"errors"
	"io"
	"log"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// fanoutBuffer is the minimum per-consumer period queue depth, and the depth
// when the period length is unknown (a fake). A consumer whose pipeline falls
// behind fills its queue and then drops whole periods rather than stalling the
// shared reader.
const fanoutBuffer = 8

const (
	// fanoutSpan is the queue time FanoutDepth aims for, so a stage that gets
	// too little CPU for a while falls behind and catches up instead of losing
	// audio. Audio can wait about this long here, on top of any wait in the
	// capture ring or a subscriber queue; it stays under the 10 s read timeout
	// BirdNET-Go gives FFmpeg by default.
	fanoutSpan = 8 * time.Second
	// fanoutMaxBytes bounds the audio fanoutSpan may queue, counted as S16LE on
	// every opened channel at the capture rate, since each consumer selects its
	// channels only after its queue.
	fanoutMaxBytes = 8 << 20
	// fanoutSlack is the queue time kept beyond the capture ring, for brief
	// scheduling hiccups while a full ring is delivered.
	fanoutSlack = 160 * time.Millisecond
	// fanoutMaxRing bounds the queue time kept for the ring and its slack, so a
	// driver that misreports a huge ring cannot lift the queue far past
	// fanoutMaxBytes.
	fanoutMaxRing = 2 * time.Second
	// fanoutMaxDepth bounds the queue in periods, since a channel allocates
	// every slot up front: a driver that reports a tiny period would otherwise
	// get millions of slots.
	fanoutMaxDepth = 1024
)

// FanoutDepth returns the per-consumer period queue depth for a capture that
// granted g at rate with channels opened: fanoutSpan of audio, but at most
// fanoutMaxBytes. Where that is shorter than the capture ring plus fanoutSlack
// (at most fanoutMaxRing), the depth covers those instead: a capture that
// resumes after a stall shorter than its ring delivers the backlog back to
// back, and the queue must take it without dropping a period. The depth is
// never below fanoutBuffer nor above fanoutMaxDepth. A rate above
// math.MaxInt32 is counted as math.MaxInt32, so for such a rate the spans come
// out shorter. A source with a period but no ring (a file source) gets
// fanoutSpan too; an unknown period gives fanoutBuffer.
func FanoutDepth(g Geometry, rate, channels int) int {
	if g.PeriodFrames <= 0 || rate <= 0 || channels <= 0 {
		return fanoutBuffer
	}
	// int64 throughout, with the rate bounded and the spans in milliseconds so
	// the frame counts below cannot overflow: a misreported geometry must not
	// wrap, on 32-bit arm or not.
	r := min(int64(rate), math.MaxInt32)
	frames := func(d time.Duration) int64 { return r * d.Milliseconds() / 1000 }
	pf := int64(g.PeriodFrames)
	periods := func(span int64) int64 { // whole periods, rounded up
		n := span / pf
		if span%pf != 0 {
			n++
		}
		return n
	}
	// The divisions are chained so no product can overflow.
	deep := min(periods(frames(fanoutSpan)), fanoutMaxBytes/2/int64(channels)/pf)
	slack := frames(fanoutSlack)
	ring := periods(min(g.RingFrames(), frames(fanoutMaxRing)-slack) + slack)
	return int(min(max(deep, ring, fanoutBuffer), fanoutMaxDepth))
}

// Fanout reads periods from one upstream Source on a single goroutine and
// distributes each to N downstream consumers, so one exclusive capture can feed
// several independent stream pipelines. Because the upstream buffer is reused on
// every Read (Source is single-consumer), each period is copied once into fresh
// storage before it is shared with the consumers; the copy is never mutated, so
// every consumer may reference it safely and simultaneously. A consumer whose
// pipeline falls behind drops whole periods (its bounded queue fills) rather than
// stalling the shared reader, which must keep draining the capture to avoid an
// ALSA overrun that would disrupt every stream at once. Run does the reading;
// distributing N encodes onto N goroutines (the consumers' pipelines) keeps the
// per-period work off the capture read loop, so a slow encoder cannot blow the
// capture period budget.
//
// A consumer whose stream has no client playing is sent nothing, and when no
// consumer has one the copy is skipped altogether, so an unattended appliance
// allocates nothing per period here and never wakes an idle stream's stage.
// The stage does not need the idle stretch to be visible: it resets its
// encoder on the play session its gate reports (see pipeline.Gate). Each
// period sent is tagged with the play session it was sent for and its capture
// time (see Period.Captured), so a stage that has fallen behind drops what was
// queued for an earlier play session and stamps the rest with their capture
// time. It also carries the period's stream position (Period.Pos), counted
// over every period read and the frames the capture lost between them, so a
// consumer can tell how much audio it missed.
type Fanout struct {
	src       Source
	name      string
	consumers []*fanoutConsumer
	closeOnce sync.Once
	// pos is the stream position of the next period: the frames of every period
	// read so far, plus the frames the capture reported lost before them. Run's
	// goroutine is the only user of pos and lostSeen, so they need no lock.
	pos uint64
	// lostSeen is src's lost-frame count (lostFrames) after the last Read.
	lostSeen uint64
}

// fanoutConsumer is one downstream Source fed by a Fanout. Read blocks until a
// period arrives or the feed closes (the shared reader ended). dropped is the
// owning stream runtime's count of the periods lost here, and path names the
// stream in the log line about them. gate is the stream's play gate (nil means
// always active, untagged); while it reports inactive the consumer is sent
// nothing and costs no copy.
type fanoutConsumer struct {
	rate, channels int
	path           string
	ch             chan Period
	dropped        *atomic.Uint64
	gate           func() (active bool, session uint64)
}

// FanoutStream describes one fan-out consumer. Path is the stream's RTSP path,
// which the drop log names. Dropped, which is required, counts the periods the
// consumer lost to a full queue. Gate reports whether the stream has any client
// playing and which play session it is (rtspserver.Feed.Session): while it
// reports inactive the consumer is sent no periods, since its stage would
// discard them unencoded anyway, and each period sent carries the session in
// Period.Session. A nil Gate means always active, with Period.Session left zero
// (Captured is still set).
type FanoutStream struct {
	Path    string
	Dropped *atomic.Uint64
	Gate    func() (active bool, session uint64)
}

// NewFanout builds a Fanout over src (typically a metered base capture, so every
// channel is metered once here) with one consumer per entry in streams. It
// returns the Fanout and the consumer Sources in the same order. name is the
// device's, for the drop log, and depth is each consumer's period queue depth
// (see FanoutDepth; below 1 it falls back to fanoutBuffer, since an unbuffered
// queue would drop every period). The consumers are ready to read immediately;
// they block until Run starts feeding them.
func NewFanout(src Source, name string, depth int, streams []FanoutStream) (*Fanout, []Source) {
	if depth < 1 {
		depth = fanoutBuffer
	}
	rate, channels := src.Negotiated()
	consumers := make([]*fanoutConsumer, len(streams))
	out := make([]Source, len(streams))
	for i, st := range streams {
		c := &fanoutConsumer{
			rate:     rate,
			channels: channels,
			path:     st.Path,
			ch:       make(chan Period, depth),
			dropped:  st.Dropped,
			gate:     st.Gate,
		}
		consumers[i] = c
		out[i] = c
	}
	// The lost-frame baseline is taken here, not at the first distribute, so
	// frames lost between Start and the first Read still move the first
	// period's Pos.
	return &Fanout{src: src, name: name, consumers: consumers, lostSeen: lostFrames(src)}, out
}

// Run reads the upstream source until it ends, copying each period and handing
// the copy to every active consumer that can accept it without blocking (an idle
// consumer is sent nothing). It returns when the source ends: nil
// on EOF, else the source's error (a real capture closed on purpose returns
// capture.ErrClosed, not EOF). On return it closes
// every consumer feed so each consumer's Read reports EOF and its pipeline
// goroutine exits. Run is the sole reader of src and the sole closer of the
// consumer channels, so no lock is needed.
func (f *Fanout) Run() error {
	for {
		p, err := f.src.Read()
		if err != nil {
			f.closeConsumers()
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		f.distribute(p)
	}
}

// distribute hands one upstream period to every consumer without blocking.
//
// The upstream buffer is reused on the next Read, and consumers hold their
// period until their pipeline reads it, so the period is copied once into fresh
// storage the consumers share (never mutated after this point). The copy is
// made for the first active consumer, so a period no client plays costs no
// allocation. An idle consumer is sent nothing, so it can neither wake its
// stage nor fill its queue and count a drop. A client that starts playing
// after this check loses this period, as it would had it connected that much
// later; it gets no audio captured while the stream sat idle. Periods already
// queued for a stage that had fallen behind stay queued across a teardown, but
// each carries the session it was sent for, so the stage drops them rather
// than encode them for a client that starts playing before it reads them.
//
// Every period read first advances the stream position by the frames the
// capture reported lost just before it, then by its own frames, before the idle
// skip and the non-blocking send, so the Pos a consumer sees jumps over the
// audio the capture lost and the periods it was not sent or lost to a full
// queue. It is always the fan-out's own count: unlike Captured, a zero Pos is a
// real position, so a position set by an upstream source cannot be told apart
// from an unset one.
func (f *Fanout) distribute(p Period) {
	// The count is cumulative and never falls, so the comparison only guards
	// against a wrapped difference.
	if n := lostFrames(f.src); n > f.lostSeen {
		f.pos += n - f.lostSeen
		f.lostSeen = n
	}
	pos := f.pos
	f.pos += uint64(p.Frames)
	var cp Period
	copied := false
	for _, c := range f.consumers {
		var session uint64
		if c.gate != nil {
			var on bool
			if on, session = c.gate(); !on {
				continue
			}
		}
		if !copied {
			// An upstream stamp is kept (as pipeline.Gate keeps it). A period
			// without one is stamped before the copy, so a large ultrasonic
			// period's copy does not delay its capture time.
			captured := p.Captured
			if captured.IsZero() {
				captured = time.Now()
			}
			buf := make([]byte, len(p.Buf))
			copy(buf, p.Buf)
			cp = Period{Buf: buf, Frames: p.Frames, Pos: pos, Captured: captured}
			copied = true
		}
		// The storage is shared; only the session tag differs per consumer.
		out := cp
		out.Session = session
		select {
		case c.ch <- out:
		default:
			// The consumer's queue is full: its stage did not get enough CPU to keep
			// up. A slow client is not the cause, since handing it a frame never
			// blocks the stage (rtspserver.Feed.Push). Drop this period for that
			// stream only; the shared reader must not block or the capture overruns
			// for every stream.
			n := c.dropped.Add(1)
			if n%50 == 1 {
				log.Printf("%s (%s): fan-out dropping periods: this host is too busy to process them in time (total: %d)", f.name, c.path, n)
			}
		}
	}
}

// closeConsumers closes every consumer feed so a blocked or subsequent Read
// returns io.EOF. Called once by Run after the source ends.
func (f *Fanout) closeConsumers() {
	for _, c := range f.consumers {
		close(c.ch)
	}
}

// Close ends the fan-out by closing the upstream source, which makes the next
// upstream Read fail and drives Run to close the consumer feeds. It is
// idempotent (a sync.Once guards the single upstream close), so the several
// teardown paths that reach for it (a deliberate stop, a spontaneous pump exit,
// a per-stream stage fault, shutdown) can all call it without double-closing the
// capture. Safe to call from a goroutine other than Run.
func (f *Fanout) Close() error {
	f.closeOnce.Do(func() { _ = f.src.Close() })
	return nil
}

func (c *fanoutConsumer) Negotiated() (rate, channels int) { return c.rate, c.channels }

// Read returns the next period, blocking until one is available or the feed is
// closed. A closed feed reports io.EOF, so the consumer's pipeline stage returns
// as it would at the end of any source.
func (c *fanoutConsumer) Read() (Period, error) {
	p, ok := <-c.ch
	if !ok {
		return Period{}, io.EOF
	}
	return p, nil
}

// Close is a no-op: the Fanout owns the shared capture's lifecycle and closing it
// (Fanout.Close) tears down every consumer. A consumer's pipeline stage never
// closes its own source.
func (c *fanoutConsumer) Close() error { return nil }
