package history

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/tphakala/birdnet-go-remote-mic/internal/atomicfile"
	"github.com/tphakala/birdnet-go-remote-mic/internal/monitor"
	"github.com/tphakala/birdnet-go-remote-mic/internal/notify"
	"github.com/tphakala/birdnet-go-remote-mic/internal/sse"
)

// FileName is the saved history inside the appliance's state directory.
const FileName = "events.jsonl"

const (
	// flushDelay is how long after the first unsaved entry the file is
	// written: the most a power cut can lose, and the least time between two
	// writes, which spares an SD card. An idle appliance arms no timer.
	flushDelay = 5 * time.Minute
	// closeWait bounds how long an exit waits for the last write, so storage
	// that hangs cannot hold the process up.
	closeWait = 5 * time.Second
)

// fileKey is the condition raised while the history file cannot be used.
const fileKey = "system:history"

// notifySource is the Source of the store's own notifications.
const notifySource = "event history"

// What a failed file operation was doing, as its notification words it.
const (
	opRead   = "read"
	opWrite  = "written"
	opRemove = "removed"
)

// mode is what the operator's setting asks for.
type mode int

const (
	// modeIdle is an absent setting: nothing is recorded, and a file an
	// earlier run left stays, since a missing config file or a downgrade can
	// drop the setting without the operator asking for it.
	modeIdle mode = iota
	// modeOff is an explicit false: nothing is recorded and the file is
	// removed.
	modeOff
	// modeOn records.
	modeOn
)

// modeOf maps the config's presence-aware flag.
func modeOf(setting *bool) mode {
	switch {
	case setting == nil:
		return modeIdle
	case *setting:
		return modeOn
	default:
		return modeOff
	}
}

// Store saves the center's entries and holds those of earlier runs. One
// goroutine does all file access after New; it starts when the setting first
// asks for work, so an appliance that never turned history on has none.
type Store struct {
	path   string
	center *notify.Center
	delay  time.Duration
	// write replaces the file; a field so a test can fail it.
	write func(path string, data []byte, perm fs.FileMode) error

	wake chan struct{}
	quit chan struct{}
	done chan struct{}

	mu      sync.Mutex
	mode    mode
	gen     uint64 // counts mode changes, so work begun under an old one is dropped
	started bool
	closed  bool
	// removeDue says the file must go before anything else is done with it. It
	// outlives a quick off and on, so turning history off always forgets.
	removeDue bool
	loaded    bool
	// previous is never modified once set, so Previous can hand it out.
	previous []Entry
	// since is the first id of this run to save, and fresh says the next
	// turning on sets it: what happened before the operator asked for history,
	// or while it was explicitly off, is not saved. A setting that merely went
	// missing and came back is no such choice, so it starts nothing anew.
	since uint64
	fresh bool

	// Only New and then the goroutine touch these. failing is the operation
	// last reported as failed, "" when all is well; dirty says there is
	// something to save.
	failing string
	dirty   bool
}

var _ monitor.Monitors = (*Store)(nil)

// New returns a Store for FileName in dir. With setting on it reads the saved
// entries before returning, so the first snapshot the API serves already has
// them. The caller must be the only process using dir (the run lock says so).
func New(dir string, center *notify.Center, setting *bool) *Store {
	s := newStore(dir, center)
	s.start(setting)
	return s
}

func newStore(dir string, center *notify.Center) *Store {
	return &Store{
		path:   filepath.Join(dir, FileName),
		center: center,
		delay:  flushDelay,
		write:  atomicfile.Replace,
		wake:   make(chan struct{}, 1),
		quit:   make(chan struct{}),
		done:   make(chan struct{}),
		fresh:  true,
	}
}

// start is the first setting, read in the caller's goroutine.
func (s *Store) start(setting *bool) {
	if modeOf(setting) == modeOn {
		s.mode, s.fresh = modeOn, false // everything since the start counts
		s.report(s.prepare())
		s.mu.Lock()
		s.launchLocked()
		s.mu.Unlock()
		return
	}
	s.set(setting)
}

// Apply follows the notifications.history setting on every config reload.
func (s *Store) Apply(settings *monitor.Settings) { s.set(settings.History) }

// set moves to the mode setting asks for. It does no file access itself, since
// a reload runs on the appliance's run loop; what the API serves changes at
// once.
func (s *Store) set(setting *bool) {
	m := modeOf(setting)
	s.mu.Lock()
	defer s.mu.Unlock()
	if m == s.mode || s.closed {
		return
	}
	s.mode = m
	s.gen++
	s.previous, s.loaded = nil, false
	switch {
	case m == modeOff:
		s.removeDue, s.fresh = true, true
	case m == modeOn && s.fresh:
		s.since, s.fresh = s.center.Snapshot().NextID, false
	}
	s.launchLocked()
}

// launchLocked starts the goroutine if it is not running and wakes it. The
// caller holds s.mu.
func (s *Store) launchLocked() {
	if !s.started {
		s.started = true
		go s.run()
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Previous returns the saved entries of earlier runs, oldest run first and in
// ascending id order within a run. ok is false while history is off or the
// saved entries have not been read, so an empty list with ok means that nothing
// was saved. The caller must not modify the slice.
func (s *Store) Previous() (entries []Entry, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.previous, s.mode == modeOn && s.loaded
}

// Close saves what is unsaved and stops the goroutine, waiting at most
// closeWait. Call it once, after everything that publishes has stopped and
// while the run lock is still held. A nil Store has nothing to do.
func (s *Store) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	started := s.started
	s.closed = true
	s.mu.Unlock()
	if !started {
		return
	}
	close(s.quit)
	select {
	case <-s.done:
	case <-time.After(closeWait):
		log.Printf("history: %s is still being written after %s; exiting without it", s.path, closeWait)
	}
}

// run owns the file. The center's event stream only tells it that something
// changed (a dropped event does no harm, and a rewritten entry counts too);
// what it saves is the center's snapshot.
func (s *Store) run() {
	defer close(s.done)
	var (
		events <-chan sse.Event
		cancel = func() {}
		due    <-chan time.Time
	)
	// track follows the mode with the subscription.
	track := func() {
		switch on := s.on(); {
		case on && events == nil:
			events, cancel = s.center.Subscribe()
			s.dirty = true // whatever the center published before this
		case !on && events != nil:
			cancel()
			events, s.dirty = nil, false
		}
	}
	// attempt does the work that is due and, after a failure or with entries
	// left to save, comes back after the delay, never sooner.
	attempt := func(save bool) {
		due = nil
		op, err := s.prepare()
		if err == nil && save && s.dirty {
			var saved bool
			if saved, err = s.save(); err != nil {
				op = opWrite
			}
			s.dirty = !saved
		}
		s.report(op, err)
		if err != nil || s.dirty {
			due = time.After(s.delay)
		}
	}
	for {
		select {
		case <-s.wake:
			track()
			attempt(false)
		case <-events:
			s.dirty = true
			if due == nil {
				due = time.After(s.delay)
			}
		case <-due:
			attempt(true)
		case <-s.quit:
			track()
			// The last entries ("Shutting down") may still be in the channel,
			// and select picks at random.
			select {
			case <-events:
				s.dirty = true
			default:
			}
			attempt(true)
			cancel()
			return
		}
	}
}

func (s *Store) on() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mode == modeOn
}

// prepare brings the file in line with the mode: it removes one the operator
// turned off, then reads the saved entries if history is on and they are not
// in memory yet. Nothing is written until the read has worked, so a fault that
// passes never costs the entries already saved. On an error it names what it
// was doing.
func (s *Store) prepare() (op string, err error) {
	s.mu.Lock()
	gen, removeDue, loadDue := s.gen, s.removeDue, s.mode == modeOn && !s.loaded
	s.mu.Unlock()
	if removeDue {
		if err := s.remove(); err != nil {
			return opRemove, err
		}
		s.dirty = loadDue // back on already: this run has nothing saved now
		s.mu.Lock()
		if s.gen == gen {
			s.removeDue = false
		}
		s.mu.Unlock()
	}
	if !loadDue {
		return "", nil
	}
	s.removeTemps()
	data, err := readFile(s.path)
	if err != nil {
		return opRead, err
	}
	entries, skipped := decode(data, s.center.BootID())
	s.mu.Lock()
	current := s.gen == gen
	if current {
		s.previous, s.loaded = entries, true
	}
	s.mu.Unlock()
	if current && skipped > 0 {
		log.Printf("history: skipped %d unreadable line(s) in %s", skipped, s.path)
		s.center.Publish(notify.Notification{
			Severity: notify.SeverityWarning,
			Category: notify.CategorySystem,
			Kind:     notify.KindEvent,
			Source:   notifySource,
			Title:    "Some saved events were unreadable",
			Message:  fmt.Sprintf("Skipped %d damaged line(s) of the saved event history; the next save leaves them out", skipped),
		})
	}
	return "", nil
}

// save writes the entries of earlier runs and this one. It reports false, and
// writes nothing, when the setting changed and the file has not been read
// since.
func (s *Store) save() (saved bool, err error) {
	s.mu.Lock()
	ready, previous, since := s.mode == modeOn && s.loaded, s.previous, s.since
	s.mu.Unlock()
	if !ready {
		return false, nil
	}
	snap := s.center.Snapshot()
	run := make([]Entry, 0, len(snap.Notifications))
	for i := range snap.Notifications {
		if n := &snap.Notifications[i]; n.ID >= since {
			run = append(run, entryOf(n))
		}
	}
	active := map[uint64]bool{}
	onsets := s.center.Active()
	for i := range onsets {
		active[onsets[i].ID] = true
	}
	keep := func(e *Entry) bool { return e.BootID == snap.BootID && active[e.ID] }
	if snap.UptimeMs < s.delay.Milliseconds() {
		if run = shortRun(previous, run, keep); len(run) == 0 {
			return true, nil // nothing the file does not already tell
		}
	}
	entries := trim(slices.Concat(previous, run), maxEntries, keep)
	if err := s.write(s.path, encode(entries), filePerm); err != nil {
		return false, err
	}
	return true, nil
}

// remove deletes the file and anything a cut-off write left beside it.
func (s *Store) remove() error {
	s.removeTemps()
	if err := os.Remove(s.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	atomicfile.SyncDir(filepath.Dir(s.path))
	return nil
}

// removeTemps deletes the temp files an atomicfile write leaves when the power
// goes mid-write; they hold saved entries, and would pile up.
func (s *Store) removeTemps() {
	dir := filepath.Dir(s.path)
	names, err := fs.Glob(os.DirFS(dir), "."+FileName+".tmp-*")
	if err != nil {
		return
	}
	for _, name := range names {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			log.Printf("history: leftover temp file not removed: %v", err)
		}
	}
}

// report raises one condition while the file cannot be used and clears it once
// it can, however many attempts lie between.
func (s *Store) report(op string, err error) {
	if err == nil {
		if s.failing != "" {
			s.failing = ""
			log.Printf("history: the problem with %s is over", s.path)
			s.center.Clear(fileKey, notify.Notification{
				Severity: notify.SeverityInfo,
				Title:    "Event history file problem over",
				Message:  "The last operation on the saved event history file succeeded",
			})
		}
		return
	}
	if op == s.failing {
		return
	}
	s.failing = op
	title := "Saved events cannot be " + op
	msg := fmt.Sprintf("The saved event history cannot be %s (%v); %s", op, err, retryText(s.delay))
	if op == opRead {
		msg += ". Nothing is saved meanwhile, to keep what the file holds; if this does not pass, delete the file"
	}
	log.Printf("history: %s cannot be %s: %v (%s)", s.path, op, err, retryText(s.delay))
	if !s.center.Onset(notify.Notification{
		Severity: notify.SeverityWarning,
		Category: notify.CategorySystem,
		Key:      fileKey,
		Source:   notifySource,
		Title:    title,
		Message:  msg,
	}) {
		s.center.Update(fileKey, title, msg)
	}
}

// readFile returns the content of the regular file at path, or nothing when
// there is none. It refuses a link, FIFO or device rather than follow or wait
// on it, and a file over maxReadBytes.
func readFile(path string) ([]byte, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file (%s)", path, fi.Mode().Type())
	}
	f, err := os.OpenFile(path, os.O_RDONLY|openFlags, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	// Check the opened file too: the entry could be swapped after the Lstat.
	if fi, err = f.Stat(); err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file (%s)", path, fi.Mode().Type())
	}
	data, err := io.ReadAll(io.LimitReader(f, maxReadBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxReadBytes {
		return nil, fmt.Errorf("%s is over %d bytes", path, maxReadBytes)
	}
	return data, nil
}
