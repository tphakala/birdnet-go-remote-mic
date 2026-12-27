// Package mgmtserver implements the appliance's management API: it adapts live
// runtime state, supplied by a Provider, into the generated mgmtapi contract.
// The generated client and types live in mgmtapi; this package is the server
// side and is never imported by an API consumer.
package mgmtserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"sync"
	"time"

	"github.com/tphakala/birdnet-go-remote-mic/internal/auth"
	"github.com/tphakala/birdnet-go-remote-mic/internal/config"
	"github.com/tphakala/birdnet-go-remote-mic/internal/mgmtapi"
	"github.com/tphakala/birdnet-go-remote-mic/internal/notify"
)

// BasePath is the API version prefix all routes are mounted under.
const BasePath = "/api/v1"

// DeviceState is a device's runtime lifecycle state.
type DeviceState string

const (
	// StateServing means the device is capturing and available over RTSP.
	StateServing DeviceState = "serving"
	// StateSkipped means the device was not opened: it is not connected, its id
	// matches several devices, it resolves to hardware another entry already
	// captures from, or the open failed. The error says which. A stable-id device
	// skipped because its open or resolve failed is retried on a backoff.
	StateSkipped DeviceState = "skipped"
	// StateFailed means the device died after opening; its RTSP path returns 404
	// until the device restarts: on a backoff while it is still present, when it
	// is reconnected, or on a config save (a card-index id only on a save).
	StateFailed DeviceState = "failed"
	// StateDisabled means the device is configured but intentionally not opened
	// (its Enabled flag is false). It is not captured or streamed until it is
	// enabled, which a config reload applies at once, no restart needed.
	StateDisabled DeviceState = "disabled"
)

// ApplianceStatus is the appliance-level runtime state the API reports.
type ApplianceStatus struct {
	Version          string
	Uptime           time.Duration
	RTSPListen       string
	DiscoveryEnabled bool
	DevicesServing   int
	DevicesTotal     int
	// Overrides lists the config fields whose effective (running) value differs
	// from the persisted config because a serve CLI flag overrode it. Empty when
	// no serve overrides are active for this run.
	Overrides []ConfigOverride
}

// ConfigOverride is one config field a serve CLI flag overrode for this run:
// the value in force now (Effective) and the value the config file holds
// (Persisted), which a restart without the flag would use.
type ConfigOverride struct {
	Field     string
	Effective string
	Persisted string
}

// DeviceStatus is one device's configuration plus its runtime state. Config
// carries the configured parameters; the remaining fields are live. A
// negotiated value of 0 means the device never opened.
type DeviceStatus struct {
	Config             config.Device
	State              DeviceState
	NegotiatedRate     int
	NegotiatedChannels int
	// NegotiatedFormat is the hardware capture format token the device negotiated
	// (s16, s24_le, s24_3le, s32); empty when the device never opened. A wider
	// capture is downconverted to S16LE, so this surfaces that reduction.
	NegotiatedFormat string
	// PeriodFrames and Periods are the capture period geometry the driver
	// granted at the device's last open: frames per period and periods in the
	// capture buffer. Both are zero when the device never opened or its
	// capture cannot report a geometry.
	PeriodFrames int
	Periods      int
	// ClientConnected is true exactly when ClientCount is above zero; the
	// provider sets both.
	ClientConnected bool
	// ClientCount is how many RTSP clients are playing the device's streams,
	// summed over them.
	ClientCount   int
	DroppedFrames int64
	// Overruns is the capture's cumulative count of recovered overruns (ALSA
	// xruns, or a file source's playback clock restarts) since the device was
	// last opened. A failed device keeps the count it
	// reached; a record that holds no capture (never opened, disabled, or skipped)
	// reports zero.
	Overruns int64
	Error    string
	// DownCause classifies why a skipped or failed device is not serving (the
	// wire downCause enum: not-connected, ambiguous, malformed, resolve-failed,
	// same-hardware, open-failed, disconnected, stalled, failed); empty when
	// there is no specific class.
	DownCause string
	// FriendlyName is a human-facing label derived from the sound card name,
	// empty when the device id resolved to no present hardware.
	FriendlyName string
	// HWAddr is the current-boot ALSA address ("hw:4,0") the configured id
	// resolved to, for display; empty when it resolved to no present hardware.
	// It changes across reboots and replugs and is never persisted.
	HWAddr string
	// IDStable is false when the configured id names a card by its kernel index,
	// which can point at a different device after a reboot or replug.
	IDStable bool
	// SupportedRates is the sample rate set from the last successful capability
	// probe for this id (re-probed each time the device is opened); empty when no
	// probe has succeeded (the device was never present and free to probe).
	SupportedRates []int
	// SupportedChannels is the channel-count set (up to 8) from the same last
	// successful probe as SupportedRates; empty when no probe has succeeded.
	SupportedChannels []int
	// Streams is the per-stream live state, one entry per stream fanned out from
	// this device's shared capture, present only while serving. ClientConnected,
	// ClientCount and DroppedFrames above aggregate these (any client
	// connected; summed clients; summed drops).
	Streams []StreamStatus
}

// StreamStatus is one stream's live state within a serving device.
type StreamStatus struct {
	Path string
	// ClientConnected is true exactly when ClientCount is above zero, that is,
	// while at least one client is playing the stream; ClientCount is how many.
	ClientConnected bool
	ClientCount     int
	DroppedFrames   int64
}

// AvailableDevice is a capture device the host exposes that the configuration
// does not list. It carries the probed capabilities the UI uses to offer the
// device for provisioning; it has no configuration until it is provisioned.
type AvailableDevice struct {
	// ID is the id provisioning persists. IDStable is false when the host offered
	// no stable form (for example no sysfs in a minimal container, or a USB device
	// with neither a serial nor a derivable port), in which case ID is a card
	// index.
	ID                string
	HWAddr            string
	IDStable          bool
	FriendlyName      string
	SupportedRates    []int
	SupportedChannels []int
}

// Provider supplies live runtime state to the management API. Its methods are
// called from HTTP handler goroutines and must be safe for concurrent use.
type Provider interface {
	// Version is the immutable appliance build version. It is separate from
	// Status so the high-frequency /healthz probe need not snapshot every device.
	Version() string
	Status() ApplianceStatus
	Devices() []DeviceStatus
	// Device returns one device by name, avoiding a full snapshot for the
	// single-device lookup. ok is false when no device has that name.
	Device(name string) (DeviceStatus, bool)
	// AvailableDevices lists capture devices the host exposes that the
	// configuration does not list, for the UI to offer for provisioning.
	AvailableDevices() []AvailableDevice
	// DetectedDevice returns a host device's probed capabilities by id whether or
	// not it is configured, so provisioning can tell an unknown device (404) from
	// an already-configured one (409). ok is false when the host has no such
	// device in the last enumeration.
	DetectedDevice(id string) (AvailableDevice, bool)
}

// Server implements mgmtapi.StrictServerInterface over a Provider.
type Server struct {
	provider      Provider
	eventStream   http.Handler
	configStore   ConfigStore
	system        SystemProvider
	cert          CertProvider
	certMgr       CertManager
	notifications Snapshotter
	history       HistorySource
	notifier      notify.Publisher
	restartFn     func()
	reloader      Reloader
	channelProbe  ChannelProbe
	updates       UpdateProvider
	staticFS      fs.FS
	// guard gates the API routes with the shared bearer token; nil or disabled
	// means open access.
	guard *auth.Guard

	// patchMu serializes a config PATCH's persist-then-reload sequence end to
	// end, so two concurrent patches cannot persist in one order and hot-reload
	// in the other (which would leave disk and the live pipeline disagreeing).
	patchMu sync.Mutex
}

// Option configures a Server.
type Option func(*Server)

// WithEventStream mounts h as the hand-written SSE handler for GET /events,
// beside the generated handlers. The generated streaming stub is a buffered
// response object and cannot stream, so the real event stream lives outside it.
func WithEventStream(h http.Handler) Option {
	return func(s *Server) { s.eventStream = h }
}

// New returns a Server backed by p, applying opts.
func New(p Provider, opts ...Option) *Server {
	s := &Server{provider: p}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

var _ mgmtapi.StrictServerInterface = (*Server)(nil)

// Handler returns the HTTP handler for the management API, with every route
// mounted under /api/v1. Request-binding and body-decode failures, which the
// generated code would otherwise report as text/plain, are rendered as RFC 9457
// problem+json so every error response matches the contract. API request bodies
// are capped at maxRequestBody (413 past it). When staticFS is
// provided, static assets and SPA fallback routing are mounted at /.
func (s *Server) Handler() http.Handler {
	strict := mgmtapi.NewStrictHandlerWithOptions(s, nil, mgmtapi.StrictHTTPServerOptions{
		RequestErrorHandlerFunc: func(w http.ResponseWriter, _ *http.Request, err error) {
			if mbe, ok := errors.AsType[*http.MaxBytesError](err); ok {
				writeProblem(w, http.StatusRequestEntityTooLarge, "request body too large", fmt.Sprintf("the request body exceeds the %d KiB limit", mbe.Limit>>10))
				return
			}
			writeProblem(w, http.StatusBadRequest, "bad request", err.Error())
		},
		ResponseErrorHandlerFunc: func(w http.ResponseWriter, _ *http.Request, err error) {
			writeProblem(w, http.StatusInternalServerError, "internal error", err.Error())
		},
	})
	generated := mgmtapi.HandlerWithOptions(strict, mgmtapi.StdHTTPServerOptions{
		BaseURL:    BasePath,
		BaseRouter: http.NewServeMux(),
		ErrorHandlerFunc: func(w http.ResponseWriter, _ *http.Request, err error) {
			writeProblem(w, http.StatusBadRequest, "invalid parameter", err.Error())
		},
	})
	// The bearer gate wraps the API subtree only (the generated routes and the
	// hand-written event stream); static assets below stay open. With no guard
	// mounted requireBearer is a no-op passthrough. Compression sits inside the
	// gate, so a 401 is never compressed.
	api := limitBody(requireBearer(s.guard, gzipGET(BasePath+"/notifications", generated)))
	if s.eventStream == nil && s.staticFS == nil {
		return api
	}
	mux := http.NewServeMux()
	if s.eventStream != nil {
		mux.Handle("GET "+BasePath+"/events", requireBearer(s.guard, s.eventStream))
	}
	if s.staticFS != nil {
		mux.Handle(BasePath+"/", api)
		// Without this, the bare base path falls through to the "/" SPA handler
		// and returns index.html 200; redirect it into the API subtree instead.
		mux.Handle(BasePath, http.RedirectHandler(BasePath+"/", http.StatusPermanentRedirect))
		mux.Handle("/", newStaticHandler(s.staticFS))
	} else {
		mux.Handle("/", api)
	}
	return mux
}

// maxRequestBody caps an API request body. The largest legitimate body is a
// certificate install, which mgmtcert bounds at 64 KiB of certificate chain plus
// 16 KiB of key (about 82 KiB once JSON-escaped); keep this well above that sum
// if those bounds grow. It still keeps a LAN client from making the JSON
// decoder buffer megabytes on a Pi with little RAM.
const maxRequestBody = 256 << 10

// limitBody caps every request body at maxRequestBody. A body past the cap
// fails the generated decoder with *http.MaxBytesError, which the request error
// handler turns into a 413 problem. It is the outermost wrapper of the generated
// API routes, so every one of them is capped; the GET-only event stream is
// mounted separately and reads no body.
func limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
		next.ServeHTTP(w, r)
	})
}

// writeProblem sends an RFC 9457 problem detail.
func writeProblem(w http.ResponseWriter, status int, title, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(problem(status, title, detail))
}

// GetHealth handles GET /healthz.
func (s *Server) GetHealth(_ context.Context, _ mgmtapi.GetHealthRequestObject) (mgmtapi.GetHealthResponseObject, error) {
	return mgmtapi.GetHealth200JSONResponse{
		Status:  mgmtapi.Ok,
		Version: s.provider.Version(),
		// Enabled is nil-safe (without a guard the appliance is open) and reports
		// the live enforcement state, so /healthz and /status give the same
		// answer even when a reload half-applied.
		AuthRequired: s.guard.Enabled(),
	}, nil
}

// GetStatus handles GET /status.
func (s *Server) GetStatus(_ context.Context, _ mgmtapi.GetStatusRequestObject) (mgmtapi.GetStatusResponseObject, error) {
	st := s.provider.Status()
	resp := mgmtapi.GetStatus200JSONResponse{
		Version:          st.Version,
		UptimeSeconds:    int64(st.Uptime.Seconds()),
		RtspListen:       st.RTSPListen,
		DiscoveryEnabled: st.DiscoveryEnabled,
		// From the guard, not the provider snapshot, so /status and /healthz agree
		// on the live auth state (the guard is what actually gates requests).
		AuthRequired:   s.guard.Enabled(),
		DevicesServing: st.DevicesServing,
		DevicesTotal:   st.DevicesTotal,
	}
	if len(st.Overrides) > 0 {
		ovs := make([]mgmtapi.ConfigOverride, 0, len(st.Overrides))
		for i := range st.Overrides {
			ovs = append(ovs, mgmtapi.ConfigOverride{
				Field:     st.Overrides[i].Field,
				Effective: st.Overrides[i].Effective,
				Persisted: st.Overrides[i].Persisted,
			})
		}
		resp.Overrides = &ovs
	}
	return resp, nil
}

// ListDevices handles GET /devices.
func (s *Server) ListDevices(_ context.Context, _ mgmtapi.ListDevicesRequestObject) (mgmtapi.ListDevicesResponseObject, error) {
	devs := s.provider.Devices()
	out := make(mgmtapi.ListDevices200JSONResponse, 0, len(devs))
	for i := range devs {
		out = append(out, mapDevice(&devs[i]))
	}
	return out, nil
}

// GetDevice handles GET /devices/{name}.
func (s *Server) GetDevice(_ context.Context, request mgmtapi.GetDeviceRequestObject) (mgmtapi.GetDeviceResponseObject, error) {
	if dev, ok := s.provider.Device(request.Name); ok {
		return mgmtapi.GetDevice200JSONResponse(mapDevice(&dev)), nil
	}
	return mgmtapi.GetDevice404ApplicationProblemPlusJSONResponse{
		ProblemApplicationProblemPlusJSONResponse: mgmtapi.ProblemApplicationProblemPlusJSONResponse(
			problem(http.StatusNotFound, "device not found", "no device named "+request.Name),
		),
	}, nil
}

// StreamEvents handles GET /events. Not implemented until a later change.
func (s *Server) StreamEvents(_ context.Context, _ mgmtapi.StreamEventsRequestObject) (mgmtapi.StreamEventsResponseObject, error) {
	return mgmtapi.StreamEventsdefaultApplicationProblemPlusJSONResponse{
		StatusCode: http.StatusNotImplemented,
		Body:       problem(http.StatusNotImplemented, "not implemented", "the event stream is not available yet"),
	}, nil
}

// mapDevice converts a runtime DeviceStatus into the generated wire type. The
// flat path/mode/channels/opus fields project the device's first stream so a
// client that predates fan-out still reads a usable single-stream device; the
// full set is in streams (config) and the per-stream runtime state in the status
// streams array. streamedChannels is the union of every stream's channels, so a
// client can tell which captured channels are carried without walking streams.
// clientConnected, clientCount and droppedFrames are the device-level
// aggregates of the per-stream figures. The granted capture period is
// emitted only when both its frame count and period count are known.
func mapDevice(d *DeviceStatus) mgmtapi.Device {
	out := mgmtapi.Device{
		Name:            d.Config.Name,
		Device:          d.Config.Device,
		Format:          mgmtapi.DeviceFormat(d.Config.Format),
		Rate:            d.Config.Rate,
		State:           mgmtapi.DeviceState(d.State),
		ClientConnected: d.ClientConnected,
		ClientCount:     d.ClientCount,
		DroppedFrames:   d.DroppedFrames,
		Overruns:        d.Overruns,
	}
	projectFirstStream(&out, &d.Config)
	if len(d.Streams) > 0 {
		ss := make([]mgmtapi.StreamStatus, 0, len(d.Streams))
		for i := range d.Streams {
			ss = append(ss, mgmtapi.StreamStatus{
				Path:            d.Streams[i].Path,
				ClientConnected: d.Streams[i].ClientConnected,
				ClientCount:     d.Streams[i].ClientCount,
				DroppedFrames:   d.Streams[i].DroppedFrames,
			})
		}
		out.Streams = &ss
	}
	if d.NegotiatedRate > 0 {
		out.NegotiatedRate = new(d.NegotiatedRate)
	}
	if d.NegotiatedChannels > 0 {
		out.NegotiatedChannels = new(d.NegotiatedChannels)
	}
	if d.NegotiatedFormat != "" {
		out.NegotiatedFormat = new(d.NegotiatedFormat)
	}
	// Both or neither: a period length without its count describes no buffer.
	if d.PeriodFrames > 0 && d.Periods > 0 {
		out.PeriodFrames = new(d.PeriodFrames)
		out.Periods = new(d.Periods)
	}
	if d.Error != "" {
		out.Error = new(d.Error)
	}
	// Only a device that is not serving carries a cause. The appliance builds a
	// fresh record when a device starts serving, so this guard is defensive: a
	// provider that kept a cause on a serving record still reports none.
	if d.DownCause != "" && d.State != StateServing {
		out.DownCause = new(mgmtapi.DeviceDownCause(d.DownCause))
	}
	if d.FriendlyName != "" {
		out.FriendlyName = new(d.FriendlyName)
	}
	if d.HWAddr != "" {
		out.HwAddr = new(d.HWAddr)
	}
	out.IdStable = new(d.IDStable)
	if len(d.SupportedRates) > 0 {
		rates := append([]int(nil), d.SupportedRates...)
		out.SupportedRates = &rates
	}
	if len(d.SupportedChannels) > 0 {
		chans := append([]int(nil), d.SupportedChannels...)
		out.SupportedChannels = &chans
	}
	return out
}

// mapMode converts a config stream mode to the wire enum.
func mapMode(m config.Mode) mgmtapi.StreamMode {
	if m == config.ModeOpus {
		return mgmtapi.Opus
	}
	return mgmtapi.Pcm
}

// firstStream maps d's first stream exactly as DeviceConfig's streams array
// (streamConfigToWire) carries it, for the flat path/mode/channels/opus fields
// the wire Device and DeviceConfig keep so a client that predates fan-out still
// reads a usable single-stream device; it reports false for a device with no
// streams. Deriving the flat fields from streamConfigToWire keeps them from
// drifting from the per-stream mapping.
func firstStream(d *config.Device) (mgmtapi.StreamConfig, bool) {
	if len(d.Streams) == 0 {
		return mgmtapi.StreamConfig{}, false
	}
	return streamConfigToWire(&d.Streams[0]), true
}

// projectFirstStream fills a wire Device's flat single-stream fields from cfg's
// first stream, and streamedChannels from the union of every stream's channels.
func projectFirstStream(out *mgmtapi.Device, cfg *config.Device) {
	flat, ok := firstStream(cfg)
	if !ok {
		return
	}
	out.Path, out.Mode, out.Channels, out.Opus = flat.Path, flat.Mode, flat.Channels, flat.Opus
	out.StreamedChannels = new(cfg.StreamChannelUnion())
}

// problem builds an RFC 9457 problem detail.
func problem(status int, title, detail string) mgmtapi.Problem {
	return mgmtapi.Problem{
		Status: new(status),
		Title:  new(title),
		Detail: new(detail),
	}
}
