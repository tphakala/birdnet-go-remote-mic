package mgmtserver

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"sync"

	"github.com/tphakala/birdnet-go-remote-mic/internal/config"
	"github.com/tphakala/birdnet-go-remote-mic/internal/mgmtapi"
	"github.com/tphakala/birdnet-go-remote-mic/internal/notify"
)

// configRestartKey is the notification-center condition key for a persisted
// configuration change that could not be hot-applied and needs a restart. It has
// no matching clear: a restart empties the ring, so the condition simply does not
// return after the next boot.
const configRestartKey = "config:restart"

// ConfigStore reads and persists the appliance configuration for the config
// endpoints. When no store is mounted, GET and PATCH /config return 501. Its
// methods are called from HTTP handler goroutines and must be safe for
// concurrent use.
type ConfigStore interface {
	// Config returns the running configuration (defaults applied). The returned
	// value is the caller's own copy; mutating it does not affect the store.
	Config() config.Config
	// Update atomically applies mutate to a copy of the current configuration
	// and persists the result, so concurrent updates cannot race or interleave
	// a read-modify-write. If mutate returns an error nothing is persisted and
	// that error is returned unchanged (so a *config.ValidationError survives).
	Update(mutate func(config.Config) (config.Config, error)) error
}

// WithConfigStore mounts cs as the backing store for GET and PATCH /config.
// Without it those endpoints return 501.
func WithConfigStore(cs ConfigStore) Option {
	return func(s *Server) { s.configStore = cs }
}

// FileConfigStore is a ConfigStore backed by a YAML config file. It holds the
// running configuration in memory and persists every accepted update to disk.
type FileConfigStore struct {
	mu   sync.Mutex
	path string
	cfg  config.Config
}

// NewFileConfigStore returns a store seeded with cfg (already loaded and
// defaulted) that persists updates to path.
func NewFileConfigStore(path string, cfg *config.Config) *FileConfigStore {
	return &FileConfigStore{path: path, cfg: cfg.Clone()}
}

// Config returns a deep copy of the current configuration.
func (s *FileConfigStore) Config() config.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.Clone()
}

// Update runs mutate against a clone of the current config under the store lock,
// persists the result if mutate succeeds, then swaps in the new config. Passing
// a clone means a mutate that fails partway (for example after replacing the
// device list but before validation) cannot corrupt the retained config.
func (s *FileConfigStore) Update(mutate func(config.Config) (config.Config, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next, err := mutate(s.cfg.Clone())
	if err != nil {
		return err
	}
	if err := config.Save(s.path, &next); err != nil {
		return err
	}
	s.cfg = next.Clone()
	return nil
}

// GetConfig handles GET /config. Without a mounted store it reports 501.
func (s *Server) GetConfig(_ context.Context, _ mgmtapi.GetConfigRequestObject) (mgmtapi.GetConfigResponseObject, error) {
	if s.configStore == nil {
		return mgmtapi.GetConfigdefaultApplicationProblemPlusJSONResponse{
			StatusCode: http.StatusNotImplemented,
			Body:       problem(http.StatusNotImplemented, "not implemented", "reading configuration is not available"),
		}, nil
	}
	cur := s.configStore.Config()
	return mgmtapi.GetConfig200JSONResponse(configToWire(&cur)), nil
}

// Reloader applies a persisted configuration to the running appliance without a
// restart. It returns nil once the change has been reconciled into the live
// capture pipeline (individual devices that then fail to open surface through
// GET /devices, exactly as at startup, and are not reload errors). A non-nil
// error means the change could not be hot-applied at all (for example the
// appliance is shutting down); the configuration is still persisted, so a
// restart will pick it up.
type Reloader func(ctx context.Context, cfg config.Config) error

// WithReloader mounts fn so a persisted PATCH /config is applied to the running
// pipeline in place. With a reloader mounted, a successful patch reports
// restartRequired=false. Without one, the change is persisted but reported as
// restart-required.
func WithReloader(fn Reloader) Option {
	return func(s *Server) { s.reloader = fn }
}

// PatchConfig handles PATCH /config. Without a mounted store it reports 501.
// Only discovery, the access token, the notifications and updates blocks and
// the device list are patchable; an absent field is left unchanged, and a present devices array
// replaces the whole list, except that it may not add or change a file: device
// id (see checkFileSources): a violation is a 422.
// The merged configuration must validate as a whole. With a reloader mounted the
// change is applied to the running pipeline in place (restartRequired=false);
// without one it is persisted but takes effect only after a restart.
func (s *Server) PatchConfig(ctx context.Context, request mgmtapi.PatchConfigRequestObject) (mgmtapi.PatchConfigResponseObject, error) {
	if s.configStore == nil {
		return mgmtapi.PatchConfigdefaultApplicationProblemPlusJSONResponse{
			StatusCode: http.StatusNotImplemented,
			Body:       problem(http.StatusNotImplemented, "not implemented", "updating configuration is not available"),
		}, nil
	}
	patch := request.Body
	// An empty patch changes nothing: report the current config without
	// rewriting the file and without claiming a restart is pending.
	if patch == nil || (patch.Discovery == nil && patch.Auth == nil && patch.Notifications == nil && patch.Updates == nil && patch.Devices == nil) {
		cur := s.configStore.Config()
		return mgmtapi.PatchConfig200JSONResponse{
			Config:          configToWire(&cur),
			RestartRequired: false,
		}, nil
	}

	// Serialize the persist-then-reload sequence: without this, two concurrent
	// patches could persist in one order but reconcile in the other, leaving the
	// file and the running pipeline disagreeing.
	s.patchMu.Lock()
	defer s.patchMu.Unlock()

	err := s.configStore.Update(func(cur config.Config) (config.Config, error) {
		prev := cur.Clone() // the stored config, for validateWrite's length caps
		mergeBlocks(&cur, patch)
		if patch.Devices != nil {
			devs, derr := patchedDevices(cur.Devices, *patch.Devices)
			if derr != nil {
				return config.Config{}, derr
			}
			cur.Devices = devs
		}
		cur.ApplyDefaults()
		if verr := validateWrite(&cur, &prev); verr != nil {
			return config.Config{}, verr
		}
		if herr := s.checkHistory(&prev, &cur); herr != nil {
			return config.Config{}, herr
		}
		return cur, nil
	})
	if err != nil {
		if verr, ok := errors.AsType[*config.ValidationError](err); ok {
			return mgmtapi.PatchConfig422ApplicationProblemPlusJSONResponse(validationProblem(verr)), nil
		}
		return mgmtapi.PatchConfigdefaultApplicationProblemPlusJSONResponse{
			StatusCode: http.StatusInternalServerError,
			Body:       problem(http.StatusInternalServerError, "persist failed", err.Error()),
		}, nil
	}

	cur := s.configStore.Config()

	// Enforce the persisted token immediately, before the reload round trip.
	// Persistence and enforcement must not be separated: GET /config returns
	// the token, so a token that is stored and readable but not yet enforced
	// (or one whose reload below fails) would leave the API answering as if it
	// were still open access. Set is idempotent, so cmd's own reconcile guard
	// applying the same token again is harmless.
	//
	// The auth-changed notification is derived here, not in the reconcile: Set
	// advances the generation only on an actual token change, and this handler's
	// Set runs before the reconcile's idempotent one, so within a PATCH,
	// comparing the generation around this Set is the only place that can
	// observe the transition. (cmd's applyEdited, which applies a file edited
	// while the API was down, observes it around its reconcile instead.)
	if s.guard != nil {
		// Snapshot reads (enabled, generation) as one consistent atomic pair, so the
		// before/after comparison cannot tear across a concurrent token change. The
		// generation advances only on an actual token change, so an unchanged token
		// emits nothing.
		wasEnabled, genBefore := s.guard.Snapshot()
		s.guard.Set(cur.Auth.Token)
		nowEnabled, genAfter := s.guard.Snapshot()
		if genAfter != genBefore && s.notifier != nil {
			s.notifier.Publish(AuthChangedNotification(wasEnabled, nowEnabled))
		}
	}

	// The event history follows the saved setting here and not in the reload,
	// which may never run if its client gives up, or may still be applying an
	// older config. Under patchMu the last saved setting always wins.
	if s.history != nil {
		s.history.Set(cur.Notifications.History)
	}

	// With a reloader mounted, apply the persisted change to the running pipeline
	// in place. A reload error (not a per-device open failure, which surfaces via
	// GET /devices) means the change is persisted but not live, so fall back to
	// reporting that a restart is needed to apply it.
	restartRequired := true
	// reloadIndeterminate marks a reload error caused by the request being canceled
	// (the PATCH client disconnected) or timing out. The reload request is enqueued
	// before the wait, so the run loop may have applied the change anyway: the
	// outcome is unknown, and it is not a config defect. Such an error must not
	// raise a "reload failed" event or a "restart required" condition that a later,
	// still-connected client would read as a real fault. restartRequired still
	// reflects it in the (already-abandoned) response.
	reloadIndeterminate := false
	if s.reloader != nil {
		if err := s.reloader(ctx, cur); err != nil {
			log.Printf("mgmtserver: config persisted but hot reload failed: %v (a restart will apply it)", err)
			reloadIndeterminate = errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
			if s.notifier != nil && !reloadIndeterminate {
				s.notifier.Publish(notify.Notification{
					Severity: notify.SeverityError,
					Category: notify.CategoryConfig,
					Kind:     notify.KindEvent,
					Title:    "Config reload failed",
					Message:  "Configuration was saved but could not be applied live: " + err.Error() + "; a restart is needed to apply it",
				})
			}
		} else {
			restartRequired = false
			// The running pipeline now matches the persisted config, so clear any
			// restart-required condition an earlier failed hot reload raised.
			if s.notifier != nil {
				ClearRestartRequired(s.notifier)
			}
		}
	}
	// A change that could not be hot-applied (no reloader, or a genuine reload
	// failure, but not an indeterminate cancellation) leaves the running pipeline
	// out of sync with the persisted config until a restart. Onset is idempotent,
	// so repeated restart-needing patches raise the condition once.
	if restartRequired && !reloadIndeterminate && s.notifier != nil {
		s.notifier.Onset(notify.Notification{
			Severity: notify.SeverityWarning,
			Category: notify.CategoryConfig,
			Key:      configRestartKey,
			Title:    "Restart required",
			Message:  "A configuration change was saved but needs a restart to take effect",
		})
	}

	return mgmtapi.PatchConfig200JSONResponse{
		Config:          configToWire(&cur),
		RestartRequired: restartRequired,
	}, nil
}

// checkHistory refuses to turn the event history on while the entries of an
// earlier turning off are still to be deleted: saved as on, a restart before the
// deletion would bring them back.
func (s *Server) checkHistory(prev, next *config.Config) error {
	on := func(c *config.Config) bool { h := c.Notifications.History; return h != nil && *h }
	if s.history == nil || on(prev) || !on(next) || !s.history.Removing() {
		return nil
	}
	return &config.ValidationError{
		Field:  "notifications.history",
		Reason: "cannot be turned on yet: the events saved earlier are still being deleted; try again shortly, and see the notifications if this persists",
	}
}

// ClearRestartRequired ends the restart-required condition a failed hot reload
// raised, once a config was applied live so the running pipeline matches the
// persisted one. It is a normal condition end (the change applied), not a
// vanished subject, so Clear carries a specific message rather than Resolve's
// generic one. Clear is a no-op when the condition is not active. The appliance
// also calls it when it applies a config file edited while the API was down.
func ClearRestartRequired(p notify.Publisher) {
	p.Clear(configRestartKey, notify.Notification{
		Severity: notify.SeverityInfo,
		Title:    "Restart no longer required",
		Message:  "The configuration was applied live, so the pending restart is no longer needed.",
	})
}

// AuthChangedNotification builds the config.auth_changed event from the guard's
// enabled state before and after a token change. The generation moved, so the
// token is not unchanged: it was enabled (open to protected), disabled (protected
// to open), or rotated (a new token while it stayed protected). The appliance
// also publishes it when a config file edited while the API was down changes
// the token.
func AuthChangedNotification(wasEnabled, nowEnabled bool) notify.Notification {
	var msg string
	switch {
	case !wasEnabled && nowEnabled:
		msg = "Access token enabled; the RTSP stream and the management API now require it"
	case wasEnabled && !nowEnabled:
		msg = "Access token disabled; the RTSP stream and the management API are now open on the network"
	default:
		msg = "Access token rotated; streaming clients must reconnect with the new token"
	}
	return notify.Notification{
		Severity: notify.SeverityInfo,
		Category: notify.CategoryConfig,
		Kind:     notify.KindEvent,
		Title:    "Access control changed",
		Message:  msg,
	}
}

// validationProblem renders a *config.ValidationError as an RFC 9457
// ValidationProblem carrying the single offending field.
func validationProblem(verr *config.ValidationError) mgmtapi.ValidationProblem {
	return mgmtapi.ValidationProblem{
		Status: new(http.StatusUnprocessableEntity),
		Title:  new("invalid configuration"),
		Detail: new(verr.Error()),
		Errors: &[]struct {
			Field  string `json:"field"`
			Reason string `json:"reason"`
		}{
			{Field: verr.Field, Reason: verr.Reason},
		},
	}
}

// validateWrite validates a config the API is about to persist that may carry
// strings from the request: the file source guard (see checkFileSources), the
// full Validate, and the length caps on the strings the write introduces
// relative to prev, the stored config. Load does not apply the caps (see
// config.MaxNameLen), so an over-cap string already stored must not block an
// unrelated write such as a token rotation.
func validateWrite(c, prev *config.Config) error {
	if err := checkFileSources(prev.Devices, c.Devices); err != nil {
		return err
	}
	if err := c.Validate(); err != nil {
		return err
	}
	return c.ValidateLengths(prev)
}

// mergeBlocks applies the present settings blocks of a patch (discovery, the
// access token, notifications and updates) onto dst. The device list, which
// can fail to merge, is handled by the caller.
func mergeBlocks(dst *config.Config, patch *mgmtapi.ConfigPatch) {
	// A discovery block with no enabled field is a no-op: copying the patch's
	// nil pointer straight in would reset the flag, and a nil discovery flag
	// defaults ON, so discovery:{} would silently re-enable advertisement an
	// operator explicitly turned off. Copy a present value into fresh storage
	// so the persisted config never aliases the request body (parity with the
	// device and auth branches).
	if patch.Discovery != nil && patch.Discovery.Enabled != nil {
		v := *patch.Discovery.Enabled
		dst.Discovery.Enabled = &v
	}
	// An auth block with no token field is a no-op; an empty string clears
	// the token (open access), which Validate accepts.
	if patch.Auth != nil && patch.Auth.Token != nil {
		dst.Auth.Token = *patch.Auth.Token
	}
	// A notifications block merges field by field: only the present fields (and
	// present nested objects) change, so {"host":{"cpuPercent":95}} touches one
	// threshold and leaves the rest as stored. mergeNotifications preserves
	// presence, so the caller's ApplyDefaults fills only fields left absent while an
	// explicitly supplied out-of-range value is kept for Validate to reject.
	if patch.Notifications != nil {
		mergeNotifications(&dst.Notifications, patch.Notifications)
	}
	// An updates block with no check field is a no-op, like discovery.
	if patch.Updates != nil && patch.Updates.Check != nil {
		dst.Updates.Check = new(*patch.Updates.Check)
	}
}

// configToWire maps the appliance configuration to the generated wire type. The
// discovery and management "enabled" flags and updates.check are materialized
// to their effective boolean (all default on when absent) so the web UI sees a concrete value
// rather than a null it would have to reinterpret.
func configToWire(c *config.Config) mgmtapi.Config {
	devs := make([]mgmtapi.DeviceConfig, 0, len(c.Devices))
	for i := range c.Devices {
		devs = append(devs, deviceConfigToWire(&c.Devices[i]))
	}
	out := mgmtapi.Config{
		Listen:    c.Listen,
		Discovery: mgmtapi.DiscoverySettings{Enabled: new(c.DiscoveryEnabled())},
		Management: mgmtapi.ManagementSettings{
			Enabled: new(c.ManagementEnabled()),
		},
		// The token is materialized even when empty so the UI sees a definite
		// "open access" rather than a null it must reinterpret. Returning it to
		// an authenticated caller (who already holds it) is not an escalation, and
		// the Access Control card needs it to show what to paste into BirdNET-Go.
		Auth:          mgmtapi.AuthSettings{Token: new(c.Auth.Token)},
		Notifications: notificationsToWire(c),
		Updates:       mgmtapi.UpdateSettings{Check: new(c.UpdateCheckEnabled())},
		Devices:       devs,
	}
	if c.Management.Listen != "" {
		out.Management.Listen = new(c.Management.Listen)
	}
	if c.Management.CertDir != "" {
		out.Management.CertDir = new(c.Management.CertDir)
	}
	return out
}

// notificationsToWire maps the notifications block to the generated wire type,
// materializing every field (each flag to its effective boolean, each
// threshold to its stored value) so the web UI sees concrete values rather than
// nulls it must reinterpret. configToWire is only called on a config from the
// store, which is always defaulted, so every threshold pointer is non-nil; each
// is copied into fresh wire storage so the response never aliases the config.
func notificationsToWire(c *config.Config) mgmtapi.NotificationSettings {
	n := &c.Notifications
	return mgmtapi.NotificationSettings{
		Enabled: new(c.NotificationsEnabled()),
		History: new(c.HistoryEnabled()),
		Audio: &mgmtapi.AudioAlertSettings{
			QuietDbfs:         new(*n.Audio.QuietDbfs),
			QuietSeconds:      new(*n.Audio.QuietSeconds),
			ZeroSeconds:       new(*n.Audio.ZeroSeconds),
			ClipPercent:       new(*n.Audio.ClipPercent),
			ClipWindowSeconds: new(*n.Audio.ClipWindowSeconds),
		},
		Host: &mgmtapi.HostAlertSettings{
			CpuPercent:       new(*n.Host.CPUPercent),
			CpuClearPercent:  new(*n.Host.CPUClearPercent),
			TempCelsius:      new(*n.Host.TempCelsius),
			TempClearCelsius: new(*n.Host.TempClearCelsius),
			DiskPercent:      new(*n.Host.DiskPercent),
			DiskClearPercent: new(*n.Host.DiskClearPercent),
			MemFreePercent:   new(*n.Host.MemFreePercent),
			MemFreeMiB:       new(*n.Host.MemFreeMiB),
		},
	}
}

// mergeNotifications applies the present fields of a notifications patch onto the
// current config block, leaving absent fields (and absent nested objects)
// unchanged. Every wire field is optional (a pointer), so a partial patch merges
// only what it carries. A present value is copied into fresh storage (so the
// config never aliases the request body) and its presence is preserved: an
// explicitly supplied out-of-range value such as 0 is kept rather than treated
// as unset, so ApplyDefaults leaves it and Validate rejects it with a 422.
func mergeNotifications(dst *config.Notifications, p *mgmtapi.NotificationSettings) {
	if p.Enabled != nil {
		v := *p.Enabled
		dst.Enabled = &v
	}
	if p.History != nil {
		dst.History = new(*p.History)
	}
	if a := p.Audio; a != nil {
		if a.QuietDbfs != nil {
			dst.Audio.QuietDbfs = new(*a.QuietDbfs)
		}
		if a.QuietSeconds != nil {
			dst.Audio.QuietSeconds = new(*a.QuietSeconds)
		}
		if a.ZeroSeconds != nil {
			dst.Audio.ZeroSeconds = new(*a.ZeroSeconds)
		}
		if a.ClipPercent != nil {
			dst.Audio.ClipPercent = new(*a.ClipPercent)
		}
		if a.ClipWindowSeconds != nil {
			dst.Audio.ClipWindowSeconds = new(*a.ClipWindowSeconds)
		}
	}
	if h := p.Host; h != nil {
		if h.CpuPercent != nil {
			dst.Host.CPUPercent = new(*h.CpuPercent)
		}
		if h.CpuClearPercent != nil {
			dst.Host.CPUClearPercent = new(*h.CpuClearPercent)
		}
		if h.TempCelsius != nil {
			dst.Host.TempCelsius = new(*h.TempCelsius)
		}
		if h.TempClearCelsius != nil {
			dst.Host.TempClearCelsius = new(*h.TempClearCelsius)
		}
		if h.DiskPercent != nil {
			dst.Host.DiskPercent = new(*h.DiskPercent)
		}
		if h.DiskClearPercent != nil {
			dst.Host.DiskClearPercent = new(*h.DiskClearPercent)
		}
		if h.MemFreePercent != nil {
			dst.Host.MemFreePercent = new(*h.MemFreePercent)
		}
		if h.MemFreeMiB != nil {
			dst.Host.MemFreeMiB = new(*h.MemFreeMiB)
		}
	}
}

// deviceConfigToWire maps one configured device to the generated wire type. The
// flat path/mode/channels/opus fields mirror the device's first stream so a
// client that predates fan-out still sees a usable single-stream device; every
// stream is also carried in the streams array.
func deviceConfigToWire(d *config.Device) mgmtapi.DeviceConfig {
	out := mgmtapi.DeviceConfig{
		Name:   d.Name,
		Device: d.Device,
		Format: mgmtapi.DeviceConfigFormat(d.Format),
		Rate:   d.Rate,
	}
	if flat, ok := firstStream(d); ok {
		out.Path, out.Mode, out.Channels, out.Opus = flat.Path, flat.Mode, flat.Channels, flat.Opus
	}
	streams := make([]mgmtapi.StreamConfig, 0, len(d.Streams))
	for i := range d.Streams {
		streams = append(streams, streamConfigToWire(&d.Streams[i]))
	}
	out.Streams = &streams
	// Materialize the default-on Enabled and QuietAlert flags to concrete booleans
	// so the web UI sees definite values rather than nulls it must reinterpret.
	out.Enabled = new(d.IsEnabled())
	out.QuietAlert = new(d.QuietAlertEnabled())
	return out
}

// streamConfigToWire maps one configured stream to the generated wire type.
func streamConfigToWire(s *config.Stream) mgmtapi.StreamConfig {
	out := mgmtapi.StreamConfig{
		Path:     s.Path,
		Mode:     mapMode(s.Mode),
		Channels: s.Channels,
	}
	if s.Mode == config.ModeOpus {
		out.Opus = &mgmtapi.OpusSettings{Bitrate: new(s.Opus.Bitrate)}
	}
	return out
}

// wireDeviceToConfig maps one device from a config patch back to the appliance
// type. A body carrying streams is authoritative; a body omitting streams
// defines a single stream from the flat path/mode/channels/opus fields (today's
// semantics for a client that predates fan-out). Missing fields become zero
// values; config.Validate rejects them with a per-field reason, which surfaces
// as a 422.
func wireDeviceToConfig(d *mgmtapi.DeviceConfig) config.Device {
	out := config.Device{
		Name:   d.Name,
		Device: d.Device,
		Format: string(d.Format),
		Rate:   d.Rate,
	}
	if d.Streams != nil {
		out.Streams = make([]config.Stream, 0, len(*d.Streams))
		for i := range *d.Streams {
			out.Streams = append(out.Streams, wireStreamToConfig(&(*d.Streams)[i]))
		}
	} else {
		out.Streams = []config.Stream{wireFlatToStream(d)}
	}
	// An absent enabled flag leaves the device enabled (the default); a present
	// one is copied into fresh storage so the persisted config does not alias the
	// request body.
	if d.Enabled != nil {
		v := *d.Enabled
		out.Enabled = &v
	}
	// QuietAlert follows the same rule as Enabled: absent defaults on, a present
	// value is copied into fresh storage rather than aliasing the request body.
	if d.QuietAlert != nil {
		v := *d.QuietAlert
		out.QuietAlert = &v
	}
	return out
}

// patchedDevices maps a wire device list to the appliance device list that
// replaces cur. A wire entry that omits streams defines a single stream from its
// flat fields; that is rejected when it would silently collapse an existing
// multi-stream device, so a client that predates fan-out cannot drop streams it
// cannot see. The existing device is looked up by BOTH its name and its device
// id. A name match that is multi-stream rejects the entry. An id match that is
// multi-stream rejects it too, unless the patch still lists that device under
// its own name: then its own entry is the one checked (a flat one is rejected,
// one with streams keeps them), so a legitimate id swap between a single-stream
// and a multi-stream device drops no stream and is accepted. Together these
// catch a rename (it keeps the id), a rebind (it keeps the name), and a name
// rotation (one device's name paired with another's id, the other left out),
// where checking only one identifier would leave the mirror bypass open. When
// both matches are multi-stream the name match is reported, since the name is
// the device's identity everywhere else (the reload plan, the runtime records,
// notifications). A wire entry that carries streams is authoritative and may
// legitimately reduce the count.
func patchedDevices(cur []config.Device, wire []mgmtapi.DeviceConfig) ([]config.Device, error) {
	devs := make([]config.Device, 0, len(wire))
	for i := range wire {
		wd := &wire[i]
		if wd.Streams == nil {
			var collapse *config.Device
			if byName, ok := deviceByName(cur, wd.Name); ok && len(byName.Streams) > 1 {
				collapse = byName
			} else if byID, ok := deviceByID(cur, wd.Device); ok && len(byID.Streams) > 1 && !wireHasName(wire, byID.Name) {
				collapse = byID
			}
			if collapse != nil {
				return nil, &config.ValidationError{
					Field:  fmt.Sprintf("devices[%d].streams", i),
					Reason: fmt.Sprintf("device %q has %d streams; include streams to update it", collapse.Name, len(collapse.Streams)),
				}
			}
		}
		devs = append(devs, wireDeviceToConfig(wd))
	}
	return devs, nil
}

// checkFileSources keeps file sources out of the management API: a file: id
// makes the appliance read a path, so only the config file may name one. next
// may carry a file id only when the stored config already has it, and a device
// that keeps its name may change its id only when neither the old nor the new
// id is virtual. A list that carries the stored file devices unchanged passes.
// An entry whose name another entry carries is left to Validate, which refuses
// the duplicate name. It never touches the filesystem, so the answer reveals
// nothing about a path.
func checkFileSources(stored, next []config.Device) error {
	for i := range next {
		// A name used twice is for Validate to report as a duplicate name; the
		// stored device that name matches is not being retargeted.
		if nameRepeated(next, i) {
			continue
		}
		id := next[i].Device
		_, known := deviceByID(stored, id)
		added := config.IsVirtualID(id) && !known
		old, sameName := deviceByName(stored, next[i].Name)
		retargeted := sameName && old.Device != id && (config.IsVirtualID(old.Device) || config.IsVirtualID(id))
		if added || retargeted {
			return &config.ValidationError{
				Field:  fmt.Sprintf("devices[%d].device", i),
				Reason: "file sources are set in the config file only; the management API cannot add or change one",
			}
		}
	}
	return nil
}

// nameRepeated reports whether another entry of devs carries devs[i]'s name.
func nameRepeated(devs []config.Device, i int) bool {
	for j := range devs {
		if j != i && devs[j].Name == devs[i].Name {
			return true
		}
	}
	return false
}

// deviceByID returns a pointer to the device with the given device id in devs,
// if present. The collapse guard also matches by id (unchanged by a rename), so
// a flat patch cannot slip a collapse past it by changing one identifier.
func deviceByID(devs []config.Device, id string) (*config.Device, bool) {
	for i := range devs {
		if devs[i].Device == id {
			return &devs[i], true
		}
	}
	return nil, false
}

// wireHasName reports whether the patch lists a device named name.
func wireHasName(wire []mgmtapi.DeviceConfig, name string) bool {
	return slices.ContainsFunc(wire, func(d mgmtapi.DeviceConfig) bool { return d.Name == name })
}

// deviceByName returns a pointer to the device named name in devs, if present.
// The collapse guard also matches by name, so rebinding a multi-stream device to
// other hardware in a flat patch, which keeps the name, is still caught.
func deviceByName(devs []config.Device, name string) (*config.Device, bool) {
	for i := range devs {
		if devs[i].Name == name {
			return &devs[i], true
		}
	}
	return nil, false
}

// wireStreamToConfig maps one stream from a config patch back to the appliance
// type, cloning the channel selection into fresh storage so the persisted config
// does not alias the request body.
func wireStreamToConfig(s *mgmtapi.StreamConfig) config.Stream {
	out := config.Stream{
		Path:     s.Path,
		Mode:     config.Mode(s.Mode),
		Channels: slices.Clone(s.Channels),
	}
	if s.Opus != nil && s.Opus.Bitrate != nil {
		out.Opus.Bitrate = *s.Opus.Bitrate
	}
	return out
}

// wireFlatToStream builds the single stream implied by a device patch that omits
// the streams array, from its flat path/mode/channels/opus fields.
func wireFlatToStream(d *mgmtapi.DeviceConfig) config.Stream {
	out := config.Stream{
		Path:     d.Path,
		Mode:     config.Mode(d.Mode),
		Channels: slices.Clone(d.Channels),
	}
	if d.Opus != nil && d.Opus.Bitrate != nil {
		out.Opus.Bitrate = *d.Opus.Bitrate
	}
	return out
}
