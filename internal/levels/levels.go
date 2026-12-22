// Package levels measures per-device audio levels and fans them out to
// subscribers as levels events. A cheap peak/RMS tap runs in each capture pump
// (Meter.Observe), a single central sampler reads and resets the meters at a
// fixed cadence, and a fan-out hub broadcasts the result to every subscriber.
// A window that no capture period reached repeats the device's last measured
// window for up to emptyGrace, marked Empty for in-process consumers, so a late
// period or a late sampler tick does not read as silence; a longer run reads as
// the floor. The hub is an sse.Source; the SSE HTTP transport itself lives in
// internal/sse.
// The package is platform-neutral: it never touches ALSA, the RTSP path, or
// HTTP, only raw S16LE bytes.
package levels

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"log"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tphakala/birdnet-go-remote-mic/internal/sse"
)

// FloorDbfs is the reported minimum; JSON cannot carry negative infinity, so
// silence and anything quieter clamps here. It is exported so the signal monitor
// can compare a channel peak against the same floor (a peak of exactly this value
// is digital zero) instead of re-typing the literal, which would silently break
// that exact-equality check if the floor ever changed.
const FloorDbfs = -99.0

// dbfsFloor is the internal alias for the exported floor.
const dbfsFloor = FloorDbfs

// fullScale is |math.MinInt16|: the divisor that maps a full-scale sample to
// 0 dBFS. A full-scale negative sample (-32768) has magnitude 32768.
const fullScale = 32768.0

// Window is the levels sampling and emit cadence (10 Hz). It is exported so the
// capture log can warn about a capture period longer than one window, which
// leaves windows that no period reached.
const Window = 100 * time.Millisecond

// emptyGrace is how long a run of windows that no capture period reached
// repeats the last measured levels before it reads as the floor. Capture periods
// are 20 to 60 ms, but a pump delay the capture ring absorbs arrives later as a
// burst, so a healthy capture can leave a gap up to its granted buffer (2 s at
// the largest); a longer gap is a stalled or stopped capture. It stays well
// under the signal monitor's 5 s minimum zero dwell.
const emptyGrace = 2 * time.Second

// ChannelLevels is one capture channel's audio levels over the last measurement
// window. The JSON tags match the OpenAPI ChannelLevels schema exactly.
type ChannelLevels struct {
	Channel  int     `json:"channel"`
	PeakDbfs float64 `json:"peakDbfs"`
	RmsDbfs  float64 `json:"rmsDbfs"`
	Clipped  bool    `json:"clipped"`
}

// DeviceLevels is one device's audio levels over the last measurement window,
// one entry per captured channel (a mono device carries a single element). The
// serialized fields match the OpenAPI DeviceLevels schema exactly; Empty is
// in-process only.
type DeviceLevels struct {
	Name     string          `json:"name"`
	Channels []ChannelLevels `json:"channels"`
	// Empty reports that no capture period reached this window and the run of
	// such windows is younger than emptyGrace. Channels then repeat the last
	// window that carried audio (the floor when there is none) and are not a new
	// measurement, so in-process consumers such as the signal monitor skip it.
	// It is not on the wire.
	Empty bool `json:"-"`
}

// LevelsEvent is the payload of one levels SSE event: levels for every device
// with a meter. The JSON tags match the OpenAPI LevelsEvent schema.
type LevelsEvent struct {
	Devices []DeviceLevels `json:"devices"`
}

// Meter accumulates peak and RMS for one device over a measurement window. The
// device's capture goroutine calls Observe; the hub's single sampler calls
// sample. subs is shared with the hub: when no client is subscribed, Observe
// returns immediately, so idle metering costs nothing.
//
// A capture period lands in one window whole, every channel and field of it, or
// a reset drops it whole. The signal monitor acts on single windows, so part of
// a period would read as a false digital zero. That is why the window sits
// behind a mutex although Observe is on the capture path, and not in separate
// atomics. Both sides hold mu only to copy, merge or clear a few words per
// channel: sample math, dBFS math and allocation stay outside it, and nothing is
// called with it held. Lock order is Hub.mu, then mu.
type Meter struct {
	subs   *atomic.Int32
	period []chanAccum // Observe's scratch, not guarded by mu

	mu     sync.Mutex  // guards the elements of ch, and frames
	ch     []chanAccum // the current window, one per capture channel; length fixed at creation
	frames uint64      // frames per channel in the current window
}

// newMeter returns a meter for channels capture channels, gated on subs.
func newMeter(subs *atomic.Int32, channels int) *Meter {
	return &Meter{
		subs:   subs,
		period: make([]chanAccum, channels),
		ch:     make([]chanAccum, channels),
	}
}

// chanAccum is one channel's accumulated samples, over one period or one window.
type chanAccum struct {
	sumSq   uint64 // sum of sample^2
	peak    uint32 // max |sample|
	clipped bool   // any full-scale sample
}

// Observe folds one interleaved S16LE period into the current window. It
// deinterleaves by the meter's channel count (frame f of channel c sits at
// interleaved index f*nch+c), accumulates the whole period into scratch, and
// merges every channel under one short lock. It runs on the capture pump's OS
// thread, so it stays allocation-free and skips all work when no client is
// watching. Only one goroutine may call it: the scratch is not locked.
func (m *Meter) Observe(pcm []byte) {
	if m.subs != nil && m.subs.Load() == 0 {
		return
	}
	nch := len(m.ch)
	if nch == 0 {
		return
	}
	frames := (len(pcm) / 2) / nch
	if frames == 0 {
		return
	}
	for c := range nch {
		var acc chanAccum
		for f := range frames {
			s := int16(binary.LittleEndian.Uint16(pcm[(f*nch+c)*2:]))
			acc.peak = max(acc.peak, abs16(s))
			acc.sumSq += uint64(int64(s) * int64(s))
			if s == math.MaxInt16 || s == math.MinInt16 {
				acc.clipped = true
			}
		}
		m.period[c] = acc
	}

	m.mu.Lock()
	m.frames += uint64(frames)
	for c := range m.ch {
		w, p := &m.ch[c], &m.period[c]
		w.sumSq += p.sumSq
		w.peak = max(w.peak, p.peak)
		w.clipped = w.clipped || p.clipped
	}
	m.mu.Unlock()
}

// sample drains the window and returns its per-channel levels and whether any
// capture period reached it (audio; digital silence counts). A window without
// audio computes to the floor; the hub decides what it reports
// (namedMeter.sample). It runs on the sampler goroutine, not the hot path, so
// the per-call slice allocations are fine.
func (m *Meter) sample(name string) (d DeviceLevels, audio bool) {
	win := make([]chanAccum, len(m.ch))
	frames := m.drain(win)

	chans := make([]ChannelLevels, len(win))
	for c := range win {
		chans[c] = ChannelLevels{
			Channel:  c,
			PeakDbfs: dbfs(float64(win[c].peak) / fullScale),
			RmsDbfs:  rmsDbfs(win[c].sumSq, frames),
			Clipped:  win[c].clipped,
		}
	}
	return DeviceLevels{Name: name, Channels: chans}, frames > 0
}

// drain copies the current window into dst, clears it, and returns the frames
// per channel it held. A nil dst discards the window.
func (m *Meter) drain(dst []chanAccum) (frames uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	copy(dst, m.ch)
	clear(m.ch)
	frames, m.frames = m.frames, 0
	return frames
}

// reset discards the current window. The hub calls it through
// namedMeter.reset, which also drops the held levels, under the hub lock,
// mutually excluded with sample, when the first client subscribes so a new
// session does not open on residual left in the meter from a previous one. An
// Observe already past the subscriber gate may still merge its period after it;
// that period is whole and current, so it belongs to the new session.
func (m *Meter) reset() { m.drain(nil) }

// abs16 returns the magnitude of s as a uint32, so that -32768 maps to 32768
// rather than overflowing int16.
func abs16(s int16) uint32 {
	if s < 0 {
		return uint32(-int32(s))
	}
	return uint32(s)
}

// dbfs converts a linear amplitude ratio (0..1) to dBFS, clamped to [-99, 0].
func dbfs(ratio float64) float64 {
	if ratio <= 0 {
		return dbfsFloor
	}
	d := 20 * math.Log10(ratio)
	switch {
	case d < dbfsFloor:
		return dbfsFloor
	case d > 0:
		return 0
	default:
		return d
	}
}

// rmsDbfs converts a sum of squares and a sample count to RMS dBFS.
func rmsDbfs(sumSq, count uint64) float64 {
	if count == 0 {
		return dbfsFloor
	}
	rms := math.Sqrt(float64(sumSq)/float64(count)) / fullScale
	return dbfs(rms)
}

// Event is one SSE event. It aliases sse.Event so the hub satisfies sse.Source
// and existing callers keep using levels.Event unchanged; the wire format and
// JSON contract are untouched.
type Event = sse.Event

// sseBuffer is the per-SSE-subscriber channel depth. A slow client that fills
// it drops levels frames rather than stalling the sampler.
const sseBuffer = 8

// eventName is the SSE event name every levels snapshot streams under.
const eventName = "levels"

// tap is one in-process structured-levels consumer. Unlike a subscriber, a tap
// receives the LevelsEvent value directly on the sampler goroutine (no SSE
// marshal, no channel, no fan-out buffer), so a consumer like the signal monitor
// reads every window's levels allocation-free. A registered tap counts as a
// subscriber, so the meters accumulate and the sampler runs even when no SSE
// client is connected.
type tap struct {
	fn func(LevelsEvent)
}

type namedMeter struct {
	name  string
	meter *Meter

	// The sampler owns these under h.mu. last is the most recent window that
	// carried audio; emptySince starts the current run of windows without audio
	// and is zero while audio flows.
	last       []ChannelLevels
	emptySince time.Time
}

// sample drains the meter for one window. A window without audio repeats the
// held levels, marked Empty, while its run is younger than emptyGrace, then
// reads as the floor. The repeat keeps the UI meter steady on the wire; Empty
// is what lets the signal monitor skip the window, so neither replaces the
// other. emptySince is kept when the grace expires, so a stopped
// capture stays at the floor instead of flapping back to Empty. now must keep
// its monotonic reading so a wall-clock step cannot stretch or cut the grace.
func (nm *namedMeter) sample(now time.Time) DeviceLevels {
	d, audio := nm.meter.sample(nm.name)
	if audio {
		nm.last = append(nm.last[:0], d.Channels...)
		nm.emptySince = time.Time{}
		return d
	}
	if nm.emptySince.IsZero() {
		nm.emptySince = now
	}
	if now.Sub(nm.emptySince) < emptyGrace {
		// Copy rather than alias: the event is read after h.mu is released.
		copy(d.Channels, nm.last)
		d.Empty = true
	}
	return d
}

// reset clears the meter's accumulators and the held levels, so a new session
// neither opens on residual nor repeats a previous session's levels, and its
// first windows without audio get a fresh grace.
func (nm *namedMeter) reset() {
	nm.meter.reset()
	nm.last = nm.last[:0]
	nm.emptySince = time.Time{}
}

// Hub owns the device meters, the SSE fan-out (a shared sse.Broadcaster) and the
// tap set, and the sampler. It is the single reader-resetter of the meters, so
// SSE clients never race each other for a measurement window.
type Hub struct {
	interval time.Duration

	// subs gates the hot path: it counts SSE subscribers plus taps and is read
	// lock-free by the capture path (Meter.Observe) and the sampler.
	subs atomic.Int32
	// bc owns the SSE subscriber channels, drop-on-full delivery, and cancel.
	bc *sse.Broadcaster

	mu     sync.Mutex
	meters []namedMeter
	// sseCount is the SSE subscriber count under mu. It mirrors the broadcaster's
	// size but lives here so the first-consumer decision and meter reset, and the
	// hasSSE sampler gate, stay atomic with meter sampling under the one hub lock.
	sseCount int
	taps     map[*tap]struct{}
}

// Hub is an sse.Source: it fans marshaled levels events to SSE subscribers. The
// heartbeat lives on the SSE connection, not here.
var (
	_ sse.Source = (*Hub)(nil)
	_ sse.Named  = (*Hub)(nil)
)

// NewHub returns a hub with the default 10 Hz sampling cadence.
func NewHub() *Hub {
	return &Hub{
		interval: Window,
		bc:       sse.NewBroadcaster(sseBuffer),
		taps:     make(map[*tap]struct{}),
	}
}

// Meter registers and returns a meter for the named device with one accumulator
// per capture channel. Call it once per device during setup, before Run,
// passing the device's negotiated capture channel count. A count below 1 is
// treated as mono so a caller that has not negotiated yet still gets a usable
// single-channel meter.
func (h *Hub) Meter(name string, channels int) *Meter {
	if channels < 1 {
		channels = 1
	}
	m := newMeter(&h.subs, channels)
	h.mu.Lock()
	h.meters = append(h.meters, namedMeter{name: name, meter: m})
	h.mu.Unlock()
	return m
}

// RemoveMeter drops the named device's meter so a hot-reloaded device that was
// stopped no longer appears in the levels stream. Removing a name that is not
// registered is a no-op. It is safe to call concurrently with Run and Subscribe.
func (h *Hub) RemoveMeter(name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := range h.meters {
		if h.meters[i].name == name {
			h.meters = append(h.meters[:i], h.meters[i+1:]...)
			return
		}
	}
}

// Run drives the sampler until ctx is cancelled. Sampling is skipped while no
// client is subscribed, so an idle appliance does no work. Heartbeats are the
// SSE connection's job (sse.Handler), not the hub's.
func (h *Hub) Run(ctx context.Context) {
	ticker := time.NewTicker(h.interval)
	defer ticker.Stop()
	// taps is reused across ticks and touched only by this goroutine, so a steady
	// state with a fixed tap set does not allocate the tap slice here.
	var taps []func(LevelsEvent)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if h.subs.Load() == 0 {
				// Drop references to any now-canceled tap so its closure can be
				// garbage-collected rather than lingering in the reused backing
				// array until the next sampled tick or until Run exits.
				clear(taps)
				taps = taps[:0]
				continue
			}
			ev, refreshed, hasSSE := h.sample(taps)
			taps = refreshed
			// Deliver the structured event to in-process taps first (on this
			// goroutine, outside the hub lock, so a slow tap cannot block
			// RemoveMeter/Subscribe/Tap; each call is panic-isolated so one bad tap
			// does not crash the sampler). Then marshal and fan out to SSE only when
			// a client is actually connected: a registered tap keeps subs>0, so
			// without this gate an appliance with no browser open would marshal a
			// levels event every tick and discard it against an empty subscriber set.
			for _, fn := range taps {
				h.deliverTap(fn, ev)
			}
			if hasSSE {
				h.bc.Broadcast(marshalLevels(ev))
			}
		}
	}
}

// sample builds this window's structured levels event and refreshes dst with a
// snapshot of the registered tap functions, both under one lock so the meter set
// and the tap set are consistent for the window. It appends into dst (reused by
// the sampler goroutine) to avoid a per-tick allocation for the tap slice; the
// returned slice aliases dst's backing array. The devices slice is freshly
// allocated, so it is safe to hand to taps and to marshal after the lock. hasSSE
// reports whether any SSE subscriber is connected, so the caller can skip the
// marshal and broadcast when only an in-process tap is registered.
func (h *Hub) sample(dst []func(LevelsEvent)) (ev LevelsEvent, taps []func(LevelsEvent), hasSSE bool) {
	now := time.Now()
	h.mu.Lock()
	devs := h.sampleDevicesLocked(now)
	// Zero the reused backing before rebuilding so a shrunk tap set does not retain
	// a canceled callback beyond the new length.
	clear(dst)
	taps = dst[:0]
	for t := range h.taps {
		taps = append(taps, t.fn)
	}
	hasSSE = h.sseCount > 0
	h.mu.Unlock()
	return LevelsEvent{Devices: devs}, taps, hasSSE
}

// deliverTap invokes one tap, recovering from a panic so a misbehaving in-process
// consumer degrades to a dropped window rather than crashing the sampler
// goroutine, which would take the whole appliance (RTSP and management) down with
// it. It runs outside the hub lock.
func (h *Hub) deliverTap(fn func(LevelsEvent), ev LevelsEvent) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("levels: tap panicked, dropping window: %v", r)
		}
	}()
	fn(ev)
}

// sampleDevicesLocked snapshots every meter into a fresh per-device slice. The
// caller holds h.mu. It samples through the element's address so each entry's
// held levels persist across windows.
func (h *Hub) sampleDevicesLocked(now time.Time) []DeviceLevels {
	devs := make([]DeviceLevels, 0, len(h.meters))
	for i := range h.meters {
		devs = append(devs, h.meters[i].sample(now))
	}
	return devs
}

// marshalLevels renders a structured levels event as the SSE wire event. The
// marshal cannot fail: every field is a clamped finite scalar (dbfs/rmsDbfs keep
// the floats finite, no NaN or Inf) plus a string and a bool.
func marshalLevels(le LevelsEvent) Event {
	data, _ := json.Marshal(le)
	return Event{Name: eventName, Data: data}
}

// EventNames reports the one event name the hub emits, so an SSE request that
// filters levels out never subscribes and never counts as a levels consumer.
func (h *Hub) EventNames() []string { return []string{eventName} }

// Subscribe registers a new SSE client and returns its event channel plus a
// cancel func that unregisters it. The shared sse.Broadcaster owns the channel
// and its never-closed, drop-on-full, idempotent-cancel contract; the hub layers
// on the subscriber gate and the first-consumer meter reset. Registering the
// first consumer of either kind (SSE or tap) resets residual meters and drops
// held levels so a new session does not open on a previous session's
// accumulation.
//
// The broadcaster registration and the matching sseCount update both happen
// under h.mu (as do the removal and decrement on cancel), so a sampler tick can
// never see the channel registered but uncounted, or counted but unregistered:
// the hasSSE gate and the broadcaster's subscriber set stay consistent. The
// atomic subs hot-path gate is bumped just outside the lock, as before.
func (h *Hub) Subscribe() (events <-chan Event, cancel func()) {
	h.mu.Lock()
	ch, cancelSub := h.bc.Subscribe()
	first := h.sseCount == 0 && len(h.taps) == 0
	h.sseCount++
	if first {
		// The sampler stops draining the meters while no client is subscribed, so
		// clear any residual before this first session starts reading. The reset
		// runs under h.mu (mutually excluded from sample) and completes before the
		// hot-path gate opens on h.subs.Add(1) below, so the sampler cannot read a
		// residual window into the fresh session.
		for i := range h.meters {
			h.meters[i].reset()
		}
	}
	h.mu.Unlock()
	h.subs.Add(1)
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			h.mu.Lock()
			cancelSub()
			h.sseCount--
			h.mu.Unlock()
			h.subs.Add(-1)
		})
	}
}

// Tap registers an in-process consumer that receives every window's structured
// LevelsEvent directly on the sampler goroutine, and returns an idempotent
// cancel that unregisters it. A tap counts as a subscriber: it increments the
// subscriber gate so the meters accumulate and the sampler runs even with no SSE
// client connected, and registering the first consumer of either kind resets
// residual meters and drops held levels the same way the first SSE subscriber
// does. The fn runs on the sampler goroutine outside the hub lock and must not
// block (the signal monitor reads the event and publishes to the notification
// center). Because fn runs outside h.mu, a tap may call its own cancel from
// inside fn without deadlocking.
// The event's devices slice is freshly allocated each window; a tap must treat it
// as read-only.
func (h *Hub) Tap(fn func(LevelsEvent)) (cancel func()) {
	t := &tap{fn: fn}
	h.mu.Lock()
	first := h.sseCount == 0 && len(h.taps) == 0
	h.taps[t] = struct{}{}
	if first {
		for i := range h.meters {
			h.meters[i].reset()
		}
	}
	h.mu.Unlock()
	h.subs.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.taps, t)
			h.mu.Unlock()
			h.subs.Add(-1)
		})
	}
}

// The SSE HTTP handler lives in internal/sse; cmd wires sse.Handler(hub, center) onto
// GET /events. The hub is only the levels Source.

// Accumulator measures per-channel RMS over a bounded one-shot capture, such as
// the short probe that picks a new device's default channel. Unlike Meter it
// is single-goroutine and never reset: feed it periods with Add, then read the
// result once with RMSDbfs.
type Accumulator struct {
	sumSq []uint64
	count uint64
}

// NewAccumulator returns an Accumulator for interleaved S16LE audio with the
// given channel count (at least one).
func NewAccumulator(channels int) *Accumulator {
	return &Accumulator{sumSq: make([]uint64, max(1, channels))}
}

// Add folds one interleaved S16LE period into the per-channel sums. A trailing
// partial frame is ignored.
func (a *Accumulator) Add(pcm []byte) {
	nch := len(a.sumSq)
	frames := (len(pcm) / 2) / nch
	for f := range frames {
		for c := range nch {
			s := int64(int16(binary.LittleEndian.Uint16(pcm[(f*nch+c)*2:])))
			a.sumSq[c] += uint64(s * s)
		}
	}
	a.count += uint64(frames)
}

// RMSDbfs returns each channel's RMS level in dBFS, floored at FloorDbfs (and
// FloorDbfs for every channel when nothing was added).
func (a *Accumulator) RMSDbfs() []float64 {
	out := make([]float64, len(a.sumSq))
	for c, s := range a.sumSq {
		out[c] = rmsDbfs(s, a.count)
	}
	return out
}
