//go:build linux

package schedbatch

import (
	"errors"
	"fmt"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// maxPasses bounds the rescans. Each pass after the first only finds threads
// an unswitched thread started during the one before, so a few suffice.
const maxPasses = 5

// threadSys is the seam over the thread list and the scheduling syscalls.
type threadSys struct {
	list func() ([]int, error)
	get  func(tid int) (*unix.SchedAttr, error)
	set  func(tid int, attr *unix.SchedAttr) error
}

// Apply switches every thread of the process that runs SCHED_OTHER to
// SCHED_BATCH and leaves the others alone. It keeps going past a thread it
// cannot switch and returns the first such error with the counts so far; a
// thread that exits meanwhile is not an error.
func Apply() (Result, error) {
	return apply(threadSys{
		list: listThreads,
		get:  func(tid int) (*unix.SchedAttr, error) { return unix.SchedGetAttr(tid, 0) },
		set:  func(tid int, attr *unix.SchedAttr) error { return unix.SchedSetAttr(tid, attr, 0) },
	}, maxPasses)
}

// listThreads returns the thread ids in /proc/self/task.
func listThreads() ([]int, error) {
	entries, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return nil, err
	}
	tids := make([]int, 0, len(entries))
	for _, e := range entries {
		if tid, err := strconv.Atoi(e.Name()); err == nil {
			tids = append(tids, tid)
		}
	}
	return tids, nil
}

// apply scans the thread list until a pass neither switches a thread nor
// sees one exit, at most passes times. A thread switched by then starts its
// own threads on SCHED_BATCH, but one not yet switched may start a thread on
// the old policy mid-scan, and may exit right after, which only the next
// pass sees.
func apply(s threadSys, passes int) (Result, error) {
	var res Result
	var firstErr error
	keep := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
	}
	// done holds every thread already counted, failed or gone, so a rescan
	// neither counts nor retries it.
	done := make(map[int]bool)
	for res.Passes < passes {
		res.Passes++
		tids, err := s.list()
		if err != nil {
			keep(fmt.Errorf("list threads: %w", err))
			return res, firstErr
		}
		rescan := false
		for _, tid := range tids {
			if done[tid] {
				continue
			}
			attr, err := s.get(tid)
			if errors.Is(err, unix.ESRCH) {
				done[tid] = true
				rescan = true
				continue
			}
			if err != nil {
				done[tid] = true
				keep(fmt.Errorf("read thread %d: %w", tid, err))
				continue
			}
			if attr.Policy != unix.SCHED_NORMAL {
				done[tid] = true
				if attr.Policy == unix.SCHED_BATCH {
					res.AlreadyBatch++
				} else {
					res.OtherPolicy++
				}
				continue
			}
			// Pass back what was read: sched_setattr also sets the nice
			// value, and lowering it (to 0 on a niced process) is refused.
			// Runtime is the exception: kernels 6.12 and later report a fair
			// thread's time slice there, and writing it back would pin the
			// slice as a custom one, so later tuning of the system's base
			// slice would no longer reach the thread. Zero keeps the default.
			attr.Policy = unix.SCHED_BATCH
			attr.Runtime = 0
			err = s.set(tid, attr)
			if errors.Is(err, unix.ESRCH) {
				done[tid] = true
				rescan = true
				continue
			}
			done[tid] = true
			if err != nil {
				keep(fmt.Errorf("switch thread %d: %w", tid, err))
				continue
			}
			res.Switched++
			rescan = true
		}
		if !rescan {
			return res, firstErr
		}
	}
	keep(fmt.Errorf("%w (%d)", ErrUnsettled, passes))
	return res, firstErr
}
