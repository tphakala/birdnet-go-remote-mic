//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	capture "github.com/tphakala/go-audio-capture"
	wavpcm "github.com/tphakala/go-wav/pcm"

	"github.com/tphakala/birdnet-go-remote-mic/internal/audio"
	"github.com/tphakala/birdnet-go-remote-mic/internal/config"
	"github.com/tphakala/birdnet-go-remote-mic/internal/filesource"
	"github.com/tphakala/birdnet-go-remote-mic/internal/levels"
	"github.com/tphakala/birdnet-go-remote-mic/internal/pipeline"
)

// devMissing is an ALSA id no test host exposes, so a real open fails fast.
const devMissing = "hw:9,9"

// swapResolveOpenChannels substitutes the channel-resolution seam and returns a
// restore func, so a test can drive the per-attempt resolution without probing
// real hardware.
func swapResolveOpenChannels(fn func(string, []int) int) func() {
	prev := resolveOpenChannels
	resolveOpenChannels = fn
	return func() { resolveOpenChannels = prev }
}

// swapOpenCaptureAt substitutes the capture-open seam and returns a restore
// func, so a test can open a device without hardware.
func swapOpenCaptureAt(fn func(*config.Device, int, audio.Geometry) (audio.Source, capture.Format, error)) func() {
	prev := openCaptureAt
	openCaptureAt = fn
	return func() { openCaptureAt = prev }
}

// TestOpenDeviceRetryReportsBusyDevice pins that a device the capture open
// reports as held by another process (ErrDeviceInUse, which the library's
// O_NONBLOCK open returns at once) is retried the full budget, not treated as
// permanent, and surfaces an error that still matches ErrDeviceInUse so the
// device is reported skipped and retried on backoff.
func TestOpenDeviceRetryReportsBusyDevice(t *testing.T) {
	defer swapResolveOpenChannels(func(string, []int) int { return 1 })()
	calls := 0
	defer swapOpenCaptureAt(func(*config.Device, int, audio.Geometry) (audio.Source, capture.Format, error) {
		calls++
		return nil, 0, capture.ErrDeviceInUse
	})()

	dev := &config.Device{Name: "busy", Device: devMissing, Rate: 48000, Format: testFmtS16, Streams: []config.Stream{{Channels: []int{1}}}}
	synctest.Test(t, func(t *testing.T) {
		_, err := openDeviceRetry(dev, 0, levels.NewHub())
		if !errors.Is(err, capture.ErrDeviceInUse) {
			t.Fatalf("openDeviceRetry error = %v, want ErrDeviceInUse", err)
		}
		if !strings.Contains(err.Error(), "in use") {
			t.Errorf("openDeviceRetry error = %q, want text naming the device in use", err)
		}
	})
	if calls != 5 {
		t.Errorf("open attempts = %d, want 5 (a busy device is retried, not permanent)", calls)
	}
}

// TestOpenDeviceRetryOpensAtResolvedCount verifies every open attempt uses the
// count the resolver returns for that attempt.
func TestOpenDeviceRetryOpensAtResolvedCount(t *testing.T) {
	defer swapResolveOpenChannels(func(string, []int) int { return 2 })()
	var seen []int
	defer swapOpenCaptureAt(func(_ *config.Device, openCh int, _ audio.Geometry) (audio.Source, capture.Format, error) {
		seen = append(seen, openCh)
		return nil, 0, capture.ErrDeviceInUse
	})()

	dev := &config.Device{Name: "stereo", Device: devMissing, Rate: 48000, Format: testFmtS16, Streams: []config.Stream{{Channels: []int{2}}}}
	synctest.Test(t, func(t *testing.T) {
		if _, err := openDeviceRetry(dev, 0, levels.NewHub()); !errors.Is(err, capture.ErrDeviceInUse) {
			t.Fatalf("openDeviceRetry error = %v, want ErrDeviceInUse", err)
		}
	})
	if len(seen) == 0 {
		t.Fatal("the capture open was never attempted")
	}
	for _, c := range seen {
		if c != 2 {
			t.Fatalf("open attempted at %d channels, want the resolved count 2", c)
		}
	}
}

// TestOpenDeviceRetryReresolvesAfterCardFrees is the closure test for the
// per-attempt resolution regression. The card is transiently busy at the first
// probe, so the resolver falls back to max(selection)=1 (a count a stereo-only
// card cannot open); once it frees, the resolver reports the true count 2. Because
// the resolution happens per attempt rather than once up front, the later attempt
// opens at 2 and succeeds, so the device is not permanently skipped. Pre-fix, the
// count was pinned from the single up-front resolution, so a card freed between
// attempts stayed stuck at the wrong count and the device was skipped.
func TestOpenDeviceRetryReresolvesAfterCardFrees(t *testing.T) {
	calls := 0
	defer swapResolveOpenChannels(func(string, []int) int {
		calls++
		if calls == 1 {
			return 1 // busy-window fallback: max(selection)
		}
		return 2 // the card has freed; the real count
	})()

	var seen []int
	defer swapOpenCaptureAt(func(_ *config.Device, openCh int, _ audio.Geometry) (audio.Source, capture.Format, error) {
		seen = append(seen, openCh)
		if openCh == 1 {
			return nil, 0, capture.ErrDeviceInUse // busy only at the wrong fallback count
		}
		return newOverrunCapture(0), capture.FormatS16LE, nil
	})()

	dev := &config.Device{Name: "stereo", Device: devMissing, Rate: 48000, Format: testFmtS16, Streams: []config.Stream{{Path: "/stereo", Mode: config.ModePCM, Channels: []int{1, 2}}}}
	synctest.Test(t, func(t *testing.T) {
		rt, err := openDeviceRetry(dev, 0, levels.NewHub())
		if err != nil {
			t.Fatalf("device stayed skipped after the card freed: %v", err)
		}
		_ = rt.fanout.Close()
	})
	if !slices.Equal(seen, []int{1, 2}) {
		t.Fatalf("open counts = %v, want the fallback 1 then the corrected 2", seen)
	}
}

// TestOpenDeviceRetryStopsOnPermanentError pins that an open failure that cannot
// change between attempts (here a malformed stable id the library rejects) is
// returned after one attempt instead of spending the retry budget.
func TestOpenDeviceRetryStopsOnPermanentError(t *testing.T) {
	attempts := 0
	defer swapResolveOpenChannels(func(string, []int) int { attempts++; return 1 })()

	dev := &config.Device{Name: "bad", Device: "usb:zz", Rate: 48000, Format: testFmtS16, Streams: []config.Stream{{Channels: []int{1}}}}
	_, err := openDeviceRetry(dev, 0, levels.NewHub())
	if _, ok := errors.AsType[*capture.BadDeviceError](err); !ok {
		t.Fatalf("openDeviceRetry error = %v, want *capture.BadDeviceError", err)
	}
	if attempts != 1 {
		t.Errorf("attempts = %d, want 1 for a permanent error", attempts)
	}
}

func TestPermanentOpenError(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{&capture.DeviceNotFoundError{ID: "x"}, true},
		{&capture.AmbiguousDeviceError{ID: "x"}, true},
		{&capture.BadDeviceError{Value: "x"}, true},
		{&capture.ConfigError{Field: "rate", Reason: "unset"}, true},
		// A rate or format rejection is not permanent: openDeviceRetry re-resolves
		// the channel count each attempt, and the accepted rates and formats can
		// depend on it, so a later attempt can succeed.
		{&capture.BadRateError{Requested: 48000}, false},
		{&capture.BadFormatError{Channels: 1}, false},
		{&capture.GeometryError{Rate: 48000}, false},
		{capture.ErrDeviceInUse, false},
		{capture.ErrDeviceGone, false},
		{errors.New("EIO"), false},
	}
	for _, c := range cases {
		if got := permanentOpenError(c.err); got != c.want {
			t.Errorf("permanentOpenError(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

// overrunCapture is a capture source that ends at once and reports a settable
// overrun count, standing in for the hardware capture openDevice opens and for
// a runtime's capture in the status and counter tests.
type overrunCapture struct{ n atomic.Uint64 }

// newOverrunCapture returns an overrunCapture reporting n overruns.
func newOverrunCapture(n uint64) *overrunCapture {
	c := &overrunCapture{}
	c.n.Store(n)
	return c
}

func (c *overrunCapture) Negotiated() (rate, channels int) { return 48000, 1 }
func (c *overrunCapture) Read() (audio.Period, error)      { return audio.Period{}, io.EOF }
func (c *overrunCapture) Close() error                     { return nil }
func (c *overrunCapture) Overruns() uint64                 { return c.n.Load() }

// openDevice keeps the (metered) base capture as the runtime's source, so the
// capture's overrun count reaches the API and the host monitor; a runtime
// pointed at a per-stream source instead would silently report zero.
func TestOpenDeviceRuntimeReadsCaptureOverruns(t *testing.T) {
	fake := newOverrunCapture(4)
	defer swapOpenCaptureAt(func(*config.Device, int, audio.Geometry) (audio.Source, capture.Format, error) {
		return fake, capture.FormatS16LE, nil
	})()

	dev := &config.Device{Name: "yard", Device: devMissing, Rate: 48000, Format: testFmtS16,
		Streams: []config.Stream{{Path: "/yard", Mode: config.ModePCM, Channels: []int{1}}}}
	rt, err := openDevice(dev, 1, audio.Geometry{}, levels.NewHub())
	if err != nil {
		t.Fatalf("openDevice: %v", err)
	}
	defer func() { _ = rt.fanout.Close() }()
	if got := rt.overruns(); got != 4 {
		t.Errorf("runtime overruns = %d, want the capture's 4", got)
	}
	fake.n.Store(9)
	if got := rt.status().Overruns; got != 9 {
		t.Errorf("status Overruns = %d, want the capture's live 9", got)
	}
}

// grantingCapture is a capture that reports the geometry its "driver" granted,
// which may differ from the one requested.
type grantingCapture struct {
	audio.Source
	granted audio.Geometry
}

func (c *grantingCapture) NegotiatedGeometry() audio.Geometry { return c.granted }

// TestOpenDeviceRetryGeometry pins the ladder's wiring into the capture open,
// through the appliance's production opener: a step becomes the requested
// period and buffer target in frames at the device's rate (geometryShortPeriod
// a 20 ms period with the 500 ms target, geometryFloor the zero Geometry, the
// library default), and the runtime records what the driver granted, not what
// was asked.
func TestOpenDeviceRetryGeometry(t *testing.T) {
	cases := []struct {
		name string
		rate int
		step int
		want audio.Geometry
	}{
		{"default", 48000, 0, audio.Geometry{PeriodFrames: 2880, BufferFrames: 48000}},
		{"step 1 at 48 kHz", 48000, 1, audio.Geometry{PeriodFrames: 2880, BufferFrames: 96000}},
		{"step 1 at 44.1 kHz", 44100, 1, audio.Geometry{PeriodFrames: 2646, BufferFrames: 88200}},
		{"short period", 48000, geometryShortPeriod, audio.Geometry{PeriodFrames: 960, BufferFrames: 24000}},
		{"floor", 48000, geometryFloor, audio.Geometry{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer swapResolveOpenChannels(func(string, []int) int { return 1 })()
			granted := audio.Geometry{PeriodFrames: 2048, Periods: 4}
			var asked audio.Geometry
			defer swapOpenCaptureAt(func(_ *config.Device, _ int, geo audio.Geometry) (audio.Source, capture.Format, error) {
				asked = geo
				return &grantingCapture{audio.NewFakeSource(tc.rate, 1, nil), granted}, capture.FormatS16LE, nil
			})()
			dev := &config.Device{Name: "g", Device: devMissing, Rate: tc.rate, Format: testFmtS16, Streams: []config.Stream{{Path: "/g", Mode: config.ModePCM, Channels: []int{1}}}}
			rt, err := newAppliance(t.Context(), nil, nil, nil, nil, nil).open(dev, tc.step, levels.NewHub())
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer func() { _ = rt.fanout.Close() }()
			if asked != tc.want {
				t.Errorf("requested geometry = %+v, want %+v", asked, tc.want)
			}
			if rt.geometry != granted {
				t.Errorf("runtime geometry = %+v, want the granted %+v", rt.geometry, granted)
			}
		})
	}
}

// geomSource is a source with a settable geometry that ends at once.
type geomSource struct{ rate, channels int }

func (g geomSource) Negotiated() (rate, channels int) { return g.rate, g.channels }
func (g geomSource) Read() (audio.Period, error)      { return audio.Period{}, io.EOF }
func (g geomSource) Close() error                     { return nil }

// overrunSource is a geomSource that counted overruns, as a file source does.
type overrunSource struct{ geomSource }

func (overrunSource) Overruns() uint64 { return 7 }

// checkQueueDepths checks rt's one stream: with a client playing and no stage
// reading, its fan-out queue must hold all but extra of the periods the source
// delivers, and its subscriber queue exactly wantSub frames.
func checkQueueDepths(t *testing.T, rt *deviceRuntime, extra uint64, wantSub int) {
	t.Helper()
	feed := rt.streams[0].frames
	sub, err := feed.Subscribe()
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Close()
	if err := rt.fanout.Run(); err != nil {
		t.Fatalf("fan-out Run: %v", err)
	}
	if got := rt.streams[0].stageDropped.Load(); got != extra {
		t.Errorf("fan-out dropped %d periods, want %d", got, extra)
	}
	for i := range wantSub {
		if n := feed.Push(pipeline.Frame{Payload: []byte{1}, Duration: 1}); n != 0 {
			t.Fatalf("Push %d dropped, want the queue to hold %d frames", i, wantSub)
		}
	}
	if n := feed.Push(pipeline.Frame{Payload: []byte{1}, Duration: 1}); n != 1 {
		t.Errorf("Push %d dropped %d, want 1 (the queue holds %d frames)", wantSub, n, wantSub)
	}
}

// openQueueDevice opens a device with one stream, which selects the first sel
// of ch channels, over a capture that was granted g and delivers n silent
// periods.
func openQueueDevice(t *testing.T, mode config.Mode, rate, ch, sel int, g audio.Geometry, n int) *deviceRuntime {
	t.Helper()
	periods := slices.Repeat([][]byte{make([]byte, g.PeriodFrames*ch*2)}, n)
	t.Cleanup(swapOpenCaptureAt(func(*config.Device, int, audio.Geometry) (audio.Source, capture.Format, error) {
		return &grantingCapture{audio.NewFakeSource(rate, ch, periods), g}, capture.FormatS16LE, nil
	}))
	chans := make([]int, sel)
	for i := range chans {
		chans[i] = i + 1
	}
	dev := &config.Device{Name: "q", Device: devMissing, Rate: rate, Format: testFmtS16,
		Streams: []config.Stream{{Path: "/q", Mode: mode, Channels: chans}}}
	rt, err := openDevice(dev, ch, audio.Geometry{}, levels.NewHub())
	if err != nil {
		t.Fatalf("openDevice: %v", err)
	}
	t.Cleanup(func() { _ = rt.fanout.Close() })
	return rt
}

// TestBuildRuntimeSizesQueues pins that the fan-out queue holds 8 s of audio,
// or the ring the driver granted where 8 MiB is less than that ring, and each
// stream's subscriber queue the frames its stage makes from a full fan-out
// queue.
func TestBuildRuntimeSizesQueues(t *testing.T) {
	const extra = 5
	cases := []struct {
		name                string
		rate, ch, sel       int // sel: channels the stream selects, the first sel of ch
		mode                config.Mode
		granted             audio.Geometry
		wantFanout, wantSub int
	}{
		// The default card: 8 s of 60 ms periods, rounded up, each one packet.
		{"48 kHz opus mono, default geometry", 48000, 1, 1, config.ModeOpus, audio.Geometry{PeriodFrames: 2880, Periods: 17, BufferFrames: 48960}, 134, 134},
		// One-second periods: the fan-out keeps its 8-period minimum, 8 s of
		// audio, which is 200 packets of 40 ms for the stereo selection, above
		// the feed's 64-frame floor. Sized from the four device channels it
		// would be 134 packets of 60 ms.
		{"48 kHz opus stereo of 4 ch, long periods", 48000, 4, 2, config.ModeOpus, audio.Geometry{PeriodFrames: 48000, Periods: 2, BufferFrames: 96000}, 8, 200},
		// 20 ms periods: 8 MiB holds 68 of them, counted on the eight channels
		// opened. Counted on the one selected it would be 400.
		{"384 kHz pcm mono of 8 ch", 384000, 8, 1, config.ModePCM, audio.Geometry{PeriodFrames: 7680, Periods: 25, BufferFrames: 192000}, 68, 68},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := openQueueDevice(t, tc.mode, tc.rate, tc.ch, tc.sel, tc.granted, tc.wantFanout+extra)
			checkQueueDepths(t, rt, extra, tc.wantSub)
		})
	}
}

// TestClientQueueTakesAFullBacklog pins that a client which reads nothing
// while the stage works off a full fan-out queue loses no frame, whatever way
// the stage splits the periods, and that its queue holds no more payload than
// that queue or 8 MiB.
func TestClientQueueTakesAFullBacklog(t *testing.T) {
	cases := []struct {
		name     string
		rate, ch int
		granted  audio.Geometry
		periods  int // the fan-out queue's depth at this geometry
		batches  int // the most 61440-byte frames, the largest PCM batch, a client holds
	}{
		// Each period makes a full batch and a short one: counted at the batch
		// size, the frames would pass 8 MiB.
		{"uneven split", 384000, 2, audio.Geometry{PeriodFrames: 23040, Periods: 17, BufferFrames: 391680}, 91, 136},
		// The 2 s ring makes the fan-out queue itself larger than 8 MiB.
		{"fan-out queue above 8 MiB", 384000, 8, audio.Geometry{PeriodFrames: 23040, Periods: 33, BufferFrames: 760320}, 34, 204},
		// One frame per 10 ms period, so the queue needs as many slots as the
		// fan-out's.
		{"short periods", 48000, 1, audio.Geometry{PeriodFrames: 480, Periods: 100, BufferFrames: 48000}, 800, 136},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := openQueueDevice(t, config.ModePCM, tc.rate, tc.ch, tc.ch, tc.granted, tc.periods)
			sr := rt.streams[0]
			sub, err := sr.frames.Subscribe()
			if err != nil {
				t.Fatalf("Subscribe: %v", err)
			}
			defer sub.Close()
			if err := rt.fanout.Run(); err != nil {
				t.Fatalf("fan-out Run: %v", err)
			}
			if got := sr.stageDropped.Load(); got != 0 {
				t.Fatalf("fan-out dropped %d of %d periods, want 0", got, tc.periods)
			}
			frames, drops := 0, 0
			if err := sr.stage.Run(sr.src, sr.frames.Session, func(f pipeline.Frame) error {
				frames++
				drops += sr.frames.Push(f)
				return nil
			}); err != nil {
				t.Fatalf("stage Run: %v", err)
			}
			if frames < tc.periods || drops != 0 {
				t.Errorf("client queue dropped %d of %d frames, want 0 of at least %d", drops, frames, tc.periods)
			}

			// A fresh client, which reads nothing either.
			sub.Close()
			full, err := sr.frames.Subscribe()
			if err != nil {
				t.Fatalf("Subscribe: %v", err)
			}
			defer full.Close()
			batch := pipeline.Frame{Payload: make([]byte, 61440), Duration: 1}
			held := 0
			for held <= tc.batches && sr.frames.Push(batch) == 0 {
				held++
			}
			if held != tc.batches {
				t.Errorf("client queue holds %d full batches (counting stops one past the limit), want %d", held, tc.batches)
			}
		})
	}
}

// TestFileDeviceQueuesHoldEightSeconds pins that a file device, whose source
// reports no capture geometry, gets queues for 8 s of its 20 ms periods, and
// that its runtime still reports no geometry.
func TestFileDeviceQueuesHoldEightSeconds(t *testing.T) {
	const depth, extra = 400, 5
	periods := slices.Repeat([][]byte{make([]byte, 960*2)}, depth+extra)
	swapOpenFileSource(t, func(filesource.Config) (audio.Source, error) {
		return audio.NewFakeSource(48000, 1, periods), nil
	})
	dev := &config.Device{Name: "clips", Device: "file:/srv/clips", Rate: 48000, Format: testFmtS16,
		Streams: []config.Stream{{Path: "/clips", Mode: config.ModePCM, Channels: []int{1}}}}
	rt, err := newAppliance(t.Context(), nil, nil, nil, nil, nil).open(dev, 0, levels.NewHub())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = rt.fanout.Close() }()
	if rt.geometry != (audio.Geometry{}) {
		t.Errorf("runtime geometry = %+v, want none", rt.geometry)
	}
	checkQueueDepths(t, rt, extra, depth)
}

// TestOpenRuntimeOpensFileSourceOnce pins the appliance's file dispatch
// through its production opener: a file id never reaches the ALSA seams, is
// attempted exactly once, gets channel bounds from the selection and the
// config cap, a failed open returns the error itself (no typed-nil source in
// the interface), and once the appliance's lifetime ends no open starts.
func TestOpenRuntimeOpensFileSourceOnce(t *testing.T) {
	defer swapResolveOpenChannels(func(string, []int) int {
		t.Error("resolveOpenChannels called for a file device")
		return 1
	})()
	defer swapOpenCaptureAt(func(*config.Device, int, audio.Geometry) (audio.Source, capture.Format, error) {
		t.Error("openCaptureAt called for a file device")
		return nil, 0, errors.New("unreachable")
	})()
	var cfgs []filesource.Config
	var openErr error
	prev := openFileSource
	openFileSource = func(cfg filesource.Config) (audio.Source, error) {
		cfgs = append(cfgs, cfg)
		if openErr != nil {
			return nil, openErr
		}
		return overrunSource{geomSource{rate: cfg.Rate, channels: 3}}, nil
	}
	defer func() { openFileSource = prev }()

	dev := &config.Device{Name: "yard", Device: "file:/srv/audio", Rate: 48000, Format: testFmtS16,
		Streams: []config.Stream{{Path: "/a", Mode: config.ModePCM, Channels: []int{1}}, {Path: "/b", Mode: config.ModePCM, Channels: []int{3, 2}}}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := newAppliance(ctx, nil, nil, nil, nil, nil)
	rt, err := a.open(dev, 2, levels.NewHub())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_ = rt.fanout.Close()
	if rt.format != "s16" || rt.rate != 48000 || rt.channels != 3 {
		t.Errorf("runtime = %s %d Hz %d ch, want s16 48000 Hz 3 ch", rt.format, rt.rate, rt.channels)
	}
	if got := rt.overruns(); got != 7 {
		t.Errorf("runtime reports %d overruns, want the source's 7", got)
	}
	want := filesource.Config{Path: "/srv/audio", Rate: 48000, MinChannels: 3, MaxChannels: config.MaxChannels}
	if len(cfgs) != 1 || cfgs[0].Path != want.Path || cfgs[0].Rate != want.Rate ||
		cfgs[0].MinChannels != want.MinChannels || cfgs[0].MaxChannels != want.MaxChannels {
		t.Fatalf("file source configs = %+v, want one with %+v", cfgs, want)
	}

	cfgs, openErr = nil, errors.New("no audio")
	rt, err = a.open(dev, 0, levels.NewHub())
	if rt != nil || !errors.Is(err, openErr) {
		t.Fatalf("open = %v, %v; want nil and the open error", rt, err)
	}
	if len(cfgs) != 1 {
		t.Errorf("failed open attempted %d times, want 1", len(cfgs))
	}

	cancel()
	cfgs = nil
	rt, err = a.open(dev, 0, levels.NewHub())
	if rt != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("open after the appliance stopped = %v, %v; want nil and context.Canceled", rt, err)
	}
	if len(cfgs) != 0 {
		t.Errorf("open after the appliance stopped attempted %d times, want 0", len(cfgs))
	}
}

// TestOpenFileSourceReturnsNilInterfaceOnError pins the default opener: a
// failed open must give a nil audio.Source (not an interface holding a nil
// *filesource.Source), and a playable file opens with its own geometry.
func TestOpenFileSourceReturnsNilInterfaceOnError(t *testing.T) {
	src, err := openFileSource(filesource.Config{Path: filepath.Join(t.TempDir(), "missing.wav"), Rate: 48000, MinChannels: 1, MaxChannels: 2})
	if src != nil || err == nil {
		t.Fatalf("openFileSource(missing) = %v, %v; want a nil source and an error", src, err)
	}

	pcm := make([]byte, 48000/50*2*2) // one period of silent stereo
	var wav bytes.Buffer
	if err := wavpcm.EncodeInterleaved(&wav, wavpcm.Config{SampleRate: 48000, Channels: 2, BitDepth: 16}, pcm); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "a.wav")
	if err := os.WriteFile(path, wav.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	src, err = openFileSource(filesource.Config{Path: path, Rate: 48000, MinChannels: 1, MaxChannels: 2})
	if err != nil {
		t.Fatalf("openFileSource(wav): %v", err)
	}
	defer func() { _ = src.Close() }()
	if rate, ch := src.Negotiated(); rate != 48000 || ch != 2 {
		t.Errorf("Negotiated = (%d, %d), want (48000, 2)", rate, ch)
	}
}
