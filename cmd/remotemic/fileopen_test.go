//go:build linux

package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tphakala/birdnet-go-remote-mic/internal/audio"
	"github.com/tphakala/birdnet-go-remote-mic/internal/config"
	"github.com/tphakala/birdnet-go-remote-mic/internal/filesource"
	"github.com/tphakala/birdnet-go-remote-mic/internal/levels"
	"github.com/tphakala/birdnet-go-remote-mic/internal/mgmtserver"
	"github.com/tphakala/birdnet-go-remote-mic/internal/notify"
)

// pendingText is in the error of an open refused because an earlier call on the
// same path has not returned.
const pendingText = "an earlier open or close has not returned"

// hungSource is a file source on a mount that stopped answering: a hung read
// or close returns once release is closed, whatever else happens, and one that
// does not hang ends as blockingSource's does.
type hungSource struct {
	*blockingSource
	readHangs, closeHangs bool
	release               chan struct{}
}

func (h hungSource) Read() (audio.Period, error) {
	if h.readHangs {
		<-h.release
	}
	return h.blockingSource.Read()
}

func (h hungSource) Close() error {
	_ = h.blockingSource.Close()
	if h.closeHangs {
		<-h.release
	}
	return nil
}

// TestApplianceHungFileOpen walks a file device whose open never returns (a
// hung network mount) through the appliance: the run loop waits for it at most
// fileOpenTimeout, then neither a reload nor a retry waits again or starts a
// second open of that path, moving the device to another path opens at once,
// and the source the hung open finally returns is closed, not adopted; the path
// opens again only once that close has returned too.
func TestApplianceHungFileOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app, _, cancel := newTestAppliance(t)
		defer shutdownApp(app, cancel)
		app.open = app.openRuntime
		// Inside the bubble, so the blocked open counts as durably blocked.
		release := make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		defer releaseOnce() // runs before shutdownApp, so a failed assertion still frees the worker

		closeLate := make(chan struct{})
		closeLateOnce := sync.OnceFunc(func() { close(closeLate) })
		defer closeLateOnce()

		const hungPath = "/mnt/hung"
		late := hungSource{blockingSource: newBlockingSource(48000, 1), closeHangs: true, release: closeLate}
		var mu sync.Mutex
		calls := map[string]int{}
		swapOpenFileSource(t, func(cfg filesource.Config) (audio.Source, error) {
			mu.Lock()
			calls[cfg.Path]++
			first := cfg.Path == hungPath && calls[cfg.Path] == 1
			mu.Unlock()
			if first {
				<-release
				return late, nil
			}
			return newBlockingSource(cfg.Rate, cfg.MinChannels), nil
		})
		callsTo := func(path string) int {
			mu.Lock()
			defer mu.Unlock()
			return calls[path]
		}
		cfgWith := func(hungID string) *config.Config {
			return &config.Config{Devices: []config.Device{
				testDevice("hung", hungID, "/h", 48000),
				testDevice("local", "file:/srv/local", "/l", 48000),
			}}
		}
		reconcile := func(cfg *config.Config) time.Duration {
			start := time.Now()
			app.reconcile(cfg)
			return time.Since(start)
		}
		wantServing := func(phase, name string) {
			t.Helper()
			if st := app.devices[name].status(); st.State != mgmtserver.StateServing {
				t.Errorf("%s: %s is %s (%s), want serving", phase, name, st.State, st.Error)
			}
		}

		// Startup: the loop waits out the bound once, then opens the rest.
		if got := reconcile(cfgWith("file:" + hungPath)); got != fileOpenTimeout {
			t.Errorf("startup reconcile took %v, want %v", got, fileOpenTimeout)
		}
		st := app.devices["hung"].status()
		if st.State != mgmtserver.StateSkipped || st.DownCause != downOpenFailed ||
			!strings.Contains(st.Error, "no answer from the filesystem within 5s") {
			t.Fatalf("after startup: hung is %s/%s %q, want skipped/%s naming the timeout", st.State, st.DownCause, st.Error, downOpenFailed)
		}
		if app.retries["hung"] == nil {
			t.Fatal("after startup: no retry scheduled for the hung device")
		}
		wantServing("startup", "local")

		// A reload while the open is stuck neither waits nor opens the path again,
		// and rewords the one active condition in place.
		if got := reconcile(cfgWith("file:" + hungPath)); got != 0 {
			t.Errorf("reload took %v, want no wait", got)
		}
		if got := callsTo(hungPath); got != 1 {
			t.Errorf("after reload: %d opens of %s, want 1", got, hungPath)
		}
		if st := app.devices["hung"].status(); !strings.Contains(st.Error, pendingText) {
			t.Errorf("after reload: hung error %q, want it to contain %q", st.Error, pendingText)
		}
		if active := applianceCenter(t, app).Active(); len(active) != 1 || !strings.Contains(active[0].Message, pendingText) {
			t.Errorf("after reload: active notifications %+v, want one containing %q", active, pendingText)
		}
		wantServing("reload", "local")

		// The backoff retry finds the open still pending: no second open, no
		// second onset.
		runFor(t, app, retryBackoff[0]+time.Second)
		if rs := app.retries["hung"]; rs == nil || rs.failures != 2 {
			t.Errorf("after the retry: retry state %+v, want 2 failures (the retry ran)", rs)
		}
		if got := callsTo(hungPath); got != 1 {
			t.Errorf("after the retry: %d opens of %s, want 1", got, hungPath)
		}
		if got := countDown(t, app, "hung", notify.KindOnset); got != 1 {
			t.Errorf("down onsets = %d, want 1", got)
		}

		// Another path is not held by the stuck one.
		if got := reconcile(cfgWith("file:/srv/other")); got != 0 {
			t.Errorf("path change took %v, want no wait", got)
		}
		if got := callsTo("/srv/other"); got != 1 {
			t.Errorf("%d opens of /srv/other, want 1", got)
		}
		wantServing("path change", "hung")

		// The hung open returns at last: its source is closed, not adopted.
		releaseOnce()
		synctest.Wait()
		select {
		case <-late.closed:
		default:
			t.Error("the late source was not closed")
		}
		wantServing("late open", "hung")

		// That close hangs in turn, and still holds the path.
		if got := reconcile(cfgWith("file:" + hungPath)); got != 0 {
			t.Errorf("path change during the late close took %v, want no wait", got)
		}
		if got := callsTo(hungPath); got != 1 {
			t.Errorf("during the late close: %d opens of %s, want 1", got, hungPath)
		}
		closeLateOnce()
		synctest.Wait()

		// The finished close cleared the path, so it opens afresh.
		if got := reconcile(cfgWith("file:" + hungPath)); got != 0 {
			t.Errorf("path change back took %v, want no wait", got)
		}
		if got := callsTo(hungPath); got != 2 {
			t.Errorf("%d opens of %s, want 2", got, hungPath)
		}
		wantServing("path change back", "hung")
	})
}

// hungStop is an appliance whose "hung" device serves a file source whose read,
// close or both hang, beside a "local" one that does not.
type hungStop struct {
	*appliance
	opens int       // opens of the hung device's path; later ones do not hang
	play  chan bool // faults (true) the hung device's stage, see scriptedStage
	free  func()    // makes the mount answer
}

// newHungStop starts the appliance inside the test's synctest bubble, and shuts
// it down at the end of the test once the mount answers.
func newHungStop(t *testing.T, readHangs, closeHangs bool) *hungStop {
	t.Helper()
	app, _, cancel := newTestAppliance(t)
	release := make(chan struct{}) // inside the bubble, so a hung call counts as durably blocked
	h := &hungStop{appliance: app, play: make(chan bool), free: sync.OnceFunc(func() { close(release) })}
	swapOpenFileSource(t, func(cfg filesource.Config) (audio.Source, error) {
		src := newBlockingSource(cfg.Rate, cfg.MinChannels)
		if cfg.Path != "/mnt/hung" {
			return src, nil
		}
		h.opens++
		if h.opens > 1 {
			return src, nil
		}
		return hungSource{src, readHangs, closeHangs, release}, nil
	})
	t.Cleanup(func() {
		h.free()
		shutdownApp(app, cancel)
	})
	app.open = func(dev *config.Device, step int, hub *levels.Hub) (*deviceRuntime, error) {
		rt, err := app.openRuntime(dev, step, hub)
		if err == nil && dev.Name == "hung" {
			rt.streams[0].stage = scriptedStage{play: h.play}
		}
		return rt, err
	}
	h.save("/h")
	synctest.Wait() // both pumps are in their first read
	return h
}

// save applies a config that serves the hung device at path, which restarts it
// when path is new, and returns how long that held the run loop.
func (h *hungStop) save(path string) time.Duration {
	start := time.Now()
	h.reconcile(&config.Config{Devices: []config.Device{
		testDevice("hung", "file:/mnt/hung", path, 48000),
		testDevice("local", "file:/srv/local", "/l", 48000),
	}})
	return time.Since(start)
}

// wantHeld checks that the hung device is down because its path is held, that
// nothing opened the path again, and that only the local pump still runs.
func (h *hungStop) wantHeld(t *testing.T) {
	t.Helper()
	if st := h.devices["hung"].status(); st.State != mgmtserver.StateSkipped || !strings.Contains(st.Error, pendingText) {
		t.Errorf("hung is %s %q, want skipped with %q", st.State, st.Error, pendingText)
	}
	if h.opens != 1 {
		t.Errorf("%d opens of the hung path, want 1", h.opens)
	}
	if h.alive != 1 {
		t.Errorf("%d pumps alive, want 1 (the local device's)", h.alive)
	}
}

// wantServing checks that the hung device serves from open number opens.
func (h *hungStop) wantServing(t *testing.T, opens int) {
	t.Helper()
	if st := h.devices["hung"].status(); st.State != mgmtserver.StateServing || h.opens != opens {
		t.Errorf("hung is %s %q after %d opens, want serving after %d", st.State, st.Error, h.opens, opens)
	}
}

// TestApplianceHungFileStop walks a serving file device whose mount hangs
// through config saves: the first holds the run loop for fileCloseTimeout, the
// later ones not at all, the old pump ends, and the path is opened again only
// once the hung call has returned, so restarts do not pile up stuck sources.
func TestApplianceHungFileStop(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		readHangs, closeHangs bool
	}{
		{"read hangs", true, false}, // Close returns, the read does not (NFS)
		{"close hangs", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHungStop(t, tc.readHangs, tc.closeHangs)

				if got := h.save("/h1"); got != fileCloseTimeout {
					t.Errorf("the save that stops the device took %v, want %v", got, fileCloseTimeout)
				}
				for _, path := range []string{"/h2", "/h3"} {
					if got := h.save(path); got != 0 {
						t.Errorf("the next save took %v, want no wait", got)
					}
				}
				runFor(t, h.appliance, retryBackoff[0]+time.Second) // includes one retry
				h.wantHeld(t)

				h.free()
				runFor(t, h.appliance, retryBackoff[1])
				h.wantServing(t, 2)
				if got := h.save("/h4"); got != 0 {
					t.Errorf("a save after the recovery took %v, want no wait", got)
				}
				h.wantServing(t, 3)
			})
		})
	}
}

// TestApplianceHungFileStageFault pins that a stage fault on a device whose
// mount hangs still fails the device within fileCloseTimeout, rather than
// leave it marked serving with a dead stage, and that its retries wait for the
// mount.
func TestApplianceHungFileStageFault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHungStop(t, true, true)

		h.play <- true
		runFor(t, h.appliance, fileCloseTimeout+time.Millisecond)
		if st := h.devices["hung"].status(); st.State != mgmtserver.StateFailed || !strings.Contains(st.Error, errTestEncode.Error()) {
			t.Errorf("after the fault: hung is %s %q, want failed with %q", st.State, st.Error, errTestEncode)
		}
		runFor(t, h.appliance, retryBackoff[0])
		h.wantHeld(t)

		h.free()
		runFor(t, h.appliance, retryBackoff[1])
		h.wantServing(t, 2)
	})
}

// funcSource is a geomSource whose reads come from read.
type funcSource struct {
	geomSource
	read func() (audio.Period, error)
}

func (s funcSource) Read() (audio.Period, error) { return s.read() }

// TestDetachedSourceRead pins that the reader hands over a period and a read
// error as they are, that it never reads ahead (the next read would overwrite
// the buffer the caller still uses), and that a Read after Close ends rather
// than wait for a reader that is gone, as a pump stopped between two reads
// relies on.
func TestDetachedSourceRead(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		buf := make([]byte, 4)
		reads := 0
		src := newDetachedSource(funcSource{read: func() (audio.Period, error) {
			reads++
			if reads > 1 {
				return audio.Period{}, errTestEIO
			}
			return audio.Period{Buf: buf, Frames: 2, Captured: time.Unix(1, 0)}, nil
		}}, &fileOpens{}, "/srv/audio")

		p, err := src.Read()
		if err != nil || &p.Buf[0] != &buf[0] || p.Frames != 2 || !p.Captured.Equal(time.Unix(1, 0)) {
			t.Errorf("Read = %+v, %v; want the source's period", p, err)
		}
		synctest.Wait()
		if reads != 1 {
			t.Errorf("%d reads of the source after one Read, want 1", reads)
		}
		if _, err := src.Read(); !errors.Is(err, errTestEIO) {
			t.Errorf("second Read = %v, want %v", err, errTestEIO)
		}
		_ = src.Close()
		if _, err := src.Read(); !errors.Is(err, filesource.ErrClosed) {
			t.Errorf("Read after Close = %v, want %v", err, filesource.ErrClosed)
		}
	})
}

// TestDetachedSourceReadDoesNotAllocate pins the per-period path of a file
// device, which hands every period over from the reader goroutine.
func TestDetachedSourceReadDoesNotAllocate(t *testing.T) {
	p := audio.Period{Buf: make([]byte, 1920), Frames: 960}
	src := newDetachedSource(funcSource{read: func() (audio.Period, error) { return p, nil }}, &fileOpens{}, "/srv/audio")
	defer func() { _ = src.Close() }()
	if got := testing.AllocsPerRun(500, func() {
		if _, err := src.Read(); err != nil {
			t.Fatal(err)
		}
	}); got != 0 {
		t.Errorf("Read allocates %v times per period, want 0", got)
	}
}

// TestFileOpensFailuresStayWithTheDevice pins that a failed open frees its
// path for the retry, and that a panic in an open or a read (a decoder on a
// malformed file) comes back as an error instead of ending the process.
func TestFileOpensFailuresStayWithTheDevice(t *testing.T) {
	opens := 0
	swapOpenFileSource(t, func(filesource.Config) (audio.Source, error) {
		opens++
		switch opens {
		case 1:
			return nil, errTestEIO
		case 2:
			panic("bad header")
		}
		return funcSource{read: func() (audio.Period, error) { panic("bad frame") }}, nil
	})
	var f fileOpens
	open := func() (audio.Source, error) {
		return f.open(t.Context(), filesource.Config{Path: "/srv/audio"})
	}

	if _, err := open(); !errors.Is(err, errTestEIO) {
		t.Fatalf("first open = %v, want %v", err, errTestEIO)
	}
	if _, err := open(); err == nil || !strings.Contains(err.Error(), "panicked: bad header") {
		t.Fatalf("open that panics = %v, want its panic as an error", err)
	}
	src, err := open()
	if err != nil {
		t.Fatalf("open after two failures = %v, want a source", err)
	}
	defer func() { _ = src.Close() }()
	if _, err := src.Read(); err == nil || !strings.Contains(err.Error(), "panicked: bad frame") {
		t.Errorf("read that panics = %v, want its panic as an error", err)
	}
}

// TestFileOpensStopsWaitingOnShutdown pins that a stuck open does not delay
// shutdown: the wait ends when the context does, and a done context starts no
// further open. The abandoned open keeps its path until it returns, with an
// error here, and frees it then.
func TestFileOpensStopsWaitingOnShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{}) // inside the bubble, so the blocked open counts as durably blocked
		var calls atomic.Int32
		swapOpenFileSource(t, func(filesource.Config) (audio.Source, error) {
			calls.Add(1)
			<-release
			return nil, errTestEIO
		})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(time.Second, cancel)
		var f fileOpens
		hung := filesource.Config{Path: "/mnt/hung"}
		start := time.Now()
		if _, err := f.open(ctx, hung); !errors.Is(err, context.Canceled) {
			t.Errorf("open = %v, want context.Canceled", err)
		}
		if got := time.Since(start); got != time.Second {
			t.Errorf("open waited %v, want %v (until the cancel)", got, time.Second)
		}

		start = time.Now()
		if _, err := f.open(ctx, filesource.Config{Path: "/mnt/other"}); !errors.Is(err, context.Canceled) {
			t.Errorf("open after cancel = %v, want context.Canceled", err)
		}
		if got := time.Since(start); got != 0 {
			t.Errorf("open after cancel waited %v, want no wait", got)
		}
		synctest.Wait() // let a wrongly started open reach the seam before counting
		if got := calls.Load(); got != 1 {
			t.Errorf("%d opens started, want 1 (none after the cancel)", got)
		}

		if _, err := f.open(t.Context(), hung); !errors.Is(err, errFileOpenPending) {
			t.Errorf("open beside the stuck one = %v, want %v", err, errFileOpenPending)
		}
		close(release)
		synctest.Wait()
		if _, err := f.open(t.Context(), hung); !errors.Is(err, errTestEIO) {
			t.Errorf("open after the stuck one returned = %v, want %v", err, errTestEIO)
		}
	})
}
