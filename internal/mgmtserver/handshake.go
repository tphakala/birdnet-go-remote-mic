package mgmtserver

import (
	"context"
	"crypto/tls"
	"net"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// NewTLSListener is tls.NewListener with a limit on how many handshakes compute
// at once. Without one, a burst of connections fills the run queue and the
// capture goroutine waits behind all of them until its buffer overruns.
//
// A handshake holds a slot only while it computes, never while it waits for its
// client, so silent and slow clients delay nobody. There is one slot per
// processor (more would only lengthen the run queue) in each of two sets: one
// for new handshakes and one for those the server has already answered. In a
// single queue the answered ones would wait behind every new one, and a large
// burst could pass its deadline with none finished.
//
// One step can run without a slot: when a client sends its next message before
// the server has answered, crypto/tls has read it already and does not call Read
// for it again.
//
// The listener is for an http.Server, which calls HandshakeContext once before
// it reads or writes. timeout ends a wait for a slot, counted from the
// start of the handshake, because the deadline net/http sets on the connection
// does not wake a queued handshake. timeout must be positive and match the
// server's handshake timeout.
func NewTLSListener(inner net.Listener, config *tls.Config, timeout time.Duration) net.Listener {
	return newTLSListener(inner, config, timeout, runtime.GOMAXPROCS(0))
}

func newTLSListener(inner net.Listener, config *tls.Config, timeout time.Duration, slots int) *tlsListener {
	return &tlsListener{
		Listener: inner,
		config:   config,
		timeout:  timeout,
		opening:  make(chan struct{}, slots),
		answered: make(chan struct{}, slots),
	}
}

type tlsListener struct {
	net.Listener
	config   *tls.Config
	timeout  time.Duration
	opening  chan struct{} // slots for new handshakes
	answered chan struct{} // slots for handshakes the server has answered
}

func (l *tlsListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	hs := &handshakeConn{Conn: c, slots: l.opening, answered: l.answered, closed: make(chan struct{})}
	return &limitedTLSConn{Conn: tls.Server(hs, l.config), hs: hs, timeout: l.timeout}, nil
}

// limitedTLSConn is the connection net/http sees.
type limitedTLSConn struct {
	*tls.Conn
	hs      *handshakeConn
	timeout time.Duration
}

func (c *limitedTLSConn) HandshakeContext(ctx context.Context) error {
	c.hs.expired = time.NewTimer(c.timeout)
	defer c.hs.finish()
	return c.Conn.HandshakeContext(ctx)
}

// Close skips the TLS close_notify until finish has run. Server.Close can come
// from another goroutine right after the handshake completes, and the
// close_notify would then go through handshakeConn.Write and race with finish
// for the slot.
func (c *limitedTLSConn) Close() error {
	if !c.hs.done.Load() {
		return c.hs.Close()
	}
	return c.Conn.Close()
}

// handshakeConn sits below crypto/tls and turns its reads and writes into slot
// changes. Until done is set, only the handshake goroutine uses slots, held and
// expired.
type handshakeConn struct {
	net.Conn
	slots    chan struct{} // the set to take from: opening, then answered
	answered chan struct{}
	held     bool // whether a slot of slots is held
	expired  *time.Timer
	done     atomic.Bool

	closeOnce sync.Once
	closed    chan struct{} // closed by Close
}

// Close also ends a wait for a slot, which closing the connection alone would
// not. crypto/tls calls it when the handshake's context is cancelled.
func (c *handshakeConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// Read takes the slot when client data has arrived, because every expensive
// step follows a message from the client. A callback such as GetConfigForClient
// would miss the steps after a HelloRetryRequest and the second half of a TLS
// 1.2 key exchange.
func (c *handshakeConn) Read(p []byte) (int, error) {
	if c.done.Load() {
		return c.Conn.Read(p)
	}
	c.release()
	n, err := c.Conn.Read(p)
	if n > 0 {
		if aerr := c.acquire(); aerr != nil {
			return 0, aerr
		}
	}
	return n, err
}

func (c *handshakeConn) Write(p []byte) (int, error) {
	if !c.done.Load() {
		c.release()
		c.slots = c.answered
	}
	return c.Conn.Write(p)
}

func (c *handshakeConn) acquire() error {
	select {
	case c.slots <- struct{}{}:
	case <-c.expired.C:
		return os.ErrDeadlineExceeded
	case <-c.closed:
		return net.ErrClosed
	}
	c.held = true
	// Yield while holding the slot. A handshake step can be shorter than a
	// scheduler time slice; each ready handshake would then run and return the
	// slot before the next one looked at it, and none would ever queue. Now the
	// others find it taken and park, and the capture goroutine gets its turn.
	runtime.Gosched()
	return nil
}

func (c *handshakeConn) release() {
	if c.held {
		<-c.slots
		c.held = false
	}
}

func (c *handshakeConn) finish() {
	c.expired.Stop()
	c.release()
	c.done.Store(true)
}
