// Package monitor holds the condition monitors behind the notification center
// and the settings seam that feeds them from configuration: the immutable
// Settings value, the SettingsFrom builder that derives it from a config, the
// Monitors interface the appliance calls on every reload, the audio Signal
// monitor, and the Host health monitor.
package monitor

import (
	"time"

	"github.com/tphakala/birdnet-go-remote-mic/internal/config"
)

// Settings is an immutable snapshot of the notification thresholds and the
// per-device quiet-alert opt-out. A monitor holds it in an atomic pointer and
// reads it once per evaluation tick, so a hot reload swaps the whole value
// rather than restarting the monitor goroutine.
type Settings struct {
	// Enabled reports whether the condition monitors run. When false the
	// monitors resolve their active conditions and stop evaluating; the discrete
	// emitters (device failures, client and config events) keep publishing.
	Enabled bool
	// Audio and Host carry the thresholds from the config's notifications block.
	// Their fields are pointers; SettingsFrom is called with a defaulted config,
	// so every threshold pointer is non-nil and safe to dereference.
	Audio config.AudioAlerts
	Host  config.HostAlerts
	// QuietAlert maps a device name to whether its very-quiet audio condition is
	// armed (the per-device quiet_alert flag, default on). A device missing from
	// the map is treated as armed by the signal monitor.
	QuietAlert map[string]bool
	// UpdateCheck reports whether the periodic release check runs (the
	// updates.check flag, default on). It is independent of Enabled: the
	// check's result is surfaced in the system view as well as the bell.
	UpdateCheck bool
	// History is the notifications.history flag as configured: whether the
	// event history is saved to disk, with nil (unset) told apart from false,
	// which also removes what was saved. It is independent of Enabled.
	History *bool
}

// SettingsFrom builds a Settings from cfg: the materialized notifications block,
// a quiet-alert entry for every configured device, and the updates.check and
// notifications.history flags. It reads the config but
// never retains a reference to it, so the returned value is safe to hand across
// goroutines.
func SettingsFrom(cfg *config.Config) Settings {
	qa := make(map[string]bool, len(cfg.Devices))
	for i := range cfg.Devices {
		qa[cfg.Devices[i].Name] = cfg.Devices[i].QuietAlertEnabled()
	}
	var hist *bool
	if h := cfg.Notifications.History; h != nil {
		hist = new(*h)
	}
	return Settings{
		History:     hist,
		Enabled:     cfg.NotificationsEnabled(),
		Audio:       cfg.Notifications.Audio,
		Host:        cfg.Notifications.Host,
		QuietAlert:  qa,
		UpdateCheck: cfg.UpdateCheckEnabled(),
	}
}

// Monitors is the appliance's handle to the running condition monitors. The
// reconcile calls Apply at the end of every reload so a threshold or opt-out
// change re-arms the monitors in place, without restarting any device. A nil
// Monitors is a no-op, so the appliance can run before any monitor exists.
type Monitors interface {
	Apply(s *Settings)
}

// Group fans Apply out to several monitors, so the appliance holds the signal
// and host monitors behind its single Monitors handle. Untyped-nil members are
// skipped; never store a typed-nil monitor, whose Apply would run on a nil
// receiver and panic.
type Group []Monitors

// Apply forwards s to every non-nil monitor in the group.
func (g Group) Apply(s *Settings) {
	for _, m := range g {
		if m != nil {
			m.Apply(s)
		}
	}
}

// Wait blocks until every member that has a Done channel is done, or until
// timeout has passed for the whole group. Members without one (the signal
// monitor and the update manager stop on their context but are not waited for)
// are skipped. The appliance calls it after cancelling the monitors' context, so
// the last log lines a waited-for monitor owes are written before the process
// exits.
func (g Group) Wait(timeout time.Duration) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for _, m := range g {
		d, ok := m.(interface{ Done() <-chan struct{} })
		if !ok {
			continue
		}
		select {
		case <-d.Done():
		case <-timer.C:
			return
		}
	}
}
