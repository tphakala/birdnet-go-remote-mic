//go:build linux

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tphakala/birdnet-go-remote-mic/internal/config"
	"github.com/tphakala/birdnet-go-remote-mic/internal/history"
	"github.com/tphakala/birdnet-go-remote-mic/internal/notify"
)

// TestStartHistory pins when a run may use the history file, and that it lies
// in the state directory, the only place besides the config directory the
// installed unit can write.
func TestStartHistory(t *testing.T) {
	tests := []struct {
		name     string
		mgmt     bool
		locked   bool
		setting  *bool
		wantFile bool
	}{
		{"on", true, true, new(true), true},
		{"not set", true, true, nil, false},
		{"off", true, true, new(false), false},
		{"no management API", false, true, new(true), false},
		{"no run lock", true, false, new(true), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state, conf := t.TempDir(), t.TempDir()
			cfg := config.Config{Management: config.Management{Enabled: new(tt.mgmt), CertDir: state}}
			cfg.Notifications.History = tt.setting
			center := notify.NewCenter()
			center.Publish(notify.Started("test"))
			hist := startHistory(&cfg, filepath.Join(conf, "config.yaml"), center, tt.locked)
			if got, want := hist != nil, tt.mgmt && tt.locked; got != want {
				t.Errorf("a store = %t, want %t", got, want)
			}
			if got, want := len(center.Active()) == 1, !tt.locked; got != want {
				t.Errorf("a warning that nothing is saved = %t, want %t", got, want)
			}
			hist.Close()
			_, err := os.Stat(filepath.Join(state, history.FileName))
			if got := err == nil; got != tt.wantFile {
				t.Errorf("saved file present = %t (%v), want %t", got, err, tt.wantFile)
			}
		})
	}
}
