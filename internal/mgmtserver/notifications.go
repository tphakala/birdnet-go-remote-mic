package mgmtserver

import (
	"context"
	"net/http"
	"reflect"

	"github.com/tphakala/birdnet-go-remote-mic/internal/history"
	"github.com/tphakala/birdnet-go-remote-mic/internal/mgmtapi"
	"github.com/tphakala/birdnet-go-remote-mic/internal/notify"
)

// Snapshotter supplies the current notification snapshot for GET /notifications.
// *notify.Center implements it. When no snapshotter is mounted the endpoint
// returns 501. Its method is called from handler goroutines and must be safe for
// concurrent use.
type Snapshotter interface {
	Snapshot() notify.Snapshot
}

// WithNotifications mounts src as the source for GET /notifications. Omit this
// option, pass nil, or pass a typed-nil pointer (for example a nil
// *notify.Center) to leave the endpoint returning 501: a typed-nil is detected
// and treated as unmounted rather than mounting a non-nil interface that would
// serve an empty snapshot.
func WithNotifications(src Snapshotter) Option {
	return func(s *Server) {
		// A typed-nil pointer is a non-nil interface, so guard against it here;
		// otherwise ListNotifications would call Snapshot on a nil receiver and
		// serve an empty snapshot instead of 501.
		if src == nil {
			return
		}
		if rv := reflect.ValueOf(src); rv.Kind() == reflect.Pointer && rv.IsNil() {
			return
		}
		s.notifications = src
	}
}

// HistorySource supplies the saved entries of earlier runs, with ok false while
// saving is off or they have not been read. *history.Store implements it. Its
// methods are called from handler goroutines and must be safe for concurrent
// use.
type HistorySource interface {
	Previous() (entries []history.Entry, ok bool)
	// Set follows notifications.history. A repeated value changes nothing.
	Set(setting *bool)
	// Removing reports whether the saved entries are still to be deleted after
	// history was turned off.
	Removing() bool
}

// WithHistory adds src's entries to GET /notifications while saving is on. Omit
// this option to leave the field out; never pass a typed nil.
func WithHistory(src HistorySource) Option {
	return func(s *Server) { s.history = src }
}

// WithNotifier mounts p as the sink the management-side emitters publish to: a
// config reload failure, a restart-required condition, an auth change on PATCH
// /config, and a restart request. Omit this option to leave those emissions off,
// the same pattern as WithReloader. A typed-nil *notify.Center is accepted and
// acts as a no-op publisher.
func WithNotifier(p notify.Publisher) Option {
	return func(s *Server) { s.notifier = p }
}

// ListNotifications handles GET /notifications. Without a mounted source it
// reports 501.
func (s *Server) ListNotifications(_ context.Context, _ mgmtapi.ListNotificationsRequestObject) (mgmtapi.ListNotificationsResponseObject, error) {
	if s.notifications == nil {
		return mgmtapi.ListNotificationsdefaultApplicationProblemPlusJSONResponse{
			StatusCode: http.StatusNotImplemented,
			Body:       problem(http.StatusNotImplemented, "not implemented", "notifications are not available"),
		}, nil
	}
	snap := s.notifications.Snapshot()
	out := notificationSnapshotToWire(&snap)
	if s.history != nil {
		if entries, ok := s.history.Previous(); ok {
			out.PreviousNotifications = new(previousToWire(entries))
		}
	}
	return mgmtapi.ListNotifications200JSONResponse(out), nil
}

// previousToWire maps the entries of earlier runs, in their order. The result
// is never nil, so history that is on but empty reads as an empty array.
func previousToWire(entries []history.Entry) []mgmtapi.PreviousNotification {
	out := make([]mgmtapi.PreviousNotification, 0, len(entries))
	for i := range entries {
		e := &entries[i]
		p := mgmtapi.PreviousNotification{
			Id:       int64(e.ID),
			BootId:   e.BootID,
			Time:     e.Time,
			UptimeMs: e.UptimeMs,
			Severity: mgmtapi.NotificationSeverity(e.Severity),
			Category: mgmtapi.NotificationCategory(e.Category),
			Kind:     mgmtapi.NotificationKind(e.Kind),
			Title:    e.Title,
		}
		if e.Source != "" {
			p.Source = new(e.Source)
		}
		out = append(out, p)
	}
	return out
}

// notificationSnapshotToWire maps a notify.Snapshot to the generated wire type.
func notificationSnapshotToWire(snap *notify.Snapshot) mgmtapi.NotificationSnapshot {
	ns := make([]mgmtapi.Notification, 0, len(snap.Notifications))
	for i := range snap.Notifications {
		ns = append(ns, notificationToWire(&snap.Notifications[i]))
	}
	return mgmtapi.NotificationSnapshot{
		BootId:        snap.BootID,
		ServerTime:    snap.ServerTime,
		UptimeMs:      snap.UptimeMs,
		Capacity:      snap.Capacity,
		NextId:        int64(snap.NextID),
		Notifications: ns,
	}
}

// notificationToWire maps one notification to the generated wire type. Key and
// source are optional pointer fields on the wire, omitted when empty.
func notificationToWire(n *notify.Notification) mgmtapi.Notification {
	out := mgmtapi.Notification{
		Id:       int64(n.ID),
		BootId:   n.BootID,
		Time:     n.Time,
		UptimeMs: n.UptimeMs,
		Severity: mgmtapi.NotificationSeverity(n.Severity),
		Category: mgmtapi.NotificationCategory(n.Category),
		Kind:     mgmtapi.NotificationKind(n.Kind),
		Title:    n.Title,
		Message:  n.Message,
	}
	if n.Key != "" {
		out.Key = new(n.Key)
	}
	if n.Source != "" {
		out.Source = new(n.Source)
	}
	return out
}
