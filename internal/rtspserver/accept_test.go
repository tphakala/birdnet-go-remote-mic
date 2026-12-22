package rtspserver

import (
	"context"
	"errors"
	"net"
	"os"
	"slices"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// scriptedListener is a net.Listener whose Accept returns the scripted errors in
// turn, a nil one as a connection its client has already closed, then blocks
// until Close. It records when each Accept was called.
type scriptedListener struct {
	script []error
	calls  []time.Time
	closed chan struct{}
}

func (l *scriptedListener) Accept() (net.Conn, error) {
	l.calls = append(l.calls, time.Now())
	if len(l.script) == 0 {
		<-l.closed
		return nil, net.ErrClosed
	}
	err := l.script[0]
	l.script = l.script[1:]
	if err != nil {
		return nil, err
	}
	conn, peer := net.Pipe()
	_ = peer.Close()
	return conn, nil
}

// checkClosed fails the test if serve returned with the listener still open.
func (l *scriptedListener) checkClosed(t *testing.T) {
	t.Helper()
	select {
	case <-l.closed:
	default:
		t.Error("serve returned with its listener open")
	}
}

// closeTime is how long Close takes on the bubble's clock, so that a serve which
// does not wait for it returns with the listener open every time.
const closeTime = time.Millisecond

func (l *scriptedListener) Close() error {
	time.Sleep(closeTime)
	close(l.closed)
	return nil
}

func (l *scriptedListener) Addr() net.Addr { return &net.TCPAddr{} }

// acceptError wraps errno the way net's Accept does.
func acceptError(errno syscall.Errno) error {
	return &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept4", errno)}
}

// TestServeRetriesTransientAcceptErrors pins that every transient error is
// retried and reported, with the wait doubling to its cap and starting over
// after a success.
func TestServeRetriesTransientAcceptErrors(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ln := &scriptedListener{closed: make(chan struct{}), script: []error{
			acceptError(syscall.EMFILE), acceptError(syscall.ENFILE),
			acceptError(syscall.ENOBUFS), acceptError(syscall.ENOMEM),
			acceptError(syscall.EMFILE), acceptError(syscall.EMFILE),
			acceptError(syscall.EMFILE), acceptError(syscall.EMFILE),
			acceptError(syscall.EMFILE), acceptError(syscall.EMFILE),
			nil, acceptError(syscall.EMFILE),
		}}
		listener := &recordingListener{}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		if err := New(Config{Listener: listener}).serve(ctx, ln); err != nil {
			t.Errorf("serve: got %v, want nil", err)
		}
		waits := make([]time.Duration, 0, len(ln.calls))
		for i := range len(ln.calls) - 1 {
			waits = append(waits, ln.calls[i+1].Sub(ln.calls[i])/time.Millisecond)
		}
		want := []time.Duration{5, 10, 20, 40, 80, 160, 320, 640, 1000, 1000, 0, 5}
		if !slices.Equal(waits, want) {
			t.Errorf("milliseconds between accepts: got %d, want %d", waits, want)
		}
		if listener.acceptFailures != 11 {
			t.Errorf("AcceptFailed calls: got %d, want 11", listener.acceptFailures)
		}
	})
}

// TestServeCancelDuringAcceptRetry pins that cancellation ends the wait before
// a retry at once, as a clean shutdown that leaves the listener closed.
func TestServeCancelDuringAcceptRetry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ln := &scriptedListener{closed: make(chan struct{}), script: []error{acceptError(syscall.EMFILE)}}
		const cancelAt = acceptRetryMin / 2
		ctx, cancel := context.WithTimeout(t.Context(), cancelAt)
		defer cancel()
		start := time.Now()
		if err := New(Config{}).serve(ctx, ln); err != nil {
			t.Errorf("serve: got %v, want nil", err)
		}
		if got, want := time.Since(start), cancelAt+closeTime; got != want {
			t.Errorf("serve returned after %v, want %v", got, want)
		}
		ln.checkClosed(t)
	})
}

// TestListenAndServeReturnsNilWhenCancelled pins the clean shutdown the
// appliance's run loop relies on: nil, although Accept failed on the listener
// that cancellation closed.
func TestListenAndServeReturnsNilWhenCancelled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := New(Config{Listen: "127.0.0.1:0"}).ListenAndServe(ctx); err != nil {
		t.Errorf("ListenAndServe: got %v, want nil", err)
	}
}

// panickingListener is a Listener that panics when an accept fails.
type panickingListener struct{ recordingListener }

func (*panickingListener) AcceptFailed(error) { panic("listener bug") }

// TestServeSurvivesPanickingListener pins that a panic in AcceptFailed does not
// stop the retries.
func TestServeSurvivesPanickingListener(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ln := &scriptedListener{closed: make(chan struct{}), script: []error{acceptError(syscall.EMFILE), acceptError(syscall.EMFILE)}}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		if err := New(Config{Listener: &panickingListener{}}).serve(ctx, ln); err != nil {
			t.Errorf("serve: got %v, want nil", err)
		}
		if got := len(ln.calls); got != 3 {
			t.Errorf("got %d accepts, want 3 (two failures and the wait for a client)", got)
		}
	})
}

// TestServeReturnsPermanentAcceptError pins that an error that is not transient
// still ends the server, so systemd restarts the appliance, and that it leaves
// the listener closed.
func TestServeReturnsPermanentAcceptError(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ln := &scriptedListener{closed: make(chan struct{}), script: []error{acceptError(syscall.EINVAL)}}
		listener := &recordingListener{}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		start := time.Now()
		if err := New(Config{Listener: listener}).serve(ctx, ln); !errors.Is(err, syscall.EINVAL) {
			t.Errorf("serve: got %v, want EINVAL", err)
		}
		if got := time.Since(start); got != closeTime {
			t.Errorf("serve returned after %v, want %v (at once, not when its context ends)", got, closeTime)
		}
		ln.checkClosed(t)
		if listener.acceptFailures != 0 {
			t.Errorf("AcceptFailed calls: got %d, want 0", listener.acceptFailures)
		}
	})
}
