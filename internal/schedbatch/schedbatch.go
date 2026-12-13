// Package schedbatch switches the threads of the running process from the
// default scheduling policy (SCHED_OTHER, called SCHED_NORMAL in the kernel)
// to SCHED_BATCH. Under SCHED_BATCH a thread that wakes does not preempt the
// one running, so a goroutine handoff no longer forces an immediate context
// switch, which matters on a single core board. Any process may
// make this change on its own threads; it needs no capability.
//
// Threads on another policy (FIFO, RR, IDLE, DEADLINE) are left alone, so an
// operator who starts the service under one keeps it. Threads created after
// Apply by a switched thread inherit SCHED_BATCH from it.
package schedbatch

import "errors"

// ErrUnsettled means threads kept being switched or exiting until the pass
// cap: a thread not yet switched may have started another that the last pass
// did not see.
var ErrUnsettled = errors.New("threads still changing after the last pass")

// Result counts what Apply did, each thread once.
type Result struct {
	Switched     int // moved from SCHED_OTHER to SCHED_BATCH
	AlreadyBatch int // already on SCHED_BATCH
	OtherPolicy  int // on another policy and left alone
	Passes       int // scans of the thread list taken
}
