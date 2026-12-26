//go:build linux

package main

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tphakala/birdnet-go-remote-mic/internal/config"
	"github.com/tphakala/birdnet-go-remote-mic/internal/history"
	"github.com/tphakala/birdnet-go-remote-mic/internal/notify"
	"github.com/tphakala/birdnet-go-remote-mic/internal/runlock"
)

// historyConfig is a config with the management API and the history set as given.
func historyConfig(mgmt bool, setting *bool, certDir string) *config.Config {
	cfg := &config.Config{Management: config.Management{Enabled: new(mgmt), CertDir: certDir}}
	cfg.Notifications.History = setting
	return cfg
}

// historyRun is one run of the appliance with the config at cfgPath, as far as
// its history goes. It returns the titles the run found saved, and leaves one of
// its own.
func historyRun(t *testing.T, cfgPath, certDir, title string, setting *bool) []string {
	t.Helper()
	center := notify.NewCenter()
	hist := startHistory(historyConfig(true, setting, certDir), runlock.PathFor(cfgPath), center, true)
	defer hist.Close()
	center.Publish(notify.Notification{Severity: notify.SeverityInfo, Category: notify.CategorySystem, Kind: notify.KindEvent, Title: title})
	previous, _ := hist.Previous()
	got := make([]string, 0, len(previous))
	for i := range previous {
		got = append(got, previous[i].Title)
	}
	return got
}

// TestStartHistory pins when a run may use the history file, and its name.
func TestStartHistory(t *testing.T) {
	tests := []struct {
		name     string
		mgmt     bool
		locked   bool
		setting  *bool
		wantFile bool
		wantWarn bool
	}{
		{"on", true, true, new(true), true, false},
		{"not set", true, true, nil, false, false},
		{"off", true, true, new(false), false, false},
		{"no management API", false, true, new(true), false, false},
		{"no run lock", true, false, new(true), false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			center := notify.NewCenter()
			center.Publish(notify.Started("test"))
			lockPath := runlock.PathFor(filepath.Join(dir, "config.yaml"))
			hist := startHistory(historyConfig(tt.mgmt, tt.setting, t.TempDir()), lockPath, center, tt.locked)
			hist.Close()
			if got := len(center.Active()) == 1; got != tt.wantWarn {
				t.Errorf("a warning that nothing is saved = %t, want %t", got, tt.wantWarn)
			}
			_, err = os.Stat(filepath.Join(dir, "config.yaml.events.jsonl"))
			if got := err == nil; got != tt.wantFile {
				t.Errorf("saved file present = %t (%v), want %t", got, err, tt.wantFile)
			}
		})
	}
}

// TestHistoryBelongsToOneConfig: configs that share a directory, a base name or
// a certificate directory have separate histories, one run after the other and
// at once, and turning one off leaves the others alone. So does a file from
// before the history was named after its config.
func TestHistoryBelongsToOneConfig(t *testing.T) {
	dir, other, certs := t.TempDir(), t.TempDir(), t.TempDir()
	a, b, sameName := filepath.Join(dir, "a.yaml"), filepath.Join(dir, "b.yaml"), filepath.Join(other, "a.yaml")
	unowned := make([]string, 0, 2)
	for _, d := range []string{dir, certs} {
		p := filepath.Join(d, "events.jsonl")
		if err := os.WriteFile(p, []byte("not ours\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		unowned = append(unowned, p)
	}
	for _, path := range []string{a, b, sameName} {
		if got := historyRun(t, path, certs, path, new(true)); len(got) != 0 {
			t.Errorf("the first run of %s found %q, want nothing", path, got)
		}
	}
	// All at once, then off in b only.
	open := make([]*history.Store, 0, 3)
	for _, path := range []string{a, b, sameName} {
		hist := startHistory(historyConfig(true, new(true), certs), runlock.PathFor(path), notify.NewCenter(), true)
		open = append(open, hist)
		if got, _ := hist.Previous(); len(got) != 1 || got[0].Title != path {
			t.Errorf("%s found %+v, want its own event", path, got)
		}
		if path == b {
			hist.Set(new(false))
		}
	}
	for _, hist := range open {
		hist.Close()
	}
	if got := historyRun(t, b, certs, b, new(true)); len(got) != 0 {
		t.Errorf("%s found %q after it was turned off, want nothing", b, got)
	}
	for _, path := range []string{a, sameName} {
		if got := historyRun(t, path, certs, path, new(true)); !slices.Equal(got, []string{path}) {
			t.Errorf("%s found %q after another config turned off, want its own event", path, got)
		}
	}
	for _, p := range unowned {
		if data, err := os.ReadFile(p); err != nil || string(data) != "not ours\n" {
			t.Errorf("%s = %q, %v, want it untouched", p, data, err)
		}
	}
}

// TestHistoryFollowsEverySpelling: a symlink, a relative path and a changed
// certificate directory all lead to the one history of a config, whether or not
// its file exists yet.
func TestHistoryFollowsEverySpelling(t *testing.T) {
	dir := t.TempDir()
	path, link := filepath.Join(dir, "config.yaml"), filepath.Join(t.TempDir(), "link.yaml")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	historyRun(t, link, "", "first", new(true)) // before the config exists
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, spelling := range []string{path, link, "config.yaml"} {
		if got := historyRun(t, spelling, t.TempDir(), "again", new(true)); !slices.Contains(got, "first") {
			t.Errorf("%s found %q, want the first run", spelling, got)
		}
	}
}

// TestHistoryFollowsAnEditedConfig: while the management API is down, the
// config file it reloads decides. One that disables the API stops the history
// and leaves its file alone, even with history off in the same edit.
func TestHistoryFollowsAnEditedConfig(t *testing.T) {
	occupied, err := net.Listen("tcp", testListenAny)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = occupied.Close() }()
	tests := []struct {
		name     string
		mgmt     bool
		setting  *bool
		wantFile bool
		wantOn   bool
	}{
		{"off", true, new(false), false, false},
		{"still on", true, new(true), true, true},
		{"API disabled", false, new(true), true, false},
		{"API disabled and off", false, new(false), true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, testCfgFile)
			historyRun(t, path, dir, "first", new(true))
			center := notify.NewCenter()
			startup := historyConfig(true, new(true), dir)
			hist := startHistory(startup, runlock.PathFor(path), center, true)
			edited := historyConfig(tt.mgmt, tt.setting, dir)
			edited.Management.Listen = occupied.Addr().String() // so the API stays down
			if err := config.Save(path, edited); err != nil {
				t.Fatal(err)
			}
			p := &mgmtParams{cfgPath: path, cfg: startup, storeCfg: startup, prov: newProvider(), center: center, history: hist}
			if _, err := reloadAndServe(t.Context(), p); err == nil {
				t.Fatal("the API came up, want it kept down")
			}
			if _, on := hist.Previous(); on != tt.wantOn {
				t.Errorf("history on = %t, want %t", on, tt.wantOn)
			}
			hist.Close()
			_, err := os.Stat(strings.TrimSuffix(runlock.PathFor(path), ".lock") + historySuffix)
			if got := err == nil; got != tt.wantFile {
				t.Errorf("saved file present = %t (%v), want %t", got, err, tt.wantFile)
			}
		})
	}
}

// TestHistorySettingCountsTheFlag: --management decides as the config does.
func TestHistorySettingCountsTheFlag(t *testing.T) {
	cfg := historyConfig(false, new(true), "")
	if got := historySetting(cfg); got != nil {
		t.Errorf("history = %t with the API disabled, want unset", *got)
	}
	applyServeOverrides(cfg, serveOverrides{management: true, set: map[string]bool{"management": true}})
	if got := historySetting(cfg); got == nil || !*got {
		t.Errorf("history = %v with --management, want true", got)
	}
}
