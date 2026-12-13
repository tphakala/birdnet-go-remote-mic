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

// apply scans the thread list until a pass switches nothing, at most passes
// times. A thread switched by then starts its own threads on SCHED_BATCH,
// but one not yet switched may start a thread on the old policy mid-scan,
// which only the next pass sees.
func apply(s threadSys, passes int) (Result, error) {
	var res Result
	var firstErr error
	keep := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
	}
	// done holds every thread already counted or failed, so a rescan
	// neither counts nor retries it.
	done := make(map[int]bool)
	for res.Passes < passes {
		res.Passes++
		tids, err := s.list()
		if err != nil {
			keep(fmt.Errorf("list threads: %w", err))
			return res, firstErr
		}
		before := res.Switched
		for _, tid := range tids {
			if done[tid] {
				continue
			}
			attr, err := s.get(tid)
			if errors.Is(err, unix.ESRCH) {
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
			attr.Policy = unix.SCHED_BATCH
			err = s.set(tid, attr)
			if errors.Is(err, unix.ESRCH) {
				continue
			}
			done[tid] = true
			if err != nil {
				keep(fmt.Errorf("switch thread %d: %w", tid, err))
				continue
			}
			res.Switched++
		}
		if res.Switched == before {
			return res, firstErr
		}
	}
	keep(fmt.Errorf("%w (%d)", ErrUnsettled, passes))
	return res, firstErr
}
