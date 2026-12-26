package mgmtserver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tphakala/birdnet-go-remote-mic/internal/auth"
	"github.com/tphakala/birdnet-go-remote-mic/internal/config"
	"github.com/tphakala/birdnet-go-remote-mic/internal/history"
	"github.com/tphakala/birdnet-go-remote-mic/internal/mgmtapi"
	"github.com/tphakala/birdnet-go-remote-mic/internal/monitor"
	"github.com/tphakala/birdnet-go-remote-mic/internal/notify"
)

// testAuthToken2 is a second valid token (16 unreserved chars), for a rotation
// that differs from testAuthToken.
const testAuthToken2 = "z4Wq8nB1cV6xM0jH"

// findNotification returns the first entry in ns (a snapshot's notifications) matching category, kind and
// title, or nil. The emitter tests wire a real *notify.Center as the notifier and
// read it back, so they exercise the same idempotency the production wiring does.
func findNotification(ns []notify.Notification, category notify.Category, kind notify.Kind, title string) *notify.Notification {
	for i := range ns {
		n := &ns[i]
		if n.Category == category && n.Kind == kind && n.Title == title {
			return n
		}
	}
	return nil
}

// patchDiscovery sends a discovery-only patch, which reaches the reloader without
// touching the auth token.
func patchDiscovery(t *testing.T, s *Server, enabled bool) {
	t.Helper()
	if _, err := s.PatchConfig(context.Background(), mgmtapi.PatchConfigRequestObject{
		Body: &mgmtapi.ConfigPatch{Discovery: &mgmtapi.DiscoverySettings{Enabled: new(enabled)}},
	}); err != nil {
		t.Fatalf("PatchConfig: %v", err)
	}
}

func TestPatchConfigReloadFailureEmitsReloadFailedAndRestartRequired(t *testing.T) {
	store, _ := tokenStore(t, "")
	center := notify.NewCenter()
	failing := func(context.Context, config.Config) error { return errors.New("shutting down") }
	s := New(&fakeProvider{}, WithConfigStore(store), WithReloader(failing), WithNotifier(center))

	patchDiscovery(t, s, false)

	snap := center.Snapshot()
	if findNotification(snap.Notifications, notify.CategoryConfig, notify.KindEvent, "Config reload failed") == nil {
		t.Error("a failed reload must publish a config reload-failed event")
	}
	restart := findNotification(snap.Notifications, notify.CategoryConfig, notify.KindOnset, "Restart required")
	if restart == nil {
		t.Fatal("a failed reload must raise a restart-required onset")
	}
	if restart.Severity != notify.SeverityWarning {
		t.Errorf("restart-required severity = %q, want warning", restart.Severity)
	}
	if restart.Key != configRestartKey {
		t.Errorf("restart-required key = %q, want %q", restart.Key, configRestartKey)
	}
	if got := center.Active(); len(got) != 1 || got[0].Key != configRestartKey {
		t.Errorf("active = %+v, want the restart condition only", got)
	}
}

func TestPatchConfigNoReloaderEmitsRestartRequiredOnly(t *testing.T) {
	store, _ := tokenStore(t, "")
	center := notify.NewCenter()
	// No reloader: the change is persisted but cannot be hot-applied, so a restart
	// is required, but there is no reload failure to report.
	s := New(&fakeProvider{}, WithConfigStore(store), WithNotifier(center))

	patchDiscovery(t, s, false)

	snap := center.Snapshot()
	if findNotification(snap.Notifications, notify.CategoryConfig, notify.KindEvent, "Config reload failed") != nil {
		t.Error("without a reloader there is no reload failure to report")
	}
	if findNotification(snap.Notifications, notify.CategoryConfig, notify.KindOnset, "Restart required") == nil {
		t.Error("a persisted change with no reloader must raise a restart-required onset")
	}
}

func TestPatchConfigReloadCancellationEmitsNothing(t *testing.T) {
	store, _ := tokenStore(t, "")
	center := notify.NewCenter()
	// A canceled request context is an indeterminate outcome (the PATCH client
	// disconnected): the run loop may have applied the change, so no reload-failed
	// event or restart-required condition should be raised.
	canceled := func(context.Context, config.Config) error { return context.Canceled }
	s := New(&fakeProvider{}, WithConfigStore(store), WithReloader(canceled), WithNotifier(center))

	patchDiscovery(t, s, false)

	snap := center.Snapshot()
	if findNotification(snap.Notifications, notify.CategoryConfig, notify.KindEvent, "Config reload failed") != nil {
		t.Error("a canceled request must not publish a reload-failed event")
	}
	if findNotification(snap.Notifications, notify.CategoryConfig, notify.KindOnset, "Restart required") != nil {
		t.Error("a canceled request must not raise a restart-required onset")
	}
	if got := len(center.Active()); got != 0 {
		t.Errorf("active conditions = %d, want 0", got)
	}
}

func TestPatchConfigSuccessfulReloadResolvesRestartRequired(t *testing.T) {
	store, _ := tokenStore(t, "")
	center := notify.NewCenter()
	failNext := true
	reloader := func(context.Context, config.Config) error {
		if failNext {
			return errors.New("shutting down")
		}
		return nil
	}
	s := New(&fakeProvider{}, WithConfigStore(store), WithReloader(reloader), WithNotifier(center))

	// First patch cannot hot-apply: the restart-required condition is raised.
	patchDiscovery(t, s, false)
	if findNotification(center.Snapshot().Notifications, notify.CategoryConfig, notify.KindOnset, "Restart required") == nil {
		t.Fatal("a failed reload must raise a restart-required onset")
	}
	if got := len(center.Active()); got != 1 {
		t.Fatalf("active conditions = %d, want 1", got)
	}

	// A later patch hot-applies successfully, so the running pipeline matches the
	// persisted config again and the restart-required condition is retracted.
	failNext = false
	patchDiscovery(t, s, true)
	if got := len(center.Active()); got != 0 {
		t.Fatalf("after a successful reload, active = %d, want the restart condition resolved", got)
	}
	ns := center.Snapshot().Notifications
	if len(ns) == 0 || ns[len(ns)-1].Kind != notify.KindClear {
		t.Errorf("expected the last entry to clear the restart condition, got %+v", ns)
	}
}

func TestPatchConfigSuccessfulReloadEmitsNoRestart(t *testing.T) {
	store, _ := tokenStore(t, "")
	center := notify.NewCenter()
	ok := func(context.Context, config.Config) error { return nil }
	s := New(&fakeProvider{}, WithConfigStore(store), WithReloader(ok), WithNotifier(center))

	patchDiscovery(t, s, false)

	snap := center.Snapshot()
	if findNotification(snap.Notifications, notify.CategoryConfig, notify.KindOnset, "Restart required") != nil {
		t.Error("a successful hot reload must not raise a restart-required onset")
	}
	if findNotification(snap.Notifications, notify.CategoryConfig, notify.KindEvent, "Config reload failed") != nil {
		t.Error("a successful hot reload must not report a reload failure")
	}
	if got := len(center.Active()); got != 0 {
		t.Errorf("active conditions = %d, want 0", got)
	}
}

func TestPatchConfigAuthEnableEmitsAuthChanged(t *testing.T) {
	store, _ := tokenStore(t, "")
	guard := auth.NewGuard("")
	center := notify.NewCenter()
	ok := func(context.Context, config.Config) error { return nil }
	s := New(&fakeProvider{}, WithConfigStore(store), WithAuth(guard), WithReloader(ok), WithNotifier(center))

	patchAuth(t, s, new(testAuthToken))

	n := findNotification(center.Snapshot().Notifications, notify.CategoryConfig, notify.KindEvent, "Access control changed")
	if n == nil {
		t.Fatal("enabling the token must publish an auth-changed event")
	}
	if n.Severity != notify.SeverityInfo {
		t.Errorf("auth-changed severity = %q, want info", n.Severity)
	}
	if !strings.Contains(n.Message, "enabled") {
		t.Errorf("auth-changed message = %q, want it to mention the token was enabled", n.Message)
	}
}

func TestPatchConfigAuthRotateEmitsAuthChanged(t *testing.T) {
	store, _ := tokenStore(t, testAuthToken)
	guard := auth.NewGuard(testAuthToken)
	center := notify.NewCenter()
	ok := func(context.Context, config.Config) error { return nil }
	s := New(&fakeProvider{}, WithConfigStore(store), WithAuth(guard), WithReloader(ok), WithNotifier(center))

	patchAuth(t, s, new(testAuthToken2))

	n := findNotification(center.Snapshot().Notifications, notify.CategoryConfig, notify.KindEvent, "Access control changed")
	if n == nil {
		t.Fatal("rotating the token must publish an auth-changed event")
	}
	if !strings.Contains(n.Message, "rotated") {
		t.Errorf("auth-changed message = %q, want it to mention the token was rotated", n.Message)
	}
}

func TestPatchConfigAuthDisableEmitsAuthChanged(t *testing.T) {
	store, _ := tokenStore(t, testAuthToken)
	guard := auth.NewGuard(testAuthToken)
	center := notify.NewCenter()
	ok := func(context.Context, config.Config) error { return nil }
	s := New(&fakeProvider{}, WithConfigStore(store), WithAuth(guard), WithReloader(ok), WithNotifier(center))

	patchAuth(t, s, new(""))

	n := findNotification(center.Snapshot().Notifications, notify.CategoryConfig, notify.KindEvent, "Access control changed")
	if n == nil {
		t.Fatal("disabling the token must publish an auth-changed event")
	}
	if !strings.Contains(n.Message, "disabled") {
		t.Errorf("auth-changed message = %q, want it to mention the token was disabled", n.Message)
	}
}

func TestPatchConfigUnchangedTokenEmitsNoAuthChanged(t *testing.T) {
	store, _ := tokenStore(t, testAuthToken)
	guard := auth.NewGuard(testAuthToken)
	center := notify.NewCenter()
	ok := func(context.Context, config.Config) error { return nil }
	s := New(&fakeProvider{}, WithConfigStore(store), WithAuth(guard), WithReloader(ok), WithNotifier(center))

	// Re-applying the same token does not advance the guard generation.
	genBefore := guard.Generation()
	patchAuth(t, s, new(testAuthToken))

	if got := guard.Generation(); got != genBefore {
		t.Errorf("generation advanced from %d to %d on an unchanged token", genBefore, got)
	}
	if findNotification(center.Snapshot().Notifications, notify.CategoryConfig, notify.KindEvent, "Access control changed") != nil {
		t.Error("re-applying the same token must not publish an auth-changed event")
	}
}

func TestPostSystemRestartEmitsRestartRequested(t *testing.T) {
	center := notify.NewCenter()
	s := New(&fakeProvider{}, WithRestart(func() {}), WithNotifier(center))

	resp, err := s.PostSystemRestart(context.Background(), mgmtapi.PostSystemRestartRequestObject{})
	if err != nil {
		t.Fatalf("PostSystemRestart: %v", err)
	}
	if _, ok := resp.(mgmtapi.PostSystemRestart202JSONResponse); !ok {
		t.Fatalf("response type %T, want 202", resp)
	}
	if findNotification(center.Snapshot().Notifications, notify.CategorySystem, notify.KindEvent, "Restart requested") == nil {
		t.Error("a restart request must publish a restart-requested event")
	}
}

// TestPatchConfigHistory pins that notifications.history reads as a definite
// boolean, is saved as given (an explicit false is what deletes the file, so it
// must not collapse to absent), and is left alone by a patch without it.
func TestPatchConfigHistory(t *testing.T) {
	store, _ := tokenStore(t, "")
	s := New(&fakeProvider{}, WithConfigStore(store))
	patch := func(n *mgmtapi.NotificationSettings) mgmtapi.PatchConfig200JSONResponse {
		t.Helper()
		resp, err := s.PatchConfig(t.Context(), mgmtapi.PatchConfigRequestObject{Body: &mgmtapi.ConfigPatch{Notifications: n}})
		if err != nil {
			t.Fatalf("PatchConfig: %v", err)
		}
		ok, is := resp.(mgmtapi.PatchConfig200JSONResponse)
		if !is {
			t.Fatalf("PatchConfig returned %T, want 200", resp)
		}
		return ok
	}
	unrelated := &mgmtapi.NotificationSettings{Enabled: new(true)}
	if got := patch(unrelated).Config.Notifications.History; got == nil || *got {
		t.Errorf("history = %v by default, want false", got)
	}
	if cfg := store.Config(); cfg.Notifications.History != nil {
		t.Error("an unrelated patch set history")
	}
	for _, want := range []bool{true, false} {
		patch(&mgmtapi.NotificationSettings{History: new(want)})
		if got := patch(unrelated).Config.Notifications.History; got == nil || *got != want {
			t.Errorf("history = %v, want %t", got, want)
		}
		if cfg := store.Config(); cfg.Notifications.History == nil || *cfg.Notifications.History != want {
			t.Errorf("stored history = %v, want an explicit %t", cfg.Notifications.History, want)
		}
	}
}

// TestPatchConfigHistoryWaitsForTheRemoval pins that history cannot be saved as
// on while the entries of an earlier turning off are still on disk, since a
// restart would then bring them back, and that turning it off reaches the store
// even when the client gives up during the reload.
func TestPatchConfigHistoryWaitsForTheRemoval(t *testing.T) {
	store, _ := tokenStore(t, "")
	hist := &fakeHistory{}
	gone := func(context.Context, config.Config) error { return context.Canceled }
	s := New(&fakeProvider{}, WithConfigStore(store), WithHistory(hist), WithReloader(gone))
	patch := func(n *mgmtapi.NotificationSettings) mgmtapi.PatchConfigResponseObject {
		t.Helper()
		resp, err := s.PatchConfig(t.Context(), mgmtapi.PatchConfigRequestObject{Body: &mgmtapi.ConfigPatch{Notifications: n}})
		if err != nil {
			t.Fatalf("PatchConfig: %v", err)
		}
		return resp
	}
	patch(&mgmtapi.NotificationSettings{History: new(false)})
	if len(hist.set) != 1 || hist.set[0] == nil || *hist.set[0] {
		t.Fatalf("the store was given %v, want one explicit false", hist.set)
	}

	hist.removing = true
	resp := patch(&mgmtapi.NotificationSettings{History: new(true)})
	if got, ok := resp.(mgmtapi.PatchConfig422ApplicationProblemPlusJSONResponse); !ok {
		t.Errorf("PatchConfig returned %T, want 422", resp)
	} else if got.Errors == nil || (*got.Errors)[0].Field != "notifications.history" {
		t.Errorf("errors = %+v, want notifications.history named", got.Errors)
	}
	if h := store.Config().Notifications.History; h == nil || *h || len(hist.set) != 1 {
		t.Errorf("stored history = %v, store given %d settings, want false and 1", h, len(hist.set))
	}
	if resp := patch(&mgmtapi.NotificationSettings{Enabled: new(true)}); !isPatched(resp) {
		t.Errorf("an unrelated patch returned %T, want 200", resp)
	}

	hist.removing = false
	if resp := patch(&mgmtapi.NotificationSettings{History: new(true)}); !isPatched(resp) {
		t.Errorf("after the removal PatchConfig returned %T, want 200", resp)
	}
	hist.removing = true // from a hand edit; history that is on already stays on
	if resp := patch(&mgmtapi.NotificationSettings{History: new(true)}); !isPatched(resp) {
		t.Errorf("repeating on returned %T, want 200", resp)
	}
}

func isPatched(resp mgmtapi.PatchConfigResponseObject) bool {
	_, ok := resp.(mgmtapi.PatchConfig200JSONResponse)
	return ok
}

// TestPatchConfigHistoryIgnoresALateReload: the clients give up, so the reload
// of an earlier save (a patch or a device change, both with history on) ends
// after a later patch turned it off, and that one's own reload never runs.
// Nothing may be recorded from then on.
func TestPatchConfigHistoryIgnoresALateReload(t *testing.T) {
	for late, name := range []string{"patch", "device change"} {
		t.Run(name, func(t *testing.T) {
			store, _ := tokenStore(t, "")
			center := notify.NewCenter()
			path := filepath.Join(t.TempDir(), "events.jsonl")
			hist := history.New(path, true, center, nil)
			var reloads []config.Config
			gone := func(_ context.Context, cfg config.Config) error {
				reloads = append(reloads, cfg)
				return context.Canceled
			}
			s := New(&fakeProvider{}, WithConfigStore(store), WithHistory(hist), WithReloader(gone))
			patch := func(on bool) {
				t.Helper()
				resp, err := s.PatchConfig(t.Context(), mgmtapi.PatchConfigRequestObject{Body: &mgmtapi.ConfigPatch{
					Notifications: &mgmtapi.NotificationSettings{History: new(on)},
				}})
				if err != nil || !isPatched(resp) {
					t.Fatalf("PatchConfig = %T, %v, want 200", resp, err)
				}
			}
			patch(true)
			resp, err := s.DeleteDevice(t.Context(), mgmtapi.DeleteDeviceRequestObject{Name: devGarden})
			if _, ok := resp.(mgmtapi.DeleteDevice204Response); err != nil || !ok {
				t.Fatalf("DeleteDevice = %T, %v, want 204", resp, err)
			}
			patch(false)
			if len(reloads) != 3 {
				t.Fatalf("got %d reloads, want one for each save", len(reloads))
			}
			// The run loop ends a reload by applying the config to every monitor.
			if m, ok := any(hist).(monitor.Monitors); ok {
				m.Apply(new(monitor.SettingsFrom(&reloads[late])))
			}
			center.Publish(notify.Notification{Severity: notify.SeverityInfo, Category: notify.CategorySystem, Kind: notify.KindEvent, Title: "after off"})
			hist.Close() // waits for the store to act on all of the above
			if _, on := hist.Previous(); on {
				t.Error("the late reload turned history back on")
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a file of saved events exists after turning off (%v)", err)
			}
			if h := store.Config().Notifications.History; h == nil || *h {
				t.Errorf("stored history = %v, want an explicit false", h)
			}
		})
	}
}
