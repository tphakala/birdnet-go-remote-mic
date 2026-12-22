//go:build linux

package main

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	capture "github.com/tphakala/go-audio-capture"

	"github.com/tphakala/birdnet-go-remote-mic/internal/audio"
	"github.com/tphakala/birdnet-go-remote-mic/internal/config"
	"github.com/tphakala/birdnet-go-remote-mic/internal/levels"
	"github.com/tphakala/birdnet-go-remote-mic/internal/mgmtserver"
	"github.com/tphakala/birdnet-go-remote-mic/internal/notify"
)

// hour61 is a run long enough to count as stable (geometryStableRun).
const hour61 = 61 * time.Minute

func shortfallErr() error {
	return &capture.ShortfallError{Rate: 48000, Window: 2 * time.Second, Expected: 96000, Delivered: 40000}
}

// countGeometry counts the device's capture-period condition entries of kind in
// the notification history (Resolve publishes a clear).
func countGeometry(t *testing.T, app *appliance, name string, kind notify.Kind) int {
	t.Helper()
	n := 0
	ns := applianceCenter(t, app).Snapshot().Notifications
	for i := range ns {
		if ns[i].Key == geometryKey(name) && ns[i].Kind == kind {
			n++
		}
	}
	return n
}

// activeGeometry returns the active capture-period condition of name.
func activeGeometry(t *testing.T, app *appliance, name string) (notify.Notification, bool) {
	t.Helper()
	act := applianceCenter(t, app).Active()
	for i := range act {
		if act[i].Key == geometryKey(name) {
			return act[i], true
		}
	}
	return notify.Notification{}, false
}

// geoHarness drives one device's deaths and retries by hand inside a synctest
// bubble, the way the serve loop would.
type geoHarness struct {
	t    *testing.T
	app  *appliance
	log  *fakeOpenLog
	name string
}

// die fails the device's capture with err and processes the death.
func (h *geoHarness) die(err error) {
	h.t.Helper()
	killDevice(h.t, h.app, h.log, h.name, err)
}

// retry runs the loop's retry handling until the device is opened again.
func (h *geoHarness) retry() {
	h.t.Helper()
	before := len(h.log.stepsFor(h.name))
	for len(h.log.stepsFor(h.name)) == before {
		<-h.app.retryDue
		h.app.onRetryDue()
	}
}

// shortfall kills the device with a shortfall and lets its retry reopen it.
func (h *geoHarness) shortfall() {
	h.t.Helper()
	h.die(shortfallErr())
	h.retry()
}

func (h *geoHarness) steps() []int { return h.log.stepsFor(h.name) }

func (h *geoHarness) wantSteps(want ...int) {
	h.t.Helper()
	if got := h.steps(); !slices.Equal(got, want) {
		h.t.Errorf("open steps = %v, want %v", got, want)
	}
}

// wantState fails the test at once unless the device is in state want.
func (h *geoHarness) wantState(want mgmtserver.DeviceState) {
	h.t.Helper()
	if s := h.app.devices[h.name].currentState(); s != want {
		h.t.Fatalf("state = %s, want %s", s, want)
	}
}

func (h *geoHarness) wantGeometry(onsets, clears int) {
	h.t.Helper()
	if got := countGeometry(h.t, h.app, h.name, notify.KindOnset); got != onsets {
		h.t.Errorf("capture-period onsets = %d, want %d", got, onsets)
	}
	if got := countGeometry(h.t, h.app, h.name, notify.KindClear); got != clears {
		h.t.Errorf("capture-period clears = %d, want %d", got, clears)
	}
}

// newGeoHarness opens one stable-id device "moth" through the fake opener.
func newGeoHarness(t *testing.T, cfg *config.Device) (*geoHarness, *fakeHost, func()) {
	t.Helper()
	app, log, cancel := newTestAppliance(t)
	host := &fakeHost{devs: []audio.Hardware{{ID: cfg.Device, HWAddr: addrHW3, IDStable: true}}}
	withHost(app, host)
	app.reconcile(&config.Config{Devices: []config.Device{*cfg}})
	return &geoHarness{t: t, app: app, log: log, name: cfg.Name}, host, func() { shutdownApp(app, cancel) }
}

func mothDevice() config.Device { return testDevice("moth", idMoth, "/m", 48000) }

// TestShortfallsRaiseCaptureBufferAndHoldTop pins the ladder: two shortfalls
// raise the buffer to the top step, which is held through further shortfalls,
// and the one capture-period condition is raised once, never re-raised,
// without disturbing the down condition's one onset and one clear.
func TestShortfallsRaiseCaptureBufferAndHoldTop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app, log, cancel := newTestAppliance(t)
		defer shutdownApp(app, cancel)
		fails := 4
		app.open = fakeOpenerWith(log, func(rate, channels int) audio.Source {
			if fails > 0 {
				fails--
				return erroringSource{rate, channels, shortfallErr()}
			}
			return newBlockingSource(rate, channels)
		})
		app.reconcile(&config.Config{Devices: []config.Device{mothDevice()}})

		runFor(t, app, 30*time.Minute)

		if s := app.devices["moth"].currentState(); s != mgmtserver.StateServing {
			t.Fatalf("moth state = %s, want serving", s)
		}
		if got, want := log.stepsFor("moth"), []int{0, 0, 1, 1, 1}; !slices.Equal(got, want) {
			t.Errorf("open steps = %v, want %v", got, want)
		}
		if got := countGeometry(t, app, "moth", notify.KindOnset); got != 1 {
			t.Errorf("capture-period onsets = %d, want 1", got)
		}
		if got := countGeometry(t, app, "moth", notify.KindClear); got != 0 {
			t.Errorf("capture-period clears = %d, want 0", got)
		}
		n, ok := activeGeometry(t, app, "moth")
		if !ok {
			t.Fatal("no active capture-period condition at the top step")
		}
		if n.Severity != notify.SeverityWarning || n.Title != "Capture buffer raised" || !strings.Contains(n.Message, "a 60 ms period and a buffer of at least 2000 ms") {
			t.Errorf("condition = %q (%s), want a warning naming the top step", n.Message, n.Severity)
		}
		if got := countDown(t, app, "moth", notify.KindOnset); got != 1 {
			t.Errorf("down onsets = %d, want 1", got)
		}
		if got := countDown(t, app, "moth", notify.KindClear); got != 1 {
			t.Errorf("down clears = %d, want 1", got)
		}
	})
}

// TestCapturePeriodStepTransitions walks sequences of deaths, restarts and
// config saves and pins the step each next open asks for and the condition's
// notifications.
func TestCapturePeriodStepTransitions(t *testing.T) {
	plain := errors.New("alsa: read failed")
	otherID := "usb:ffff:0001:s=X:if=0,0"

	cases := []struct {
		name string
		run  func(h *geoHarness, host *fakeHost)
		cfg  func() config.Device
	}{
		{"stable run then a plain death resets", func(h *geoHarness, _ *fakeHost) {
			h.shortfall()
			h.shortfall()
			runFor(h.t, h.app, hour61)
			h.die(plain)
			h.retry()
			h.wantSteps(0, 0, 1, 0)
			h.wantGeometry(1, 1)
		}, nil},
		{"stable run resets from the top step", func(h *geoHarness, _ *fakeHost) {
			for range 4 {
				h.shortfall()
			}
			runFor(h.t, h.app, hour61)
			h.die(plain)
			h.retry()
			h.wantSteps(0, 0, 1, 1, 1, 0)
			h.wantGeometry(1, 1)
		}, nil},
		{"stable run then a deliberate restart resets", func(h *geoHarness, _ *fakeHost) {
			h.shortfall()
			h.shortfall()
			runFor(h.t, h.app, hour61)
			d := mothDevice()
			d.Streams[0].Path = "/m2"
			h.app.reconcile(&config.Config{Devices: []config.Device{d}})
			h.wantSteps(0, 0, 1, 0)
			h.wantGeometry(1, 1)
		}, nil},
		{"intermittent shortfalls do not escalate", func(h *geoHarness, _ *fakeHost) {
			h.shortfall()
			runFor(h.t, h.app, hour61)
			h.shortfall()
			h.wantSteps(0, 0, 0)
			h.wantGeometry(0, 0)
		}, nil},
		{"short runs do not reset", func(h *geoHarness, _ *fakeHost) {
			h.shortfall()
			h.shortfall()
			runFor(h.t, h.app, 30*time.Minute)
			h.shortfall()
			h.wantSteps(0, 0, 1, 1)
			h.wantGeometry(1, 0)
		}, nil},
		{"only shortfalls count", func(h *geoHarness, _ *fakeHost) {
			h.shortfall()
			h.die(&capture.StallError{Recoveries: 3, Err: syscall.EIO})
			h.retry()
			h.die(plain)
			h.retry()
			h.shortfall()
			h.wantSteps(0, 0, 0, 0, 1)
		}, nil},
		{"a changed rate starts over", func(h *geoHarness, _ *fakeHost) {
			h.shortfall()
			h.shortfall()
			d := mothDevice()
			d.Rate = 44100
			h.app.reconcile(&config.Config{Devices: []config.Device{d}})
			h.wantSteps(0, 0, 1, 0)
			if _, ok := activeGeometry(h.t, h.app, "moth"); ok {
				h.t.Error("capture-period condition still active after the rate changed")
			}
		}, nil},
		{"a changed channel set starts over", func(h *geoHarness, _ *fakeHost) {
			h.shortfall()
			h.shortfall()
			d := mothDevice()
			d.Streams[0].Channels = []int{1, 2}
			h.app.reconcile(&config.Config{Devices: []config.Device{d}})
			h.wantSteps(0, 0, 1, 0)
		}, nil},
		{"a changed id that does not resolve starts over", func(h *geoHarness, _ *fakeHost) {
			h.shortfall()
			h.shortfall()
			d := mothDevice()
			d.Device = otherID
			h.app.reconcile(&config.Config{Devices: []config.Device{d}})
			if _, ok := activeGeometry(h.t, h.app, "moth"); ok {
				h.t.Error("capture-period condition still active after the id changed")
			}
			h.app.reconcile(&config.Config{Devices: []config.Device{mothDevice()}})
			h.wantSteps(0, 0, 1, 0)
		}, nil},
		{"a removed device starts over", func(h *geoHarness, _ *fakeHost) {
			h.shortfall()
			h.shortfall()
			h.app.reconcile(&config.Config{})
			h.app.reconcile(&config.Config{Devices: []config.Device{mothDevice()}})
			h.wantSteps(0, 0, 1, 0)
			if _, ok := activeGeometry(h.t, h.app, "moth"); ok {
				h.t.Error("capture-period condition still active after the device was removed")
			}
		}, nil},
		{"a disabled device starts over", func(h *geoHarness, _ *fakeHost) {
			h.shortfall()
			h.shortfall()
			off := false
			d := mothDevice()
			d.Enabled = &off
			h.app.reconcile(&config.Config{Devices: []config.Device{d}})
			h.app.reconcile(&config.Config{Devices: []config.Device{mothDevice()}})
			h.wantSteps(0, 0, 1, 0)
			if _, ok := activeGeometry(h.t, h.app, "moth"); ok {
				h.t.Error("capture-period condition still active after the device was disabled")
			}
		}, nil},
		{"an unchanged save keeps the step", func(h *geoHarness, _ *fakeHost) {
			h.shortfall()
			h.die(shortfallErr())
			h.app.reconcile(&config.Config{Devices: []config.Device{mothDevice()}})
			h.wantSteps(0, 0, 1)
		}, nil},
		{"a card-index id never escalates", func(h *geoHarness, _ *fakeHost) {
			for range 2 {
				h.die(shortfallErr())
				h.app.reconcile(&config.Config{Devices: []config.Device{testDevice("moth", "hw:1,0", "/m", 48000)}})
			}
			h.wantSteps(0, 0, 0)
			h.wantGeometry(0, 0)
		}, func() config.Device { return testDevice("moth", "hw:1,0", "/m", 48000) }},
		{"a disconnect keeps the step", func(h *geoHarness, host *fakeHost) {
			h.shortfall()
			h.shortfall()
			full := host.devs
			host.devs = nil
			h.die(plain)
			host.devs = full
			h.app.retryDown()
			h.wantSteps(0, 0, 1, 1)
		}, nil},
		{"no condition is claimed for a step that never opened", func(h *geoHarness, host *fakeHost) {
			h.shortfall()
			h.die(shortfallErr())
			host.devs = nil
			<-h.app.retryDue
			h.app.onRetryDue()
			h.wantSteps(0, 0)
			h.wantGeometry(0, 0)
		}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := mothDevice()
				if tc.cfg != nil {
					cfg = tc.cfg()
				}
				h, host, stop := newGeoHarness(t, &cfg)
				defer stop()
				tc.run(h, host)
			})
		})
	}
}

// failingStepOpener wraps a fake opener so opens at a ladder step for which
// failAt returns an error fail with it.
func failingStepOpener(next func(*config.Device, int, *levels.Hub) (*deviceRuntime, error), log *fakeOpenLog, failAt func(step int) error) func(*config.Device, int, *levels.Hub) (*deviceRuntime, error) {
	return func(dev *config.Device, step int, hub *levels.Hub) (*deviceRuntime, error) {
		if err := failAt(step); err != nil {
			log.add("open:" + dev.Name + "@" + dev.Device)
			log.addStep(dev.Name, step)
			return nil, err
		}
		return next(dev, step, hub)
	}
}

// grantingOpener wraps a fake opener so a runtime opened at a ladder step in
// grants reports that geometry as the driver's grant.
func grantingOpener(next func(*config.Device, int, *levels.Hub) (*deviceRuntime, error), grants map[int]audio.Geometry) func(*config.Device, int, *levels.Hub) (*deviceRuntime, error) {
	return func(dev *config.Device, step int, hub *levels.Hub) (*deviceRuntime, error) {
		rt, err := next(dev, step, hub)
		if err == nil {
			rt.geometry = grants[step]
		}
		return rt, err
	}
}

// TestEscalatedOpenFailureFallsBack pins that an escalated open the driver
// refuses goes back to the default step, without skipping the device and
// without asking for the refused step again, while busy and gone errors
// (which say nothing about the geometry) are not retried at another step.
func TestEscalatedOpenFailureFallsBack(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		fallback bool
	}{
		{"geometry error", &capture.GeometryError{Err: errors.New("no accepted geometry")}, true},
		{"bad rate error", &capture.BadRateError{Requested: 48000}, true},
		{"commit ENOMEM", fmt.Errorf("alsa: HW_PARAMS: %w", syscall.ENOMEM), true},
		{"busy", capture.ErrDeviceInUse, false},
		{"gone", capture.ErrDeviceGone, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, _, stop := newGeoHarness(t, new(mothDevice()))
				defer stop()
				app := h.app
				app.open = failingStepOpener(app.open, h.log, func(step int) error {
					if step == 1 {
						return tc.err
					}
					return nil
				})
				h.shortfall()
				h.shortfall()
				if tc.fallback {
					h.wantSteps(0, 0, 1, 0)
					h.wantState(mgmtserver.StateServing)
					if st := app.geometry["moth"]; st == nil || st.step != 0 || st.ceiling != 0 {
						t.Errorf("geometry state = %+v, want step and ceiling pinned at 0", st)
					}
					h.shortfall()
					h.shortfall()
					h.wantSteps(0, 0, 1, 0, 0, 0)
					h.wantGeometry(0, 0)
					return
				}
				h.wantSteps(0, 0, 1)
				if s := app.devices["moth"].currentState(); s != mgmtserver.StateSkipped {
					t.Errorf("state = %s, want skipped as before escalation", s)
				}
				if st := app.geometry["moth"]; st == nil || st.step != 1 || st.ceiling != 1 {
					t.Errorf("geometry state = %+v, want step 1 with the ceiling untouched", st)
				}
			})
		})
	}
}

// TestStepZeroFailureFallsBackPerOpen pins the chain below step 0: an open that
// fails at step 0 for a reason that is not busy, gone or permanent retries with
// a 20 ms period and a 500 ms buffer, and only a refusal there falls to the
// capture library's default. The chain is per open and never remembered, so
// the next open asks for step 0 again, and a fallback run neither escalates nor
// leaves the capture-period warning up.
func TestStepZeroFailureFallsBackPerOpen(t *testing.T) {
	refused := &capture.GeometryError{Rate: 48000, PeriodFrames: 2880, Err: syscall.ENOMEM}
	eio := fmt.Errorf("open capture: %w", syscall.EIO)
	cases := []struct {
		name string
		run  func(h *geoHarness, failAt map[int]error, logBuf *bytes.Buffer)
	}{
		{"refused at step 0 opens with the short period and stays at step 0", func(h *geoHarness, failAt map[int]error, logBuf *bytes.Buffer) {
			t := h.t
			failAt[0] = refused
			h.app.reconcile(&config.Config{Devices: []config.Device{mothDevice()}})
			h.wantState(mgmtserver.StateServing)
			if got := logBuf.String(); !strings.Contains(got, "opening with a 60 ms period and a buffer of at least 1000 ms failed") ||
				!strings.Contains(got, "opened with a 20 ms period and a buffer of at least 500 ms") {
				t.Errorf("log = %q, want it to name the failed step 0 geometry and the short period", got)
			}
			h.shortfall()
			h.shortfall()
			h.wantSteps(0, geometryShortPeriod, 0, geometryShortPeriod, 0, geometryShortPeriod)
			h.wantGeometry(0, 0)
			if st := h.app.geometry["moth"]; st != nil {
				t.Errorf("geometry state = %+v, want none for fallback runs", st)
			}
		}},
		{"a failure that is not a refusal also opens with the short period", func(h *geoHarness, failAt map[int]error, _ *bytes.Buffer) {
			failAt[0] = eio
			h.app.reconcile(&config.Config{Devices: []config.Device{mothDevice()}})
			h.wantSteps(0, geometryShortPeriod)
			h.wantState(mgmtserver.StateServing)
		}},
		{"a failure at the short period that is not a refusal gets no library default open, whatever step 0 said", func(h *geoHarness, failAt map[int]error, _ *bytes.Buffer) {
			failAt[0], failAt[geometryShortPeriod] = refused, eio
			h.app.reconcile(&config.Config{Devices: []config.Device{mothDevice()}})
			h.wantSteps(0, geometryShortPeriod)
			h.wantState(mgmtserver.StateSkipped)
		}},
		{"refused at the short period opens at the library default, whatever step 0 said", func(h *geoHarness, failAt map[int]error, logBuf *bytes.Buffer) {
			failAt[0], failAt[geometryShortPeriod] = eio, refused
			h.app.reconcile(&config.Config{Devices: []config.Device{mothDevice()}})
			h.wantSteps(0, geometryShortPeriod, geometryFloor)
			h.wantState(mgmtserver.StateServing)
			if got := logBuf.String(); !strings.Contains(got, "opened with the capture library's default") {
				h.t.Errorf("log = %q, want it to name the library default", got)
			}
		}},
		{"busy at step 0 gets no fallback", func(h *geoHarness, failAt map[int]error, _ *bytes.Buffer) {
			failAt[0] = capture.ErrDeviceInUse
			h.app.reconcile(&config.Config{Devices: []config.Device{mothDevice()}})
			h.wantSteps(0)
			h.wantState(mgmtserver.StateSkipped)
		}},
		{"gone at step 0 gets no fallback", func(h *geoHarness, failAt map[int]error, _ *bytes.Buffer) {
			failAt[0] = capture.ErrDeviceGone
			h.app.reconcile(&config.Config{Devices: []config.Device{mothDevice()}})
			h.wantSteps(0)
			h.wantState(mgmtserver.StateSkipped)
		}},
		{"a permanent error at step 0 gets no fallback", func(h *geoHarness, failAt map[int]error, _ *bytes.Buffer) {
			failAt[0] = &capture.ConfigError{Field: "rate", Reason: "unset"}
			h.app.reconcile(&config.Config{Devices: []config.Device{mothDevice()}})
			h.wantSteps(0)
			h.wantState(mgmtserver.StateSkipped)
		}},
		{"a file device gets no fallback", func(h *geoHarness, failAt map[int]error, _ *bytes.Buffer) {
			failAt[0] = refused
			d := mothDevice()
			d.Device = "file:/nonexistent/moth.wav"
			h.app.reconcile(&config.Config{Devices: []config.Device{d}})
			h.wantSteps(0)
			h.wantState(mgmtserver.StateSkipped)
		}},
		{"refused down from the escalated step opens with the short period and clears", func(h *geoHarness, failAt map[int]error, _ *bytes.Buffer) {
			t := h.t
			h.app.reconcile(&config.Config{Devices: []config.Device{mothDevice()}})
			h.shortfall()
			h.shortfall()
			h.wantGeometry(1, 0)
			failAt[1], failAt[0] = refused, refused
			h.die(errors.New("alsa: read failed"))
			h.retry()
			h.wantSteps(0, 0, 1, 1, 0, geometryShortPeriod)
			h.wantState(mgmtserver.StateServing)
			h.wantGeometry(1, 1)
			if st := h.app.geometry["moth"]; st == nil || st.ceiling != 0 {
				t.Errorf("geometry state = %+v, want the ceiling at 0", st)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logBuf := captureLog(t)
			synctest.Test(t, func(t *testing.T) {
				app, log, cancel := newTestAppliance(t)
				defer shutdownApp(app, cancel)
				failAt := map[int]error{}
				app.open = failingStepOpener(app.open, log, func(step int) error { return failAt[step] })
				withHost(app, &fakeHost{devs: []audio.Hardware{{ID: idMoth, HWAddr: addrHW3, IDStable: true}}})
				tc.run(&geoHarness{t: t, app: app, log: log, name: mothDevice().Name}, failAt, logBuf)
			})
		})
	}
}

// TestCapturePeriodConditionAndLogNameGrantedGeometry pins that the capture log
// line and the condition report what the driver granted, not what the ladder
// asked for: at the default step too, with a note when the driver allowed less
// buffer than asked for and a warning when its period is longer than a level
// window, while a source that reports no geometry adds nothing.
func TestCapturePeriodConditionAndLogNameGrantedGeometry(t *testing.T) {
	defaults := []struct {
		name    string
		granted audio.Geometry
		want    string
	}{
		{"full grant", audio.Geometry{PeriodFrames: 2880, Periods: 17, BufferFrames: 48960}, "serving /m, period 2880 frames x 17 (60 ms, 1020 ms buffer)\n"},
		{"short grant", audio.Geometry{PeriodFrames: 2880, Periods: 2}, "serving /m, period 2880 frames x 2 (60 ms, 120 ms buffer), less than the 1000 ms buffer asked for\n"},
		{"period that prints as one level window", audio.Geometry{PeriodFrames: 4847, Periods: 10, BufferFrames: 48470}, "serving /m, period 4847 frames x 10 (100 ms, 1009 ms buffer)\n"},
		{"period longer than the level window", audio.Geometry{PeriodFrames: 4848, Periods: 10, BufferFrames: 48480}, "serving /m, period 4848 frames x 10 (101 ms, 1010 ms buffer); warning: the period is longer than the 100 ms level window, so some level windows have no new audio\n"},
	}
	for _, tc := range defaults {
		t.Run(tc.name, func(t *testing.T) {
			logBuf := captureLog(t)
			synctest.Test(t, func(t *testing.T) {
				app, _, cancel := newTestAppliance(t)
				defer shutdownApp(app, cancel)
				app.open = grantingOpener(app.open, map[int]audio.Geometry{0: tc.granted})
				cfg := mothDevice()
				withHost(app, &fakeHost{devs: []audio.Hardware{{ID: cfg.Device, HWAddr: addrHW3, IDStable: true}}})
				app.reconcile(&config.Config{Devices: []config.Device{cfg}})
				if got := logBuf.String(); !strings.Contains(got, tc.want) {
					t.Errorf("step 0 log = %q, want it to end the capture line with %q", got, tc.want)
				}
			})
		})
	}
	t.Run("escalated", func(t *testing.T) {
		logBuf := captureLog(t)
		synctest.Test(t, func(t *testing.T) {
			h, _, stop := newGeoHarness(t, new(mothDevice()))
			defer stop()
			if got := logBuf.String(); !strings.Contains(got, `capture "moth"`) || strings.Contains(got, ", period ") {
				t.Fatalf("log = %q, want a capture line without a period suffix for a source that reports no geometry", got)
			}
			// The driver granted step 0 only 4 periods, and step 1 only 8.
			h.app.open = grantingOpener(h.app.open, map[int]audio.Geometry{
				0: {PeriodFrames: 2880, Periods: 4},
				1: {PeriodFrames: 2880, Periods: 8},
			})
			h.shortfall()
			h.shortfall()
			if got := logBuf.String(); !strings.Contains(got, "fell short of its sample rate 2 times at a 60 ms period and 4 periods (240 ms buffer)") {
				t.Errorf("log = %q, want the shortfall line to name the granted 60 ms x 4", got)
			}
			if got := logBuf.String(); !strings.Contains(got, "period 2880 frames x 8") {
				t.Errorf("log = %q, want the granted period 2880 frames x 8", got)
			}
			n, ok := activeGeometry(t, h.app, "moth")
			if !ok || !strings.Contains(n.Message, "60 ms period and 8 periods (480 ms buffer)") {
				t.Errorf("condition = %q, %v; want the granted 60 ms x 8", n.Message, ok)
			}
		})
	})
}

// TestOnRetryDuePrunesGeometryOfUnconfiguredDevice pins the backstop that
// drops a geometry state, and resolves its condition, for a name that is no
// longer an enabled configured device even when reconcile did not run.
func TestOnRetryDuePrunesGeometryOfUnconfiguredDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _, stop := newGeoHarness(t, new(mothDevice()))
		defer stop()
		h.shortfall()
		h.shortfall()
		if _, ok := activeGeometry(t, h.app, "moth"); !ok {
			t.Fatal("no capture-period condition before the prune")
		}
		h.app.cfg = config.Config{}
		h.app.onRetryDue()
		if h.app.geometry["moth"] != nil {
			t.Error("geometry state survived for an unconfigured device")
		}
		if _, ok := activeGeometry(t, h.app, "moth"); ok {
			t.Error("capture-period condition still active for an unconfigured device")
		}
	})
}

// TestFallbackLogNamesGrantedGeometry pins that the line logged when an
// escalated open falls back names the geometry the driver granted for the step
// that opened, not the ladder's request for it.
func TestFallbackLogNamesGrantedGeometry(t *testing.T) {
	logBuf := captureLog(t)
	synctest.Test(t, func(t *testing.T) {
		h, _, stop := newGeoHarness(t, new(mothDevice()))
		defer stop()
		next := failingStepOpener(h.app.open, h.log, func(step int) error {
			if step == 1 {
				return fmt.Errorf("alsa: HW_PARAMS: %w", syscall.ENOMEM)
			}
			return nil
		})
		// The driver granted step 0 only 8 periods.
		h.app.open = grantingOpener(next, map[int]audio.Geometry{0: {PeriodFrames: 2880, Periods: 8}})
		h.shortfall()
		h.shortfall()
		h.wantSteps(0, 0, 1, 0)
		if got := logBuf.String(); !strings.Contains(got, "using a 60 ms period and 8 periods (480 ms buffer)") {
			t.Errorf("log = %q, want the fallback line to name the granted 60 ms x 8", got)
		}
	})
}

// TestDescribeGeometry pins the three shapes a geometry is worded in.
func TestDescribeGeometry(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		g    audio.Geometry
		want string
	}{
		{"grant sums the buffer from frames", audio.Geometry{PeriodFrames: 1024, Periods: 24}, "a 21 ms period and 24 periods (512 ms buffer)"},
		{"request names the buffer target", audio.Geometry{PeriodFrames: 2880, BufferFrames: 24000}, "a 60 ms period and a buffer of at least 500 ms"},
		{"zero is the library default", audio.Geometry{}, "the capture library's default (a 20 ms period and 4 periods)"},
	}
	for _, tc := range cases {
		if got := describeGeometry(tc.g, 48000); got != tc.want {
			t.Errorf("%s: describeGeometry(%+v) = %q, want %q", tc.name, tc.g, got, tc.want)
		}
	}
}

// TestGeometryRefused pins which open errors count as the driver refusing a
// geometry (and so lower the ceiling) and which do not.
func TestGeometryRefused(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"geometry error", &capture.GeometryError{Err: syscall.EINVAL}, true},
		{"bad rate error", &capture.BadRateError{Requested: 48000}, true},
		{"wrapped commit ENOMEM", fmt.Errorf("open capture: %w", fmt.Errorf("alsa: HW_PARAMS: %w", syscall.ENOMEM)), true},
		{"raw commit EINVAL", fmt.Errorf("alsa: HW_PARAMS: %w", syscall.EINVAL), true},
		{"EIO right after open", fmt.Errorf("open capture: %w", syscall.EIO), false},
		{"negotiated below open count", errors.New("audio: device negotiated 1 channels but 2 were requested"), false},
		{"device in use", capture.ErrDeviceInUse, false},
		{"device gone", capture.ErrDeviceGone, false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		if got := geometryRefused(tc.err); got != tc.want {
			t.Errorf("%s: geometryRefused = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestTransientEscalatedOpenFailureDoesNotPinCeiling pins that an open error
// that does not mean the driver refused the geometry falls back for that open
// only: the step and ceiling stay where they were, and the next open asks for
// the escalated step again and raises the condition once it opens.
func TestTransientEscalatedOpenFailureDoesNotPinCeiling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _, stop := newGeoHarness(t, new(mothDevice()))
		defer stop()
		failures := 1
		h.app.open = failingStepOpener(h.app.open, h.log, func(step int) error {
			if step == 1 && failures > 0 {
				failures--
				return fmt.Errorf("open capture: %w", syscall.EIO)
			}
			return nil
		})
		h.shortfall()
		h.shortfall()
		h.wantSteps(0, 0, 1, 0)
		h.wantState(mgmtserver.StateServing)
		if st := h.app.geometry["moth"]; st == nil || st.step != 1 || st.ceiling != 1 {
			t.Errorf("geometry state = %+v, want step 1 and the ceiling untouched", st)
		}
		h.wantGeometry(0, 0)

		h.die(errors.New("alsa: read failed"))
		h.retry()
		h.wantSteps(0, 0, 1, 0, 1)
		n, ok := activeGeometry(t, h.app, "moth")
		if !ok || !strings.Contains(n.Message, "a 60 ms period and a buffer of at least 2000 ms") {
			t.Errorf("condition = %q, %v; want step 1 once it opened", n.Message, ok)
		}
		h.wantGeometry(1, 0)
	})
}

// TestFallbackToDefaultClearsCondition pins that an open that lands at or below
// the default after an escalated ask clears the capture-period condition an
// earlier open at the escalated step raised, whether the larger buffer was
// refused or failed transiently, and that the escalated step stays in state
// unless the ceiling forbids it.
func TestFallbackToDefaultClearsCondition(t *testing.T) {
	enomem := fmt.Errorf("alsa: HW_PARAMS: %w", syscall.ENOMEM)
	eio := fmt.Errorf("open capture: %w", syscall.EIO)
	cases := []struct {
		name                  string
		at1, at0              error
		steps                 []int
		wantStep, wantCeiling int
		wantMsg               string
	}{
		{"transient", eio, nil, []int{0, 0, 1, 1, 0}, 1, 1, "did not open this time"},
		{"transient down to the short period", eio, eio, []int{0, 0, 1, 1, 0, geometryShortPeriod}, 1, 1, "did not open this time"},
		{"refused down to the default", enomem, nil, []int{0, 0, 1, 1, 0}, 0, 0, "driver refused"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, _, stop := newGeoHarness(t, new(mothDevice()))
				defer stop()
				armed := false
				h.app.open = failingStepOpener(h.app.open, h.log, func(step int) error {
					switch {
					case armed && step == 1:
						return tc.at1
					case armed && step == 0:
						return tc.at0
					}
					return nil
				})
				h.shortfall()
				h.shortfall()
				h.wantGeometry(1, 0)
				armed = true
				h.shortfall()
				h.wantSteps(tc.steps...)
				h.wantGeometry(1, 1)
				if _, ok := activeGeometry(t, h.app, "moth"); ok {
					t.Error("capture-period condition still active while capturing at the default buffer")
				}
				last := lastNotification(t, applianceCenter(t, h.app))
				if last.Title != "Capture buffer back to default" || !strings.Contains(last.Message, tc.wantMsg) {
					t.Errorf("clear = %q: %q, want the buffer title and a message containing %q", last.Title, last.Message, tc.wantMsg)
				}
				if st := h.app.geometry["moth"]; st == nil || st.step != tc.wantStep || st.ceiling != tc.wantCeiling {
					t.Errorf("geometry state = %+v, want step %d and ceiling %d", st, tc.wantStep, tc.wantCeiling)
				}
			})
		})
	}
}

// TestShortfallFromFallbackRunDoesNotAdvanceLadder pins that a shortfall counts
// only against the step the failing run actually opened at: a run that fell
// back below the step in state neither counts nor resets, so the ladder does
// not climb on evidence from a geometry it did not ask for.
func TestShortfallFromFallbackRunDoesNotAdvanceLadder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _, stop := newGeoHarness(t, new(mothDevice()))
		defer stop()
		armed := false
		h.app.open = failingStepOpener(h.app.open, h.log, func(step int) error {
			if armed && step == 0 {
				return fmt.Errorf("open capture: %w", syscall.EIO)
			}
			return nil
		})
		h.die(shortfallErr())
		armed = true
		h.retry()
		for range 3 {
			h.shortfall()
		}
		h.wantSteps(0, 0, geometryShortPeriod, 0, geometryShortPeriod, 0, geometryShortPeriod, 0, geometryShortPeriod)
		if st := h.app.geometry["moth"]; st == nil || st.step != 0 || st.shortfalls != 1 {
			t.Errorf("geometry state = %+v, want step 0 with only the first shortfall counted", st)
		}
	})
}

// TestRefusalThenTotalOpenFailureLowersCeiling pins that a refusal is recorded
// even when the whole open then fails, so the next retry does not ask for a
// geometry the driver already refused. A refusal down to the default also
// clears the capture-period condition then, since no later open asks for a
// larger buffer, and a retry at the default neither re-raises nor clears it
// again.
func TestRefusalThenTotalOpenFailureLowersCeiling(t *testing.T) {
	enomem := fmt.Errorf("alsa: HW_PARAMS: %w", syscall.ENOMEM)
	eio := fmt.Errorf("open capture: %w", syscall.EIO)
	cases := []struct {
		name       string
		at0        error
		steps      []int
		retrySteps []int
	}{
		{"every fallback fails", eio, []int{0, 0, 1, 1, 0, geometryShortPeriod}, []int{0, geometryShortPeriod}},
		{"busy at the default", capture.ErrDeviceInUse, []int{0, 0, 1, 1, 0}, []int{0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, _, stop := newGeoHarness(t, new(mothDevice()))
				defer stop()
				armed := false
				h.app.open = failingStepOpener(h.app.open, h.log, func(step int) error {
					switch {
					case armed && step == 1:
						return enomem
					case armed && step == 0:
						return tc.at0
					case armed && step == geometryShortPeriod:
						return eio
					}
					return nil
				})
				h.shortfall()
				h.shortfall()
				armed = true
				h.die(shortfallErr())
				h.retry()
				h.wantSteps(tc.steps...)
				h.wantState(mgmtserver.StateSkipped)
				if st := h.app.geometry["moth"]; st == nil || st.ceiling != 0 || st.step != 0 {
					t.Errorf("geometry state = %+v, want the refusal recorded as ceiling and step 0", st)
				}
				if n, active := activeGeometry(t, h.app, "moth"); active {
					t.Errorf("capture-period condition still active (%q) after a refusal down to the default", n.Message)
				}
				h.wantGeometry(1, 1)
				h.retry()
				h.wantSteps(append(tc.steps, tc.retrySteps...)...)
				h.wantGeometry(1, 1)
			})
		})
	}
}

// TestRunEndedLogNamesOpenedGeometry pins that the reset log names the geometry
// the run actually served at, not the step in state, when the run had fallen back.
func TestRunEndedLogNamesOpenedGeometry(t *testing.T) {
	logBuf := captureLog(t)
	synctest.Test(t, func(t *testing.T) {
		h, _, stop := newGeoHarness(t, new(mothDevice()))
		defer stop()
		armed := false
		h.app.open = failingStepOpener(h.app.open, h.log, func(step int) error {
			if armed && step == 1 {
				return fmt.Errorf("open capture: %w", syscall.EIO)
			}
			return nil
		})
		h.shortfall()
		h.shortfall()
		armed = true
		h.shortfall()
		h.wantSteps(0, 0, 1, 1, 0)
		runFor(t, h.app, hour61)
		h.die(errors.New("alsa: read failed"))
		if got := logBuf.String(); !strings.Contains(got, "at a 60 ms period and a buffer of at least 1000 ms; its next open uses the default") {
			t.Errorf("log = %q, want the reset line to name the step 0 geometry the run served at", got)
		}
	})
}
