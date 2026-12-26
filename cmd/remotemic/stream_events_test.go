//go:build linux

package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tphakala/birdnet-go-remote-mic/internal/notify"
	"github.com/tphakala/birdnet-go-remote-mic/internal/rtspserver"
)

const (
	opPublish = "publish"
	opOnset   = "onset"
	opClear   = "clear"
	opResolve = "resolve"

	titleConnected = "Client connected"

	evPath   = "/stream"
	evHostA  = "10.0.0.9"
	evRemote = evHostA + ":41000"
	evHostB  = "10.0.0.20"
)

// recordedNote is one publish the adapter made, captured by recordedPub.
type recordedNote struct {
	op  string // opPublish | opOnset | opClear | opResolve
	key string
	n   notify.Notification
}

// recordedPub is a notify.Publisher that records every call, so a test can
// assert both what was published and, by their absence, what was suppressed. Its
// Onset and Clear always report success, matching a fresh key transitioning. It
// is mutex-guarded so the Run sweep test can drive it from Run's goroutine while
// the test polls; the single-threaded tests are unaffected.
type recordedPub struct {
	mu    sync.Mutex
	notes []recordedNote
}

//nolint:gocritic // Notification by value is the Publisher contract; the fake must match the interface signature.
func (p *recordedPub) Publish(n notify.Notification) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.notes = append(p.notes, recordedNote{op: opPublish, n: n})
}

//nolint:gocritic // Notification by value is the Publisher contract; the fake must match the interface signature.
func (p *recordedPub) Onset(n notify.Notification) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.notes = append(p.notes, recordedNote{op: opOnset, key: n.Key, n: n})
	return true
}

//nolint:gocritic // Notification by value is the Publisher contract; the fake must match the interface signature.
func (p *recordedPub) Clear(key string, n notify.Notification) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.notes = append(p.notes, recordedNote{op: opClear, key: key, n: n})
	return true
}

func (p *recordedPub) Resolve(key, reason string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.notes = append(p.notes, recordedNote{op: opResolve, key: key})
	return true
}

// countTitles tallies notes with the given op whose Title matches.
func (p *recordedPub) countTitles(op, title string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for i := range p.notes {
		if p.notes[i].op == op && p.notes[i].n.Title == title {
			n++
		}
	}
	return n
}

// lastByOp returns a copy of the last recorded note with the given op, or nil.
func (p *recordedPub) lastByOp(op string) *recordedNote {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range slices.Backward(p.notes) {
		if p.notes[i].op == op {
			cp := p.notes[i]
			return &cp
		}
	}
	return nil
}

func TestStreamEventsNormalConnectDisconnect(t *testing.T) {
	pub := &recordedPub{}
	se := newStreamEvents(pub, func() time.Time { return time.Unix(0, 0) })

	se.ClientConnected(evPath, evRemote)
	se.ClientDisconnected(evPath, evRemote, rtspserver.DisconnectTeardown)

	if len(pub.notes) != 2 {
		t.Fatalf("published %d notes, want 2: %+v", len(pub.notes), pub.notes)
	}
	first := pub.notes[0]
	if first.op != opPublish || first.n.Title != titleConnected {
		t.Errorf("first note = %+v, want a client-connected publish", first)
	}
	if first.n.Category != notify.CategoryStream || first.n.Severity != notify.SeverityInfo || first.n.Kind != notify.KindEvent {
		t.Errorf("connect note = %+v, want info/stream/event", first.n)
	}
	if want := evPath + " from " + evRemote; first.n.Source != want {
		t.Errorf("connect source = %q, want %q", first.n.Source, want)
	}
	// Subject is what the saved history keeps, so it must not name the client.
	for i := range pub.notes {
		if got := pub.notes[i].n.Subject; got != evPath {
			t.Errorf("note %d subject = %q, want %q", i, got, evPath)
		}
	}
	second := pub.notes[1]
	if second.op != opPublish || second.n.Title != "Client disconnected" || second.n.Kind != notify.KindEvent {
		t.Errorf("second note = %+v, want a client-disconnected event publish", second)
	}
	if !strings.Contains(second.n.Message, "disconnected") {
		t.Errorf("teardown disconnect message = %q, want it to say the client disconnected", second.n.Message)
	}
}

// TestStreamEventsReadErrorDisconnect covers a dropped connection reported while
// the path is not flapping, and constructs the adapter with a nil clock so the
// time.Now default is exercised.
func TestStreamEventsReadErrorDisconnect(t *testing.T) {
	pub := &recordedPub{}
	se := newStreamEvents(pub, nil)

	se.ClientConnected(evPath, evRemote)
	se.ClientDisconnected(evPath, evRemote, rtspserver.DisconnectReadError)

	last := pub.lastByOp(opPublish)
	if last == nil || last.n.Title != "Client disconnected" {
		t.Fatalf("last publish = %+v, want a client-disconnected publish", last)
	}
	if !strings.Contains(last.n.Message, "connection was lost") {
		t.Errorf("read-error disconnect message = %q, want it to mention the lost connection", last.n.Message)
	}
}

func TestStreamEventsEvictionAlwaysPublished(t *testing.T) {
	pub := &recordedPub{}
	now := time.Unix(0, 0)
	se := newStreamEvents(pub, func() time.Time { return now })

	// Drive the path into a flap so normal disconnects are suppressed.
	for range flapMax + 1 {
		se.ClientConnected(evPath, evRemote)
		now = now.Add(time.Second)
	}
	before := len(pub.notes)

	// A normal disconnect is suppressed while flapping.
	se.ClientDisconnected(evPath, evRemote, rtspserver.DisconnectReadError)
	if len(pub.notes) != before {
		t.Errorf("a normal disconnect published %d notes while flapping, want 0", len(pub.notes)-before)
	}

	// An eviction is published even while flapping: a token rotation is deliberate.
	se.ClientDisconnected(evPath, evRemote, rtspserver.DisconnectEvicted)
	if len(pub.notes) != before+1 {
		t.Fatalf("an eviction published %d notes while flapping, want 1", len(pub.notes)-before)
	}
	last := pub.notes[len(pub.notes)-1]
	if last.op != opPublish || last.n.Title != "Client evicted" || last.n.Category != notify.CategoryStream || last.n.Kind != notify.KindEvent {
		t.Errorf("eviction note = %+v, want a client-evicted stream event publish", last)
	}
}

func TestStreamEventsFlapOnsetSuppressesInfos(t *testing.T) {
	pub := &recordedPub{}
	now := time.Unix(0, 0)
	se := newStreamEvents(pub, func() time.Time { return now })

	// Four connects inside the window: the first three are reported, the fourth
	// crosses the flapMax threshold and raises one warning instead.
	for range flapMax + 1 {
		se.ClientConnected(evPath, evRemote)
		now = now.Add(time.Second)
	}
	if got := pub.countTitles(opPublish, titleConnected); got != 3 {
		t.Errorf("client-connected infos = %d, want 3 before the flap onset suppresses", got)
	}
	if got := pub.countTitles(opOnset, "Client reconnecting repeatedly"); got != 1 {
		t.Errorf("flap onsets = %d, want 1", got)
	}
	onset := pub.lastByOp(opOnset)
	if onset == nil {
		t.Fatal("no flap onset was published")
	}
	if onset.key != streamFlapKey(flapIDOf(evPath, evRemote)) {
		t.Errorf("flap onset key = %q, want %q", onset.key, streamFlapKey(flapIDOf(evPath, evRemote)))
	}
	if onset.n.Severity != notify.SeverityWarning || onset.n.Category != notify.CategoryStream {
		t.Errorf("flap onset = %+v, want warning/stream", onset.n)
	}

	// A further reconnect while flapping is suppressed entirely.
	before := len(pub.notes)
	se.ClientConnected(evPath, evRemote)
	if len(pub.notes) != before {
		t.Errorf("a reconnect while flapping published %d notes, want 0", len(pub.notes)-before)
	}
}

func TestStreamEventsFlapClearsAfterQuiet(t *testing.T) {
	pub := &recordedPub{}
	now := time.Unix(0, 0)
	se := newStreamEvents(pub, func() time.Time { return now })

	for range flapMax + 1 {
		se.ClientConnected(evPath, evRemote)
		now = now.Add(time.Second)
	}
	// Quiet longer than flapQuiet, then a reconnect: the flap clears and this
	// connect is reported as a fresh session.
	now = now.Add(flapQuiet + time.Second)
	se.ClientConnected(evPath, evRemote)

	if got := pub.countTitles(opClear, "Client stopped reconnecting"); got != 1 {
		t.Errorf("flap clears = %d, want 1", got)
	}
	last := pub.notes[len(pub.notes)-1]
	if last.op != opPublish || last.n.Title != titleConnected {
		t.Errorf("note after the clear = %+v, want a fresh client-connected publish", last)
	}
	// The clear must carry the same key as the onset so the two pair.
	clearNote := pub.lastByOp(opClear)
	if clearNote == nil || clearNote.key != streamFlapKey(flapIDOf(evPath, evRemote)) {
		t.Fatalf("clear = %+v, want key %q", clearNote, streamFlapKey(flapIDOf(evPath, evRemote)))
	}
}

// TestStreamEventsSweepClearsSettledFlap covers the flap-clear fix: a client that
// stops reconnecting (settles into a steady connection or gives up) sends no
// further connect, so Flap.Event never clears the warning. The periodic sweep
// ages it out once the quiet window elapses, and drops the path.
func TestStreamEventsSweepClearsSettledFlap(t *testing.T) {
	pub := &recordedPub{}
	now := time.Unix(0, 0)
	se := newStreamEvents(pub, func() time.Time { return now })

	for range flapMax + 1 {
		se.ClientConnected(evPath, evRemote)
		now = now.Add(time.Second)
	}
	// A sweep before the quiet window elapses does nothing.
	se.sweep(now)
	if got := pub.countTitles(opClear, "Client stopped reconnecting"); got != 0 {
		t.Fatalf("premature sweep clear = %d, want 0", got)
	}
	// After the quiet window with no reconnect, the sweep clears the warning.
	now = now.Add(flapQuiet + time.Second)
	se.sweep(now)
	if got := pub.countTitles(opClear, "Client stopped reconnecting"); got != 1 {
		t.Fatalf("sweep clear = %d, want 1", got)
	}
	clearNote := pub.lastByOp(opClear)
	if clearNote == nil || clearNote.key != streamFlapKey(flapIDOf(evPath, evRemote)) {
		t.Fatalf("sweep clear = %+v, want key %q", clearNote, streamFlapKey(flapIDOf(evPath, evRemote)))
	}
	// The now-idle path is pruned so the map does not retain it.
	if len(se.paths) != 0 {
		t.Errorf("path not pruned after sweep clear: paths = %d, want 0", len(se.paths))
	}
}

// TestStreamEventsSweepPrunesIdlePaths proves the sweep drops a path whose flap
// detector has gone idle (its window aged out) even though it never flapped, so a
// removed device does not leave an entry behind.
func TestStreamEventsSweepPrunesIdlePaths(t *testing.T) {
	pub := &recordedPub{}
	now := time.Unix(0, 0)
	se := newStreamEvents(pub, func() time.Time { return now })

	se.ClientConnected(evPath, evRemote) // one connect: a partial window, no flap
	if len(se.paths) != 1 {
		t.Fatalf("paths = %d, want 1 after a connect", len(se.paths))
	}
	// Sweeping while the window is still live keeps the path.
	se.sweep(now)
	if len(se.paths) != 1 {
		t.Fatalf("path pruned too early: paths = %d, want 1", len(se.paths))
	}
	// Once the window has aged out the idle path is pruned, and nothing is cleared
	// (it never flapped).
	now = now.Add(flapWindow + time.Second)
	se.sweep(now)
	if len(se.paths) != 0 {
		t.Errorf("idle path not pruned: paths = %d, want 0", len(se.paths))
	}
	if got := pub.countTitles(opClear, "Client stopped reconnecting"); got != 0 {
		t.Errorf("a never-flapped path published %d clears, want 0", got)
	}
}

// TestStreamEventsRunSweepsSettledFlap drives the periodic Run loop end to end: a
// settled flap is cleared by the sweep on a tick, and the loop stops on cancel.
func TestStreamEventsRunSweepsSettledFlap(t *testing.T) {
	pub := &recordedPub{}
	var mu sync.Mutex
	cur := time.Unix(0, 0)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return cur }
	advance := func(d time.Duration) { mu.Lock(); cur = cur.Add(d); mu.Unlock() }

	se := newStreamEvents(pub, clock)
	se.sweepInterval = 5 * time.Millisecond

	// Onset a flap synchronously (no Run goroutine yet), then let the quiet window
	// pass with no further connect so the sweep will clear it.
	for range flapMax + 1 {
		se.ClientConnected(evPath, evRemote)
		advance(time.Second)
	}
	advance(flapQuiet + time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { se.Run(ctx); close(done) }()

	deadline := time.Now().Add(2 * time.Second)
	for pub.countTitles(opClear, "Client stopped reconnecting") == 0 {
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("Run did not sweep the settled flap")
		}
		time.Sleep(2 * time.Millisecond)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop on cancel")
	}
}

// TestStreamEventsPathsAreIndependent proves two paths keep separate flap state:
// flapping one does not suppress the other's infos.
func TestStreamEventsPathsAreIndependent(t *testing.T) {
	pub := &recordedPub{}
	now := time.Unix(0, 0)
	se := newStreamEvents(pub, func() time.Time { return now })

	for range flapMax + 1 {
		se.ClientConnected("/a", evRemote)
		now = now.Add(time.Second)
	}
	// /a is flapping now; /b is untouched, so its connect is reported normally.
	se.ClientConnected("/b", evRemote)
	found := false
	for i := range pub.notes {
		e := &pub.notes[i]
		if e.op == opPublish && e.n.Title == titleConnected && e.n.Source == "/b from "+evRemote {
			found = true
		}
	}
	if !found {
		t.Error("a connect on an unrelated path was suppressed by another path's flap")
	}
}

// TestStreamEventsHostsFlapIndependently pins that two hosts connecting to one
// path in turn do not add up to a flap, while one host reconnecting rapidly
// does.
func TestStreamEventsHostsFlapIndependently(t *testing.T) {
	pub := &recordedPub{}
	now := time.Unix(0, 0)
	se := newStreamEvents(pub, func() time.Time { return now })
	hostA, hostB := evRemote, evHostB+":52000"

	// Six connects on the path inside the window, three per host: over the
	// threshold for the path as a whole, under it for each host.
	for range flapMax {
		for _, remote := range []string{hostA, hostB} {
			se.ClientConnected(evPath, remote)
			now = now.Add(time.Second)
		}
	}
	if got := pub.countTitles(opOnset, "Client reconnecting repeatedly"); got != 0 {
		t.Fatalf("flap onsets = %d after two hosts connected in turn, want 0", got)
	}
	if got := pub.countTitles(opPublish, titleConnected); got != 2*flapMax {
		t.Errorf("client-connected infos = %d, want %d", got, 2*flapMax)
	}

	// One more from host A crosses its own threshold.
	se.ClientConnected(evPath, hostA)
	onset := pub.lastByOp(opOnset)
	if onset == nil {
		t.Fatal("host A reconnecting rapidly raised no flap warning")
	}
	// The key is compared with a literal, not with streamFlapKey, so a key that
	// dropped the host would fail here.
	if want := "stream:/stream:10.0.0.9:flap"; onset.key != want {
		t.Errorf("onset key = %q, want %q", onset.key, want)
	}
	if want := evPath + " from " + evHostA; onset.n.Source != want {
		t.Errorf("onset source = %q, want %q", onset.n.Source, want)
	}
	if onset.n.Subject != evPath {
		t.Errorf("onset subject = %q, want %q", onset.n.Subject, evPath)
	}
	if !strings.Contains(onset.n.Message, evHostA) || !strings.Contains(onset.n.Message, evPath) {
		t.Errorf("onset message %q does not name the host and the path", onset.n.Message)
	}

	// A third host is not flapping, so its connect and disconnect are still
	// reported while host A's are suppressed.
	hostC := "10.0.0.30:53000"
	connects := pub.countTitles(opPublish, titleConnected)
	se.ClientConnected(evPath, hostC)
	se.ClientDisconnected(evPath, hostC, rtspserver.DisconnectTeardown)
	se.ClientDisconnected(evPath, hostA, rtspserver.DisconnectTeardown)
	if got := pub.countTitles(opPublish, titleConnected); got != connects+1 {
		t.Errorf("host C connect while host A flaps: infos = %d, want %d", got, connects+1)
	}
	if got := pub.countTitles(opPublish, "Client disconnected"); got != 1 {
		t.Errorf("disconnect infos = %d, want 1: only host C's, not flapping host A's", got)
	}
}

// TestStreamEventsOneHostSettlingKeepsAnothersWarning pins that a flap clear is
// per host: when one host settles, the other host's warning stays raised.
func TestStreamEventsOneHostSettlingKeepsAnothersWarning(t *testing.T) {
	pub := &recordedPub{}
	now := time.Unix(0, 0)
	se := newStreamEvents(pub, func() time.Time { return now })
	hostA, hostB := evRemote, evHostB+":52000"

	for range flapMax + 1 {
		se.ClientConnected(evPath, hostA)
		se.ClientConnected(evPath, hostB)
		now = now.Add(time.Second)
	}
	if got := pub.countTitles(opOnset, "Client reconnecting repeatedly"); got != 2 {
		t.Fatalf("flap onsets = %d, want one per host", got)
	}
	// Each host has a condition key of its own: with one shared key, one host's
	// clear would resolve the other's warning.
	const keyA, keyB = "stream:/stream:10.0.0.9:flap", "stream:/stream:10.0.0.20:flap"
	var onsetKeys []string
	for i := range pub.notes {
		if pub.notes[i].op == opOnset {
			onsetKeys = append(onsetKeys, pub.notes[i].key)
		}
	}
	if !slices.Equal(onsetKeys, []string{keyA, keyB}) {
		t.Fatalf("onset keys = %q, want %q", onsetKeys, []string{keyA, keyB})
	}

	// Host B keeps reconnecting (silently, while flapping) so its quiet window
	// restarts; host A goes quiet for longer than flapQuiet.
	now = now.Add(flapQuiet - time.Minute)
	se.ClientConnected(evPath, hostB)
	now = now.Add(2 * time.Minute)
	se.sweep(now)

	cleared := pub.lastByOp(opClear)
	if cleared == nil {
		t.Fatal("host A's warning was not cleared after it went quiet")
	}
	if cleared.key != keyA {
		t.Errorf("cleared %q, want %q", cleared.key, keyA)
	}
	if got := pub.countTitles(opClear, "Client stopped reconnecting"); got != 1 {
		t.Errorf("flap clears = %d, want 1: host B is still reconnecting", got)
	}
	se.mu.Lock()
	defer se.mu.Unlock()
	if !se.paths[flapID{path: evPath, host: evHostB}].Active() {
		t.Error("host B's flap warning was cleared along with host A's")
	}
}

// TestFlapIDOf pins how a remote address becomes a detector id: the host
// without its port, IPv6 brackets stripped, and an address that does not split
// (no port, or empty) kept whole, with the path carried through unchanged.
func TestFlapIDOf(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, remote, wantHost string
	}{
		{"ipv4 with port", evRemote, evHostA},
		{"ipv6 with port", "[fe80::1]:41000", "fe80::1"},
		{"host without port", evHostA, evHostA},
		{"empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			want := flapID{path: evPath, host: tt.wantHost}
			if got := flapIDOf(evPath, tt.remote); got != want {
				t.Errorf("flapIDOf(%q, %q) = %+v, want %+v", evPath, tt.remote, got, want)
			}
		})
	}
}

// TestStreamEventsAcceptFailure pins that a streak of failed accepts raises one
// warning, that a sweep clears it only once acceptQuiet has passed since the last
// failure, with no client needed, that the next streak raises it again, and that
// each of these logs one line.
func TestStreamEventsAcceptFailure(t *testing.T) {
	// Not parallel: it swaps the process-wide log output.
	out := captureLog(t)
	pub := &recordedPub{}
	now := time.Unix(0, 0)
	se := newStreamEvents(pub, func() time.Time { return now })
	errAccept := errors.New("accept: too many open files")
	check := func(when string, want ...string) {
		t.Helper()
		got := make([]string, 0, len(pub.notes))
		for _, n := range pub.notes {
			if n.key != acceptFailingKey {
				t.Errorf("%s: got key %q, want %q", when, n.key, acceptFailingKey)
			}
			got = append(got, n.op)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s: got %v, want %v", when, got, want)
		}
		if lines := strings.Count(out.String(), "rtsp: "); lines != len(want) {
			t.Errorf("%s: got %d log lines, want %d:\n%s", when, lines, len(want), out)
		}
	}

	for range 4 {
		se.AcceptFailed(errAccept)
		now = now.Add(acceptQuiet - time.Second)
		se.sweep(now)
	}
	check("failures less than acceptQuiet apart", opOnset)
	if msg := pub.notes[0].n.Message; !strings.Contains(msg, errAccept.Error()) {
		t.Errorf("onset message = %q, want it to name the cause %q", msg, errAccept)
	}
	now = now.Add(time.Second)
	se.sweep(now)
	check("acceptQuiet after the last failure", opOnset, opClear)
	se.sweep(now.Add(flapSweepInterval))
	check("a sweep later", opOnset, opClear)
	if msg := pub.notes[1].n.Message; !strings.Contains(msg, acceptQuiet.String()) {
		t.Errorf("clear message = %q, want it to say how long no accept has failed (%v)", msg, acceptQuiet)
	}
	se.AcceptFailed(errAccept)
	check("the next streak", opOnset, opClear, opOnset)
}
