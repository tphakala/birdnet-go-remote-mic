//go:build linux

package schedbatch

import (
	"errors"
	"maps"
	"runtime"
	"slices"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

// fakeThreads is a process whose threads are a map from tid to attributes.
// spawn, when set, runs after each set and may add threads, standing in for a
// thread that starts another mid-scan.
type fakeThreads struct {
	attrs map[int]unix.SchedAttr
	fail  map[int]error // returned by set for that tid
	gone  map[int]bool  // get returns ESRCH, as for a thread that exited
	sets  []int
	spawn func(f *fakeThreads, tid int)
	onGet func(f *fakeThreads, tid int) // runs before each get
}

func (f *fakeThreads) sys() threadSys {
	return threadSys{
		list: func() ([]int, error) { return slices.Sorted(maps.Keys(f.attrs)), nil },
		get: func(tid int) (*unix.SchedAttr, error) {
			if f.onGet != nil {
				f.onGet(f, tid)
			}
			if f.gone[tid] {
				return nil, unix.ESRCH
			}
			a, ok := f.attrs[tid]
			if !ok {
				return nil, unix.ESRCH
			}
			return &a, nil
		},
		set: func(tid int, a *unix.SchedAttr) error {
			f.sets = append(f.sets, tid)
			if err := f.fail[tid]; err != nil {
				return err
			}
			f.attrs[tid] = *a
			if f.spawn != nil {
				f.spawn(f, tid)
			}
			return nil
		},
	}
}

func normal(nice int32) unix.SchedAttr { return unix.SchedAttr{Policy: unix.SCHED_NORMAL, Nice: nice} }

func policyOf(policy uint32) unix.SchedAttr { return unix.SchedAttr{Policy: policy} }

func TestApplySwitchesNormalThreadsKeepingNice(t *testing.T) {
	t.Parallel()
	f := &fakeThreads{attrs: map[int]unix.SchedAttr{
		1: normal(0),
		2: normal(5),
		3: {Policy: unix.SCHED_NORMAL, Nice: -3, Flags: unix.SCHED_FLAG_RESET_ON_FORK},
	}}
	res, err := apply(f.sys(), maxPasses)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if want := (Result{Switched: 3, Passes: 2}); res != want {
		t.Errorf("result %+v, want %+v", res, want)
	}
	for tid, want := range map[int]unix.SchedAttr{
		1: policyOf(unix.SCHED_BATCH),
		2: {Policy: unix.SCHED_BATCH, Nice: 5},
		3: {Policy: unix.SCHED_BATCH, Nice: -3, Flags: unix.SCHED_FLAG_RESET_ON_FORK},
	} {
		if got := f.attrs[tid]; got != want {
			t.Errorf("tid %d attrs %+v, want %+v", tid, got, want)
		}
	}
}

func TestApplyLeavesBatchAndOtherPolicies(t *testing.T) {
	t.Parallel()
	f := &fakeThreads{attrs: map[int]unix.SchedAttr{
		1: policyOf(unix.SCHED_BATCH),
		2: {Policy: unix.SCHED_FIFO, Priority: 10},
		3: {Policy: unix.SCHED_RR, Priority: 5},
		4: policyOf(unix.SCHED_IDLE),
		5: policyOf(unix.SCHED_DEADLINE),
		6: normal(0),
	}}
	res, err := apply(f.sys(), maxPasses)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if want := (Result{Switched: 1, AlreadyBatch: 1, OtherPolicy: 4, Passes: 2}); res != want {
		t.Errorf("result %+v, want %+v", res, want)
	}
	if want := []int{6}; !slices.Equal(f.sets, want) {
		t.Errorf("set called for %v, want %v", f.sets, want)
	}
}

func TestApplyIgnoresExitedThreads(t *testing.T) {
	t.Parallel()
	f := &fakeThreads{
		attrs: map[int]unix.SchedAttr{1: normal(0), 2: normal(0), 3: normal(0)},
		fail:  map[int]error{3: unix.ESRCH},
		gone:  map[int]bool{2: true},
	}
	res, err := apply(f.sys(), maxPasses)
	if err != nil {
		t.Fatalf("apply: %v, want ESRCH ignored", err)
	}
	if res.Switched != 1 {
		t.Errorf("switched %d, want 1", res.Switched)
	}
}

func TestApplyKeepsGoingPastAnError(t *testing.T) {
	t.Parallel()
	f := &fakeThreads{
		attrs: map[int]unix.SchedAttr{1: normal(0), 2: normal(0), 3: normal(0)},
		fail:  map[int]error{2: unix.EPERM},
	}
	res, err := apply(f.sys(), maxPasses)
	if !errors.Is(err, unix.EPERM) {
		t.Fatalf("apply err %v, want EPERM", err)
	}
	if res.Switched != 2 {
		t.Errorf("switched %d, want 2", res.Switched)
	}
	if got := f.attrs[1].Policy; got != unix.SCHED_BATCH {
		t.Errorf("tid 1 policy %d, want SCHED_BATCH", got)
	}
	if got := f.attrs[3].Policy; got != unix.SCHED_BATCH {
		t.Errorf("tid 3 policy %d, want SCHED_BATCH", got)
	}
	if want := []int{1, 2, 3}; !slices.Equal(f.sets, want) {
		t.Errorf("set called for %v, want %v (tid 2 not retried)", f.sets, want)
	}
}

func TestApplyRescansForThreadsStartedMidScan(t *testing.T) {
	t.Parallel()
	f := &fakeThreads{attrs: map[int]unix.SchedAttr{1: normal(0), 2: normal(0)}}
	// Switching tid 2 starts tid 3 on the old policy, as if an unswitched
	// thread had created it just before.
	f.spawn = func(f *fakeThreads, tid int) {
		if tid == 2 {
			f.attrs[3] = normal(0)
		}
	}
	res, err := apply(f.sys(), maxPasses)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if want := (Result{Switched: 3, Passes: 3}); res != want {
		t.Errorf("result %+v, want %+v", res, want)
	}
	if got := f.attrs[3].Policy; got != unix.SCHED_BATCH {
		t.Errorf("tid 3 policy %d, want SCHED_BATCH", got)
	}
}

func TestApplyRescansAfterThreadExits(t *testing.T) {
	t.Parallel()
	f := &fakeThreads{attrs: map[int]unix.SchedAttr{1: policyOf(unix.SCHED_BATCH), 2: normal(0)}}
	// Read in a pass that switches nothing else, tid 2 starts tid 3 on the
	// old policy and exits, after that pass listed the threads.
	f.onGet = func(f *fakeThreads, tid int) {
		if tid == 2 {
			delete(f.attrs, 2)
			f.attrs[3] = normal(0)
		}
	}
	res, err := apply(f.sys(), maxPasses)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := f.attrs[3].Policy; got != unix.SCHED_BATCH {
		t.Errorf("tid 3 policy %d, want SCHED_BATCH", got)
	}
	if want := (Result{Switched: 1, AlreadyBatch: 1, Passes: 3}); res != want {
		t.Errorf("result %+v, want %+v", res, want)
	}
}

func TestApplyStopsAtPassCap(t *testing.T) {
	t.Parallel()
	f := &fakeThreads{attrs: map[int]unix.SchedAttr{1: normal(0)}}
	// Every switch starts one more unswitched thread, so no pass is ever
	// quiet.
	f.spawn = func(f *fakeThreads, tid int) { f.attrs[tid+1] = normal(0) }
	res, err := apply(f.sys(), 3)
	if !errors.Is(err, ErrUnsettled) {
		t.Fatalf("apply err %v, want ErrUnsettled", err)
	}
	if want := (Result{Switched: 3, Passes: 3}); res != want {
		t.Errorf("result %+v, want %+v", res, want)
	}
}

// TestApplyRealThreads switches the test binary's own threads, which is
// harmless: it only changes how they are woken. It runs alone so no other
// test starts threads mid-check.
func TestApplyRealThreads(t *testing.T) {
	// Every goroutine below holds its locked thread until release closes,
	// and the test waits for all of them on every exit.
	var wg sync.WaitGroup
	release := make(chan struct{})
	defer func() {
		close(release)
		wg.Wait()
	}()

	// A locked goroutine pins an extra thread while Apply runs.
	locked := make(chan struct{})
	wg.Go(func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		close(locked)
		<-release
	})
	<-locked

	if _, err := Apply(); errors.Is(err, unix.EPERM) {
		t.Skipf("sched_setattr refused here (a seccomp sandbox?): %v", err)
	} else if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	tids, err := listThreads()
	if err != nil {
		t.Fatal(err)
	}
	for _, tid := range tids {
		a, err := unix.SchedGetAttr(tid, 0)
		if errors.Is(err, unix.ESRCH) {
			continue
		}
		if err != nil {
			t.Fatalf("SchedGetAttr(%d): %v", tid, err)
		}
		if a.Policy == unix.SCHED_NORMAL {
			t.Errorf("tid %d still on SCHED_OTHER after Apply", tid)
		}
	}

	// Threads started after Apply inherit the policy. More locked goroutines
	// than the process has threads force the runtime to start new ones.
	extra := len(tids) + 2
	policies := make(chan uint32, extra)
	for range extra {
		wg.Go(func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			a, err := unix.SchedGetAttr(0, 0)
			if err != nil {
				policies <- ^uint32(0)
			} else {
				policies <- a.Policy
			}
			<-release
		})
	}
	for range extra {
		if p := <-policies; p != unix.SCHED_BATCH {
			t.Errorf("thread started after Apply has policy %d, want SCHED_BATCH (%d)", p, unix.SCHED_BATCH)
		}
	}
}
