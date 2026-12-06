/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package server

import (
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"google.golang.org/grpc/credentials"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// Defaults of the pre-handshake throttle.
//
// In TLS 1.3 the server signs its CertificateVerify before it looks at the
// client's certificate, so every ClientHello from any peer that can reach the
// port costs the host key one signature. The throttle keeps a flood of
// unauthenticated connections from reaching the signer at all: a source
// address may open a few connections a second, and only a few handshakes run
// at once; the rest are closed before the TLS handshake starts. A Provider
// holds one long-lived connection (renewed every MaxConnectionAge), so the
// defaults leave it a wide margin. The agent port must still be firewalled to
// the Provider's address ranges: the throttle bounds the harm of a peer that
// can connect, it does not authenticate one.
const (
	// DefaultMaxHandshakes bounds the TLS handshakes in progress at once.
	DefaultMaxHandshakes = 16
	// DefaultPerSourceRate is the sustained new connections per second one
	// source address may open.
	DefaultPerSourceRate = 2.0
	// DefaultPerSourceBurst is the burst of new connections one source
	// address may open.
	DefaultPerSourceBurst = 10
	// DefaultPerSourceHandshakes bounds the handshakes one source may have in
	// progress at once.
	DefaultPerSourceHandshakes = 2
	// DefaultHelloTimeout is how long a new connection may stay silent: it
	// must send its ClientHello within this time or it is closed, and until
	// then it holds no handshake slot.
	DefaultHelloTimeout = 2 * time.Second
	// DefaultHandshakeStall bounds how long a client that has sent its
	// ClientHello may keep its handshake slot without sending the rest of its
	// handshake: with a slot held for the whole connection timeout, a few
	// sources could keep every slot busy.
	DefaultHandshakeStall = 2500 * time.Millisecond
	// maxTrackedSources bounds each generation of the table of source
	// addresses the throttle remembers (see sourceLimiter).
	maxTrackedSources = 4096
	// refusalLogEvery is the shortest interval between two log lines of the
	// same kind of refusal; the lines carry the count suppressed since.
	refusalLogEvery = 30 * time.Second
)

// Lingering on a refused connection. In TLS 1.3 the agent refuses a client
// certificate after the client finished its handshake, and the client is
// already writing (a gRPC client sends its preface and settings at once).
// Were the agent to close the socket outright, the kernel would answer those
// writes with a reset; the client's write fails, and gRPC closes the
// connection before its reader reads the agent's alert, so a refused
// Provider sees an unreachable agent instead of a refusal. The agent instead
// half-closes the connection after the alert and drains it until the client
// hangs up, within bounds: only a connection whose client sent its last
// flight lingers (not a silent one, nor one refused before or stalled during
// the handshake), for refusalLinger and refusalDrainLimit bytes at most, and
// no more than maxLingering at once (beyond that it is closed outright). A
// lingering connection holds no handshake slot.
const (
	// refusalLinger bounds how long a refused connection lingers.
	refusalLinger = 2 * time.Second
	// refusalDrainLimit bounds what a lingering connection reads.
	refusalDrainLimit = 64 << 10
	// maxLingering bounds the connections lingering at once.
	maxLingering = 64
)

// Throttle configures the pre-handshake throttle; a zero field takes its
// default.
type Throttle struct {
	// MaxHandshakes bounds the handshakes in progress at once.
	MaxHandshakes int
	// PerSourceRate and PerSourceBurst are the token bucket of each source
	// address, counted in new connections.
	PerSourceRate float64
	// PerSourceBurst is the bucket size of each source address.
	PerSourceBurst int
	// PerSourceHandshakes bounds the handshakes in progress from one source.
	PerSourceHandshakes int
	// HelloTimeout is how long a connection may stay silent before its
	// ClientHello.
	HelloTimeout time.Duration
	// HandshakeStall is how long a client that has sent its ClientHello may
	// take to send the next flight (its certificate and Finished) while it
	// holds a handshake slot.
	HandshakeStall time.Duration
}

func (t Throttle) withDefaults() Throttle {
	if t.MaxHandshakes <= 0 {
		t.MaxHandshakes = DefaultMaxHandshakes
	}
	if t.PerSourceRate <= 0 {
		t.PerSourceRate = DefaultPerSourceRate
	}
	if t.PerSourceBurst <= 0 {
		t.PerSourceBurst = DefaultPerSourceBurst
	}
	if t.PerSourceHandshakes <= 0 {
		t.PerSourceHandshakes = DefaultPerSourceHandshakes
	}
	if t.HelloTimeout <= 0 {
		t.HelloTimeout = DefaultHelloTimeout
	}
	if t.HandshakeStall <= 0 {
		t.HandshakeStall = DefaultHandshakeStall
	}
	return t
}

// logGate lets a log line through at most once per interval and counts what
// it held back, so that a flood is one line, not one line per connection.
type logGate struct {
	mu         sync.Mutex
	every      time.Duration
	last       time.Time
	suppressed uint64
}

// allow reports whether to log now, and how many lines were held back since
// the last one that went through.
func (g *logGate) allow(now time.Time) (bool, uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.last.IsZero() && now.Sub(g.last) < g.every {
		g.suppressed++
		return false, 0
	}
	n := g.suppressed
	g.suppressed, g.last = 0, now
	return true, n
}

// sourceBucket is one source's token bucket.
type sourceBucket struct {
	tokens float64
	last   time.Time
}

// sourceLimiter limits events per key (a source address) with one token
// bucket each. It remembers at most 2*maxTrackedSources keys, in two
// generations: a key is looked up in the current one and then in the
// previous one (and moved to the current one); when the current one is full
// it becomes the previous one and the old previous one is dropped. So the
// keys forgotten are those not seen for the longest, a new key never has to
// be refused, and the cost of forgetting is amortised O(1) per event, with
// no scan under the lock. A forgotten key starts again with a full bucket.
type sourceLimiter struct {
	mu       sync.Mutex
	rate     float64
	burst    float64
	max      int
	cur, old map[string]*sourceBucket
}

func newSourceLimiter(rate float64, burst int) *sourceLimiter {
	return &sourceLimiter{rate: rate, burst: float64(burst), max: maxTrackedSources,
		cur: map[string]*sourceBucket{}, old: map[string]*sourceBucket{}}
}

// allow takes a token of source at now.
func (l *sourceLimiter) allow(source string, now time.Time) bool {
	if guard.Off(guard.SourceThrottle) {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.cur[source]
	if !ok {
		if b, ok = l.old[source]; ok {
			delete(l.old, source)
		} else {
			b = &sourceBucket{tokens: l.burst, last: now}
		}
		if len(l.cur) >= l.max {
			l.old, l.cur = l.cur, make(map[string]*sourceBucket, l.max)
		}
		l.cur[source] = b
	}
	if el := now.Sub(b.last).Seconds(); el > 0 {
		b.tokens = min(l.burst, b.tokens+el*l.rate)
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// size is the number of keys remembered.
func (l *sourceLimiter) size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.cur) + len(l.old)
}

// sourceOf returns the key of a connection's source: its IPv4 address, or
// its IPv6 address truncated to the /64 (one subscriber or pod network holds
// a whole /64, so keying on the full address would give one host 2^64
// sources).
func sourceOf(c net.Conn) string {
	addr := c.RemoteAddr()
	if addr == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		host = addr.String()
	}
	if ip, perr := netip.ParseAddr(host); perr == nil {
		ip = ip.Unmap()
		if ip.Is6() {
			if p, perr := ip.Prefix(64); perr == nil {
				return p.String()
			}
		}
		return ip.String()
	}
	return host
}

// throttle holds the pre-handshake limits of one server.
type throttle struct {
	cfg     Throttle
	sources *sourceLimiter
	slots   chan struct{}
	log     logr.Logger
	now     func() time.Time

	hsMu       sync.Mutex
	hsBySource map[string]int

	sourceGate, slotGate logGate
	sourceRefused        atomic.Uint64
	slotRefused          atomic.Uint64
	// lingering counts the refused connections lingering now; lingerSet
	// holds them (under lingerMu), so that Shutdown can end them.
	lingering atomic.Int32
	lingerMu  sync.Mutex
	lingerSet map[*acceptedConn]struct{}
	stopped   bool
}

func newThrottle(cfg Throttle, log logr.Logger, now func() time.Time) *throttle {
	cfg = cfg.withDefaults()
	return &throttle{cfg: cfg, sources: newSourceLimiter(cfg.PerSourceRate, cfg.PerSourceBurst),
		slots: make(chan struct{}, cfg.MaxHandshakes), log: log, now: now, hsBySource: map[string]int{},
		lingerSet:  map[*acceptedConn]struct{}{},
		sourceGate: logGate{every: refusalLogEvery}, slotGate: logGate{every: refusalLogEvery}}
}

// listener wraps lis so that a connection from a source above its rate is
// closed before it is returned.
func (t *throttle) listener(lis net.Listener) net.Listener {
	return &throttleListener{Listener: lis, t: t}
}

type throttleListener struct {
	net.Listener
	t *throttle
}

// Accept implements net.Listener.
func (l *throttleListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.t.sources.allow(sourceOf(c), l.t.now()) {
			return &acceptedConn{Conn: c, t: l.t}, nil
		}
		_ = c.Close()
		l.t.sourceRefused.Add(1)
		if ok, n := l.t.sourceGate.allow(l.t.now()); ok {
			l.t.log.Info("connection refused before the handshake: source above its rate", "suppressedSinceLast", n,
				"refusedTotal", l.t.sourceRefused.Load())
		}
	}
}

// acceptedConn is a connection the throttle let through. Closing it closes
// the socket, unless it lingers (see linger and refusalLinger): its own
// close then comes when the client hangs up or the linger ends, and gRPC's
// close of a connection whose handshake failed does nothing.
type acceptedConn struct {
	net.Conn
	t        *throttle
	once     sync.Once
	lingered atomic.Bool
}

// Close implements net.Conn.
func (c *acceptedConn) Close() error {
	if c.lingered.Load() {
		return nil
	}
	return c.Conn.Close()
}

// linger closes the connection after a refused handshake without resetting
// it: the write side is shut (the alert already written is followed by a
// FIN) and what the client sends is read and discarded until it hangs up,
// for refusalLinger and refusalDrainLimit bytes at most. Beyond maxLingering
// lingering connections, or on a connection that cannot half-close, it
// closes the connection outright.
func (c *acceptedConn) linger() {
	c.once.Do(func() {
		cw, ok := c.Conn.(interface{ CloseWrite() error })
		if !ok || guard.Off(guard.RefusalLinger) {
			_ = c.Conn.Close()
			return
		}
		if !c.t.startLinger(c) {
			_ = c.Conn.Close()
			return
		}
		c.lingered.Store(true)
		_ = cw.CloseWrite()
		go func() {
			defer c.t.endLinger(c)
			defer func() { _ = c.Conn.Close() }()
			_ = c.SetReadDeadline(c.t.now().Add(refusalLinger))
			_, _ = io.CopyN(io.Discard, c.Conn, refusalDrainLimit)
		}()
	})
}

// startLinger registers c as lingering; it refuses beyond maxLingering and
// once the server stopped.
func (t *throttle) startLinger(c *acceptedConn) bool {
	t.lingerMu.Lock()
	defer t.lingerMu.Unlock()
	if t.stopped || t.lingering.Load() >= maxLingering {
		return false
	}
	t.lingering.Add(1)
	t.lingerSet[c] = struct{}{}
	return true
}

// endLinger removes c from the lingering connections.
func (t *throttle) endLinger(c *acceptedConn) {
	t.lingerMu.Lock()
	defer t.lingerMu.Unlock()
	if _, ok := t.lingerSet[c]; ok {
		delete(t.lingerSet, c)
		t.lingering.Add(-1)
	}
}

// stop closes every lingering connection and refuses new lingers: a stopped
// server leaves no connection behind.
func (t *throttle) stop() {
	t.lingerMu.Lock()
	t.stopped = true
	conns := make([]*acceptedConn, 0, len(t.lingerSet))
	for c := range t.lingerSet {
		conns = append(conns, c)
	}
	t.lingerMu.Unlock()
	for _, c := range conns {
		_ = c.Conn.Close()
	}
}

// errTooManyHandshakes is returned for a handshake refused because the
// handshake slots, or the source's share of them, are taken.
var errTooManyHandshakes = errors.New("too many handshakes in progress")

// conn is a connection in the handshake: it knows its source, the slot it
// holds (none until the ClientHello has arrived) and the deadline to restore
// once it has.
type conn struct {
	net.Conn
	t      *throttle
	source string

	mu   sync.Mutex
	held bool
	// wrote is set once the server wrote anything (its first flight);
	// flight once the client sent anything after that (its last flight,
	// which carries its certificate); done once the handshake succeeded.
	wrote, flight, done atomic.Bool
}

// Read implements net.Conn.
func (c *conn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 && !c.done.Load() && c.wrote.Load() {
		c.flight.Store(true)
	}
	return n, err
}

// Write implements net.Conn.
func (c *conn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if n > 0 && !c.done.Load() {
		c.wrote.Store(true)
	}
	return n, err
}

// acquire takes a handshake slot for this connection; it is called when the
// ClientHello has arrived, so a connection that stays silent holds nothing,
// and before the server signs anything. At most MaxHandshakes handshakes run
// at once and at most PerSourceHandshakes from one source; the rest fail
// before the signer is asked. The client then has HandshakeStall to send its
// next flight; gRPC resets the deadline itself when the handshake ends.
func (c *conn) acquire() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.held {
		return nil
	}
	t := c.t
	if !guard.Off(guard.HandshakeCap) {
		t.hsMu.Lock()
		if t.hsBySource[c.source] >= t.cfg.PerSourceHandshakes {
			t.hsMu.Unlock()
			t.refuseSlot()
			return errTooManyHandshakes
		}
		t.hsBySource[c.source]++
		t.hsMu.Unlock()
		select {
		case t.slots <- struct{}{}:
		default:
			t.releaseSource(c.source)
			t.refuseSlot()
			return errTooManyHandshakes
		}
	}
	c.held = true
	_ = c.SetReadDeadline(t.now().Add(t.cfg.HandshakeStall))
	return nil
}

// Close gives the slot back before closing the connection. gRPC's TLS
// credentials close a connection whose handshake failed before
// ServerHandshake returns, so a client could otherwise see the close and
// reconnect while the slot was still held.
//
// A handshake that fails after the client sent its last flight (the agent
// refused its certificate) lingers instead of closing (see refusalLinger).
func (c *conn) Close() error {
	c.release()
	if a, ok := c.Conn.(*acceptedConn); ok && !c.done.Load() && c.flight.Load() {
		a.linger()
		return nil
	}
	return c.Conn.Close()
}

// release gives the slot back; it is safe to call twice.
func (c *conn) release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.held {
		return
	}
	c.held = false
	if !guard.Off(guard.HandshakeCap) {
		<-c.t.slots
		c.t.releaseSource(c.source)
	}
}

func (t *throttle) releaseSource(source string) {
	t.hsMu.Lock()
	defer t.hsMu.Unlock()
	if t.hsBySource[source] <= 1 {
		delete(t.hsBySource, source)
		return
	}
	t.hsBySource[source]--
}

func (t *throttle) refuseSlot() {
	t.slotRefused.Add(1)
	if ok, n := t.slotGate.allow(t.now()); ok {
		t.log.Info("handshake refused: too many handshakes in progress", "suppressedSinceLast", n,
			"refusedTotal", t.slotRefused.Load())
	}
}

// acquire is the TLS configuration's hook for the ClientHello: it takes the
// slot of the connection the hello came on.
func (t *throttle) acquire(hello net.Conn) error {
	c, ok := hello.(*conn)
	if !ok {
		return errors.New("handshake on a connection the throttle did not see")
	}
	return c.acquire()
}

// creds wraps transport credentials so that a connection must send its
// ClientHello within HelloTimeout, holding no slot until then; it takes a
// slot (see conn.acquire) for the rest of the handshake and gives it back
// when the handshake ends.
func (t *throttle) creds(inner credentials.TransportCredentials) credentials.TransportCredentials {
	return &cappedCreds{TransportCredentials: inner, t: t}
}

type cappedCreds struct {
	credentials.TransportCredentials
	t *throttle
}

// ServerHandshake implements credentials.TransportCredentials.
func (c *cappedCreds) ServerHandshake(raw net.Conn) (net.Conn, credentials.AuthInfo, error) {
	// gRPC has set a deadline for the whole handshake; until the ClientHello
	// is in allow only HelloTimeout, and after it HandshakeStall per flight.
	cn := &conn{Conn: raw, t: c.t, source: sourceOf(raw)}
	defer cn.release()
	_ = raw.SetReadDeadline(c.t.now().Add(c.t.cfg.HelloTimeout))
	out, info, err := c.TransportCredentials.ServerHandshake(cn)
	if err == nil {
		cn.done.Store(true)
	}
	return out, info, err
}

// Clone implements credentials.TransportCredentials.
func (c *cappedCreds) Clone() credentials.TransportCredentials {
	return &cappedCreds{TransportCredentials: c.TransportCredentials.Clone(), t: c.t}
}
