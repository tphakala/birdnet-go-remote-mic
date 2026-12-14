//go:build linux

package audio

import (
	"errors"
	"fmt"
	"math"
	"time"

	capture "github.com/tphakala/go-audio-capture"

	"github.com/tphakala/birdnet-go-remote-mic/internal/config"
)

// captureStream is the subset of *capture.Stream the appliance uses; the seam
// lets tests substitute a stub with no hardware.
type captureStream interface {
	Negotiated() capture.Config
	Start() error
	Read(buf []byte) (int, error)
	Close() error
	// Xruns is the count of overruns (and suspends) the stream recovered from
	// inside Read.
	Xruns() uint64
	// LostFrames is the cumulative count of frames lost (never delivered) while
	// Read recovered from an overrun, a suspend or a restarted stall. It rises
	// before the recovering Read returns, so its rise across a Read is the loss
	// just before that Read's first frame. It is an estimate (see
	// capture.Stream.LostFrames).
	LostFrames() uint64
	// QueuedFrames estimates the frames the capture had taken in that the last
	// successful Read left in the buffer. It is set before that Read returns,
	// so the newest frame the Read returned was captured that many frames
	// before it returned (see capture.Stream.QueuedFrames).
	QueuedFrames() int
}

// openStream is a package var so tests can inject a fake capture layer.
var openStream = func(cfg capture.Config) (captureStream, error) {
	s, err := capture.Open(cfg)
	if err != nil {
		return nil, err
	}
	return s, nil
}

type captureSource struct {
	s          captureStream
	rate       int
	channels   int
	frameBytes int
	buf        []byte
}

// captureFormat maps a validated config format string to the go-audio-capture
// Format of the STREAM OUTPUT. config.Validate already rejects anything but
// "s16", so this is a belt-and-braces guard on the pipeline's output contract:
// the whole send path (L16 packetization, SDP byte math, Opus encode) is
// S16-only, and this fails loud the moment a new stream format is added to
// validation without wiring the rest of the pipeline. It is distinct from the
// hardware CAPTURE format, which OpenCaptureAt negotiates (S16, S32, or 24-bit
// S24_LE / S24_3LE) and downconverts to S16 so this output contract always holds.
func captureFormat(format string) (capture.Format, error) {
	switch format {
	case "s16", "":
		return capture.FormatS16LE, nil
	default:
		return 0, fmt.Errorf("audio: unsupported stream format %q (only s16 is supported)", format)
	}
}

// captureFormats is the order OpenCaptureAt negotiates the hardware capture
// format in: S16LE first (the common case, no conversion needed), then the wider
// fallbacks for interfaces that do not expose S16. S32LE stays ahead of the
// 24-bit formats so a device that already opened in S32 (e.g. the ZOOM AMS-24)
// keeps doing so, then S24LE (24-in-32) and S24_3LE (24 packed in 3 bytes, the
// native format of USB mics like the Apogee HypeMiC that offer only 24-bit). The
// stream output stays S16 either way; any wider capture is downconverted.
var captureFormats = []capture.Format{capture.FormatS16LE, capture.FormatS32LE, capture.FormatS24LE, capture.FormatS243LE}

// openNegotiate opens the device at the requested rate, trying each capture
// format in captureFormats order and returning the first that opens along with
// the format it opened with. A failure to open one format does not stop the
// next: a device can accept the requested rate only in a wider format (S32 or a
// 24-bit format), so even a *BadRateError from S16 must not short-circuit the
// remaining attempts. When no format opens it returns the most informative error,
// preferring a *BadRateError (which carries the supported rate range) or a
// *GeometryError (the period geometry was refused) over a raw driver error.
// Among format errors, one that names the device's channel range wins over one
// that does not (an S32-only or 24-bit-only device rejects S16 at any channel
// count, with no range).
func openNegotiate(device string, rate, channels int, geo Geometry) (captureStream, capture.Format, error) {
	var chosenErr error
	for _, f := range captureFormats {
		s, err := openStream(capture.Config{
			Device:       device,
			Rate:         rate,
			Channels:     channels,
			Format:       f,
			PeriodFrames: geo.PeriodFrames,
			Periods:      geo.Periods,
			BufferFrames: geo.BufferFrames,
		})
		if err == nil {
			return s, f, nil
		}
		chosenErr = preferRateError(chosenErr, err)
	}
	return nil, 0, chosenErr
}

// preferRateError keeps whichever of two open errors is more useful to report.
// A *BadRateError (it names the supported rate window) and a *GeometryError (the
// rate, channels and format were accepted and only the period geometry commit
// failed) both outrank every other error, so a caller sees the specific
// diagnostic rather than a bare EINVAL or a *BadFormatError from another format.
// Among errors of equal rank the FIRST is kept, so the reported error is the
// preferred format's (S16, tried first) rather than a narrower fallback's. The
// one tie-break: a *BadFormatError that names the device's channel range
// replaces an earlier one that does not.
func preferRateError(existing, next error) error {
	if existing == nil {
		return next
	}
	if openErrorRank(next) > openErrorRank(existing) {
		return next
	}
	if openErrorRank(next) == openErrorRank(existing) {
		prev, okPrev := errors.AsType[*capture.BadFormatError](existing)
		cur, okCur := errors.AsType[*capture.BadFormatError](next)
		if okPrev && okCur && prev.MaxChannels == 0 && cur.MaxChannels > 0 {
			return next
		}
	}
	return existing
}

// openErrorRank orders open errors for preferRateError: the specific ones
// (*BadRateError, *GeometryError) rank 1, everything else 0.
func openErrorRank(err error) int {
	if _, ok := errors.AsType[*capture.BadRateError](err); ok {
		return 1
	}
	if _, ok := errors.AsType[*capture.GeometryError](err); ok {
		return 1
	}
	return 0
}

// maxProbeChannels caps how many capture channels ResolveOpenChannels will probe
// for. It is sourced from the config channel cap so the two cannot drift.
const maxProbeChannels = config.MaxChannels

// ResolveOpenChannels returns the channel COUNT to open the device at so every
// channel in the 1-based selection is captured. ALSA opens a contiguous channel
// count starting at channel 0, so streaming channel N requires opening at least N
// channels; a device that cannot open exactly that count (a stereo-only interface
// asked for a single channel, say) is opened at the smallest supported count above
// it, and the selecting source drops the surplus. It probes counts from
// max(selection) up to maxProbeChannels with the non-blocking refine capability
// query (any capture format accepting the count wins). If none probes cleanly it
// falls back to max(selection) so the real open surfaces an honest error rather
// than this guessing. A device that supports the exact count is the common case
// and returns on the first probe.
func ResolveOpenChannels(device string, selection []int) int {
	maxSel := maxSelected(selection)
	for count := maxSel; count <= maxProbeChannels; count++ {
		for _, f := range captureFormats {
			if _, err := supportedRatesFn(device, count, f); err == nil {
				return count
			}
		}
	}
	return maxSel
}

// maxSelected returns the highest channel number in a 1-based selection, or 1 for
// an empty selection so the caller opens at least one channel.
func maxSelected(selection []int) int {
	m := 1
	for _, c := range selection {
		if c > m {
			m = c
		}
	}
	return m
}

// OpenCapture opens and starts a capture stream for dev, resolving the open
// channel count (ResolveOpenChannels over the union of the device's streams)
// itself for callers that do not. The appliance resolves per open attempt and
// calls OpenCaptureAt directly, so this convenience wrapper has no production
// caller today; it is kept for callers and tests that just want "open dev"
// without managing the count. See OpenCaptureAt.
func OpenCapture(dev *config.Device) (Source, error) {
	src, _, err := OpenCaptureAt(dev, ResolveOpenChannels(dev.Device, dev.StreamChannelUnion()), Geometry{})
	return src, err
}

// OpenCaptureAt opens and starts a capture stream for dev at openCh hardware
// channels, which the caller resolved (ResolveOpenChannels over the union of the
// device's streams) so the rate probe and the open agree on
// one count without re-probing. It negotiates the hardware capture format (S16LE
// preferred, then S32LE and the 24-bit S24LE / S24_3LE fallbacks) and, for a
// wider-than-S16 device, wraps the stream so every period is downconverted to
// S16LE. It returns the UNSELECTED base source
// carrying every opened channel: the fan-out layer meters all of them once, then
// each stream extracts its own channels with NewSelectingSource. It enforces the
// honest-rate policy: go-audio-capture already fails a rate it cannot deliver
// exactly, and OpenCaptureAt double-checks the negotiated rate matches the
// request. The caller's read goroutine should runtime.LockOSThread so the capture
// loop is not descheduled mid-period. geo is the requested period geometry and
// buffer target; the zero Geometry leaves both to the library default, and
// NegotiatedGeometry reports what the driver granted (a buffer target may be
// granted short).
func OpenCaptureAt(dev *config.Device, openCh int, geo Geometry) (Source, capture.Format, error) {
	// dev.Format is the stream OUTPUT format; guard it (S16-only) before touching
	// hardware. The capture format is negotiated separately below.
	if _, err := captureFormat(dev.Format); err != nil {
		return nil, 0, err
	}
	if openCh < 1 {
		openCh = 1
	}
	s, format, err := openNegotiate(dev.Device, dev.Rate, openCh, geo)
	if err != nil {
		return nil, 0, err
	}
	n := s.Negotiated()
	if n.Rate != dev.Rate {
		_ = s.Close()
		return nil, 0, fmt.Errorf("audio: negotiated rate %d Hz does not match requested %d Hz", n.Rate, dev.Rate)
	}
	// Honesty check on the channel count, mirroring the rate check: a stream's
	// selecting source extracts channel indices up to the opened count from the
	// negotiated buffer, so a device that delivered fewer channels than we opened
	// at would make a strided copy read out of bounds. ALSA pins the channel count
	// exactly (or fails the open), so this cannot trigger on the linux backend
	// today; the guard turns any future surprise into an honest error instead of a
	// panic in the capture pump.
	if n.Channels < openCh {
		_ = s.Close()
		return nil, 0, fmt.Errorf("audio: device negotiated %d channels but %d were requested", n.Channels, openCh)
	}
	if err := s.Start(); err != nil {
		_ = s.Close()
		return nil, 0, err
	}
	switch format {
	case capture.FormatS16LE:
		frameBytes := n.Channels * 2 // S16LE
		return &captureSource{
			s:          s,
			rate:       n.Rate,
			channels:   n.Channels,
			frameBytes: frameBytes,
			buf:        make([]byte, n.PeriodFrames*frameBytes),
		}, format, nil
	case capture.FormatS32LE:
		return newConvertingSource(s, n, format, downconvertS32ToS16), format, nil
	case capture.FormatS24LE:
		return newConvertingSource(s, n, format, downconvertS24LEToS16), format, nil
	case capture.FormatS243LE:
		return newConvertingSource(s, n, format, downconvertS243LEToS16), format, nil
	default:
		_ = s.Close()
		return nil, 0, fmt.Errorf("audio: negotiated unsupported capture format %v", format)
	}
}

// selectingSource wraps an interleaved S16LE Source opened at srcChannels and
// delivers only the selected channels, interleaved in selection order. This is
// how a device opened at a contiguous channel count (from channel 0) serves an
// arbitrary subset: a strided copy per frame extracts the wanted channels, so a
// stereo-only interface can serve a single-channel stream (and thus Opus). Like
// the sources it wraps it is single-consumer; the returned buffer is valid only
// until the next Read.
type selectingSource struct {
	inner Source
	rate  int
	srcCh int   // channels the inner source delivers (the open count)
	idx   []int // 0-based source channel indices to keep, in selection order
	out   []byte
}

// NewSelectingSource wraps inner to extract the 1-based selection from an
// srcChannels-wide interleaved S16 stream. It is how each fan-out stream picks
// its own channels from the shared capture. When the selection is exactly
// channels 1..srcChannels in order the extraction is a no-op, so inner is
// returned unwrapped and the hot path stays a plain passthrough.
func NewSelectingSource(inner Source, srcChannels int, selection []int) Source {
	idx := make([]int, len(selection))
	for i, c := range selection {
		idx[i] = c - 1
	}
	if len(idx) == srcChannels {
		passthrough := true
		for i, v := range idx {
			if v != i {
				passthrough = false
				break
			}
		}
		if passthrough {
			return inner
		}
	}
	rate, _ := inner.Negotiated()
	return &selectingSource{inner: inner, rate: rate, srcCh: srcChannels, idx: idx}
}

func (s *selectingSource) Negotiated() (rate, channels int) { return s.rate, len(s.idx) }

func (s *selectingSource) Read() (Period, error) {
	p, err := s.inner.Read()
	if err != nil {
		return Period{}, err
	}
	outCh := len(s.idx)
	need := p.Frames * outCh * 2 // S16LE
	if cap(s.out) < need {
		s.out = make([]byte, need)
	}
	out := s.out[:need]
	// Plain indexed copies on purpose: slicing a per-frame or per-sample window
	// to drop the bounds checks measured slower for the one- and two-channel
	// selections that dominate here (the per-frame window setup costs more than
	// the checks it removes), on amd64, arm64 and arm alike.
	srcFrameBytes := s.srcCh * 2
	for f := range p.Frames {
		base := f * srcFrameBytes
		o := f * outCh * 2
		for j, ci := range s.idx {
			so := base + ci*2
			out[o+j*2] = p.Buf[so]
			out[o+j*2+1] = p.Buf[so+1]
		}
	}
	p.Buf = out
	return p, nil
}

func (s *selectingSource) Close() error { return s.inner.Close() }

func (c *captureSource) Negotiated() (rate, channels int) { return c.rate, c.channels }

func (c *captureSource) Read() (Period, error) {
	n, err := c.s.Read(c.buf)
	if err != nil {
		return Period{}, err
	}
	return Period{Buf: c.buf[:n*c.frameBytes], Frames: n, Captured: periodEnd(c.s, c.rate)}, nil
}

func (c *captureSource) Close() error { return c.s.Close() }

func (c *captureSource) Overruns() uint64 { return c.s.Xruns() }

func (c *captureSource) LostFrames() uint64 { return c.s.LostFrames() }

func (c *captureSource) NegotiatedGeometry() Geometry { return streamGeometry(c.s) }

// streamGeometry reads the granted period geometry from a stream.
func streamGeometry(s captureStream) Geometry {
	n := s.Negotiated()
	return Geometry{PeriodFrames: n.PeriodFrames, Periods: n.Periods, BufferFrames: n.BufferFrames}
}

// periodEnd dates the end of the period a Read of s just returned: now, less
// the frames the capture reports that Read left queued, at most the stream's
// negotiated BufferFrames (none for a stream that reports no ring), so a
// period drained from a backlog after a stall carries the time it was
// captured, not the time it was read. The figure is the library's estimate,
// which can date periods early for a while after the device stops delivering
// without an error. Call it right after the Read returns, before any work on
// the period, so that work does not age the stamp.
func periodEnd(s captureStream, rate int) time.Time {
	now := time.Now()
	// Bounded by the ring, as the library bounds its own estimate, and below
	// the count whose conversion to nanoseconds would overflow.
	q := min(int64(s.QueuedFrames()), int64(s.Negotiated().BufferFrames), math.MaxInt64/int64(time.Second))
	if q <= 0 || rate <= 0 {
		return now
	}
	return now.Add(-(time.Duration(q) * time.Second / time.Duration(rate)))
}

// convertingSource wraps a wider-than-S16 capture stream (S32LE, or the 24-bit
// S24LE / S24_3LE) and delivers S16LE periods, so a 24/32-bit-only device looks
// like any other S16 Source to the pipeline. It keeps two reused buffers: in
// receives the raw capture period from the stream, out holds its S16 reduction.
// srcBytes is the width of one captured sample and reduce is the format-specific
// reduction to S16LE; both come from the negotiated capture format. Like
// captureSource it is single-consumer; out is valid only until the next Read.
type convertingSource struct {
	s        captureStream
	rate     int
	channels int
	srcBytes int                       // bytes per captured sample (from the capture Format)
	reduce   func(dst, src []byte) int // capture-format-specific reduction to S16LE
	in       []byte                    // raw capture read buffer
	out      []byte                    // S16LE output buffer
}

// newConvertingSource builds a convertingSource for the negotiated wide capture
// format. It derives the captured sample width from format.BytesPerSample() (so
// the read buffer can never drift from what the stream delivers) and sizes the
// output buffer to the S16LE reduction (2 bytes per sample). reduce must be the
// reduction matching format.
func newConvertingSource(s captureStream, n capture.Config, format capture.Format, reduce func(dst, src []byte) int) *convertingSource {
	srcBytes := format.BytesPerSample()
	return &convertingSource{
		s:        s,
		rate:     n.Rate,
		channels: n.Channels,
		srcBytes: srcBytes,
		reduce:   reduce,
		in:       make([]byte, n.PeriodFrames*n.Channels*srcBytes),
		out:      make([]byte, n.PeriodFrames*n.Channels*2), // S16LE
	}
}

func (c *convertingSource) Negotiated() (rate, channels int) { return c.rate, c.channels }

func (c *convertingSource) Read() (Period, error) {
	n, err := c.s.Read(c.in)
	if err != nil {
		return Period{}, err
	}
	// Dated before the reduction, which takes longer the wider and faster the
	// capture.
	end := periodEnd(c.s, c.rate)
	nbytes := c.reduce(c.out, c.in[:n*c.channels*c.srcBytes])
	return Period{Buf: c.out[:nbytes], Frames: n, Captured: end}, nil
}

func (c *convertingSource) Close() error { return c.s.Close() }

func (c *convertingSource) Overruns() uint64 { return c.s.Xruns() }

func (c *convertingSource) LostFrames() uint64 { return c.s.LostFrames() }

func (c *convertingSource) NegotiatedGeometry() Geometry { return streamGeometry(c.s) }
