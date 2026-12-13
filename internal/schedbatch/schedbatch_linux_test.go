//go:build linux

package schedbatch

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

// fakeThreads is a process whose threads are a map from tid to attributes.
// spawn, when set, runs after each set and may add threads, standing in for a
// thread that starts another mid-scan.
type fakeThreads struct {
	attrs   map[int]unix.SchedAttr
	fail    map[int]error // returned by set for that tid
	getFail map[int]error // returned by get for that tid
	listErr error         // returned by list
	gone    map[int]bool  // get returns ESRCH, as for a thread that exited
	gets    []int
	sets    []int
	spawn   func(f *fakeThreads, tid int)
	onGet   func(f *fakeThreads, tid int) // runs before each get
}

func (f *fakeThreads) sys() threadSys {
	return threadSys{
		list: func() ([]int, error) {
			if f.listErr != nil {
				return nil, f.listErr
			}
			return slices.Sorted(maps.Keys(f.attrs)), nil
		},
		get: func(tid int) (*unix.SchedAttr, error) {
			f.gets = append(f.gets, tid)
			if f.onGet != nil {
				f.onGet(f, tid)
			}
			if f.gone[tid] {
				return nil, unix.ESRCH
			}
			if err := f.getFail[tid]; err != nil {
				return nil, err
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
		// Kernels 6.12 and later report a fair thread's slice in Runtime.
		2: {Policy: unix.SCHED_NORMAL, Nice: 5, Runtime: 2_800_000},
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
	const thread2 = "thread 2"
	threeNormal := func() map[int]unix.SchedAttr {
		return map[int]unix.SchedAttr{1: normal(0), 2: normal(0), 3: normal(0)}
	}
	for _, tc := range []struct {
		name         string
		f            *fakeThreads
		passes       int
		wantErr      error
		wantInErr    string
		wantSets     []int
		wantSwitched int
	}{
		{
			name:    "set refused on one thread",
			f:       &fakeThreads{attrs: threeNormal(), fail: map[int]error{2: unix.EPERM}},
			wantErr: unix.EPERM, wantInErr: thread2, wantSets: []int{1, 2, 3}, wantSwitched: 2,
		},
		{
			name:    "read fails on one thread",
			f:       &fakeThreads{attrs: threeNormal(), getFail: map[int]error{2: unix.EIO}},
			wantErr: unix.EIO, wantInErr: thread2, wantSets: []int{1, 3}, wantSwitched: 2,
		},
		{
			name: "first of two errors returned",
			f: &fakeThreads{
				attrs:   threeNormal(),
				getFail: map[int]error{2: unix.EIO},
				fail:    map[int]error{3: unix.EPERM},
			},
			wantErr: unix.EIO, wantInErr: thread2, wantSets: []int{1, 3}, wantSwitched: 1,
		},
		{
			// Every switch of tid 2 and up starts one more thread, so the cap
			// ends the scan; the earlier refusal stays the error.
			name: "refusal kept over the pass cap",
			f: &fakeThreads{
				attrs: map[int]unix.SchedAttr{1: normal(0), 2: normal(0)},
				fail:  map[int]error{1: unix.EPERM},
				spawn: func(f *fakeThreads, tid int) { f.attrs[tid+1] = normal(0) },
			},
			passes:  3,
			wantErr: unix.EPERM, wantInErr: "thread 1", wantSets: []int{1, 2, 3, 4}, wantSwitched: 3,
		},
		{
			name:    "list fails",
			f:       &fakeThreads{attrs: threeNormal(), listErr: unix.EIO},
			wantErr: unix.EIO, wantInErr: "list threads", wantSwitched: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			passes := cmp.Or(tc.passes, maxPasses)
			res, err := apply(tc.f.sys(), passes)
			if !errors.Is(err, tc.wantErr) || !strings.Contains(fmt.Sprint(err), tc.wantInErr) {
				t.Fatalf("apply err %v, want %v naming %q", err, tc.wantErr, tc.wantInErr)
			}
			if res.Switched != tc.wantSwitched {
				t.Errorf("switched %d, want %d", res.Switched, tc.wantSwitched)
			}
			if !slices.Equal(tc.f.sets, tc.wantSets) {
				t.Errorf("set called for %v, want %v (no failed thread retried)", tc.f.sets, tc.wantSets)
			}
			if gets := slices.Sorted(slices.Values(tc.f.gets)); len(slices.Compact(gets)) != len(tc.f.gets) {
				t.Errorf("get called for %v, want each thread read once (no failed read retried)", tc.f.gets)
			}
		})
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
	// In a pass that switches nothing else, tid 2 starts tid 3 on the old
	// policy and exits, after that pass listed the threads: before it is
	// read (get sees ESRCH) or between its read and its switch (set does).
	for _, tc := range []struct {
		name       string
		exitOnRead bool
	}{
		{name: "exits before it is read", exitOnRead: true},
		{name: "exits before it is switched"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeThreads{attrs: map[int]unix.SchedAttr{1: policyOf(unix.SCHED_BATCH), 2: normal(0)}}
			if !tc.exitOnRead {
				f.fail = map[int]error{2: unix.ESRCH}
			}
			f.onGet = func(f *fakeThreads, tid int) {
				if tid == 2 {
					if tc.exitOnRead {
						delete(f.attrs, 2)
					}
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
		})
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

	if _, err := Apply(); errors.Is(err, unix.EPERM) || errors.Is(err, unix.ENOSYS) {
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
