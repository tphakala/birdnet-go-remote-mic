package levels

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tphakala/birdnet-go-remote-mic/internal/mgmtapi"
	"github.com/tphakala/birdnet-go-remote-mic/internal/sse"
)

const nameGarden = "garden"

// pcm builds an S16LE byte slice from samples.
func pcm(samples ...int16) []byte {
	b := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(b[i*2:], uint16(s))
	}
	return b
}

// repeat returns n copies of s.
func repeat(s int16, n int) []int16 {
	out := make([]int16, n)
	for i := range out {
		out[i] = s
	}
	return out
}

// meterN returns a meter with the given channel count and its subscriber gate
// already open.
func meterN(channels int) *Meter {
	var subs atomic.Int32
	subs.Store(1)
	return newMeter(&subs, channels)
}

// meterWithSubs returns a mono meter whose subscriber gate is already open.
func meterWithSubs() *Meter { return meterN(1) }

func approx(t *testing.T, got, want, tol float64, what string) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Errorf("%s = %.4f, want %.4f (+/- %.4f)", what, got, want, tol)
	}
}

func TestMeterSilence(t *testing.T) {
	m := meterWithSubs()
	m.Observe(pcm(repeat(0, 480)...))
	d, _ := m.sample(nameGarden)
	if d.Name != nameGarden {
		t.Errorf("name = %q, want garden", d.Name)
	}
	approx(t, d.Channels[0].PeakDbfs, dbfsFloor, 0.001, "peak")
	approx(t, d.Channels[0].RmsDbfs, dbfsFloor, 0.001, "rms")
	if d.Channels[0].Clipped {
		t.Error("silence must not be clipped")
	}
}

func TestMeterFullScalePositive(t *testing.T) {
	m := meterWithSubs()
	m.Observe(pcm(repeat(math.MaxInt16, 256)...))
	d, _ := m.sample("x")
	approx(t, d.Channels[0].PeakDbfs, 0, 0.01, "peak")
	approx(t, d.Channels[0].RmsDbfs, 0, 0.01, "rms")
	if !d.Channels[0].Clipped {
		t.Error("full-scale positive samples must be clipped")
	}
}

func TestMeterFullScaleNegative(t *testing.T) {
	m := meterWithSubs()
	m.Observe(pcm(repeat(math.MinInt16, 256)...))
	d, _ := m.sample("x")
	// |MinInt16| == 32768 == fullScale, so exactly 0 dBFS.
	approx(t, d.Channels[0].PeakDbfs, 0, 0.0001, "peak")
	approx(t, d.Channels[0].RmsDbfs, 0, 0.0001, "rms")
	if !d.Channels[0].Clipped {
		t.Error("full-scale negative samples must be clipped")
	}
}

func TestMeterHalfScale(t *testing.T) {
	m := meterWithSubs()
	m.Observe(pcm(repeat(16384, 300)...)) // 0.5 of full scale
	d, _ := m.sample("x")
	const wantDb = -6.0206 // 20*log10(0.5)
	approx(t, d.Channels[0].PeakDbfs, wantDb, 0.01, "peak")
	approx(t, d.Channels[0].RmsDbfs, wantDb, 0.01, "rms")
	if d.Channels[0].Clipped {
		t.Error("half-scale must not be clipped")
	}
}

// TestEmptyWindowHoldsLastAudioUntilGrace walks one device through every
// transition of the empty-window hold: a window no period reached repeats the
// last window that carried audio, marked Empty, for less than emptyGrace, then
// reads as the floor and stays there until audio returns.
func TestEmptyWindowHoldsLastAudioUntilGrace(t *testing.T) {
	t.Parallel()
	nm := &namedMeter{name: "x", meter: meterN(2)}
	t0 := time.Unix(1_000_000, 0)
	floor := []ChannelLevels{
		{Channel: 0, PeakDbfs: dbfsFloor, RmsDbfs: dbfsFloor},
		{Channel: 1, PeakDbfs: dbfsFloor, RmsDbfs: dbfsFloor},
	}
	check := func(step string, d DeviceLevels, wantEmpty bool, want []ChannelLevels) {
		t.Helper()
		if d.Empty != wantEmpty {
			t.Errorf("%s: Empty = %v, want %v", step, d.Empty, wantEmpty)
		}
		if !slices.Equal(d.Channels, want) {
			t.Errorf("%s: channels = %+v, want %+v", step, d.Channels, want)
		}
	}

	// (a) Nothing held yet: the first empty window is Empty at the floor.
	check("(a) first empty window", nm.sample(t0), true, floor)

	// (b) A measured window: left half scale, right quarter scale.
	stereo := make([]int16, 0, 200)
	for range 100 {
		stereo = append(stereo, 16384, 8192)
	}
	nm.meter.Observe(pcm(stereo...))
	measured := nm.sample(t0.Add(100 * time.Millisecond))
	if measured.Empty {
		t.Fatal("(b) a window with audio is Empty")
	}
	approx(t, measured.Channels[0].PeakDbfs, -6.0206, 0.01, "(b) left peak")
	approx(t, measured.Channels[1].PeakDbfs, -12.0412, 0.01, "(b) right peak")

	// (c) The read drained the meter, so the next window has no audio: it
	// repeats (b).
	start := t0.Add(200 * time.Millisecond)
	check("(c) empty window after audio", nm.sample(start), true, measured.Channels)

	// (d) Just inside the grace the hold continues.
	check("(d) inside the grace", nm.sample(start.Add(emptyGrace-time.Millisecond)), true, measured.Channels)

	// (e) At the grace the window reads as the floor and is no longer Empty.
	check("(e) grace expired", nm.sample(start.Add(emptyGrace)), false, floor)

	// (f) And stays so: the run of empty windows does not restart its grace.
	check("(f) after expiry", nm.sample(start.Add(emptyGrace+100*time.Millisecond)), false, floor)

	// (g) Audio returns after the grace, on the right channel only.
	nm.meter.Observe(pcm(slices.Repeat([]int16{0, 16384}, 100)...))
	returned := nm.sample(start.Add(emptyGrace + 200*time.Millisecond))
	if returned.Empty {
		t.Fatal("(g) Empty = true for a window with audio, want false")
	}
	if returned.Channels[0] != floor[0] {
		t.Errorf("(g) left = %+v, want %+v", returned.Channels[0], floor[0])
	}
	approx(t, returned.Channels[1].PeakDbfs, -6.0206, 0.01, "(g) right peak")

	// (h) The hold was refreshed by (g), not left at (b).
	check("(h) hold refreshed", nm.sample(start.Add(emptyGrace+300*time.Millisecond)), true, returned.Channels)

	// (i) Digital silence counts frames: it is audio at the floor, not an
	// empty window repeating (g).
	nm.meter.Observe(pcm(repeat(0, 200)...))
	check("(i) digital silence", nm.sample(start.Add(emptyGrace+400*time.Millisecond)), false, floor)
}

// TestEmptyWindowRepeatsLevelsOnTheWire checks the hub applies the hold and that
// the Empty flag stays off the wire: a held window serializes byte for byte like
// the window it repeats.
func TestEmptyWindowRepeatsLevelsOnTheWire(t *testing.T) {
	t.Parallel()
	h := NewHub()
	m := h.Meter(nameGarden, 1)
	h.subs.Store(1)
	m.Observe(pcm(repeat(16384, 300)...))
	ev1, _, _ := h.sample(nil)
	ev2, _, _ := h.sample(nil)
	if !ev2.Devices[0].Empty {
		t.Fatal("second window with no audio is not Empty")
	}
	if got, want := string(marshalLevels(ev2).Data), string(marshalLevels(ev1).Data); got != want {
		t.Errorf("held window on the wire = %s, want %s", got, want)
	}
}

func TestMeterSubscriberGate(t *testing.T) {
	var subs atomic.Int32 // starts at 0: no subscribers
	m := newMeter(&subs, 1)
	m.Observe(pcm(repeat(math.MaxInt16, 256)...))
	d, _ := m.sample("x")
	if d.Channels[0].PeakDbfs != dbfsFloor || d.Channels[0].RmsDbfs != dbfsFloor || d.Channels[0].Clipped {
		t.Errorf("with no subscribers Observe must be a no-op, got %+v", d)
	}
	subs.Store(1)
	m.Observe(pcm(repeat(math.MaxInt16, 256)...))
	d, _ = m.sample("x")
	if d.Channels[0].PeakDbfs == dbfsFloor {
		t.Error("with a subscriber Observe must accumulate")
	}
}

func TestHubEventNamesMatchEmitted(t *testing.T) {
	t.Parallel()
	h := NewHub()
	h.Meter(nameGarden, 1)
	ev := h.levelsEvent()
	if got := h.EventNames(); !slices.Equal(got, []string{ev.Name}) {
		t.Errorf("EventNames() = %v, want [%s], the name the hub emits", got, ev.Name)
	}
}

// signalSource is an sse.Source that reports each Subscribe on a channel, so a
// test knows the handler has reached it.
type signalSource chan struct{}

func (s signalSource) Subscribe() (events <-chan sse.Event, cancel func()) {
	s <- struct{}{}
	return nil, func() {}
}

func TestFilteredStreamDoesNotSubscribeTheHub(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		query string
		want  int32
	}{
		{"other events only", "?events=notification", 0},
		{"no filter", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := NewHub()
			h.Meter(nameGarden, 1)
			// The handler subscribes in source order, so once the source after the
			// hub has been reached, the hub has been decided.
			reached := make(signalSource, 1)
			srv := httptest.NewServer(sse.Handler(h, reached))
			defer srv.Close()
			// A bounded request, so a handler that blocks before its header
			// flush fails the test instead of hanging it.
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+tc.query, http.NoBody)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			select {
			case <-reached:
			case <-time.After(2 * time.Second):
				t.Fatal("the handler never reached the source after the hub")
			}
			h.mu.Lock()
			count := h.sseCount
			h.mu.Unlock()
			if count != int(tc.want) {
				t.Errorf("hub SSE subscribers = %d, want %d", count, tc.want)
			}
			if got := h.subs.Load(); got != tc.want {
				t.Errorf("hub metering gate = %d, want %d (no tap is registered here)", got, tc.want)
			}
		})
	}
}

func TestLevelsEventMatchesContract(t *testing.T) {
	// The hand-rolled JSON must unmarshal cleanly into the generated contract
	// types, so the SSE payload and the OpenAPI schema cannot drift apart.
	h := NewHub()
	m := h.Meter(nameGarden, 1)
	h.subs.Store(1)
	m.Observe(pcm(repeat(16384, 480)...))
	ev := h.levelsEvent()
	if ev.Name != "levels" {
		t.Fatalf("event name = %q, want levels", ev.Name)
	}
	var contract mgmtapi.LevelsEvent
	if err := json.Unmarshal(ev.Data, &contract); err != nil {
		t.Fatalf("levels payload does not match contract: %v", err)
	}
	if len(contract.Devices) != 1 || contract.Devices[0].Name != nameGarden {
		t.Fatalf("contract devices wrong: %+v", contract.Devices)
	}
	// Assert the numeric and bool fields decode into the contract type, so a
	// renamed json tag on DeviceLevels (peakDbfs/rmsDbfs/clipped) fails the test
	// instead of silently leaving the mgmtapi field zero-valued. 16384 is half
	// scale, so both peak and RMS are 20*log10(0.5) = -6.02 dBFS.
	const wantDb = -6.0206
	d := contract.Devices[0]
	if math.Abs(d.Channels[0].PeakDbfs-wantDb) > 0.01 {
		t.Errorf("peakDbfs tag not carried into contract: got %v, want ~%v", d.Channels[0].PeakDbfs, wantDb)
	}
	if math.Abs(d.Channels[0].RmsDbfs-wantDb) > 0.01 {
		t.Errorf("rmsDbfs tag not carried into contract: got %v, want ~%v", d.Channels[0].RmsDbfs, wantDb)
	}
	if d.Channels[0].Clipped {
		t.Errorf("clipped tag: got true, want false")
	}
}

func TestSubscribeTracksCount(t *testing.T) {
	h := NewHub()
	if got := h.subs.Load(); got != 0 {
		t.Fatalf("initial subs = %d, want 0", got)
	}
	_, cancel := h.Subscribe()
	if got := h.subs.Load(); got != 1 {
		t.Fatalf("after subscribe subs = %d, want 1", got)
	}
	cancel()
	if got := h.subs.Load(); got != 0 {
		t.Fatalf("after cancel subs = %d, want 0", got)
	}
	cancel() // idempotent
	if got := h.subs.Load(); got != 0 {
		t.Fatalf("double cancel subs = %d, want 0", got)
	}
}

// TestFirstConsumerResetsResidualAndHeldLevels checks that the first consumer
// of either kind clears what a previous session left behind: residual in the
// meter (the sampler stops draining while nobody is subscribed), the held
// levels, and an expired run of empty windows, so the new session opens on
// neither stale levels nor an immediate floor reading.
func TestFirstConsumerResetsResidualAndHeldLevels(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		register func(h *Hub) func()
	}{
		{"sse", func(h *Hub) func() { _, cancel := h.Subscribe(); return cancel }},
		{"tap", func(h *Hub) func() { return h.Tap(func(LevelsEvent) {}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				h := NewHub()
				m := h.Meter("x", 1)

				cancel := tc.register(h)
				m.Observe(pcm(repeat(math.MaxInt16, 256)...))
				h.sample(nil) // audio, now held
				h.sample(nil) // first empty window starts the run
				time.Sleep(2 * emptyGrace)
				m.Observe(pcm(repeat(math.MaxInt16, 256)...)) // residual
				cancel()

				cancel = tc.register(h) // first consumer again: must reset
				defer cancel()
				ev, _, _ := h.sample(nil)
				d := ev.Devices[0]
				if !d.Empty {
					t.Error("first window after reset is not Empty: the old empty run survived")
				}
				if c := d.Channels[0]; c.PeakDbfs != dbfsFloor || c.RmsDbfs != dbfsFloor || c.Clipped {
					t.Errorf("first window after reset = %+v, want the floor", c)
				}
			})
		})
	}
}

// TestRunBroadcastsLevels drives the sampler loop end to end: Run samples every
// meter each tick and broadcasts a marshaled levels event to each subscriber.
// The SSE transport moved to internal/sse, so this is the only coverage of
// Hub.Run (the 10 Hz sampler, whose heartbeat case this change removed) and
// the shared sse.Broadcaster fan-out (h.bc.Broadcast); without it a regression
// in the subscriber gate or the fan-out would ship green.
func TestRunBroadcastsLevels(t *testing.T) {
	h := NewHub()
	h.interval = 5 * time.Millisecond
	m := h.Meter(nameGarden, 1)

	ctx := t.Context()
	go h.Run(ctx)

	// Subscribing flips subs to 1, so the sampler starts broadcasting; before
	// this the tick hits the subs==0 gate and does nothing.
	ch, unsub := h.Subscribe()
	defer unsub()
	m.Observe(pcm(repeat(16384, 480)...))

	select {
	case ev := <-ch:
		if ev.Name != "levels" {
			t.Fatalf("broadcast event name = %q, want levels", ev.Name)
		}
		var le mgmtapi.LevelsEvent
		if err := json.Unmarshal(ev.Data, &le); err != nil {
			t.Fatalf("levels data: %v", err)
		}
		if len(le.Devices) != 1 || le.Devices[0].Name != nameGarden {
			t.Fatalf("devices = %+v, want one garden", le.Devices)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no levels event broadcast within timeout")
	}
}

// TestMeterPerChannel checks that a multi-channel meter deinterleaves the lanes
// and reports independent levels: a half-scale left channel and a silent right
// channel must not bleed into each other, and each carries its own index.
func TestMeterPerChannel(t *testing.T) {
	m := meterN(2)
	// Interleaved L,R frames: left at half scale (16384), right silent.
	const frames = 300
	samples := make([]int16, 0, frames*2)
	for range frames {
		samples = append(samples, 16384, 0)
	}
	m.Observe(pcm(samples...))

	d, _ := m.sample(nameGarden)
	if len(d.Channels) != 2 {
		t.Fatalf("channels = %d, want 2", len(d.Channels))
	}
	if d.Channels[0].Channel != 0 || d.Channels[1].Channel != 1 {
		t.Errorf("channel indices = %d,%d, want 0,1", d.Channels[0].Channel, d.Channels[1].Channel)
	}
	const halfDb = -6.0206 // 20*log10(0.5)
	approx(t, d.Channels[0].PeakDbfs, halfDb, 0.01, "left peak")
	approx(t, d.Channels[0].RmsDbfs, halfDb, 0.01, "left rms")
	approx(t, d.Channels[1].PeakDbfs, dbfsFloor, 0.001, "right peak (silent)")
	approx(t, d.Channels[1].RmsDbfs, dbfsFloor, 0.001, "right rms (silent)")
	if d.Channels[0].Clipped || d.Channels[1].Clipped {
		t.Error("half-scale and silence must not clip")
	}
}

// silentAndFullScale returns a stereo meter with its subscriber gate open and a
// 100 ms period at 48 kHz: channel 0 digital silence, channel 1 full scale.
func silentAndFullScale() (m *Meter, period []byte) {
	return meterN(2), pcm(slices.Repeat([]int16{0, math.MaxInt16}, 4800)...)
}

// TestPeriodLandsInOneWindow samples while another goroutine observes. The
// signal is constant, so every window that holds whole periods reads the same
// levels however many it holds, and any other reading is part of a period. It
// needs two CPUs to interleave the goroutines; on one it can pass untested.
func TestPeriodLandsInOneWindow(t *testing.T) {
	t.Parallel()
	m, period := silentAndFullScale()
	m.Observe(period)
	want, audio := m.sample("x")
	if !audio {
		t.Fatal("audio = false for a window with one period, want true")
	}

	var wg sync.WaitGroup
	var done atomic.Bool
	wg.Go(func() {
		defer done.Store(true)
		for range 200 {
			m.Observe(period)
		}
	})
	seen := 0
	for running := true; running; {
		running = !done.Load() // read before sampling: one more window after the last period
		d, audio := m.sample("x")
		if !audio {
			continue
		}
		seen++
		if !slices.Equal(d.Channels, want.Channels) {
			t.Errorf("window = %+v, want %+v", d.Channels, want.Channels)
			break
		}
	}
	wg.Wait()
	if seen == 0 {
		t.Error("windows with audio = 0, want at least 1")
	}
}

// TestMeterFoldsPeriodsIntoOneWindow checks that a second period adds to the
// window instead of replacing it: a quiet period after a clipped one must keep
// the peak and the clip flag, and the RMS covers the frames of both.
func TestMeterFoldsPeriodsIntoOneWindow(t *testing.T) {
	t.Parallel()
	m := meterWithSubs()
	m.Observe(pcm(repeat(math.MinInt16, 100)...))
	m.Observe(pcm(repeat(0, 300)...))
	d, _ := m.sample("x")
	c := d.Channels[0]
	approx(t, c.PeakDbfs, 0, 0.0001, "peak")
	approx(t, c.RmsDbfs, -6.0206, 0.01, "rms") // a quarter of the energy
	if !c.Clipped {
		t.Error("clipped = false, want true")
	}
}

// TestObserveDoesNotAllocate is not parallel: AllocsPerRun counts allocations
// process-wide.
func TestObserveDoesNotAllocate(t *testing.T) {
	m, period := silentAndFullScale()
	if got := testing.AllocsPerRun(100, func() { m.Observe(period) }); got != 0 {
		t.Errorf("Observe allocations per period = %v, want 0", got)
	}
	// A closed subscriber gate would also read 0 above.
	if _, audio := m.sample("x"); !audio {
		t.Error("audio = false after the observed periods, want true")
	}
}

// TestMeterPartialFrame checks that a period whose sample count is not a clean
// multiple of the channel count is handled without a panic: the trailing partial
// frame is dropped, and a period shorter than one whole frame is a no-op. An
// off-by-one that rounded frames up instead of down would index past the buffer
// and panic on the capture hot path; this is the test that would catch it.
func TestMeterPartialFrame(t *testing.T) {
	m := meterN(2)
	// 5 samples on a stereo meter: two whole L,R frames plus a dangling 5th
	// sample. frames = 5/2 = 2; the remainder must be dropped, not read.
	m.Observe(pcm(16384, 16384, 16384, 16384, 16384))
	d, _ := m.sample("x")
	if len(d.Channels) != 2 {
		t.Fatalf("channels = %d, want 2", len(d.Channels))
	}
	const halfDb = -6.0206
	approx(t, d.Channels[0].RmsDbfs, halfDb, 0.01, "left rms over 2 frames")
	approx(t, d.Channels[1].RmsDbfs, halfDb, 0.01, "right rms over 2 frames")

	// A period shorter than one full frame, and an empty period, are no-ops
	// (frames == 0), not panics.
	m2 := meterN(2)
	m2.Observe(pcm(16384)) // 1 sample across 2 channels -> frames 0
	m2.Observe(nil)        // empty period
	d2, _ := m2.sample("x")
	approx(t, d2.Channels[0].RmsDbfs, dbfsFloor, 0.001, "left rms, no whole frame")
	approx(t, d2.Channels[1].RmsDbfs, dbfsFloor, 0.001, "right rms, no whole frame")
}

// TestMeterDefaultsToMono checks that a non-positive channel count is clamped to
// a single mono lane, so a caller that registers a meter before negotiating the
// hardware channel count still gets a usable, non-empty meter (sample() must
// never return an empty Channels slice that downstream Channels[0] access would
// panic on).
func TestMeterDefaultsToMono(t *testing.T) {
	h := NewHub()
	h.subs.Store(1)
	for _, ch := range []int{0, -3} {
		m := h.Meter("x", ch)
		if len(m.ch) != 1 {
			t.Errorf("Meter(x, %d): channels = %d, want 1", ch, len(m.ch))
		}
		m.Observe(pcm(repeat(16384, 100)...))
		d, _ := m.sample("x")
		if len(d.Channels) != 1 {
			t.Fatalf("Meter(x, %d): sample channels = %d, want 1", ch, len(d.Channels))
		}
		approx(t, d.Channels[0].RmsDbfs, -6.0206, 0.01, "mono rms")
	}
}

// TestRunIdleGateActivatesOnlyWithConsumer exercises the sampler's idle gate: it
// hits the subs==0 branch and does no work while nothing is registered, then wakes
// and invokes a tap once a consumer registers (subs>0).
func TestRunIdleGateActivatesOnlyWithConsumer(t *testing.T) {
	h := NewHub()
	h.interval = 2 * time.Millisecond
	h.Meter("x", 1)
	var calls atomic.Int32
	ctx := t.Context()
	go h.Run(ctx)

	// Phase 1: no consumer. Many ticks fire against the subs==0 idle gate and do
	// nothing (this exercises the continue branch).
	time.Sleep(20 * time.Millisecond)

	// Phase 2: register a tap. subs>0, so the sampler wakes and invokes it.
	tapCancel := h.Tap(func(LevelsEvent) { calls.Add(1) })
	defer tapCancel()
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("sampler never invoked the tap after a consumer registered")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestTapPanicIsolationKeepsSamplerAlive checks that a panicking tap is recovered
// so it degrades to a dropped window instead of crashing the sampler goroutine (a
// panic there would take the whole appliance down). A sibling tap keeps receiving.
func TestTapPanicIsolationKeepsSamplerAlive(t *testing.T) {
	h := NewHub()
	h.interval = 5 * time.Millisecond
	m := h.Meter(nameGarden, 1)
	var panicked atomic.Int32
	got := make(chan LevelsEvent, 8)
	ctx := t.Context()
	go h.Run(ctx)

	badCancel := h.Tap(func(LevelsEvent) { panicked.Add(1); panic("boom") })
	defer badCancel()
	goodCancel := h.Tap(func(ev LevelsEvent) {
		select {
		case got <- ev:
		default:
		}
	})
	defer goodCancel()

	// Require a good delivery that lands AFTER the bad tap has panicked at least
	// once. Taps run in map order, so a good event can arrive before the bad tap
	// panics on the first tick; discarding those proves the sampler survived the
	// recovery path rather than merely that the good tap ran first.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m.Observe(pcm(repeat(16384, 480)...))
		select {
		case <-got:
			if panicked.Load() > 0 {
				return // sampler kept delivering after recovering a tap panic
			}
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatal("panicking tap starved the sampler; no good event arrived after a recovered panic")
}

// TestTapDrivesSamplerWithoutSSEClient checks that a registered tap alone keeps
// the sampler running and the meters accumulating even with no SSE subscriber,
// and that the tap receives the structured per-window levels event. This is the
// property the signal monitor relies on: it observes levels continuously without
// a browser open.
func TestTapDrivesSamplerWithoutSSEClient(t *testing.T) {
	h := NewHub()
	h.interval = 5 * time.Millisecond
	m := h.Meter(nameGarden, 1)

	got := make(chan LevelsEvent, 8)
	ctx := t.Context()
	go h.Run(ctx)

	// No Subscribe: the only consumer is the tap. It must still make subs>0 so the
	// sampler ticks and the meter accumulates.
	unsub := h.Tap(func(ev LevelsEvent) {
		select {
		case got <- ev:
		default:
		}
	})
	defer unsub()

	// Use a wall-clock deadline as the loop bound rather than a select case, so a
	// data receive and the timeout can never both be ready in the same select and
	// race to a spurious failure.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m.Observe(pcm(repeat(16384, 480)...))
		select {
		case ev := <-got:
			if len(ev.Devices) == 1 && ev.Devices[0].Name == nameGarden &&
				ev.Devices[0].Channels[0].RmsDbfs > -50 {
				return // a real signal reached the tap: success
			}
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatal("no levels event with signal delivered to tap within timeout")
}

// TestTapCancelUnregisters checks the subscriber-gate bookkeeping: a tap
// increments subs, its cancel decrements it, and the cancel is idempotent.
func TestTapCancelUnregisters(t *testing.T) {
	h := NewHub()
	if got := h.subs.Load(); got != 0 {
		t.Fatalf("initial subs = %d, want 0", got)
	}
	unsub := h.Tap(func(LevelsEvent) {})
	if got := h.subs.Load(); got != 1 {
		t.Fatalf("after Tap subs = %d, want 1", got)
	}
	unsub()
	if got := h.subs.Load(); got != 0 {
		t.Fatalf("after cancel subs = %d, want 0", got)
	}
	unsub() // idempotent
	if got := h.subs.Load(); got != 0 {
		t.Fatalf("double cancel subs = %d, want 0", got)
	}
}

// TestLevelsEventMultiChannelContract drives a 2-channel meter through the SSE
// marshal and asserts the per-channel array survives the wire contract with more
// than one element and in order. The single-channel contract test cannot catch a
// dropped, reordered, or empty channels array on the multi-channel path.
func TestLevelsEventMultiChannelContract(t *testing.T) {
	h := NewHub()
	m := h.Meter(nameGarden, 2)
	h.subs.Store(1)
	// Interleaved left half-scale, right silent.
	samples := make([]int16, 0, 200)
	for range 100 {
		samples = append(samples, 16384, 0)
	}
	m.Observe(pcm(samples...))
	ev := h.levelsEvent()

	var contract mgmtapi.LevelsEvent
	if err := json.Unmarshal(ev.Data, &contract); err != nil {
		t.Fatalf("levels payload does not match contract: %v", err)
	}
	if len(contract.Devices) != 1 {
		t.Fatalf("devices = %d, want 1", len(contract.Devices))
	}
	chans := contract.Devices[0].Channels
	if len(chans) != 2 {
		t.Fatalf("channels = %d, want 2", len(chans))
	}
	if chans[0].Channel != 0 || chans[1].Channel != 1 {
		t.Errorf("channel indices = %d,%d, want 0,1", chans[0].Channel, chans[1].Channel)
	}
	approx(t, chans[0].RmsDbfs, -6.0206, 0.01, "left rms via contract")
	approx(t, chans[1].RmsDbfs, dbfsFloor, 0.001, "right rms via contract (silent)")
}

// levelsEvent snapshots every meter into a marshaled levels event through the real
// sample() path, for tests that assert on the wire payload without running the
// sampler goroutine. Going through sample() (rather than re-implementing it) keeps
// these wire-payload assertions sensitive to a future change in sample().
func (h *Hub) levelsEvent() Event {
	ev, _, _ := h.sample(nil)
	return marshalLevels(ev)
}

// TestAccumulatorPerChannelRMS asserts the one-shot accumulator keeps channels
// apart and converts to dBFS: a full-scale square wave on channel 2 reads near
// 0 dBFS while a silent channel 1 sits at the floor.
func TestAccumulatorPerChannelRMS(t *testing.T) {
	const frames = 480
	pcm := make([]byte, frames*2*2)
	for f := range frames {
		v := int16(math.MaxInt16)
		if f%2 == 1 {
			v = -math.MaxInt16
		}
		binary.LittleEndian.PutUint16(pcm[(f*2+1)*2:], uint16(v))
	}
	acc := NewAccumulator(2)
	acc.Add(pcm[:len(pcm)/2])
	acc.Add(pcm[len(pcm)/2:])
	got := acc.RMSDbfs()
	if got[0] != FloorDbfs {
		t.Errorf("silent channel = %.2f dBFS, want the floor %.0f", got[0], FloorDbfs)
	}
	if got[1] < -0.1 {
		t.Errorf("full-scale channel = %.2f dBFS, want about 0", got[1])
	}
	if empty := NewAccumulator(3).RMSDbfs(); len(empty) != 3 || empty[2] != FloorDbfs {
		t.Errorf("empty accumulator = %v, want three floor values", empty)
	}
}

// TestAccumulatorHalfScaleSquareWave asserts a square wave at half full scale
// reads -6.02 dBFS, the closed-form 20*log10(0.5).
func TestAccumulatorHalfScaleSquareWave(t *testing.T) {
	acc := NewAccumulator(1)
	// Alternating +/- 16384 is a square wave with RMS 16384, half of the 32768
	// full scale.
	acc.Add(pcm(16384, -16384, 16384, -16384))
	got := acc.RMSDbfs()
	if len(got) != 1 {
		t.Fatalf("RMSDbfs len = %d, want 1", len(got))
	}
	if math.Abs(got[0]-(-6.02)) > 0.05 {
		t.Fatalf("half-scale square wave = %.4f dBFS, want -6.02 +/- 0.05", got[0])
	}
}
