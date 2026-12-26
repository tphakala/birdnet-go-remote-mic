// Package history keeps the notification center's entries across restarts, for
// the operator who asks for it (notifications.history, off by default). It
// watches the center from outside: the center stays RAM-only, and publishing
// never waits for a disk. Entries of earlier runs are served as they were
// saved, apart from the live ring, and never become active conditions again.
//
// What reaches the disk is an allowlist (see Entry). Messages and condition
// keys are left out, since they quote client addresses, file paths and error
// text.
package history

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/tphakala/birdnet-go-remote-mic/internal/notify"
)

const (
	// maxEntries bounds the file, and so the entries of earlier runs a start
	// loads, whatever number of runs they come from.
	maxEntries = 500
	// maxFileBytes bounds the file as written. Entries are about 200 bytes, so
	// the count is normally what limits it.
	maxFileBytes = 256 << 10
	// maxReadBytes is the most a start reads. It is above maxFileBytes, so the
	// appliance never writes a file it would refuse.
	maxReadBytes = 1 << 20
	// maxShortRuns and maxShortEntries bound what runs that ended before their
	// first timed save may take of the file: a restart loop adds at most
	// 100 entries across consecutive short runs.
	maxShortRuns    = 5
	maxShortEntries = 20
	// maxText caps a saved title or source, in characters.
	maxText = 128
	// maxID is the largest id a JSON number carries exactly.
	maxID = 1 << 53
	// bootIDLen is the length of the center's hex boot ids.
	bootIDLen = 16
	// filePerm keeps the file private to the service user.
	filePerm fs.FileMode = 0o600
)

// Entry is one saved notification: a line of the file, and what the API serves
// for an earlier run. The JSON fields are a contract between versions: add
// optional ones, never rename or repurpose one. Lines carry no version, and a
// reader skips a line it cannot make sense of.
type Entry struct {
	ID       uint64          `json:"id"`
	BootID   string          `json:"bootId"`
	Time     time.Time       `json:"time"`
	UptimeMs int64           `json:"uptimeMs"`
	Severity notify.Severity `json:"severity"`
	Category notify.Category `json:"category"`
	Kind     notify.Kind     `json:"kind"`
	Title    string          `json:"title"`
	// Source is the device, stream path or subsystem concerned, never a
	// client's address.
	Source string `json:"source,omitempty"`
	// Short marks the entries of a short run (see shortRun).
	Short bool `json:"short,omitempty"`
}

// entryOf keeps the fields of n that may go to disk. The source of a stream
// entry usually names the client's address, so only what the emitter put in
// Subject is kept for one; an emitter that sets none saves no source.
func entryOf(n *notify.Notification) Entry {
	source := n.Source
	if n.Category == notify.CategoryStream {
		source = n.Subject
	}
	return Entry{
		ID:       n.ID,
		BootID:   n.BootID,
		Time:     n.Time.UTC(),
		UptimeMs: n.UptimeMs,
		Severity: n.Severity,
		Category: n.Category,
		Kind:     n.Kind,
		Title:    clip(n.Title),
		Source:   clip(source),
	}
}

// clip shortens s to maxText characters.
func clip(s string) string {
	if utf8.RuneCountInString(s) <= maxText {
		return s
	}
	return string([]rune(s)[:maxText])
}

// valid reports whether a line read back is an entry the appliance could have
// written, so a damaged or edited file cannot break the API's contract.
func (e *Entry) valid() bool {
	if _, err := hex.DecodeString(e.BootID); err != nil || len(e.BootID) != bootIDLen {
		return false
	}
	if e.ID < 1 || e.ID > maxID || e.UptimeMs < 0 || e.UptimeMs > maxID {
		return false
	}
	if e.Title == "" || utf8.RuneCountInString(e.Title) > maxText || utf8.RuneCountInString(e.Source) > maxText {
		return false
	}
	switch e.Severity {
	case notify.SeverityError, notify.SeverityWarning, notify.SeverityInfo:
	default:
		return false
	}
	switch e.Category {
	case notify.CategoryDevice, notify.CategoryAudio, notify.CategoryStream, notify.CategorySystem, notify.CategoryConfig:
	default:
		return false
	}
	switch e.Kind {
	case notify.KindEvent, notify.KindOnset, notify.KindClear:
	default:
		return false
	}
	return true
}

// cause is what makes two entries tell the same story in different runs.
type cause struct {
	severity      notify.Severity
	category      notify.Category
	kind          notify.Kind
	title, source string
}

// causes is the set of causes in entries. Order and count are left out: they
// vary between runs that fail the same way, since devices open concurrently.
func causes(entries []Entry) map[cause]bool {
	out := make(map[cause]bool, len(entries))
	for i := range entries {
		e := &entries[i]
		out[cause{e.Severity, e.Category, e.Kind, e.Title, e.Source}] = true
	}
	return out
}

// shortRun returns what to save of a run that ends before its first timed save,
// given the entries of earlier runs: its newest entries (keep as in trim), or
// nothing when the
// short runs since the last longer one already include one like it, or are
// already as many as may be kept. A restart loop so leaves its first failures
// on record, and then neither displaces older events nor writes to the disk.
func shortRun(previous, run []Entry, keep func(e *Entry) bool) []Entry {
	run = trim(run, maxShortEntries, keep)
	run = slices.Clone(run[max(0, len(run)-maxShortEntries):])
	for i := range run {
		run[i].Short = true
	}
	story := causes(run)
	kept := 0
	for rest := previous; len(rest) > 0 && rest[len(rest)-1].Short; kept++ {
		start := len(rest) - 1
		for start > 0 && rest[start-1].BootID == rest[start].BootID {
			start--
		}
		if maps.Equal(causes(rest[start:]), story) {
			return nil
		}
		rest = rest[:start]
	}
	if kept >= maxShortRuns {
		return nil
	}
	return run
}

// trim drops the oldest entries over limit, except those keep names: the onset
// of a condition that is still active explains the entries after it. Only when
// keep names more than limit does the result exceed it.
func trim(entries []Entry, limit int, keep func(e *Entry) bool) []Entry {
	excess := len(entries) - limit
	if excess <= 0 {
		return entries
	}
	out := make([]Entry, 0, limit)
	for i := range entries {
		if excess > 0 && !keep(&entries[i]) {
			excess--
			continue
		}
		out = append(out, entries[i])
	}
	return out
}

// encode renders the newest entries that fit both limits, one JSON object per
// line, oldest first. The order is the slice's: it never sorts by time, since
// the clock of an appliance without an RTC can step between runs.
func encode(entries []Entry) []byte {
	if len(entries) > maxEntries {
		entries = entries[len(entries)-maxEntries:]
	}
	lines := make([][]byte, 0, len(entries))
	size := 0
	for i := range slices.Backward(entries) {
		line, err := json.Marshal(&entries[i])
		if err != nil {
			continue // a year JSON cannot carry; the other entries still save
		}
		if size += len(line) + 1; size > maxFileBytes {
			break
		}
		lines = append(lines, line)
	}
	out := make([]byte, 0, min(size, maxFileBytes))
	for _, line := range slices.Backward(lines) {
		out = append(out, line...)
		out = append(out, '\n')
	}
	return out
}

// decode parses a saved file, skipping (and counting) every line that is not a
// valid entry, so damage costs only the lines it hit. Entries of current, the
// running boot, are left out without counting: the center still has them. The
// entries of one boot come out together and in ascending id order, as encode
// wrote them; a line that breaks that is skipped too.
func decode(data []byte, current string) (entries []Entry, skipped int) {
	seen := map[string]bool{}
	var boot string
	var last uint64
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var e Entry
		if err := json.Unmarshal(line, &e); err != nil || !e.valid() {
			skipped++
			continue
		}
		if e.BootID == current {
			continue
		}
		if e.BootID == boot {
			if e.ID <= last {
				skipped++
				continue
			}
		} else if seen[e.BootID] {
			skipped++
			continue
		}
		boot, last = e.BootID, e.ID
		seen[boot] = true
		entries = append(entries, e)
	}
	if len(entries) > maxEntries {
		entries = slices.Clone(entries[len(entries)-maxEntries:])
	}
	return entries, skipped
}

// retryText words how often a failed file operation is tried again.
func retryText(d time.Duration) string {
	return fmt.Sprintf("retrying every %d minutes", int(d/time.Minute))
}
