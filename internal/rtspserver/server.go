// Package rtspserver is the appliance's minimal TCP-interleaved RTSP server. It
// serves one or more audio tracks (L16 or Opus), routed by URL path, each to
// up to maxClients simultaneous playing clients, reusing go-audio-stream's RTSP
// message layer and send primitives.
package rtspserver

import (
	"context"
	"errors"
	"log"
	"net"
	"sync"
	"syscall"
	"time"

	"github.com/tphakala/birdnet-go-remote-mic/internal/auth"
)

// Config configures the server.
type Config struct {
	Listen     string        // RTSP listen address (host:port)
	Timeout    time.Duration // session/idle timeout; defaults to 60s
	SRInterval time.Duration // RTCP sender report interval; defaults to 5s
	// Auth is the shared-token guard. A nil or disabled guard means open access;
	// an enabled one makes every method except OPTIONS require a Digest answer
	// (RFC 7616, MD5) with the token as the password. A connection stays
	// authenticated only while the guard's generation is unchanged: enabling or
	// rotating the token via a hot reload advances the generation, so a
	// connection authenticated under the old token (or one serving under open
	// access) is torn down. A session actively streaming is dropped by its
	// writer as soon as the change lands (proactive, not waiting on the client),
	// and any other connection is re-challenged on its next request.
	Auth *auth.Guard

	// Listener, when non-nil, observes playing-client connect and disconnect
	// transitions and failed accepts (see Listener). A nil Listener disables the
	// hooks; the cmd adapter supplies one that turns them into notification-center
	// entries with flap suppression.
	Listener Listener
}

// DisconnectReason explains why a playing client's RTSP session ended; it is
// passed to Listener.ClientDisconnected.
type DisconnectReason int

const (
	// DisconnectReadError is the zero value and the catch-all: a dropped
	// connection, an idle timeout, or a server shutdown that closes the socket. A
	// session that ends without a more specific cause (an explicit TEARDOWN or a
	// token-change eviction) reports it.
	DisconnectReadError DisconnectReason = iota
	// DisconnectTeardown is the client sending an explicit TEARDOWN.
	DisconnectTeardown
	// DisconnectEvicted is the writer dropping the client because the access
	// token changed (see shouldEvict); the reason is decided on the writer
	// goroutine and recorded before the socket closes.
	DisconnectEvicted
)

// Listener observes the RTSP playing-client lifecycle and the accept loop: a
// client starts playing on its first PLAY (ClientConnected) and its session ends
// at connection cleanup (ClientDisconnected). Those two run on the session's read
// goroutine and AcceptFailed on the accept goroutine, so an implementation must
// return promptly and must not block. Only a session that reached PLAY reports a
// disconnect; a SETUP that never played reports nothing.
type Listener interface {
	ClientConnected(path, remote string)
	ClientDisconnected(path, remote string, reason DisconnectReason)
	// AcceptFailed reports a transient Accept error: no new client gets in
	// until a retry succeeds. It is called for every failed attempt, about a
	// second apart at most while they last. No call reports the recovery: a much
	// longer silence means that an attempt worked or that Accept waits for the
	// next client.
	AcceptFailed(err error)
}

// Track is one device's stream: its RTSP path, DESCRIBE body, payload type and
// frame feed. Any number of clients, up to the feed's cap, play it at once; the
// track holds no client state.
type Track struct {
	Path        string // session path, e.g. "/stream"; SETUP matches Path+"/trackID=0"
	SDP         []byte // the DESCRIBE body, built at startup
	PayloadType int    // RTP payload type (96 L16, 97 Opus)
	// Feed must be non-nil for a track that is played: PLAY calls Feed.Subscribe
	// unguarded, so a nil Feed panics on the first PLAY. DESCRIBE and SETUP do not
	// use it.
	Feed FrameFeed
}

// Server accepts RTSP connections and routes each request to a track by URL
// path.
type Server struct {
	cfg Config

	mu     sync.RWMutex
	tracks map[string]*Track
}

// New builds a Server over tracks. Track paths must be unique (config
// validation guarantees this); a duplicate would silently keep the last one.
//
//nolint:gocritic // Config by value is the constructor API; New runs once at startup.
func New(cfg Config, tracks ...*Track) *Server {
	if cfg.Timeout == 0 {
		cfg.Timeout = 60 * time.Second
	}
	if cfg.SRInterval == 0 {
		cfg.SRInterval = 5 * time.Second
	}
	m := make(map[string]*Track, len(tracks))
	for _, tr := range tracks {
		m[tr.Path] = tr
	}
	return &Server{cfg: cfg, tracks: m}
}

// lookup returns the track registered at path, or nil.
func (s *Server) lookup(path string) *Track {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.tracks[path]
}

// RemoveTrack unregisters a dead device's path: later requests get 404. The
// caller also closes the track's feed so the playing writers tear down.
func (s *Server) RemoveTrack(path string) {
	s.mu.Lock()
	delete(s.tracks, path)
	s.mu.Unlock()
}

// AddTrack registers a track at its path so the running server routes to it
// without rebinding the listener. It is how a hot-reloaded device joins a
// serving appliance. Registering a path that already exists replaces it (the
// restart-on-param-change case removes the old track and adds the new one on the
// same path); the caller is responsible for closing the old track's feed first
// so no writer keeps draining it.
func (s *Server) AddTrack(t *Track) {
	s.mu.Lock()
	s.tracks[t.Path] = t
	s.mu.Unlock()
}

// HasTrack reports whether a track is currently registered at path. It lets a
// caller confirm a hot-reload add or remove took effect without opening an RTSP
// session.
func (s *Server) HasTrack(path string) bool {
	return s.lookup(path) != nil
}

// The wait before Accept is retried after a transient error: it starts at the
// minimum, doubles up to the maximum, and starts over after a success.
const (
	acceptRetryMin = 5 * time.Millisecond
	acceptRetryMax = time.Second
)

// ListenAndServe listens on cfg.Listen and serves until ctx is cancelled. A
// transient Accept error is retried and reported to cfg.Listener; any other
// error is returned.
func (s *Server) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return err
	}
	return s.serve(ctx, ln)
}

// serve is ListenAndServe on an open listener, which is closed when serve
// returns.
func (s *Server) serve(ctx context.Context, ln net.Listener) error {
	// A cancelled ctx has to close the listener to end a blocked Accept. serve
	// waits for that close, so its address is free again when it returns.
	closing, stop := context.WithCancel(ctx)
	var closer sync.WaitGroup
	closer.Go(func() {
		<-closing.Done()
		_ = ln.Close()
	})
	defer closer.Wait()
	defer stop()
	var delay time.Duration
	for {
		conn, err := ln.Accept()
		if err == nil {
			delay = 0
			go s.serveConn(ctx, conn)
			continue
		}
		if ctx.Err() != nil {
			return nil //nolint:nilerr // Accept failed because ctx cancellation closed the listener: a clean shutdown, not an error.
		}
		if !transientAcceptError(err) {
			return err
		}
		s.acceptFailed(err)
		delay = min(max(2*delay, acceptRetryMin), acceptRetryMax)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
	}
}

// acceptFailed reports a transient Accept error to the listener, if any. It
// recovers a panic there, which would otherwise end every stream.
func (s *Server) acceptFailed(err error) {
	if s.cfg.Listener == nil {
		return
	}
	defer recoverListenerPanic("reporting a failed accept")
	s.cfg.Listener.AcceptFailed(err)
}

// Defer this around each listener call. Recovering at the goroutine boundary
// would still end the accept loop or cut short a playing session.
func recoverListenerPanic(action string) {
	if r := recover(); r != nil {
		log.Printf("rtsp: %s panicked: %v", action, r)
	}
}

// transientAcceptError reports whether Accept failed because the process or the
// system is out of descriptors or memory, which can pass without a new listener.
// net.Error.Temporary is deprecated and false for ENOBUFS and ENOMEM.
func transientAcceptError(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) ||
		errors.Is(err, syscall.ENOBUFS) || errors.Is(err, syscall.ENOMEM)
}
