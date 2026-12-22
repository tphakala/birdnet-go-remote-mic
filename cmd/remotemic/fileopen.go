//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/tphakala/birdnet-go-remote-mic/internal/audio"
	"github.com/tphakala/birdnet-go-remote-mic/internal/filesource"
)

// fileOpenTimeout bounds the wait for one open of a file source (the path's
// stat and listing, then each tried file's header and first read), which a
// hung network mount can block indefinitely. The appliance's run loop and
// serve --check both stop waiting after it. A slower open (a disk spinning up)
// is abandoned and retried; the abandoned open still runs to the end, which may
// warm the caches for the retry.
const fileOpenTimeout = 5 * time.Second

// fileCloseTimeout bounds the wait for one close of a file source, on the run
// loop or on a stage goroutine. A close that gets an answer takes far less.
const fileCloseTimeout = time.Second

var (
	errFileOpenTimeout = fmt.Errorf("no answer from the filesystem within %v", fileOpenTimeout)
	errFileOpenPending = errors.New("no answer from the filesystem yet: an earlier open or close has not returned")
)

// fileOpens opens file sources off the caller's goroutine and waits for each
// at most fileOpenTimeout. It holds a path from the start of an open until that
// open failed or its source is fully closed: a call for a held path starts
// nothing and fails at once with errFileOpenPending. A path has one device,
// since the config refuses a duplicate id, and a device is stopped before it
// opens again, so only an unfinished open or close keeps an open out.
//
// A call blocked in a syscall cannot be interrupted, so its goroutine has no
// owner that stops or waits for it: it ends when the syscall returns (closing
// the source if its caller stopped waiting) or with the process. The hold
// bounds these to one stuck open or one stuck source per path, however often
// the device restarts. The zero value is ready to use.
type fileOpens struct {
	mu   sync.Mutex
	held map[string]bool // paths being opened, open, or being closed
}

// open opens cfg's source, giving up after fileOpenTimeout or once ctx is
// done. A source that opens after its caller gave up is closed, never handed
// to a later call. The source it returns bounds its Close too (see
// detachedSource), and the caller must close it, which releases the path.
func (f *fileOpens) open(ctx context.Context, cfg filesource.Config) (audio.Source, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !f.hold(cfg.Path) {
		return nil, errFileOpenPending
	}

	open := openFileSource // read here: the goroutine may outlive a swap of the seam
	type result struct {
		src audio.Source
		err error
	}
	res := make(chan result)       // unbuffered: only a caller still waiting takes the source
	abandon := make(chan struct{}) // closed once the caller stopped waiting
	// Not waited for (see fileOpens). A source that arrives after the caller
	// gave up is closed here, before the path is released, as that close can
	// hang too.
	go func() {
		src, err := recovered(func() (audio.Source, error) { return open(cfg) })
		select {
		case res <- result{src, err}:
		case <-abandon:
			if src != nil {
				_ = src.Close()
			}
			f.release(cfg.Path)
		}
	}()
	ctx, cancel := context.WithTimeoutCause(ctx, fileOpenTimeout, errFileOpenTimeout)
	defer cancel()
	select {
	case r := <-res:
		if r.err != nil {
			f.release(cfg.Path)
			return nil, r.err
		}
		return newDetachedSource(r.src, f, cfg.Path), nil
	case <-ctx.Done():
		close(abandon)
		return nil, context.Cause(ctx) // errFileOpenTimeout, or why the caller's ctx ended
	}
}

// recovered calls fn and turns a panic into an error, so a decoder that
// panics on a malformed file fails its device, which is retried, and not the
// process.
func recovered[T any](fn func() (T, error)) (v T, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("file source panicked: %v", r)
		}
	}()
	return fn()
}

// hold takes path, and reports false when it is already held.
func (f *fileOpens) hold(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.held[path] {
		return false
	}
	if f.held == nil {
		f.held = make(map[string]bool)
	}
	f.held[path] = true
	return true
}

func (f *fileOpens) release(path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.held, path)
}

// detachedSource runs an open file source's reads and its close on goroutines
// of their own, so a mount that stops answering holds neither the pump, nor a
// stage, nor the run loop. Read returns filesource.ErrClosed as soon as Close
// is called, even with a read stuck in the filesystem, so the pump always
// ends. Close waits at most fileCloseTimeout for the source to close and its
// last read to return; what has not finished by then goes on in the
// background. The source took over the hold on its path, and releases it once
// all of that has finished. Overruns is the only optional method a file source
// has, so it is the only one forwarded.
type detachedSource struct {
	audio.Source
	opens *fileOpens
	path  string

	next    chan struct{} // Read asks for a period; not read ahead, as src reuses its buffer
	periods chan fileRead // unbuffered: the reader's answer
	done    chan struct{} // closed by Close
	reader  sync.WaitGroup
	once    sync.Once
}

// fileRead is the result of one read of the wrapped source.
type fileRead struct {
	p   audio.Period
	err error
}

func newDetachedSource(src audio.Source, opens *fileOpens, path string) *detachedSource {
	s := &detachedSource{
		Source: src, opens: opens, path: path,
		next: make(chan struct{}), periods: make(chan fileRead), done: make(chan struct{}),
	}
	s.reader.Go(func() {
		for {
			select {
			case <-s.next:
			case <-s.done:
				return
			}
			p, err := recovered(src.Read)
			select {
			case s.periods <- fileRead{p, err}:
			case <-s.done:
				return
			}
		}
	})
	return s
}

func (s *detachedSource) Read() (audio.Period, error) {
	select {
	case s.next <- struct{}{}:
	case <-s.done:
		return audio.Period{}, filesource.ErrClosed
	}
	select {
	case r := <-s.periods:
		return r.p, r.err
	case <-s.done:
		return audio.Period{}, filesource.ErrClosed
	}
}

func (s *detachedSource) Overruns() uint64 { return audio.Overruns(s.Source) }

func (s *detachedSource) Close() error {
	s.once.Do(func() {
		close(s.done)
		closed := make(chan struct{})
		// Not waited for past the bound (see fileOpens).
		go func() {
			_ = s.Source.Close()
			s.reader.Wait()
			// Released before the wait below ends, so a restart after a close
			// that finished in time never finds its path held.
			s.opens.release(s.path)
			close(closed)
		}()
		select {
		case <-closed:
		case <-time.After(fileCloseTimeout):
			log.Printf("file source %s: no answer from the filesystem within %v while closing; it closes in the background", s.path, fileCloseTimeout)
		}
	})
	return nil
}
