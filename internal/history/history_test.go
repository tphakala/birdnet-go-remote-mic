package history

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/birdnet-go-remote-mic/internal/notify"
)

const (
	bootA = "aaaaaaaaaaaaaaaa"
	bootB = "bbbbbbbbbbbbbbbb"
	bootC = "cccccccccccccccc"

	titleTest  = "Test event"
	nameGarden = "garden"
	pathGarden = "/garden"
	// clientSource is the Source of a client event, address included.
	clientSource = "/garden from 10.1.2.3:5555"
)

func entry(boot string, id uint64) Entry {
	return Entry{
		ID: id, BootID: boot, Time: time.Unix(1_700_000_000, 0).UTC(), UptimeMs: 1000,
		Severity: notify.SeverityInfo, Category: notify.CategorySystem, Kind: notify.KindEvent,
		Title: titleTest,
	}
}

// ids renders entries as "a1 a2 b1" for comparison.
func ids(entries []Entry) string {
	out := make([]string, 0, len(entries))
	for i := range entries {
		out = append(out, fmt.Sprintf("%s%d", entries[i].BootID[:1], entries[i].ID))
	}
	return strings.Join(out, " ")
}

func TestEntryOfKeepsOnlyTheAllowlist(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		n    notify.Notification
		want string
	}{
		{"device", notify.Notification{Category: notify.CategoryDevice, Source: nameGarden}, nameGarden},
		{"client", notify.Notification{Category: notify.CategoryStream, Source: clientSource, Subject: pathGarden}, pathGarden},
		{"stream entry without a subject", notify.Notification{Category: notify.CategoryStream, Source: clientSource}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.n.Title, tt.n.Message, tt.n.Key = titleTest, "client at 10.1.2.3 read /etc/x", "stream:/garden:10.1.2.3:flap"
			e := entryOf(&tt.n)
			if e.Source != tt.want {
				t.Errorf("source = %q, want %q", e.Source, tt.want)
			}
			line, err := json.Marshal(&e)
			if err != nil {
				t.Fatal(err)
			}
			for _, leak := range []string{"10.1.2.3", "/etc/x", "message", "key"} {
				if bytes.Contains(line, []byte(leak)) {
					t.Errorf("saved line holds %q: %s", leak, line)
				}
			}
		})
	}
}

func TestEntryOfClipsLongText(t *testing.T) {
	t.Parallel()
	n := notify.Notification{Category: notify.CategoryDevice, Title: strings.Repeat("ä", 200), Source: strings.Repeat("ö", 200)}
	e := entryOf(&n)
	if want := strings.Repeat("ä", maxText); e.Title != want {
		t.Errorf("title has %d bytes, want %d", len(e.Title), len(want))
	}
	if want := strings.Repeat("ö", maxText); e.Source != want {
		t.Errorf("source has %d bytes, want %d", len(e.Source), len(want))
	}
}

func TestEncodeDecodeRoundTripKeepsOrder(t *testing.T) {
	t.Parallel()
	in := []Entry{entry(bootA, 1), entry(bootA, 2), entry(bootB, 1)}
	// The clock stepped back between the runs; the order must not follow it.
	in[2].Time = in[0].Time.Add(-24 * time.Hour)
	out, skipped := decode(encode(in), bootC)
	if skipped != 0 {
		t.Errorf("skipped = %d, want 0", skipped)
	}
	if got := ids(out); got != "a1 a2 b1" {
		t.Errorf("entries = %q, want a1 a2 b1", got)
	}
	if out[2] != in[2] {
		t.Errorf("entry = %+v, want %+v", out[2], in[2])
	}
}

func TestEncodeLimits(t *testing.T) {
	t.Parallel()
	for _, n := range []int{maxEntries - 1, maxEntries, maxEntries + 1} {
		in := make([]Entry, 0, n)
		for i := range n {
			in = append(in, entry(bootA, uint64(i+1)))
		}
		out, _ := decode(encode(in), bootC)
		if want := min(n, maxEntries); len(out) != want {
			t.Fatalf("%d entries in, %d out, want %d", n, len(out), want)
		}
		if last := out[len(out)-1].ID; last != uint64(n) {
			t.Errorf("newest id = %d, want %d", last, n)
		}
	}

	// Long text reaches the byte ceiling before the count.
	in := make([]Entry, 0, maxEntries)
	for i := range maxEntries {
		e := entry(bootA, uint64(i+1))
		e.Title, e.Source = strings.Repeat("<", maxText), strings.Repeat("<", maxText)
		in = append(in, e)
	}
	data := encode(in)
	if len(data) > maxFileBytes {
		t.Errorf("file = %d bytes, want at most %d", len(data), maxFileBytes)
	}
	out, skipped := decode(data, bootC)
	if len(out) == 0 || len(out) >= maxEntries || skipped != 0 {
		t.Fatalf("got %d entries, %d skipped, want some dropped whole", len(out), skipped)
	}
	if last := out[len(out)-1].ID; last != maxEntries {
		t.Errorf("newest id = %d, want %d", last, maxEntries)
	}
}

func TestEncodeSkipsAnEntryJSONCannotCarry(t *testing.T) {
	t.Parallel()
	bad := entry(bootA, 2)
	bad.Time = time.Date(12000, 1, 1, 0, 0, 0, 0, time.UTC)
	out, _ := decode(encode([]Entry{entry(bootA, 1), bad, entry(bootA, 3)}), bootC)
	if got := ids(out); got != "a1 a3" {
		t.Errorf("entries = %q, want a1 a3", got)
	}
}

func TestDecodeSkipsBadLines(t *testing.T) {
	t.Parallel()
	line := func(mutate func(e *Entry)) string {
		e := entry(bootB, 1)
		mutate(&e)
		b, err := json.Marshal(&e)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	bad := map[string]string{
		"not JSON":         "garbage",
		"truncated":        line(func(*Entry) {})[:40],
		"NUL bytes":        "\x00\x00\x00",
		"id zero":          line(func(e *Entry) { e.ID = 0 }),
		"id too large":     line(func(e *Entry) { e.ID = maxID + 1 }),
		"negative uptime":  line(func(e *Entry) { e.UptimeMs = -1 }),
		"boot id":          line(func(e *Entry) { e.BootID = "../../etc" }),
		"severity":         line(func(e *Entry) { e.Severity = "fatal" }),
		"category":         line(func(e *Entry) { e.Category = "" }),
		"kind":             line(func(e *Entry) { e.Kind = "x" }),
		"no title":         line(func(e *Entry) { e.Title = "" }),
		"huge title":       line(func(e *Entry) { e.Title = strings.Repeat("x", maxText+1) }),
		"huge source":      line(func(e *Entry) { e.Source = strings.Repeat("x", maxText+1) }),
		"repeated entry":   line(func(e *Entry) { e.BootID, e.ID = bootA, 1 }),
		"ids out of order": line(func(e *Entry) { e.BootID, e.ID = bootA, 0 }),
	}
	first, last := string(encode([]Entry{entry(bootA, 1)})), string(encode([]Entry{entry(bootA, 2)}))
	for name, text := range bad {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out, skipped := decode([]byte(first+text+"\n\n"+last), bootC)
			if got := ids(out); got != "a1 a2" || skipped != 1 {
				t.Errorf("entries = %q, skipped %d, want a1 a2 and 1", got, skipped)
			}
		})
	}
}

func TestDecodeKeepsEachBootTogether(t *testing.T) {
	t.Parallel()
	data := encode([]Entry{entry(bootA, 1), entry(bootB, 1), entry(bootA, 2), entry(bootB, 2)})
	out, skipped := decode(data, bootC)
	if got := ids(out); got != "a1 b1 b2" || skipped != 1 {
		t.Errorf("entries = %q, skipped %d, want a1 b1 b2 and 1", got, skipped)
	}
}

func TestDecodeLeavesOutTheRunningBoot(t *testing.T) {
	t.Parallel()
	out, skipped := decode(encode([]Entry{entry(bootA, 1), entry(bootB, 1)}), bootB)
	if got := ids(out); got != "a1" || skipped != 0 {
		t.Errorf("entries = %q, skipped %d, want a1 and 0", got, skipped)
	}
}
