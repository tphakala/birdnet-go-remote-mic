//go:build linux

package main

import (
	"errors"
	"fmt"
	"log"
	"slices"
	"syscall"
	"time"

	capture "github.com/tphakala/go-audio-capture"

	"github.com/tphakala/birdnet-go-remote-mic/internal/audio"
	"github.com/tphakala/birdnet-go-remote-mic/internal/config"
	"github.com/tphakala/birdnet-go-remote-mic/internal/notify"
)

// geometryLadder is the capture geometries a device is opened with: step 0 is
// the appliance default, and a device that keeps falling short of its sample
// rate is reopened one step higher after geometryShortfalls shortfalls. Each
// step asks for a period and a minimum buffer; the driver may grant a nearby
// period or a shorter buffer and the open still succeeds. Step 1 doubles the
// buffer target at the same period. The period stays at 60 ms because Opus
// packets are at most 60 ms (internal/pipeline) and a levels.Window must
// normally hold at least one period; the capture log warns when the driver
// grants a longer one (grantedNote). The library's shortfall check spans 20
// buffers of audio (at least 2 s), so with the full buffer granted (17 periods
// of 60 ms at step 0) it takes about 20 s at step 0 and about 40 s at step 1.
// A buffer must stay well below the 3 s at which an Opus stream counts as
// behind (opusBehind in internal/pipeline), because a capture stamp can be
// early by one buffer.
var geometryLadder = [...]struct {
	period, buffer time.Duration
}{
	{60 * time.Millisecond, 1000 * time.Millisecond},
	{60 * time.Millisecond, 2000 * time.Millisecond},
}

// geometryShortPeriod and geometryFloor are the steps below step 0 that one
// open falls back to when step 0 fails (see openAndStart): first a 20 ms period
// with a 500 ms buffer target of its own, less than step 0's, so a driver that
// refuses the 1 s ring gets one it can allocate; then, if the driver refuses
// that too, the capture library's own default geometry (the zero Geometry,
// 20 ms x 4). Both are per open and never remembered: the next open asks for
// the step in state again, which is step 0 unless the device had escalated. A
// run opened at either is never escalated (geometryShortfall counts only a run
// opened at the step in state).
const (
	geometryShortPeriod = -1
	geometryFloor       = -2
)

const (
	// geometryShortfalls is how many shortfalls at one step raise the next.
	geometryShortfalls = 2
	// geometryStableRun is how long a run of a device must have served for its
	// escalation to be forgotten when that run ends (see geometryRunEnded).
	geometryStableRun = time.Hour
)

// geometryFor returns the capture geometry for ladder step at rate: the step's
// period and buffer target in frames, with the period count left to the
// library; for geometryShortPeriod its own fixed pair, and for geometryFloor the
// zero Geometry (the library default). rate is validated to 8000..384000, so the
// frame counts cannot overflow.
func geometryFor(rate, step int) audio.Geometry {
	var period, buffer time.Duration
	switch {
	case step == geometryShortPeriod:
		period, buffer = 20*time.Millisecond, 500*time.Millisecond
	case step < 0:
		return audio.Geometry{}
	default:
		l := geometryLadder[min(step, len(geometryLadder)-1)]
		period, buffer = l.period, l.buffer
	}
	return audio.Geometry{
		PeriodFrames: int(int64(rate) * period.Milliseconds() / 1000),
		BufferFrames: int(int64(rate) * buffer.Milliseconds() / 1000),
	}
}

// describeGeometry words a geometry at rate for logs and notifications: a
// granted geometry with its period count and buffer, a request with its buffer
// target, and the zero Geometry as the library default.
func describeGeometry(g audio.Geometry, rate int) string {
	if rate <= 0 || (g.Periods == 0 && g.BufferFrames == 0) {
		return "the capture library's default (a 20 ms period and 4 periods)"
	}
	period := frameMillis(int64(g.PeriodFrames), rate)
	if g.Periods == 0 {
		return fmt.Sprintf("a %d ms period and a buffer of at least %d ms", period, frameMillis(int64(g.BufferFrames), rate))
	}
	return fmt.Sprintf("a %d ms period and %d periods (%d ms buffer)", period, g.Periods, frameMillis(g.RingFrames(), rate))
}

// frameMillis is the whole milliseconds frames last at rate, which must be
// positive.
func frameMillis(frames int64, rate int) int64 { return frames * 1000 / int64(rate) }

// geometryFallback reports whether a failed open should be retried one step
// lower: an escalated step back toward the default, or step 0 at
// geometryShortPeriod (see openAndStart). Busy (another process holds the device), gone and permanent
// errors say nothing about the geometry, so they are not retried at another
// step; any other failure, whatever the library calls it, goes back to what
// worked for this open (geometryRefused decides whether it is remembered).
func geometryFallback(err error) bool {
	return !errors.Is(err, capture.ErrDeviceInUse) && !errors.Is(err, capture.ErrDeviceGone) && !permanentOpenError(err)
}

// geometryState is one device's capture geometry escalation: the ladder step
// its next open asks for, and the identity it was earned under. It lives in
// memory only and is touched only on the run loop.
type geometryState struct {
	// device, rate and channels are the capture id, sample rate and stream
	// channel union the step was earned under (the last two set the ring's
	// size); a device opened with any of them changed starts over.
	device   string
	rate     int
	channels []int
	// step is the ladder step the next open asks for. ceiling is the highest
	// step the driver has not refused (see geometryRefused); escalation stops
	// there.
	step, ceiling int
	// shortfalls counts shortfalls at step since it was entered.
	shortfalls int
}

// geometryKey is the notification condition key for a device's raised capture
// buffer (the key keeps its historical name). Every site that raises,
// rewrites, clears or resolves it goes through here.
func geometryKey(name string) string { return "device:" + name + ":capture-period" }

// geometryOnset builds the warning onset for a device capturing with a larger
// buffer than the default.
func geometryOnset(name string, g audio.Geometry, rate int) notify.Notification {
	return notify.Notification{
		Severity: notify.SeverityWarning,
		Category: notify.CategoryDevice,
		Key:      geometryKey(name),
		Source:   name,
		Title:    "Capture buffer raised",
		Message: fmt.Sprintf("Capture fell short of %d Hz repeatedly, so the device now captures with %s instead of the default buffer. It returns to the default once a run of the device ends after an hour of serving.",
			rate, describeGeometry(g, rate)),
	}
}

// geometryStep returns the ladder step dev's next open asks for. It is the
// first thing an open does, before any refusal, so a state earned under a
// different capture id, rate or channel set is dropped even when the new
// configuration cannot open at all.
func (a *appliance) geometryStep(dev *config.Device) int {
	st := a.geometry[dev.Name]
	if st == nil {
		return 0
	}
	if st.device != dev.Device || st.rate != dev.Rate || !slices.Equal(st.channels, dev.StreamChannelUnion()) {
		a.dropGeometry(dev.Name, "the device's capture settings changed")
		return 0
	}
	return st.step
}

// geometryRunEnded forgets a device's escalation when the run that just ended
// (a death or a deliberate stop) had served for geometryStableRun, so the next
// open uses the default. A state that never escalated is dropped silently.
func (a *appliance) geometryRunEnded(rt *deviceRuntime) {
	name := rt.dev.Name
	st := a.geometry[name]
	if st == nil || rt.started.IsZero() {
		return
	}
	served := time.Since(rt.started)
	if served < geometryStableRun {
		return
	}
	delete(a.geometry, name)
	if st.step == 0 {
		return
	}
	log.Printf("device %q: served %s at %s; its next open uses the default capture buffer", name, served.Round(time.Minute), describeGeometry(rt.geometryOrStep(rt.geoStep), rt.rate))
	a.clearGeometry(name, "The device served for an hour, so its next open uses the default capture buffer.")
}

// geometryShortfall counts a shortfall of rt, the failing run of a device that
// stays on the backoff retry, and raises the step its next open asks for after
// geometryShortfalls of them at one step. Only the step the run actually
// opened at counts: a run that fell back below the step in state says nothing
// about that step, so it neither counts nor resets. It raises no notification: the condition says
// what is in effect, so only an open that succeeded at the step raises it
// (geometryOpened).
func (a *appliance) geometryShortfall(rt *deviceRuntime) {
	dev, openedStep := &rt.dev, rt.geoStep
	st := a.geometry[dev.Name]
	if st == nil {
		if openedStep != 0 {
			return
		}
		st = &geometryState{device: dev.Device, rate: dev.Rate, channels: dev.StreamChannelUnion(), ceiling: len(geometryLadder) - 1}
		a.geometry[dev.Name] = st
	}
	if openedStep != st.step || st.step >= st.ceiling {
		return
	}
	st.shortfalls++
	if st.shortfalls < geometryShortfalls {
		return
	}
	st.step++
	st.shortfalls = 0
	log.Printf("device %q: fell short of its sample rate %d times at %s; its next open asks for %s", dev.Name, geometryShortfalls,
		describeGeometry(rt.geometryOrStep(openedStep), dev.Rate), describeGeometry(geometryFor(dev.Rate, st.step), dev.Rate))
}

// geometryRefuse records that the driver refused the geometry of step refusedAt
// (the lowest refused step of an open attempt): the ceiling drops below it and
// the step follows, whether or not the attempt then opened at a lower step. A
// refusal down to the default clears the capture-period condition here, whether
// or not the open then succeeds: no later open asks for a larger buffer, and an
// open that asks for the default never reaches geometryOpened.
func (a *appliance) geometryRefuse(name string, refusedAt int) {
	st := a.geometry[name]
	if st == nil {
		return
	}
	st.ceiling = min(st.ceiling, refusedAt-1)
	st.step = min(st.step, st.ceiling)
	st.shortfalls = 0
	if st.ceiling == 0 {
		a.clearGeometry(name, "The driver refused a larger capture buffer; the next open uses the default buffer.")
	}
}

// geometryOpened records the outcome of an open that asked for step asked and
// succeeded (rt.geoStep is the step it opened at, lower after a fallback, and
// firstErr the failure that started it); geometryRefuse has already lowered the
// ceiling below asked if a refusal was involved. The capture-period
// condition must say what is in effect: with the two-step ladder every
// fallback lands at the default or below it (geometryShortPeriod,
// geometryFloor), which clears it whatever the reason (a refusal down to the
// default has already cleared it in geometryRefuse); a transient fallback
// leaves the step in state, so the next open asks for the escalated step
// again. An open at the asked step raises or rewrites it with the geometry the
// driver granted.
func (a *appliance) geometryOpened(name string, rt *deviceRuntime, asked int, firstErr error) {
	st := a.geometry[name]
	if st == nil {
		return
	}
	got := rt.geoStep
	if got < asked {
		log.Printf("device %q: opening with %s failed (%v); using %s", name,
			describeGeometry(geometryFor(rt.rate, asked), rt.rate), firstErr, describeGeometry(rt.geometryOrStep(got), rt.rate))
	}
	if got <= 0 {
		a.clearGeometry(name, "A larger capture buffer did not open this time; capture uses the default buffer.")
		return
	}
	n := geometryOnset(name, rt.geometryOrStep(got), rt.rate)
	if !a.notifier.Onset(n) && a.updater != nil {
		a.updater.Update(n.Key, n.Title, n.Message)
	}
}

// clearGeometry clears name's capture-period condition with msg as the reason.
// It is a no-op when the condition is not active.
func (a *appliance) clearGeometry(name, msg string) {
	a.notifier.Clear(geometryKey(name), notify.Notification{
		Severity: notify.SeverityInfo,
		Title:    "Capture buffer back to default",
		Message:  msg,
	})
}

// geometryOrStep is the geometry the driver granted this runtime, or ladder
// step's request when its source cannot report one.
func (rt *deviceRuntime) geometryOrStep(step int) audio.Geometry {
	if rt.geometry.Periods != 0 {
		return rt.geometry
	}
	return geometryFor(rt.rate, step)
}

// dropGeometry forgets name's geometry state and resolves its condition, for a
// device that was removed, disabled or reconfigured. Resolve is a no-op when the
// condition is not active.
func (a *appliance) dropGeometry(name, reason string) {
	delete(a.geometry, name)
	a.notifier.Resolve(geometryKey(name), reason)
}

// pruneGeometry drops the state of every name that is not an enabled configured
// device, backstopping reconcileRecords so a device configured again under that
// name cannot inherit a step.
func (a *appliance) pruneGeometry() {
	for name := range a.geometry {
		if !a.enabledInConfig(name) {
			a.dropGeometry(name, "device removed from the configuration")
		}
	}
}

// geometryRefused reports whether an open error plausibly means the driver
// refused the requested geometry: the library's *GeometryError, the
// *BadRateError that openNegotiate can surface over a *GeometryError from
// another format, and a HW_PARAMS commit that failed with ENOMEM (a ring the
// driver cannot allocate) or EINVAL. Only these lower a device's ceiling; any
// other failure at an escalated step (EIO right after open, an unplug race, a
// channel-count mismatch) says nothing about the geometry, so the open falls
// back for that attempt only.
func geometryRefused(err error) bool {
	if _, ok := errors.AsType[*capture.GeometryError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*capture.BadRateError](err); ok {
		return true
	}
	return errors.Is(err, syscall.ENOMEM) || errors.Is(err, syscall.EINVAL)
}
