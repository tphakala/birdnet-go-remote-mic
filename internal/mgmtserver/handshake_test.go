package mgmtserver

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tphakala/birdnet-go-remote-mic/internal/mgmtcert"
)

const testHandshakeTimeout = 10 * time.Second

func handshakeCert(t *testing.T) *tls.Certificate {
	t.Helper()
	dir := t.TempDir()
	cert, err := mgmtcert.Ensure(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"), []string{"mic.test"})
	if err != nil {
		t.Fatal(err)
	}
	return &cert
}

// pipeListener hands out the server ends of net.Pipe connections.
type pipeListener chan net.Conn

func (l pipeListener) Accept() (net.Conn, error) { return <-l, nil }
func (l pipeListener) Close() error              { return nil }
func (l pipeListener) Addr() net.Addr            { return &net.TCPAddr{} }

// handshakeServer runs the server side of handshakes as net/http does, over
// net.Pipe so that a test can use fake time.
type handshakeServer struct {
	raw     pipeListener
	ln      net.Listener
	results chan error // one per finished handshake
}

func newHandshakeServer(getCert func() (*tls.Certificate, error), config *tls.Config, slots int) *handshakeServer {
	config.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return getCert() }
	config.SessionTicketsDisabled = true
	raw := make(pipeListener, 1)
	return &handshakeServer{
		raw:     raw,
		ln:      newTLSListener(raw, config, testHandshakeTimeout, slots),
		results: make(chan error, runtime.GOMAXPROCS(0)+16),
	}
}

// dial connects a client, starts the server's handshake for it, and returns
// both ends.
func (s *handshakeServer) dial(t *testing.T) (client, server net.Conn) {
	t.Helper()
	return s.dialContext(t.Context(), t)
}

// dialContext is dial with the context of the server's handshake.
func (s *handshakeServer) dialContext(ctx context.Context, t *testing.T) (client, server net.Conn) {
	t.Helper()
	pipeServer, pipeClient := net.Pipe()
	s.raw <- pipeServer
	server, err := s.ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		s.results <- server.(*limitedTLSConn).HandshakeContext(ctx)
	}()
	t.Cleanup(func() { _ = pipeClient.Close() })
	return newBufferedConn(t.Context(), pipeClient), server
}

// bufferedConn writes without waiting for the reader, like a socket. net.Pipe
// has no buffer, so a client and a server that both write, as they do around a
// HelloRetryRequest, would block each other for good.
type bufferedConn struct {
	net.Conn
	out chan []byte
}

func newBufferedConn(ctx context.Context, conn net.Conn) *bufferedConn {
	c := &bufferedConn{Conn: conn, out: make(chan []byte, 16)}
	go func() {
		for {
			select {
			case p := <-c.out:
				_, _ = conn.Write(p)
			case <-ctx.Done():
				return
			}
		}
	}()
	return c
}

func (c *bufferedConn) Write(p []byte) (int, error) {
	c.out <- bytes.Clone(p)
	return len(p), nil
}

func clientHandshake(conn net.Conn, maxVersion uint16) error {
	return tls.Client(conn, &tls.Config{InsecureSkipVerify: true, MaxVersion: maxVersion}).Handshake() //nolint:gosec // self-signed test cert
}

// TestHandshakeLimit pins that every expensive stage of a handshake runs under
// the limit and gives its slot back.
func TestHandshakeLimit(t *testing.T) {
	t.Parallel()
	cert := handshakeCert(t)
	for _, tc := range []struct {
		name        string
		maxVersion  uint16
		retry       bool // the server asks for a second ClientHello
		keyExchange bool // block after the client's key exchange, not in the server's flight
	}{
		{name: "TLS 1.3"},
		{name: "TLS 1.3 after a HelloRetryRequest", retry: true},
		{name: "TLS 1.2 server flight", maxVersion: tls.VersionTLS12},
		{name: "TLS 1.2 client key exchange", maxVersion: tls.VersionTLS12, keyExchange: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				slots := runtime.GOMAXPROCS(0)
				clients := slots + 3
				var computing atomic.Int32
				proceed := make(chan struct{})
				compute := func() {
					computing.Add(1)
					<-proceed
					computing.Add(-1)
				}
				config := &tls.Config{VerifyConnection: func(cs tls.ConnectionState) error {
					if cs.HelloRetryRequest != tc.retry {
						t.Errorf("HelloRetryRequest %v, want %v", cs.HelloRetryRequest, tc.retry)
					}
					if tc.keyExchange {
						compute()
					}
					return nil
				}}
				if tc.retry {
					// Go's client offers this curve but sends no key share for it.
					config.CurvePreferences = []tls.CurveID{tls.CurveP521}
				}
				s := newHandshakeServer(func() (*tls.Certificate, error) {
					if !tc.keyExchange {
						compute()
					}
					return cert, nil
				}, config, slots)
				// The exported constructor, so that its slot count is pinned too.
				s.ln = NewTLSListener(s.raw, config, testHandshakeTimeout)
				for range clients {
					conn, _ := s.dial(t)
					go func() {
						if err := clientHandshake(conn, tc.maxVersion); err != nil {
							t.Errorf("client: %v", err)
						}
					}()
				}
				for left := clients; left > 0; left-- {
					synctest.Wait()
					if got, want := int(computing.Load()), min(slots, left); got != want {
						t.Errorf("%d handshakes compute at once with %d left, want %d", got, left, want)
						break
					}
					proceed <- struct{}{}
				}
				close(proceed)
				for range clients {
					if err := <-s.results; err != nil {
						t.Errorf("server: %v", err)
					}
				}
			})
		})
	}
}

// writeOnlyConn is a client that never reads what the server sends.
type writeOnlyConn struct{ net.Conn }

func (writeOnlyConn) Read([]byte) (int, error) { return 0, io.EOF }

// TestStalledClientsHoldNoSlot pins that a client the server waits for delays
// nobody else.
func TestStalledClientsHoldNoSlot(t *testing.T) {
	t.Parallel()
	cert := handshakeCert(t)
	for _, tc := range []struct {
		name  string
		stall func(net.Conn)
	}{
		{"silent", func(net.Conn) {}},
		{"partial record", func(c net.Conn) { _, _ = c.Write([]byte{22, 3, 1, 1}) }},
		{"never reads the server's flight", func(c net.Conn) { _ = clientHandshake(writeOnlyConn{c}, 0) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				s := newHandshakeServer(func() (*tls.Certificate, error) { return cert, nil }, &tls.Config{}, 1)
				stalled := make([]net.Conn, 3)
				for i := range stalled {
					client, server := s.dial(t)
					stalled[i] = server
					tc.stall(client)
				}
				synctest.Wait()

				start := time.Now()
				client, _ := s.dial(t)
				if err := clientHandshake(client, 0); err != nil {
					t.Errorf("client: %v", err)
				}
				if err := <-s.results; err != nil {
					t.Errorf("server: %v", err)
				}
				if waited := time.Since(start); waited != 0 {
					t.Errorf("a new client waited %v behind stalled ones, want 0s", waited)
				}

				for _, c := range stalled {
					_ = c.Close()
				}
				for range stalled {
					if err := <-s.results; err == nil {
						t.Error("a stalled handshake succeeded")
					}
				}
			})
		})
	}
}

// TestQueuedHandshakeExpires pins that the timeout covers the queue, and that a
// handshake that fails while it computes gives its slot back.
func TestQueuedHandshakeExpires(t *testing.T) {
	t.Parallel()
	cert := handshakeCert(t)
	synctest.Test(t, func(t *testing.T) {
		errCert := errors.New("no certificate")
		fail := make(chan struct{})
		var calls atomic.Int32
		s := newHandshakeServer(func() (*tls.Certificate, error) {
			if calls.Add(1) == 1 {
				<-fail
				return nil, errCert
			}
			return cert, nil
		}, &tls.Config{}, 1)

		start := time.Now()
		holder, _ := s.dial(t)
		queued, _ := s.dial(t)
		// The timeout counts from here, not from when a hello arrives.
		time.Sleep(testHandshakeTimeout / 2)
		for _, client := range []net.Conn{holder, queued} {
			go func() { _ = clientHandshake(client, 0) }()
			synctest.Wait()
		}
		if err := <-s.results; !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("queued handshake: got %v, want %v", err, os.ErrDeadlineExceeded)
		}
		if got := time.Since(start); got != testHandshakeTimeout {
			t.Errorf("queued handshake ended after %v, want %v", got, testHandshakeTimeout)
		}
		close(fail)
		if err := <-s.results; !errors.Is(err, errCert) {
			t.Errorf("slot holder: got %v, want %v", err, errCert)
		}

		client, _ := s.dial(t)
		if err := clientHandshake(client, 0); err != nil {
			t.Errorf("later client: %v", err)
		}
		if err := <-s.results; err != nil {
			t.Errorf("later client, server side: %v", err)
		}
	})
}

// TestQueuedHandshakeEndsWithItsConnection pins that a handshake waiting for a
// slot does not outlive its connection or its context, and takes no slot with it.
func TestQueuedHandshakeEndsWithItsConnection(t *testing.T) {
	t.Parallel()
	cert := handshakeCert(t)
	for _, tc := range []struct {
		name string
		end  func(server net.Conn, cancel context.CancelFunc)
		want error
	}{
		{"closed", func(server net.Conn, _ context.CancelFunc) { _ = server.Close() }, net.ErrClosed},
		{"cancelled", func(_ net.Conn, cancel context.CancelFunc) { cancel() }, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				proceed := make(chan struct{})
				s := newHandshakeServer(func() (*tls.Certificate, error) {
					<-proceed
					return cert, nil
				}, &tls.Config{}, 1)
				holder, _ := s.dial(t)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				queued, server := s.dialContext(ctx, t)
				for _, client := range []net.Conn{holder, queued} {
					go func() { _ = clientHandshake(client, 0) }()
					synctest.Wait()
				}

				start := time.Now()
				tc.end(server, cancel)
				if err := <-s.results; !errors.Is(err, tc.want) {
					t.Errorf("queued handshake: got %v, want %v", err, tc.want)
				}
				if got := time.Since(start); got != 0 {
					t.Errorf("queued handshake ended after %v, want at once", got)
				}
				close(proceed)
				if err := <-s.results; err != nil {
					t.Errorf("slot holder: %v", err)
				}
				client, _ := s.dial(t)
				if err := clientHandshake(client, 0); err != nil {
					t.Errorf("later client: %v", err)
				}
				if err := <-s.results; err != nil {
					t.Errorf("later client, server side: %v", err)
				}
			})
		})
	}
}

// pausedConn holds back the client's writes after the first (its ClientHello)
// until resume is closed.
type pausedConn struct {
	net.Conn
	started bool
	resume  chan struct{}
}

func (c *pausedConn) Write(p []byte) (int, error) {
	if c.started {
		<-c.resume
	}
	c.started = true
	return c.Conn.Write(p)
}

// TestAnsweredHandshakePassesNewOnes pins the second set of slots.
func TestAnsweredHandshakePassesNewOnes(t *testing.T) {
	t.Parallel()
	cert := handshakeCert(t)
	synctest.Test(t, func(t *testing.T) {
		proceed := make(chan struct{})
		var calls atomic.Int32
		s := newHandshakeServer(func() (*tls.Certificate, error) {
			if calls.Add(1) == 2 {
				<-proceed
			}
			return cert, nil
		}, &tls.Config{}, 1)

		client, _ := s.dial(t)
		answered := &pausedConn{Conn: client, resume: make(chan struct{})}
		go func() { _ = clientHandshake(answered, 0) }()
		synctest.Wait()
		opening, _ := s.dial(t)
		go func() { _ = clientHandshake(opening, 0) }()
		synctest.Wait()

		close(answered.resume)
		synctest.Wait()
		select {
		case err := <-s.results:
			if err != nil {
				t.Errorf("answered handshake: %v", err)
			}
		default:
			t.Error("an answered handshake waits behind a new one")
		}
		close(proceed)
		if err := <-s.results; err != nil {
			t.Errorf("last handshake: %v", err)
		}
	})
}

// TestFinishedConnectionTakesNoSlot pins that requests never queue behind
// handshakes.
func TestFinishedConnectionTakesNoSlot(t *testing.T) {
	t.Parallel()
	cert := handshakeCert(t)
	synctest.Test(t, func(t *testing.T) {
		proceed := make(chan struct{})
		config := &tls.Config{VerifyConnection: func(cs tls.ConnectionState) error {
			if cs.Version == tls.VersionTLS12 {
				<-proceed
			}
			return nil
		}}
		s := newHandshakeServer(func() (*tls.Certificate, error) { return cert, nil }, config, 1)

		conn, server := s.dial(t)
		client := tls.Client(conn, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // self-signed test cert
		if err := client.Handshake(); err != nil {
			t.Fatal(err)
		}
		if err := <-s.results; err != nil {
			t.Fatal(err)
		}
		// The second handshake now holds the only slot for answered ones.
		holder, _ := s.dial(t)
		go func() { _ = clientHandshake(holder, tls.VersionTLS12) }()
		synctest.Wait()

		if _, err := client.Write([]byte("x")); err != nil {
			t.Error(err)
		}
		read := make(chan error, 1)
		go func() {
			_, err := server.Read(make([]byte, 1))
			read <- err
		}()
		synctest.Wait()
		select {
		case err := <-read:
			if err != nil {
				t.Errorf("reading a request: %v", err)
			}
		default:
			t.Error("a finished connection waits for a handshake slot")
		}
		close(proceed)
		if err := <-s.results; err != nil {
			t.Errorf("slot holder: %v", err)
		}
	})
}

// TestTLSListenerUnderHTTPServer runs the listener as the appliance does, and
// closes the server in the middle of a burst for the race detector.
func TestTLSListenerUnderHTTPServer(t *testing.T) {
	t.Parallel()
	cert := handshakeCert(t)
	for range 5 {
		lines := make(lineWriter, 16)
		ts := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			if r.TLS == nil {
				t.Error("the request has no TLS state")
			}
		}))
		ts.Config.ReadHeaderTimeout = testHandshakeTimeout
		ts.Config.ErrorLog = log.New(lines, "", 0)
		redirecting := RedirectPlainHTTP(ts.Listener, func() (*tls.Certificate, error) { return cert, nil })
		ts.Listener = NewTLSListener(redirecting, &tls.Config{Certificates: []tls.Certificate{*cert}}, testHandshakeTimeout)
		ts.Start()
		t.Cleanup(ts.Close)

		resp := plainExchange(t, ts, "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
		if resp == nil || resp.status != http.StatusTemporaryRedirect {
			t.Fatalf("plain HTTP response %v, want 307", resp)
		}
		if line := nextLine(t, lines); !isExpectedHandshakeError([]byte(line)) {
			t.Errorf("the log filter would keep the redirect's line: %q", line)
		}

		client := &http.Client{Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // self-signed test cert
			DisableKeepAlives: true,
		}}
		const clients = 20
		done := make(chan bool, clients) // true for a request that was answered
		for range clients {
			go func() {
				resp, err := client.Get("https://" + ts.Listener.Addr().String())
				if err == nil {
					_ = resp.Body.Close()
				}
				done <- err == nil
			}()
		}
		if !<-done {
			t.Error("the first request failed")
		}
		if err := ts.Config.Close(); err != nil {
			t.Errorf("closing the server: %v", err)
		}
		// The close cuts the rest off, so they may fail; they must all end.
		for range clients - 1 {
			<-done
		}
	}
}
