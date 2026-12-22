//go:build linux

package audio

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	capture "github.com/tphakala/go-audio-capture"

	"github.com/tphakala/birdnet-go-remote-mic/internal/config"
)

// stubStream is a captureStream that reports a fixed negotiated config.
type stubStream struct {
	neg     capture.Config
	started bool
	closed  bool
	xruns   uint64
}

func (s *stubStream) Negotiated() capture.Config { return s.neg }
func (s *stubStream) Start() error               { s.started = true; return nil }
func (s *stubStream) Read(buf []byte) (int, error) {
	return len(buf) / 2, nil
}
func (s *stubStream) Close() error       { s.closed = true; return nil }
func (s *stubStream) Xruns() uint64      { return s.xruns }
func (s *stubStream) LostFrames() uint64 { return 0 }
func (s *stubStream) QueuedFrames() int  { return 0 }

func swapOpenStream(neg capture.Config) (stub *stubStream, restore func()) {
	stub = &stubStream{neg: neg}
	prev := openStream
	openStream = func(capture.Config) (captureStream, error) { return stub, nil }
	return stub, func() { openStream = prev }
}

// swapMonoProbe stubs the channel-resolution probe (supportedRatesFn) so a test
// that calls the OpenCapture convenience wrapper resolves to one channel without
// touching real hardware. OpenCapture runs ResolveOpenChannels first, which
// probes supportedRatesFn: on a dev host with a multi-channel capture card at
// hw:1,0 the live probe resolves to that card's count and then mismatches a mono
// stub, so these tests failed on any machine with a sound card (#59). Restoring
// the previous seam is the caller's job (defer swapMonoProbe()()).
func swapMonoProbe() func() {
	return swapSupportedRates(func(_ string, ch int, _ capture.Format) (capture.RateSupport, error) {
		if ch == 1 {
			return capture.RateSupport{Rates: []int{48000}}, nil
		}
		return capture.RateSupport{}, &capture.BadFormatError{Channels: ch}
	})
}

func TestCaptureFormat(t *testing.T) {
	for _, f := range []string{testFmtS16, ""} {
		got, err := captureFormat(f)
		if err != nil || got != capture.FormatS16LE {
			t.Errorf("captureFormat(%q) = %v, %v; want FormatS16LE, nil", f, got, err)
		}
	}
	if _, err := captureFormat("s32"); err == nil {
		t.Error("captureFormat(\"s32\") = nil error, want unsupported-format error")
	}
}

func TestOpenCaptureRejectsUnknownFormat(t *testing.T) {
	// A format that config.Validate does not (yet) permit must fail loud rather
	// than silently fall back to S16LE and corrupt the byte math.
	defer swapMonoProbe()()
	if _, err := OpenCapture(&config.Device{Device: testDevID, Rate: 48000, Format: "s32", Streams: []config.Stream{{Channels: []int{1}}}}); err == nil {
		t.Fatal("OpenCapture accepted format s32, want error")
	}
}

func TestOpenCaptureAtRejectsNegotiatedBelowOpenCount(t *testing.T) {
	// OpenCaptureAt opens at openCh channels and returns the unselected base; each
	// stream selects its channels downstream. If the driver negotiates FEWER
	// channels than were opened, a stream's strided selecting copy could read past
	// the buffer, so OpenCaptureAt must reject before Start and close the stream.
	stub, restore := swapOpenStream(capture.Config{Rate: 48000, Channels: 1, PeriodFrames: 960})
	defer restore()
	if _, _, err := OpenCaptureAt(&config.Device{Device: testDevID, Rate: 48000, Format: testFmtS16, Streams: []config.Stream{{Channels: []int{1}}}}, 2, Geometry{}); err == nil {
		t.Fatal("OpenCaptureAt accepted a device negotiating 1 channel when 2 were opened, want error")
	}
	if stub.started {
		t.Error("OpenCaptureAt started the stream despite the channel-count mismatch")
	}
	if !stub.closed {
		t.Error("OpenCaptureAt did not close the stream on the channel-count mismatch")
	}
}

func TestOpenCapturePassesS16Format(t *testing.T) {
	defer swapMonoProbe()()
	var got capture.Format
	prev := openStream
	openStream = func(cfg capture.Config) (captureStream, error) {
		got = cfg.Format
		return &stubStream{neg: capture.Config{Rate: 48000, Channels: 1, PeriodFrames: 960}}, nil
	}
	defer func() { openStream = prev }()
	src, err := OpenCapture(&config.Device{Device: testDevID, Rate: 48000, Format: testFmtS16, Streams: []config.Stream{{Channels: []int{1}}}})
	if err != nil {
		t.Fatalf("OpenCapture: %v", err)
	}
	defer func() { _ = src.Close() }()
	if got != capture.FormatS16LE {
		t.Errorf("openStream got Format %v, want FormatS16LE", got)
	}
}

// The capture's recovered-overrun count must reach the appliance through the
// metered wrapper it actually holds, read live rather than snapshotted at open.
func TestOverrunsForwardedFromCapture(t *testing.T) {
	defer swapMonoProbe()()
	stub, restore := swapOpenStream(capture.Config{Rate: 48000, Channels: 1, PeriodFrames: 960})
	defer restore()
	src, err := OpenCapture(&config.Device{Device: testDevID, Rate: 48000, Format: testFmtS16, Streams: []config.Stream{{Channels: []int{1}}}})
	if err != nil {
		t.Fatalf("OpenCapture: %v", err)
	}
	defer func() { _ = src.Close() }()
	metered := NewMeteredSource(src, &recordingObserver{})

	if got := Overruns(metered); got != 0 {
		t.Fatalf("Overruns before any xrun = %d, want 0", got)
	}
	stub.xruns = 3
	if got := Overruns(src); got != 3 {
		t.Errorf("Overruns(capture) = %d, want 3", got)
	}
	if got := Overruns(metered); got != 3 {
		t.Errorf("Overruns(metered) = %d, want 3", got)
	}
}

func TestOverrunsZeroForUncountedSource(t *testing.T) {
	t.Parallel()
	if got := Overruns(NewFakeSource(48000, 1, nil)); got != 0 {
		t.Errorf("Overruns(fake) = %d, want 0", got)
	}
}

func TestOpenCaptureAtReturnsNegotiatedFormatAndGeometry(t *testing.T) {
	// The negotiated hardware capture format is surfaced in device status, so
	// OpenCaptureAt returns it alongside the source. A native-S16 device reports
	// s16; a device that only opens in a wider format (here S24_3LE, the Apogee
	// HypeMiC case from #76) reports that wider format even though the stream is
	// downconverted to S16LE. The requested period geometry and buffer target
	// must reach every format attempt, and the granted geometry is readable from
	// the source (plain and converting alike).
	geo := Geometry{PeriodFrames: 1920, Periods: 8, BufferFrames: 24000}
	cases := []struct {
		name       string
		openFormat capture.Format
		want       capture.Format
	}{
		{"native s16", capture.FormatS16LE, capture.FormatS16LE},
		{"wide s32", capture.FormatS32LE, capture.FormatS32LE},
		{"wide s24_le", capture.FormatS24LE, capture.FormatS24LE},
		{"wide s24_3le", capture.FormatS243LE, capture.FormatS243LE},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prev := openStream
			openStream = func(cfg capture.Config) (captureStream, error) {
				if cfg.PeriodFrames != geo.PeriodFrames || cfg.Periods != geo.Periods || cfg.BufferFrames != geo.BufferFrames {
					t.Errorf("format %v opened with geometry %d x %d (buffer %d), want %d x %d (buffer %d)", cfg.Format,
						cfg.PeriodFrames, cfg.Periods, cfg.BufferFrames, geo.PeriodFrames, geo.Periods, geo.BufferFrames)
				}
				if cfg.Format != tc.openFormat {
					return nil, &capture.BadFormatError{Channels: cfg.Channels, Format: cfg.Format}
				}
				return &stubStream{neg: capture.Config{Rate: 48000, Channels: 1, PeriodFrames: geo.PeriodFrames, Periods: geo.Periods, BufferFrames: geo.BufferFrames}}, nil
			}
			defer func() { openStream = prev }()

			src, format, err := OpenCaptureAt(&config.Device{Device: testDevID, Rate: 48000, Format: testFmtS16, Streams: []config.Stream{{Channels: []int{1}}}}, 1, geo)
			if err != nil {
				t.Fatalf("OpenCaptureAt: %v", err)
			}
			defer func() { _ = src.Close() }()
			if format != tc.want {
				t.Errorf("negotiated format = %v (%q), want %v", format, format.String(), tc.want)
			}
			if got, ok := NegotiatedGeometry(src); !ok || got != geo {
				t.Errorf("NegotiatedGeometry = %+v, %v; want %+v, true", got, ok, geo)
			}
		})
	}
}

// twoChanStub negotiates 2 channels and emits interleaved S16 with a distinct
// value per channel (ch0=0x1111, ch1=0x2222), so a test can prove which channel
// the selecting source kept.
type twoChanStub struct {
	neg     capture.Config
	started bool
	closed  bool
}

func (s *twoChanStub) Negotiated() capture.Config { return s.neg }
func (s *twoChanStub) Start() error               { s.started = true; return nil }
func (s *twoChanStub) Read(buf []byte) (int, error) {
	frames := len(buf) / 4 // 2 channels x S16
	for f := range frames {
		binary.LittleEndian.PutUint16(buf[f*4:], 0x1111)
		binary.LittleEndian.PutUint16(buf[f*4+2:], 0x2222)
	}
	return frames, nil
}
func (s *twoChanStub) Close() error       { s.closed = true; return nil }
func (s *twoChanStub) Xruns() uint64      { return 0 }
func (s *twoChanStub) LostFrames() uint64 { return 0 }
func (s *twoChanStub) QueuedFrames() int  { return 0 }

func TestOpenCaptureOpensAtResolvedCountUnselected(t *testing.T) {
	// A stereo-only device (opens only at 2 channels) with a single-channel
	// selection: OpenCapture resolves the open count to 2 (ResolveOpenChannels over
	// the stream channel union) and returns the UNSELECTED base carrying BOTH
	// channels interleaved. A stream reduces 2->1 downstream with NewSelectingSource;
	// the base itself no longer selects.
	restoreCh := swapSupportedRates(func(_ string, ch int, _ capture.Format) (capture.RateSupport, error) {
		if ch == 2 {
			return capture.RateSupport{Rates: []int{48000}}, nil
		}
		return capture.RateSupport{}, &capture.BadFormatError{Channels: ch}
	})
	defer restoreCh()

	var opened int
	prev := openStream
	openStream = func(cfg capture.Config) (captureStream, error) {
		opened = cfg.Channels
		return &twoChanStub{neg: capture.Config{Rate: 48000, Channels: 2, PeriodFrames: 3}}, nil
	}
	defer func() { openStream = prev }()

	src, err := OpenCapture(&config.Device{Device: testDevID, Rate: 48000, Format: testFmtS16, Streams: []config.Stream{{Channels: []int{1}}}})
	if err != nil {
		t.Fatalf("OpenCapture: %v", err)
	}
	defer func() { _ = src.Close() }()
	if opened != 2 {
		t.Errorf("hardware opened at %d channels, want 2 (stereo-only, resolved from the selection)", opened)
	}
	if _, ch := src.Negotiated(); ch != 2 {
		t.Fatalf("base delivers %d channels, want 2 (unselected: selection happens per stream)", ch)
	}
	p, err := src.Read()
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if p.Frames == 0 {
		t.Fatal("Read returned 0 frames")
	}
	// The base is interleaved: channel 0 = 0x1111, channel 1 = 0x2222.
	if s := int16(binary.LittleEndian.Uint16(p.Buf[0:])); s != 0x1111 {
		t.Errorf("channel 0 sample = %#x, want 0x1111", uint16(s))
	}
	if s := int16(binary.LittleEndian.Uint16(p.Buf[2:])); s != 0x2222 {
		t.Errorf("channel 1 sample = %#x, want 0x2222 (base keeps every channel)", uint16(s))
	}
}

// s32Stream is a captureStream that emits fixed interleaved S32LE sample data,
// for exercising OpenCapture's S32 fallback and the converting source.
type s32Stream struct {
	neg     capture.Config
	samples []int32
	closed  bool
	xruns   uint64
}

func (s *s32Stream) Negotiated() capture.Config { return s.neg }
func (s *s32Stream) Start() error               { return nil }
func (s *s32Stream) Read(buf []byte) (int, error) {
	for i, v := range s.samples {
		binary.LittleEndian.PutUint32(buf[i*4:], uint32(v))
	}
	return len(s.samples) / s.neg.Channels, nil
}
func (s *s32Stream) Close() error       { s.closed = true; return nil }
func (s *s32Stream) Xruns() uint64      { return s.xruns }
func (s *s32Stream) LostFrames() uint64 { return 0 }
func (s *s32Stream) QueuedFrames() int  { return 0 }

func TestOpenCaptureFallsBackToS32AndDownconverts(t *testing.T) {
	// The device rejects S16 (here with a rate error, which must NOT short-circuit
	// the S32 attempt), then opens in S32. Each S32 sample is downconverted to its
	// top 16 bits before reaching the pipeline.
	defer swapMonoProbe()()
	fake := &s32Stream{
		neg:     capture.Config{Rate: 48000, Channels: 1, PeriodFrames: 2},
		samples: []int32{0x11112222, 0x33334444},
	}
	var tried []capture.Format
	prev := openStream
	openStream = func(cfg capture.Config) (captureStream, error) {
		tried = append(tried, cfg.Format)
		if cfg.Format == capture.FormatS16LE {
			return nil, &capture.BadRateError{Requested: cfg.Rate}
		}
		return fake, nil
	}
	defer func() { openStream = prev }()

	src, err := OpenCapture(&config.Device{Device: testDevID, Rate: 48000, Format: testFmtS16, Streams: []config.Stream{{Channels: []int{1}}}})
	if err != nil {
		t.Fatalf("OpenCapture: %v", err)
	}
	defer func() { _ = src.Close() }()

	if len(tried) != 2 || tried[0] != capture.FormatS16LE || tried[1] != capture.FormatS32LE {
		t.Fatalf("tried formats = %v, want [FormatS16LE FormatS32LE]", tried)
	}
	if r, ch := src.Negotiated(); r != 48000 || ch != 1 {
		t.Errorf("Negotiated = %d, %d; want 48000, 1", r, ch)
	}
	p, err := src.Read()
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if p.Frames != 2 {
		t.Errorf("frames = %d, want 2", p.Frames)
	}
	want := []int16{0x1111, 0x3333}
	if len(p.Buf) != len(want)*2 {
		t.Fatalf("buf len = %d, want %d", len(p.Buf), len(want)*2)
	}
	for i, w := range want {
		if got := int16(binary.LittleEndian.Uint16(p.Buf[i*2:])); got != w {
			t.Errorf("sample %d = %#04x, want %#04x", i, uint16(got), uint16(w))
		}
	}
	// A converting source forwards the stream's overrun count like the plain one.
	fake.xruns = 4
	if got := Overruns(src); got != 4 {
		t.Errorf("Overruns = %d, want 4", got)
	}
	if err := src.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !fake.closed {
		t.Error("Close did not close the underlying S32 stream")
	}
}

// s243Stream emits fixed interleaved S24_3LE data (24-bit samples packed in 3
// bytes), for exercising OpenCapture's S24_3LE fallback and its converting source.
type s243Stream struct {
	neg     capture.Config
	samples [][3]byte
	closed  bool
}

func (s *s243Stream) Negotiated() capture.Config { return s.neg }
func (s *s243Stream) Start() error               { return nil }
func (s *s243Stream) Read(buf []byte) (int, error) {
	for i, smp := range s.samples {
		copy(buf[i*3:], smp[:])
	}
	return len(s.samples) / s.neg.Channels, nil
}
func (s *s243Stream) Close() error       { s.closed = true; return nil }
func (s *s243Stream) Xruns() uint64      { return 0 }
func (s *s243Stream) LostFrames() uint64 { return 0 }
func (s *s243Stream) QueuedFrames() int  { return 0 }

func TestOpenCaptureFallsBackToS243LEAndDownconverts(t *testing.T) {
	// The Apogee HypeMiC (issue #76) exposes only native 24-bit packed capture, so
	// S16, S32, and S24_LE all fail and the device opens in S24_3LE. Negotiation
	// walks captureFormats in order and each 3-byte sample is downconverted to its
	// top 16 bits before reaching the pipeline.
	defer swapMonoProbe()()
	fake := &s243Stream{
		neg:     capture.Config{Rate: 96000, Channels: 1, PeriodFrames: 2},
		samples: [][3]byte{{0x11, 0x22, 0x33}, {0x44, 0x55, 0x66}},
	}
	var tried []capture.Format
	prev := openStream
	openStream = func(cfg capture.Config) (captureStream, error) {
		tried = append(tried, cfg.Format)
		if cfg.Format == capture.FormatS243LE {
			return fake, nil
		}
		return nil, &capture.BadFormatError{Channels: cfg.Channels, Format: cfg.Format}
	}
	defer func() { openStream = prev }()

	src, err := OpenCapture(&config.Device{Device: testDevID, Rate: 96000, Format: testFmtS16, Streams: []config.Stream{{Channels: []int{1}}}})
	if err != nil {
		t.Fatalf("OpenCapture: %v", err)
	}
	defer func() { _ = src.Close() }()

	wantTried := []capture.Format{capture.FormatS16LE, capture.FormatS32LE, capture.FormatS24LE, capture.FormatS243LE}
	if len(tried) != len(wantTried) {
		t.Fatalf("tried formats = %v, want %v", tried, wantTried)
	}
	for i, w := range wantTried {
		if tried[i] != w {
			t.Fatalf("tried formats = %v, want %v", tried, wantTried)
		}
	}
	if r, ch := src.Negotiated(); r != 96000 || ch != 1 {
		t.Errorf("Negotiated = %d, %d; want 96000, 1", r, ch)
	}
	p, err := src.Read()
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if p.Frames != 2 {
		t.Errorf("frames = %d, want 2", p.Frames)
	}
	// int16(sample24>>8): the top 16 bits, i.e. bytes [1] and [2] of each sample.
	want := []int16{0x3322, 0x6655}
	if len(p.Buf) != len(want)*2 {
		t.Fatalf("buf len = %d, want %d", len(p.Buf), len(want)*2)
	}
	for i, w := range want {
		if got := int16(binary.LittleEndian.Uint16(p.Buf[i*2:])); got != w {
			t.Errorf("sample %d = %#04x, want %#04x", i, uint16(got), uint16(w))
		}
	}
	if err := src.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !fake.closed {
		t.Error("Close did not close the underlying S24_3LE stream")
	}
}

// s24leStream emits fixed interleaved S24_LE data: 24 valid bits in the low 3
// bytes of a 4-byte word. Its 4th byte is deliberately non-zero (unreliable
// device padding) so a test can prove the converting source ignores it.
type s24leStream struct {
	neg    capture.Config
	words  [][4]byte
	closed bool
}

func (s *s24leStream) Negotiated() capture.Config { return s.neg }
func (s *s24leStream) Start() error               { return nil }
func (s *s24leStream) Read(buf []byte) (int, error) {
	for i, w := range s.words {
		copy(buf[i*4:], w[:])
	}
	return len(s.words) / s.neg.Channels, nil
}
func (s *s24leStream) Close() error       { s.closed = true; return nil }
func (s *s24leStream) Xruns() uint64      { return 0 }
func (s *s24leStream) LostFrames() uint64 { return 0 }
func (s *s24leStream) QueuedFrames() int  { return 0 }

func TestOpenCaptureFallsBackToS24LEAndDownconverts(t *testing.T) {
	// A 24-in-32 interface: S16 and S32 fail and the device opens in S24_LE, before
	// S24_3LE is tried. The 4th byte of each word is unreliable padding (here 0xFF
	// then 0x00); the converting source must reduce from the low-3-byte 24-bit
	// value and ignore that byte, so the same 24-bit values as the S24_3LE case
	// yield the same S16 output.
	defer swapMonoProbe()()
	fake := &s24leStream{
		neg:   capture.Config{Rate: 48000, Channels: 1, PeriodFrames: 2},
		words: [][4]byte{{0x11, 0x22, 0x33, 0xFF}, {0x44, 0x55, 0x66, 0x00}},
	}
	var tried []capture.Format
	prev := openStream
	openStream = func(cfg capture.Config) (captureStream, error) {
		tried = append(tried, cfg.Format)
		if cfg.Format == capture.FormatS24LE {
			return fake, nil
		}
		return nil, &capture.BadFormatError{Channels: cfg.Channels, Format: cfg.Format}
	}
	defer func() { openStream = prev }()

	src, err := OpenCapture(&config.Device{Device: testDevID, Rate: 48000, Format: testFmtS16, Streams: []config.Stream{{Channels: []int{1}}}})
	if err != nil {
		t.Fatalf("OpenCapture: %v", err)
	}
	defer func() { _ = src.Close() }()

	// Negotiation stops at S24_LE, so S24_3LE is never tried.
	wantTried := []capture.Format{capture.FormatS16LE, capture.FormatS32LE, capture.FormatS24LE}
	if len(tried) != len(wantTried) {
		t.Fatalf("tried formats = %v, want %v", tried, wantTried)
	}
	for i, w := range wantTried {
		if tried[i] != w {
			t.Fatalf("tried formats = %v, want %v", tried, wantTried)
		}
	}
	p, err := src.Read()
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	want := []int16{0x3322, 0x6655}
	if len(p.Buf) != len(want)*2 {
		t.Fatalf("buf len = %d, want %d", len(p.Buf), len(want)*2)
	}
	for i, w := range want {
		if got := int16(binary.LittleEndian.Uint16(p.Buf[i*2:])); got != w {
			t.Errorf("sample %d = %#04x, want %#04x (padding byte must not leak)", i, uint16(got), uint16(w))
		}
	}
	if err := src.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !fake.closed {
		t.Error("Close did not close the underlying S24_LE stream")
	}
}

func TestOpenCapturePrefersRateErrorAcrossFormats(t *testing.T) {
	// preferRateError must surface a *BadRateError over a raw driver error
	// whichever format produced it, and when BOTH formats reject the rate it must
	// keep the FIRST (S16) error so the reported range is the preferred format's,
	// not the narrower fallback's. Min identifies which format's error survived.
	defer swapMonoProbe()()
	raw := errors.New("alsa: HW_REFINE: invalid argument")
	s16Rate := &capture.BadRateError{Requested: 384000, Min: 16000, Max: 384000}
	s32Rate := &capture.BadRateError{Requested: 384000, Min: 44100, Max: 96000}
	cases := []struct {
		name     string
		s16, s32 error
		wantRate bool // expect a *BadRateError to surface
		wantMin  int  // Min of the surfaced range (identifies which format's error)
	}{
		{"raw_then_rate", raw, s32Rate, true, 44100},            // S32 rate error beats S16 raw
		{"rate_then_raw", s16Rate, raw, true, 16000},            // S16 rate error kept over S32 raw
		{"both_rate_keep_first", s16Rate, s32Rate, true, 16000}, // S16 (first) range wins
		{"both_raw", raw, errors.New("other"), false, 0},        // no rate error to prefer
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prev := openStream
			openStream = func(cfg capture.Config) (captureStream, error) {
				if cfg.Format == capture.FormatS16LE {
					return nil, tc.s16
				}
				return nil, tc.s32
			}
			defer func() { openStream = prev }()

			_, err := OpenCapture(&config.Device{Device: testDevID, Rate: 384000, Format: testFmtS16, Streams: []config.Stream{{Channels: []int{1}}}})
			var bre *capture.BadRateError
			if got := errors.As(err, &bre); got != tc.wantRate {
				t.Fatalf("errors.As BadRateError = %v, want %v (err=%v)", got, tc.wantRate, err)
			}
			if tc.wantRate && bre.Min != tc.wantMin {
				t.Errorf("surfaced range Min = %d, want %d (wrong format's error surfaced)", bre.Min, tc.wantMin)
			}
		})
	}
}

func TestOpenCapturePrefersGeometryError(t *testing.T) {
	// A *GeometryError means the rate, channels and format were accepted and only
	// the period geometry commit failed, so it must surface over a
	// *BadFormatError or a raw errno from another format. It ranks equal to a
	// *BadRateError and the FIRST of two equal-rank errors is kept. Rate
	// identifies which instance survived.
	defer swapMonoProbe()()
	raw := errors.New("alsa: HW_REFINE: invalid argument")
	badFmt := &capture.BadFormatError{Rate: 384000, Channels: 1, Format: capture.FormatS16LE}
	geoA := &capture.GeometryError{Rate: 111, Err: syscall.EINVAL}
	geoB := &capture.GeometryError{Rate: 222, Err: syscall.EINVAL}
	badRate := &capture.BadRateError{Requested: 384000, Min: 16000, Max: 96000}
	cases := []struct {
		name     string
		s16, s32 error
		wantGeo  int // Rate of the surfaced GeometryError, 0 for none
		wantRate bool
	}{
		{"bad_format_then_geometry", badFmt, geoA, 111, false},
		{"raw_then_geometry", raw, geoA, 111, false},
		{"geometry_then_raw", geoA, raw, 111, false},
		{"geometry_then_bad_rate", geoA, badRate, 111, false},
		{"bad_rate_then_geometry", badRate, geoA, 0, true},
		{"geometry_then_geometry", geoA, geoB, 111, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prev := openStream
			openStream = func(cfg capture.Config) (captureStream, error) {
				if cfg.Format == capture.FormatS16LE {
					return nil, tc.s16
				}
				return nil, tc.s32
			}
			defer func() { openStream = prev }()

			_, err := OpenCapture(&config.Device{Device: testDevID, Rate: 384000, Format: testFmtS16, Streams: []config.Stream{{Channels: []int{1}}}})
			ge, isGeo := errors.AsType[*capture.GeometryError](err)
			if tc.wantGeo != 0 {
				if !isGeo || ge.Rate != tc.wantGeo {
					t.Fatalf("surfaced error = %v, want GeometryError with Rate %d", err, tc.wantGeo)
				}
			} else if isGeo {
				t.Fatalf("surfaced error = %v, want no GeometryError", err)
			}
			if _, isRate := errors.AsType[*capture.BadRateError](err); isRate != tc.wantRate {
				t.Errorf("BadRateError surfaced = %v, want %v (err=%v)", isRate, tc.wantRate, err)
			}
		})
	}
}

func TestOpenCaptureKeepsBusyError(t *testing.T) {
	// A device held by another process fails every format with ErrDeviceInUse; the
	// caller (the open retry) must still be able to match it. When a later format
	// fails differently, the first error is kept.
	defer swapMonoProbe()()
	raw := errors.New("alsa: HW_REFINE: invalid argument")
	cases := []struct {
		name     string
		s16, s32 error
	}{
		{"all_busy", capture.ErrDeviceInUse, capture.ErrDeviceInUse},
		{"busy_then_raw", capture.ErrDeviceInUse, raw},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prev := openStream
			openStream = func(cfg capture.Config) (captureStream, error) {
				if cfg.Format == capture.FormatS16LE {
					return nil, tc.s16
				}
				return nil, tc.s32
			}
			defer func() { openStream = prev }()

			_, err := OpenCapture(&config.Device{Device: testDevID, Rate: 48000, Format: testFmtS16, Streams: []config.Stream{{Channels: []int{1}}}})
			if !errors.Is(err, capture.ErrDeviceInUse) {
				t.Fatalf("OpenCapture error = %v, want ErrDeviceInUse", err)
			}
		})
	}
}

func TestOpenCaptureRejectsRateMismatch(t *testing.T) {
	// Requested 256000 but the driver negotiated 48000: OpenCapture must refuse
	// rather than silently deliver the wrong rate.
	defer swapMonoProbe()()
	stub, restore := swapOpenStream(capture.Config{Rate: 48000, Channels: 1, PeriodFrames: 960})
	defer restore()
	if _, err := OpenCapture(&config.Device{Device: testDevID, Rate: 256000, Format: testFmtS16, Streams: []config.Stream{{Channels: []int{1}}}}); err == nil {
		t.Fatal("OpenCapture accepted a rate mismatch, want error")
	}
	if !stub.closed {
		t.Error("OpenCapture did not close the stream on the mismatch")
	}
}

func TestOpenCaptureStartsAndReads(t *testing.T) {
	defer swapMonoProbe()()
	_, restore := swapOpenStream(capture.Config{Rate: 256000, Channels: 1, PeriodFrames: 5120})
	defer restore()
	src, err := OpenCapture(&config.Device{Device: testDevID, Rate: 256000, Format: testFmtS16, Streams: []config.Stream{{Channels: []int{1}}}})
	if err != nil {
		t.Fatalf("OpenCapture: %v", err)
	}
	defer func() { _ = src.Close() }()
	rate, ch := src.Negotiated()
	if rate != 256000 || ch != 1 {
		t.Errorf("Negotiated = %d, %d; want 256000, 1", rate, ch)
	}
	p, err := src.Read()
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if p.Frames != 5120 { // buffer is PeriodFrames*frameBytes; stub returns len/2 frames
		t.Errorf("Read frames = %d, want 5120", p.Frames)
	}
}

// TestOpenCaptureAtOpensAtGivenCount verifies the caller-resolved open channel
// count is what reaches the hardware open, so the appliance can resolve it once
// (for the rate probe and the open) instead of re-probing here.
func TestOpenCaptureAtOpensAtGivenCount(t *testing.T) {
	var got int
	prev := openStream
	openStream = func(cfg capture.Config) (captureStream, error) {
		got = cfg.Channels
		// The zero Geometry stays the library default: the channel probe and the
		// appliance's floor after a refused buffer use it, so no buffer target may
		// be injected here.
		if cfg.PeriodFrames != 0 || cfg.Periods != 0 || cfg.BufferFrames != 0 {
			t.Errorf("zero Geometry sent PeriodFrames=%d Periods=%d BufferFrames=%d, want all 0", cfg.PeriodFrames, cfg.Periods, cfg.BufferFrames)
		}
		return &stubStream{neg: capture.Config{Rate: 48000, Channels: cfg.Channels, PeriodFrames: 960}}, nil
	}
	defer func() { openStream = prev }()
	src, _, err := OpenCaptureAt(&config.Device{Device: testDevID, Rate: 48000, Format: testFmtS16, Streams: []config.Stream{{Channels: []int{1}}}}, 2, Geometry{})
	if err != nil {
		t.Fatalf("OpenCaptureAt: %v", err)
	}
	defer func() { _ = src.Close() }()
	if got != 2 {
		t.Errorf("hardware opened at %d channels, want the given 2", got)
	}
	if _, ch := src.Negotiated(); ch != 2 {
		t.Errorf("base delivers %d channels, want the 2 opened (unselected)", ch)
	}
}

func TestOpenCapturePrefersRangedFormatError(t *testing.T) {
	// A *BadFormatError that names the device's channel range is kept over one
	// that does not (an S32-only device rejects S16 at any channel count, with
	// no range). Only a tie-break between format errors: a rate error still
	// wins, and a raw error from an earlier format is not replaced.
	defer swapMonoProbe()()
	raw := errors.New("alsa: HW_REFINE: invalid argument")
	unranged := &capture.BadFormatError{Format: capture.FormatS16LE}
	unranged2 := &capture.BadFormatError{Format: capture.FormatS32LE}
	ranged := &capture.BadFormatError{Format: capture.FormatS32LE, MaxChannels: 2}
	ranged2 := &capture.BadFormatError{Format: capture.FormatS24LE, MaxChannels: 4}
	rate := &capture.BadRateError{Requested: 384000, Min: 44100, Max: 96000}
	cases := []struct {
		name     string
		s16, s32 error
		want     error
	}{
		{"unranged_then_ranged", unranged, ranged, ranged},
		{"ranged_then_ranged_keeps_first", ranged, ranged2, ranged},
		{"ranged_then_unranged_keeps_first", ranged, unranged, ranged},
		{"raw_then_ranged_keeps_raw", raw, ranged, raw},
		{"unranged_then_unranged_keeps_first", unranged, unranged2, unranged},
		{"unranged_then_rate", unranged, rate, rate},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prev := openStream
			openStream = func(cfg capture.Config) (captureStream, error) {
				if cfg.Format == capture.FormatS16LE {
					return nil, tc.s16
				}
				return nil, tc.s32
			}
			defer func() { openStream = prev }()

			_, err := OpenCapture(&config.Device{Device: testDevID, Rate: 384000, Format: testFmtS16, Streams: []config.Stream{{Channels: []int{1}}}})
			if !errors.Is(err, tc.want) {
				t.Fatalf("surfaced %v, want %v", err, tc.want)
			}
		})
	}
}

// lossyRead is one scripted Read of lossyStream: the frames it returns and the
// frames the stream counts as lost just before them.
type lossyRead struct {
	frames int
	lost   uint64
}

// lossyStream is a captureStream that plays a script of reads, raising its
// lost-frame count inside the Read that recovered, before it returns (as
// go-audio-capture does), and ends with io.EOF.
type lossyStream struct {
	neg    capture.Config
	script []lossyRead
	lost   uint64
}

func (s *lossyStream) Negotiated() capture.Config { return s.neg }
func (s *lossyStream) Start() error               { return nil }
func (s *lossyStream) Read([]byte) (int, error) {
	if len(s.script) == 0 {
		return 0, io.EOF
	}
	r := s.script[0]
	s.script = s.script[1:]
	s.lost += r.lost
	return r.frames, nil
}
func (s *lossyStream) Close() error       { return nil }
func (s *lossyStream) Xruns() uint64      { return 0 }
func (s *lossyStream) LostFrames() uint64 { return s.lost }
func (s *lossyStream) QueuedFrames() int  { return 0 }

// TestCaptureLostFramesLeaveGapInStreamPosition pins that the frames the
// capture reports lost in the Read that recovered move that Read's period, and
// every later one, by exactly that many frames, through the production wiring
// (capture adapter, metered wrapper, fan-out, selecting source), for the plain
// and the converting adapter.
func TestCaptureLostFramesLeaveGapInStreamPosition(t *testing.T) {
	// Not parallel: swaps the openStream seam.
	for _, format := range []capture.Format{capture.FormatS16LE, capture.FormatS32LE} {
		t.Run(format.String(), func(t *testing.T) {
			src := openFormatCapture(t, format, &lossyStream{
				neg:    capture.Config{Rate: 48000, Channels: 2, PeriodFrames: 480},
				script: []lossyRead{{480, 0}, {480, 0}, {300, 1377}, {480, 0}},
			})
			f, cons := NewFanout(NewMeteredSource(src, &countObserver{}), "dev", fanoutBuffer, always(new(atomic.Uint64)))
			sel := NewSelectingSource(cons[0], 2, []int{2})
			// Four periods fit the fan-out queue, so Run queues them all and
			// closes the feed on EOF.
			if err := f.Run(); err != nil {
				t.Fatalf("Run: %v", err)
			}
			want := []struct {
				pos    uint64
				frames int
			}{{0, 480}, {480, 480}, {2337, 300}, {2637, 480}}
			for i, w := range want {
				p, err := sel.Read()
				if err != nil {
					t.Fatalf("period %d: Read: %v", i, err)
				}
				if p.Pos != w.pos || p.Frames != w.frames {
					t.Errorf("period %d: got Pos %d, %d frames; want Pos %d, %d frames", i, p.Pos, p.Frames, w.pos, w.frames)
				}
			}
			if _, err := sel.Read(); !errors.Is(err, io.EOF) {
				t.Errorf("after the script: got %v, want io.EOF", err)
			}
		})
	}
}

// queuedStream is a captureStream whose every Read takes wait, returns a full
// period and then reports the next count from queued, cycled, as its
// QueuedFrames, the way go-audio-capture updates the figure before its Read
// returns. wait is meant for a synctest bubble, where it advances the fake
// clock; leave it zero outside one.
type queuedStream struct {
	neg    capture.Config
	wait   time.Duration
	queued []int
	next   int
	last   int
}

func (s *queuedStream) Negotiated() capture.Config { return s.neg }
func (s *queuedStream) Start() error               { return nil }
func (s *queuedStream) Read([]byte) (int, error) {
	if s.wait > 0 {
		time.Sleep(s.wait) // models capture time on the bubble's fake clock
	}
	s.last = s.queued[s.next]
	s.next = (s.next + 1) % len(s.queued)
	return s.neg.PeriodFrames, nil
}
func (s *queuedStream) QueuedFrames() int  { return s.last }
func (s *queuedStream) Close() error       { return nil }
func (s *queuedStream) Xruns() uint64      { return 0 }
func (s *queuedStream) LostFrames() uint64 { return 0 }

// openFormatCapture swaps the openStream seam for one that serves stream to a
// format probe for format, and opens a two-channel capture through it.
func openFormatCapture(t *testing.T, format capture.Format, stream captureStream) Source {
	t.Helper()
	prev := openStream
	openStream = func(cfg capture.Config) (captureStream, error) {
		if cfg.Format != format {
			return nil, &capture.BadFormatError{Channels: cfg.Channels}
		}
		return stream, nil
	}
	t.Cleanup(func() { openStream = prev })
	src, got, err := OpenCaptureAt(&config.Device{Device: testDevID, Rate: 48000, Format: testFmtS16, Streams: []config.Stream{{Channels: []int{1, 2}}}}, 2, Geometry{})
	if err != nil {
		t.Fatalf("OpenCaptureAt: %v", err)
	}
	t.Cleanup(func() { _ = src.Close() })
	if got != format {
		t.Fatalf("negotiated format = %v, want %v", got, format)
	}
	return src
}

// TestCaptureStampsPeriodEndFromQueuedFrames pins that both capture adapters
// date each period's end from the time its Read returned less the frames that
// Read left queued, bounded by the negotiated ring, and that the metered
// wrapper keeps the stamp. Each Read takes wait on the fake clock, so a clock
// read moved before the stream Read is caught for both adapters.
func TestCaptureStampsPeriodEndFromQueuedFrames(t *testing.T) {
	// Not parallel: swaps the openStream seam.
	for _, format := range []capture.Format{capture.FormatS16LE, capture.FormatS32LE} {
		t.Run(format.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const wait = 20 * time.Millisecond
				src := openFormatCapture(t, format, &queuedStream{
					neg:    capture.Config{Rate: 48000, Channels: 2, PeriodFrames: 480, BufferFrames: 9600},
					wait:   wait,
					queued: []int{0, 4800, 0, math.MaxInt},
				})
				metered := NewMeteredSource(src, &countObserver{})
				start := time.Now()
				for i, back := range []time.Duration{0, 100 * time.Millisecond, 0, 200 * time.Millisecond} {
					p, err := metered.Read()
					if err != nil {
						t.Fatalf("read %d: %v", i, err)
					}
					// The Read returned after i+1 waits; the stamp is that less the back-date.
					want := time.Duration(i+1)*wait - back
					if p.Captured.IsZero() {
						t.Errorf("read %d: got an unstamped period, want %v after start", i, want)
						continue
					}
					if got := p.Captured.Sub(start); got != want {
						t.Errorf("read %d: got %v after start, want %v", i, got, want)
					}
				}
			})
		})
	}
}

// TestCaptureStampsKeepMonotonicReading pins that a stamp of either capture
// adapter, back-dated or not, keeps its monotonic reading (see Period.Captured).
// Not in a synctest bubble, whose times have none.
func TestCaptureStampsKeepMonotonicReading(t *testing.T) {
	// Not parallel: swaps the openStream seam.
	for _, format := range []capture.Format{capture.FormatS16LE, capture.FormatS32LE} {
		t.Run(format.String(), func(t *testing.T) {
			src := openFormatCapture(t, format, &queuedStream{
				neg:    capture.Config{Rate: 48000, Channels: 2, PeriodFrames: 480, BufferFrames: 9600},
				queued: []int{0, 4800},
			})
			for i := range 2 {
				p, err := src.Read()
				if err != nil {
					t.Fatalf("read %d: %v", i, err)
				}
				if !strings.Contains(p.Captured.String(), " m=") {
					t.Errorf("read %d: got stamp %v with no monotonic reading, want one", i, p.Captured)
				}
			}
		})
	}
}

// TestPeriodEndNeverDatesAhead pins that a stream reporting a queue and a
// ring too large to convert to nanoseconds still gets a stamp before the read
// time, not one wrapped into the future.
func TestPeriodEndNeverDatesAhead(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := &queuedStream{neg: capture.Config{BufferFrames: math.MaxInt}, last: math.MaxInt}
		now := time.Now()
		if end := periodEnd(s, 48000); !end.Before(now) {
			t.Errorf("got stamp %v after the read time, want before it", end.Sub(now))
		}
	})
}

// TestConvertingSourceStampsBetweenReadAndReduction pins that the converting
// adapter reads the clock after the stream Read returns and before the format
// reduction, so neither the reduction nor the wait for the period moves the
// stamp.
func TestConvertingSourceStampsBetweenReadAndReduction(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		n := capture.Config{Rate: 48000, Channels: 1, PeriodFrames: 480}
		reduce := func(dst, src []byte) int {
			time.Sleep(50 * time.Millisecond) // a slow reduction on the fake clock
			return downconvertS32ToS16(dst, src)
		}
		src := newConvertingSource(&queuedStream{neg: n, wait: 20 * time.Millisecond, queued: []int{0}}, n, capture.FormatS32LE, reduce)
		start := time.Now()
		p, err := src.Read()
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		if want := start.Add(20 * time.Millisecond); !p.Captured.Equal(want) {
			t.Errorf("got Captured %v after start, want %v", p.Captured.Sub(start), want.Sub(start))
		}
	})
}

// TestCaptureReadAllocs pins that a Read of either capture adapter, back-date
// included, allocates nothing.
func TestCaptureReadAllocs(t *testing.T) {
	// Not parallel: AllocsPerRun counts process-wide, and the test swaps the
	// openStream seam.
	for _, format := range []capture.Format{capture.FormatS16LE, capture.FormatS32LE} {
		t.Run(format.String(), func(t *testing.T) {
			src := openFormatCapture(t, format, &queuedStream{
				neg:    capture.Config{Rate: 48000, Channels: 2, PeriodFrames: 480, BufferFrames: 9600},
				queued: []int{4800},
			})
			allocs := testing.AllocsPerRun(100, func() {
				p, err := src.Read()
				if err != nil || p.Frames != 480 {
					t.Fatalf("Read: got %d frames, %v; want 480 frames", p.Frames, err)
				}
			})
			if allocs != 0 {
				t.Errorf("got %v allocs per Read, want 0", allocs)
			}
		})
	}
}
