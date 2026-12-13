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
// rate is reopened one step higher per geometryShortfalls shortfalls. Each step
// asks for a period and a minimum buffer; the driver may grant a shorter buffer
// and the open still succeeds. Step 1 doubles the period at the same buffer
// target (half the wakeups, the same ring bytes), and step 2 doubles the
// buffer target. The period stays at 40 ms or less because RTP packetization
// is 20 ms (Opus frames and SDP ptime, internal/pipeline). The library's
// shortfall check spans 20 buffers of audio (at least 2 s), so with the full
// buffer granted it takes 10 s at step 0 and 20 s at step 2.
var geometryLadder = [...]struct {
	period, buffer time.Duration
}{
	{20 * time.Millisecond, 500 * time.Millisecond},
	{40 * time.Millisecond, 500 * time.Millisecond},
	{40 * time.Millisecond, 1000 * time.Millisecond},
}

// geometryFloor is the step of an open with the capture library's own default
// geometry (the zero Geometry, 20 ms x 4), used only for the one open after
// the driver refused step 0's buffer. A run opened there is not escalated
// (geometryShortfall counts only a run at the step in state), and the floor
// is not remembered: the next open asks for the step in state again, which is
// step 0 unless the device had escalated.
const geometryFloor = -1

const (
	// geometryShortfalls is how many shortfalls at one step raise the next.
	geometryShortfalls = 2
	// geometryStableRun is how long a run of a device must have served for its
	// escalation to be forgotten when that run ends (see geometryRunEnded).
	geometryStableRun = time.Hour
)

// geometryFor returns the capture geometry for ladder step at rate: the step's
// period and buffer target in frames, with the period count left to the
// library, or the zero Geometry (the library default) for geometryFloor. rate
// is validated to 8000..384000, so the frame counts cannot overflow.
func geometryFor(rate, step int) audio.Geometry {
	if step < 0 {
		return audio.Geometry{}
	}
	l := geometryLadder[min(step, len(geometryLadder)-1)]
	return audio.Geometry{
		PeriodFrames: int(int64(rate) * l.period.Milliseconds() / 1000),
		BufferFrames: int(int64(rate) * l.buffer.Milliseconds() / 1000),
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

// geometryFallback reports whether a failed escalated open should be retried one
// step lower. Busy (another process holds the device), gone and permanent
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
// period. Every site that raises, rewrites, clears or resolves it goes through
// here.
func geometryKey(name string) string { return "device:" + name + ":capture-period" }

// geometryOnset builds the warning onset for a device capturing with a larger
// period than the default.
func geometryOnset(name string, g audio.Geometry, rate int) notify.Notification {
	return notify.Notification{
		Severity: notify.SeverityWarning,
		Category: notify.CategoryDevice,
		Key:      geometryKey(name),
		Source:   name,
		Title:    "Capture period raised",
		Message: fmt.Sprintf("Capture fell short of %d Hz repeatedly, so the device now captures with %s instead of the default; this adds latency. It returns to the default once a run of the device ends after an hour of serving.",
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
	log.Printf("device %q: served %s at %s; its next open uses the default capture period", name, served.Round(time.Minute), describeGeometry(rt.geometryOrStep(rt.geoStep), rt.rate))
	a.clearGeometry(name, "The device served for an hour, so its next open uses the default capture period.")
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
// or not the open then succeeds: no later open asks for a larger period, and an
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
		a.clearGeometry(name, "The driver refused a larger capture period; the next open uses the default period.")
	}
}

// geometryOpened records the outcome of an open that asked for step asked and
// succeeded (rt.geoStep is the step it opened at, lower after a fallback, and
// firstErr the failure that started it); geometryRefuse has already lowered the
// ceiling below asked if a refusal was involved. The capture-period
// condition must say what is in effect: an open at the default (or at the
// library's own, geometryFloor) clears it whatever the reason (a refusal down
// to the default has already cleared it in geometryRefuse), and a fallback to
// another escalated step rewrites it only after a refusal (a transient
// fallback leaves it, and the step in state, so the next open asks for the
// escalated step again). An open at the asked step raises
// or rewrites it with the geometry the driver granted.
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
		a.clearGeometry(name, "A larger capture period did not open this time; capture uses the default period.")
		return
	}
	if got < asked && st.ceiling >= asked {
		return // a transient fallback; a refusal would have lowered the ceiling below asked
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
		Title:    "Capture period back to default",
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
