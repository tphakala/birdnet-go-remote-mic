package history

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tphakala/birdnet-go-remote-mic/internal/notify"
)

// testFile is a history file as the appliance names it, with a config name that
// is also a glob pattern.
const testFile = "mic[1].yaml.events.jsonl"

func event(title string) notify.Notification {
	return notify.Notification{Severity: notify.SeverityInfo, Category: notify.CategorySystem, Kind: notify.KindEvent, Title: title}
}

func deviceDown() notify.Notification {
	return notify.Notification{Severity: notify.SeverityError, Category: notify.CategoryDevice, Key: "device:garden:down", Source: nameGarden, Title: "Device failed"}
}

// seed writes entries as an earlier run would have.
func seed(t *testing.T, dir string, entries ...Entry) string {
	t.Helper()
	path := filepath.Join(dir, testFile)
	if err := os.WriteFile(path, encode(entries), filePerm); err != nil {
		t.Fatal(err)
	}
	return path
}

// titles reads the file and joins its titles.
func titles(t *testing.T, path string) string {
	t.Helper()
	data, err := readFile(path)
	if err != nil {
		t.Fatal(err)
	}
	entries, skipped := decode(data, "")
	if skipped != 0 {
		t.Errorf("the saved file has %d bad lines", skipped)
	}
	out := make([]string, 0, len(entries))
	for i := range entries {
		out = append(out, entries[i].Title)
	}
	return strings.Join(out, ",")
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// apply changes the setting and lets the store act.
func apply(s *Store, setting *bool) {
	s.Set(setting)
	synctest.Wait()
}

// TestRestartKeepsRunsApart is the reason for the package: run A's event 1 and
// run B's event 1 both survive, and only B's is live.
func TestRestartKeepsRunsApart(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		a := notify.NewCenter()
		a.Onset(deviceDown()) // never cleared before the restart
		s := New(filepath.Join(dir, testFile), true, a, new(true))
		a.Publish(event("Shutting down"))
		s.Close()

		b := notify.NewCenter()
		b.Publish(event("Appliance started"))
		s = New(filepath.Join(dir, testFile), true, b, new(true))
		defer s.Close()
		prev, on := s.Previous()
		if !on || len(prev) != 2 {
			t.Fatalf("previous = %+v, on %t, want two entries and on", prev, on)
		}
		if prev[0].BootID != a.BootID() || prev[0].ID != 1 || prev[0].Kind != notify.KindOnset || prev[0].Source != nameGarden {
			t.Errorf("previous[0] = %+v, want run A's onset", prev[0])
		}
		if prev[1].Title != "Shutting down" {
			t.Errorf("previous[1] = %q, want the last entry of run A", prev[1].Title)
		}
		snap := b.Snapshot()
		if len(b.Active()) != 0 || len(snap.Notifications) != 1 || snap.NextID != 2 {
			t.Errorf("run B: %d active, %d entries, next id %d, want 0, 1, 2", len(b.Active()), len(snap.Notifications), snap.NextID)
		}
	})
}

func TestSavesInBatches(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		center := notify.NewCenter()
		s := newStore(filepath.Join(t.TempDir(), testFile), center)
		var writes atomic.Int64
		write := s.write
		s.write = func(path string, data []byte, perm fs.FileMode) error {
			writes.Add(1)
			return write(path, data, perm)
		}
		s.start(new(true))
		defer s.Close()
		center.Publish(event("one"))
		time.Sleep(flushDelay - time.Second)
		for range 100 {
			center.Publish(event("burst"))
		}
		synctest.Wait()
		if n := writes.Load(); n != 0 {
			t.Fatalf("writes = %d before the delay, want 0", n)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if n := writes.Load(); n != 1 {
			t.Fatalf("writes = %d after the delay, want 1", n)
		}
		if got := titles(t, s.path); strings.Count(got, "burst") != 100 {
			t.Errorf("saved %d burst entries, want 100", strings.Count(got, "burst"))
		}
		// Idle: nothing more is written.
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if n := writes.Load(); n != 1 {
			t.Errorf("writes = %d after an idle day, want 1", n)
		}
	})
}

// TestSavesARewrittenEntry covers Center.Update, which changes an entry without
// a new id.
func TestSavesARewrittenEntry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		center := notify.NewCenter()
		s := New(filepath.Join(t.TempDir(), testFile), true, center, new(true))
		defer s.Close()
		down := deviceDown()
		center.Onset(down)
		time.Sleep(flushDelay + time.Second)
		synctest.Wait()
		center.Update(down.Key, "Device unavailable", "x")
		time.Sleep(flushDelay + time.Second)
		synctest.Wait()
		if got := titles(t, s.path); got != "Device unavailable" {
			t.Errorf("saved titles = %q, want the new text", got)
		}
	})
}

func TestSavedFileIsPrivate(t *testing.T) {
	t.Parallel()
	center := notify.NewCenter()
	center.Publish(notify.Notification{
		Severity: notify.SeverityInfo, Category: notify.CategoryStream, Kind: notify.KindEvent,
		Source: clientSource, Subject: pathGarden, Title: "Client connected",
		Message: "A client connected to /garden from 10.1.2.3:5555",
	})
	center.Onset(notify.Notification{
		Severity: notify.SeverityWarning, Category: notify.CategoryStream, Key: "stream:/garden:10.1.2.3:flap",
		Source: "/garden from 10.1.2.3", Subject: pathGarden, Title: "Client reconnecting repeatedly",
	})
	center.Clear("stream:/garden:10.1.2.3:flap", notify.Notification{Severity: notify.SeverityInfo, Title: "Client stopped reconnecting"})
	s := New(filepath.Join(t.TempDir(), testFile), true, center, new(true))
	s.Close()
	fi, err := os.Stat(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", fi.Mode().Perm())
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("10.1.2.3")) {
		t.Errorf("the file holds a client address: %s", data)
	}
	if n := bytes.Count(data, []byte(`"source":"/garden"`)); n != 3 {
		t.Errorf("%d entries name the path, want 3 (the clear included): %s", n, data)
	}
}

// TestUnsetTouchesNothing: an absent setting starts no goroutine and leaves an
// earlier file alone, since a lost config file must not delete it.
func TestUnsetTouchesNothing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := seed(t, dir, entry(bootA, 1))
	s := New(filepath.Join(dir, testFile), true, notify.NewCenter(), nil)
	if s.started {
		t.Error("a store that is off started its goroutine")
	}
	if prev, on := s.Previous(); on || prev != nil {
		t.Errorf("previous = %v, on %t, want none and off", prev, on)
	}
	s.Close()
	if !exists(t, path) {
		t.Error("an absent setting removed the saved file")
	}
	(*Store)(nil).Close()
}

func TestTurningOffForgets(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		path := seed(t, dir, entry(bootA, 1))
		temp := filepath.Join(dir, "."+testFile+".tmp-123")
		other := filepath.Join(dir, "config.yaml")
		center := notify.NewCenter()
		s := New(filepath.Join(dir, testFile), true, center, new(true))
		defer s.Close()
		for _, p := range []string{temp, other} {
			if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		center.Publish(event("one"))
		s.Set(new(false))
		if prev, on := s.Previous(); on || prev != nil {
			t.Errorf("previous = %v, on %t right after turning off, want none and off", prev, on)
		}
		synctest.Wait()
		if exists(t, path) || exists(t, temp) {
			t.Error("the saved file or its leftover is still there")
		}
		if !exists(t, other) {
			t.Error("an unrelated file was removed")
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if exists(t, path) {
			t.Error("the file came back while history is off")
		}

		center.Publish(event("while off"))
		apply(s, new(true))
		center.Publish(event("two"))
		if prev, on := s.Previous(); !on || len(prev) != 0 {
			t.Errorf("previous = %v, on %t after turning on again, want none and on", prev, on)
		}
		time.Sleep(flushDelay + time.Second)
		synctest.Wait()
		if got := titles(t, path); got != "two" {
			t.Errorf("saved titles = %q, want only what followed turning on", got)
		}
	})
}

// TestQuickOffAndOnStillForgets: both changes can reach the goroutine as one
// wake, and the earlier entries must go all the same.
func TestQuickOffAndOnStillForgets(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		path := seed(t, dir, entry(bootA, 1))
		s := New(filepath.Join(dir, testFile), true, notify.NewCenter(), new(true))
		defer s.Close()
		synctest.Wait()
		s.Set(new(false))
		apply(s, new(true))
		if prev, _ := s.Previous(); len(prev) != 0 || exists(t, path) {
			t.Errorf("previous = %v, file present %t, want both gone", prev, exists(t, path))
		}
		// A quiet run is recorded again without waiting for its next event.
		time.Sleep(flushDelay + time.Second)
		synctest.Wait()
		if !exists(t, path) {
			t.Error("nothing was saved after turning on again")
		}
	})
}

// TestTurningOffDuringASave: the write in progress finishes, then the file goes.
func TestTurningOffDuringASave(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		center := notify.NewCenter()
		s := newStore(filepath.Join(t.TempDir(), testFile), center)
		writing, release := make(chan struct{}), make(chan struct{})
		write := s.write
		s.write = func(path string, data []byte, perm fs.FileMode) error {
			close(writing)
			<-release
			return write(path, data, perm)
		}
		s.start(new(true))
		defer s.Close()
		<-writing
		center.Publish(event("not held up by the disk"))
		s.Set(new(false))
		close(release)
		synctest.Wait()
		if exists(t, s.path) {
			t.Error("the file outlived turning history off")
		}
	})
}

// TestUnsetKeepsTheFileForLater: losing the setting (not setting it to false)
// stops saving, and turning history on again finds the earlier entries.
func TestUnsetKeepsTheFileForLater(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		seed(t, dir, entry(bootA, 1))
		s := New(filepath.Join(dir, testFile), true, notify.NewCenter(), new(true))
		defer s.Close()
		apply(s, nil)
		if prev, on := s.Previous(); on || prev != nil {
			t.Errorf("previous = %v, on %t, want none and off", prev, on)
		}
		apply(s, new(true))
		if prev, _ := s.Previous(); ids(prev) != "a1" {
			t.Errorf("previous = %q, want a1", ids(prev))
		}
	})
}

func TestWriteFailureIsReportedOnceAndRecovers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		center := notify.NewCenter()
		s := newStore(filepath.Join(t.TempDir(), testFile), center)
		var failing atomic.Bool
		failing.Store(true)
		var writes atomic.Int64
		write := s.write
		s.write = func(path string, data []byte, perm fs.FileMode) error {
			writes.Add(1)
			if failing.Load() {
				return errors.New("no space left on device")
			}
			return write(path, data, perm)
		}
		s.start(new(true))
		defer s.Close()
		time.Sleep(time.Hour + time.Second)
		synctest.Wait()
		if n, want := writes.Load(), int64(time.Hour/flushDelay); n != want {
			t.Errorf("writes = %d in an hour of failures, want %d", n, want)
		}
		if n := len(center.Snapshot().Notifications); n != 1 || len(center.Active()) != 1 {
			t.Errorf("%d notifications, %d active, want one onset", n, len(center.Active()))
		}
		failing.Store(false)
		writes.Store(0)
		time.Sleep(time.Hour)
		synctest.Wait()
		if len(center.Active()) != 0 {
			t.Error("the condition did not clear")
		}
		// One write recovers, a second saves the recovery itself, then quiet.
		if n := writes.Load(); n != 2 {
			t.Errorf("writes = %d after the recovery, want 2", n)
		}
	})
}

// TestReadFailureNeverOverwrites: while the file cannot be read it is not
// written either, and once it reads its entries are all there.
func TestReadFailureNeverOverwrites(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, testFile)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		center := notify.NewCenter()
		s := newStore(filepath.Join(dir, testFile), center)
		var writes atomic.Int64
		write := s.write
		s.write = func(path string, data []byte, perm fs.FileMode) error {
			writes.Add(1)
			return write(path, data, perm)
		}
		s.start(new(true))
		defer s.Close()
		time.Sleep(time.Hour)
		synctest.Wait()
		if n := writes.Load(); n != 0 {
			t.Errorf("writes = %d while the file cannot be read, want 0", n)
		}
		if prev, ok := s.Previous(); ok || prev != nil || len(center.Active()) != 1 {
			t.Errorf("previous %v, ok %t, %d active, want none, not ok and one condition", prev, ok, len(center.Active()))
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		seed(t, dir, entry(bootA, 1))
		time.Sleep(2 * flushDelay)
		synctest.Wait()
		if prev, _ := s.Previous(); ids(prev) != "a1" {
			t.Errorf("previous = %q, want a1", ids(prev))
		}
		if len(center.Active()) != 0 {
			t.Error("the condition did not clear")
		}
		if got := titles(t, path); !strings.HasPrefix(got, titleTest) {
			t.Errorf("saved titles = %q, want the earlier entry first", got)
		}
	})
}

func TestDamagedFileStillStarts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := seed(t, dir, entry(bootA, 1))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, "{\"id\":"...), filePerm); err != nil {
		t.Fatal(err)
	}
	center := notify.NewCenter()
	s := New(filepath.Join(dir, testFile), true, center, new(true))
	defer s.Close()
	if prev, _ := s.Previous(); ids(prev) != "a1" {
		t.Errorf("previous = %q, want the undamaged a1", ids(prev))
	}
	got := center.Snapshot().Notifications
	if len(got) != 1 || got[0].Severity != notify.SeverityWarning {
		t.Errorf("notifications = %+v, want one warning about the damage", got)
	}
}

func TestReadFileRefusesWhatItDidNotWrite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	big := filepath.Join(dir, "big")
	if err := os.WriteFile(big, make([]byte, maxReadBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dir, link, big} {
		if _, err := readFile(path); err == nil {
			t.Errorf("readFile(%s) succeeded, want an error", filepath.Base(path))
		}
	}
	if data, err := readFile(filepath.Join(dir, "missing")); err != nil || data != nil {
		t.Errorf("a missing file = %q, %v, want nothing and no error", data, err)
	}
}

// TestRestartLoopKeepsTheNight is an appliance that failed to start every few
// seconds after a useful run: the useful run stays, the loop leaves a sample of
// its failures, and the disk sees a handful of writes, not hundreds.
func TestRestartLoopKeepsTheNight(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		title func(run int) string
		runs  int64 // of the loop, in the file and written
	}{
		{"the same failure", func(int) string { return "Device failed" }, 1},
		{"two failures in turn", func(run int) string { return fmt.Sprintf("Failure %d", run%2) }, 2},
		{"ever new failures", func(run int) string { return fmt.Sprintf("Failure %d", run) }, maxShortRuns},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			night := make([]Entry, 0, 300)
			for i := range 300 {
				night = append(night, entry(bootA, uint64(i+1)))
			}
			path := seed(t, dir, night...)
			var writes atomic.Int64
			for run := range 600 {
				center := notify.NewCenter()
				center.Publish(notify.Started("v1"))
				s := newStore(filepath.Join(dir, testFile), center)
				write := s.write
				s.write = func(path string, data []byte, perm fs.FileMode) error {
					writes.Add(1)
					return write(path, data, perm)
				}
				s.start(new(true))
				center.Publish(event(tt.title(run)))
				s.Close()
			}
			got := titles(t, path)
			if n := strings.Count(got, titleTest); n != len(night) {
				t.Errorf("%d of %d events from the night are left", n, len(night))
			}
			if n := int64(strings.Count(got, "Appliance started")); n != tt.runs || writes.Load() != tt.runs {
				t.Errorf("%d runs of the loop saved in %d writes, want %d in %d", n, writes.Load(), tt.runs, tt.runs)
			}
		})
	}
}

// TestLongRunsResetTheShortRunQuota: one loop does not silence the next.
func TestLongRunsResetTheShortRunQuota(t *testing.T) {
	t.Parallel()
	short := func(boot string) Entry {
		e := entry(boot, 1)
		e.Short = true
		return e
	}
	none := func(*Entry) bool { return false }
	run := []Entry{entry(bootC, 1)}
	if got := shortRun([]Entry{entry(bootA, 1), short(bootB)}, run, none); got != nil {
		t.Errorf("a repeat of the last short run is saved: %+v", got)
	}
	got := shortRun([]Entry{short(bootA), entry(bootB, 1)}, run, none)
	if len(got) != 1 || !got[0].Short || run[0].Short {
		t.Errorf("saved %+v, want the run marked short, and the input left alone", got)
	}
	many := make([]Entry, 0, 3*maxShortEntries)
	for i := range cap(many) {
		many = append(many, entry(bootC, uint64(i+1)))
	}
	if got := shortRun(nil, many, none); len(got) != maxShortEntries || got[len(got)-1].ID != uint64(len(many)) {
		t.Errorf("a busy short run saves %d entries, want its newest %d", len(got), maxShortEntries)
	}
	got = shortRun(nil, many, func(e *Entry) bool { return e.ID == 1 })
	if len(got) != maxShortEntries || got[0].ID != 1 || got[1].ID != uint64(len(many)-maxShortEntries+2) {
		t.Errorf("a busy short run saves %q, want its active onset and the newest", ids(got))
	}
	if got := shortRun(nil, many, func(*Entry) bool { return true }); len(got) != maxShortEntries {
		t.Errorf("a short run full of active onsets saves %d entries, want %d", len(got), maxShortEntries)
	}
}

// TestActiveOnsetOutlivesABusyRun: the center pins the onset of a condition that
// is still active beyond its ring, and so does the file.
func TestActiveOnsetOutlivesABusyRun(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		seed(t, dir, entry(bootA, 1))
		center := notify.NewCenter()
		s := New(filepath.Join(dir, testFile), true, center, new(true))
		center.Onset(deviceDown())
		for range maxEntries + 50 {
			center.Publish(event("chatter"))
		}
		time.Sleep(flushDelay + time.Second)
		s.Close()
		got := titles(t, s.path)
		if !strings.HasPrefix(got, "Device failed,") || strings.Count(got, ",")+1 != maxEntries {
			t.Errorf("%d entries starting %.30q, want %d with the active onset first", strings.Count(got, ",")+1, got, maxEntries)
		}
	})
}

// TestCloseIsBounded: storage that hangs does not hold up the exit.
func TestCloseIsBounded(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		center := notify.NewCenter()
		center.Publish(event("one"))
		s := newStore(filepath.Join(t.TempDir(), testFile), center)
		release := make(chan struct{})
		s.write = func(string, []byte, fs.FileMode) error { <-release; return nil }
		s.start(new(true))
		begin := time.Now()
		s.Close()
		if d := time.Since(begin); d != closeWait {
			t.Errorf("Close took %v, want %v", d, closeWait)
		}
		close(release)
	})
}

// TestLastEventDuringASaveIsSaved: an event published while a save is in progress, just before the exit, must
// still be saved. The store then finds its event and the quit signal ready
// together and select picks at random, so the case is repeated.
func TestLastEventDuringASaveIsSaved(t *testing.T) {
	t.Parallel()
	for range 40 {
		synctest.Test(t, func(t *testing.T) {
			center := notify.NewCenter()
			s := newStore(filepath.Join(t.TempDir(), testFile), center)
			writing, release := make(chan struct{}, 1), make(chan struct{})
			write, first := s.write, true
			s.write = func(path string, data []byte, perm fs.FileMode) error {
				if first {
					first = false
					writing <- struct{}{}
					<-release
				}
				return write(path, data, perm)
			}
			center.Publish(event("early"))
			s.start(new(true))
			<-writing
			center.Publish(event("the last event"))
			closed := make(chan struct{})
			go func() { s.Close(); close(closed) }()
			time.Sleep(time.Second)
			synctest.Wait()
			close(release)
			<-closed
			if got := titles(t, s.path); !strings.Contains(got, "the last event") {
				t.Fatalf("saved %q, want the last event too", got)
			}
		})
	}
}

// block puts something at path that can be neither read nor removed.
func block(t *testing.T, path string) {
	t.Helper()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
}

// TestRemovingUntilTheFileIsGone: a removal that fails stays owed, whatever the
// setting does next, and says so until it works.
func TestRemovingUntilTheFileIsGone(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		center := notify.NewCenter()
		s := New(filepath.Join(t.TempDir(), testFile), true, center, new(true))
		defer s.Close()
		block(t, s.path)
		s.Set(new(false))
		if !s.Removing() {
			t.Error("not removing right after turning off")
		}
		synctest.Wait()
		apply(s, nil)
		if on := center.Active(); !s.Removing() || len(on) != 1 || on[0].Key != fileKey+opRemove {
			t.Errorf("removing %t, active %+v, want true and the failed removal", s.Removing(), on)
		}
		if err := os.Remove(filepath.Join(s.path, "x")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(flushDelay + time.Second)
		synctest.Wait()
		if s.Removing() || exists(t, s.path) || len(center.Active()) != 0 {
			t.Errorf("removing %t, file present %t, %d active, want all over", s.Removing(), exists(t, s.path), len(center.Active()))
		}
	})
}

// TestALeftoverKeepsTheRemovalOwed: a temp file holds saved entries too.
func TestALeftoverKeepsTheRemovalOwed(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		path := seed(t, dir, entry(bootA, 1))
		s := New(path, true, notify.NewCenter(), new(true))
		defer s.Close()
		block(t, filepath.Join(dir, "."+testFile+".tmp-1"))
		apply(s, new(false))
		if exists(t, path) || !s.Removing() {
			t.Errorf("file present %t, removing %t, want only the leftover still owed", exists(t, path), s.Removing())
		}
	})
}

// TestOnlyAWriteClearsAWriteFailure: reading the file, or removing it, says
// nothing about whether it can be written.
func TestOnlyAWriteClearsAWriteFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		center := notify.NewCenter()
		s := newStore(filepath.Join(t.TempDir(), testFile), center)
		var full atomic.Bool
		full.Store(true)
		write := s.write
		s.write = func(path string, data []byte, perm fs.FileMode) error {
			if full.Load() {
				return errors.New("no space left on device")
			}
			return write(path, data, perm)
		}
		s.start(new(true))
		defer s.Close()
		failed := func() bool {
			on := center.Active()
			return len(on) == 1 && on[0].Key == fileKey+opWrite
		}
		time.Sleep(flushDelay + time.Second)
		synctest.Wait()
		if !failed() {
			t.Fatalf("active = %+v, want the failed write", center.Active())
		}
		s.Set(new(false)) // both reach the goroutine as one wake
		apply(s, new(true))
		if !failed() {
			t.Errorf("active = %+v after a quick off and on, want the failed write still", center.Active())
		}
		full.Store(false)
		time.Sleep(flushDelay + time.Second)
		synctest.Wait()
		if len(center.Active()) != 0 {
			t.Errorf("active = %+v after a good write, want none", center.Active())
		}
		full.Store(true)
		center.Publish(event("one"))
		time.Sleep(flushDelay + time.Second)
		synctest.Wait()
		if !failed() {
			t.Fatalf("active = %+v, want the failed write again", center.Active())
		}
		apply(s, nil)
		if len(center.Active()) != 0 {
			t.Errorf("active = %+v once nothing is recorded, want none", center.Active())
		}
	})
}

// TestWithoutTheLockTheFileIsLeftAlone: another process may own the file, so
// neither setting touches it, and both say so.
func TestWithoutTheLockTheFileIsLeftAlone(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		path := seed(t, dir, entry(bootA, 1))
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		center := notify.NewCenter()
		s := New(path, false, center, nil)
		if len(center.Active()) != 0 {
			t.Error("a warning although history is not configured")
		}
		for _, tt := range []struct {
			setting *bool
			key     string
		}{{new(true), fileKey + opRead}, {new(false), fileKey + opRemove}} {
			apply(s, tt.setting)
			if on := center.Active(); len(on) != 1 || on[0].Key != tt.key {
				t.Errorf("active = %+v with history %t, want %s", on, *tt.setting, tt.key)
			}
			if _, ok := s.Previous(); ok {
				t.Error("entries are served without the lock")
			}
		}
		center.Publish(event("one"))
		time.Sleep(time.Hour)
		s.Close()
		if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, before) {
			t.Errorf("the file changed (%v): %s", err, after)
		}
	})
}
