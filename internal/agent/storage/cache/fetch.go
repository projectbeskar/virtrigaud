//go:build virtrigaud_dev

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

package cache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// Fetch defaults.
const (
	// DefaultMaxImageBytes caps an image download (64 GiB).
	DefaultMaxImageBytes uint64 = 64 << 30
	// DefaultIdleTimeout is how long a download may make no progress.
	DefaultIdleTimeout = 2 * time.Minute
	// DefaultMaxRedirects is the number of redirect hops followed.
	DefaultMaxRedirects = 3
	// floorRate is the slowest download rate the default total timeout
	// allows for (50 MB/s), plus fixedSlack.
	floorRate  = 50 * 1000 * 1000
	fixedSlack = 10 * time.Minute
	// chunkSize is the read and sparse-detection unit.
	chunkSize = 64 << 10
	// maxHeaderBytes bounds a response's headers.
	maxHeaderBytes = 64 << 10
	// connectTimeout bounds one TCP connect.
	connectTimeout = 30 * time.Second
	// identity is the only accepted Content-Encoding.
	identity = "identity"
)

// DefaultTotalTimeout returns the default total time a download of at most
// maxBytes may take: maxBytes at 50 MB/s plus ten minutes.
func DefaultTotalTimeout(maxBytes uint64) time.Duration {
	secs := maxBytes / floorRate
	if secs > uint64(24*time.Hour/time.Second) {
		secs = uint64(24 * time.Hour / time.Second)
	}
	return time.Duration(secs)*time.Second + fixedSlack // #nosec G115 -- bounded above
}

// convertFloorRate is the slowest rate the default publish deadline allows
// for converting and hashing a converted image's output (the same 50 MB/s as
// floorRate), per byte of the virtual size.
const convertFloorRate = floorRate

// DefaultPublishDeadline returns the default time one publish may take: the
// download's DefaultTotalTimeout(maxImageBytes) and, when a converter is set
// (converter true), the conversion and the hash of up to maxVirtualBytes of
// output at 50 MB/s. The conversion term is bounded at 24 hours, so the
// whole deadline never exceeds 48 hours plus the fixed slack.
func DefaultPublishDeadline(maxImageBytes, maxVirtualBytes uint64, converter bool) time.Duration {
	d := DefaultTotalTimeout(maxImageBytes)
	if !converter {
		return d
	}
	secs := maxVirtualBytes / convertFloorRate
	if secs > uint64(24*time.Hour/time.Second) {
		secs = uint64(24 * time.Hour / time.Second)
	}
	return d + time.Duration(secs)*time.Second // #nosec G115 -- bounded above
}

// Resolver resolves a host name. *net.Resolver satisfies it.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Dialer opens a connection to an address. *net.Dialer satisfies it. The
// fetcher always hands it an IP literal and a port.
type Dialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

// FetchOptions configure a Fetcher.
type FetchOptions struct {
	// Allow is the image source allow-list. Nil allows nothing.
	Allow *AllowList
	// Resolver resolves host names; nil uses net.DefaultResolver.
	Resolver Resolver
	// Dialer opens connections; nil uses a net.Dialer with a 30 s connect
	// timeout.
	Dialer Dialer
	// RootCAs are the trusted roots; nil uses the system roots.
	RootCAs *x509.CertPool
	// OwnAddrs returns the agent's own listening addresses, refused as
	// download targets unless an entry's AllowedCIDRs name them. Nil means
	// none are known.
	OwnAddrs func() []netip.Addr
	// MaxBytes caps a download; 0 means DefaultMaxImageBytes.
	MaxBytes uint64
	// IdleTimeout bounds a stretch without progress; 0 means
	// DefaultIdleTimeout.
	IdleTimeout time.Duration
	// TotalTimeout bounds the whole download; 0 means
	// DefaultTotalTimeout(MaxBytes).
	TotalTimeout time.Duration
}

// Fetcher downloads images from allowed sources.
type Fetcher struct {
	o FetchOptions
}

// NewFetcher returns a Fetcher with the defaults filled in.
func NewFetcher(o FetchOptions) *Fetcher {
	if o.Resolver == nil {
		o.Resolver = net.DefaultResolver
	}
	if o.Dialer == nil {
		o.Dialer = &net.Dialer{Timeout: connectTimeout}
	}
	if o.MaxBytes == 0 {
		o.MaxBytes = DefaultMaxImageBytes
	}
	if o.IdleTimeout == 0 {
		o.IdleTimeout = DefaultIdleTimeout
	}
	if o.TotalTimeout == 0 {
		o.TotalTimeout = DefaultTotalTimeout(o.MaxBytes)
	}
	return &Fetcher{o: o}
}

// MaxBytes returns the download cap.
func (f *Fetcher) MaxBytes() uint64 { return f.o.MaxBytes }

// Match checks a URL against the fetcher's allow-list.
func (f *Fetcher) Match(raw string) (*Match, error) { return f.o.Allow.Match(raw) }

// Causes of the fetcher's own cancellations.
var (
	errIdle  = errors.New("image download made no progress")
	errTotal = errors.New("image download took too long")
)

// special reports whether ip is an address a download never goes to unless
// an entry names it: loopback, link-local, unspecified or multicast.
func special(ip netip.Addr) bool {
	return ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() ||
		ip.IsMulticast() || ip.IsInterfaceLocalMulticast()
}

// nonGlobalRanges are ranges that are not reachable public addresses, or
// that embed an IPv4 address (so that a translator could reach an internal
// one): shared address space (carrier-grade NAT), "this network",
// IETF protocol assignments, benchmarking, reserved and broadcast, the
// IPv4-compatible and IPv4-mapped forms, NAT64, 6to4, Teredo, the discard
// prefix and the deprecated IPv6 site-local range. Private ranges (RFC 1918, unique local) are checked with
// netip's IsPrivate.
var nonGlobalRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("255.255.255.255/32"),
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("::ffff:0:0/96"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("fec0::/10"),
}

// nonGlobal reports whether ip is not a global unicast address: private,
// shared, reserved, or a translation or tunnelling form. An internal mirror
// must be named with an entry's address ranges.
func nonGlobal(ip netip.Addr) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return true
	}
	for _, p := range nonGlobalRanges {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

func (f *Fetcher) own(ip netip.Addr) bool {
	if f.o.OwnAddrs == nil {
		return false
	}
	for _, a := range f.o.OwnAddrs() {
		if a.Unmap() == ip {
			return true
		}
	}
	return false
}

// addrAllowed reports whether one of entries admits ip: an entry with
// address ranges admits exactly those ranges; one without admits any address
// that is not special and not the agent's own.
func (f *Fetcher) addrAllowed(ip netip.Addr, entries []entry) bool {
	for _, e := range entries {
		if len(e.cidrs) > 0 && !guard.Off(guard.CacheIPAllowedCIDRs) {
			for _, p := range e.cidrs {
				if p.Contains(ip) {
					return true
				}
			}
			continue
		}
		if special(ip) && !guard.Off(guard.CacheIPRefuseSpecial) {
			continue
		}
		if nonGlobal(ip) && !special(ip) && !guard.Off(guard.CacheIPRefuseNonGlobal) {
			continue
		}
		if f.own(ip) && !guard.Off(guard.CacheIPRefuseOwn) {
			continue
		}
		return true
	}
	return false
}

// dial resolves the host once, checks every address and dials a checked
// address itself (never the name: a second resolution could answer
// differently). It is the transport's only way to open a connection.
func (f *Fetcher) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, portS, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fail(ReasonSourceNotAllowed, SubAddress)
	}
	port, err := strconv.Atoi(portS)
	if err != nil {
		return nil, fail(ReasonSourceNotAllowed, SubAddress)
	}
	chost, ok := canonicalHost(host)
	if !ok {
		return nil, fail(ReasonSourceNotAllowed, SubAddress)
	}
	entries := f.o.Allow.entriesFor(chost, port)
	if len(entries) == 0 {
		// Defence in depth: the URL and every redirect matched an entry
		// already; a connection to anything else (a proxy, say) is refused.
		return nil, fail(ReasonSourceNotAllowed, SubAddress)
	}
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(chost); err == nil {
		ips = []netip.Addr{ip}
	} else {
		ips, err = f.o.Resolver.LookupNetIP(ctx, "ip", chost)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fail(ReasonFetchFailed, SubDNS)
		}
	}
	var last error = fail(ReasonSourceNotAllowed, SubAddress)
	for _, ip := range ips {
		if !guard.Off(guard.CacheIPUnmap) {
			ip = ip.Unmap()
		}
		if !f.addrAllowed(ip, entries) {
			continue
		}
		target := net.JoinHostPort(ip.String(), portS)
		if guard.Off(guard.CacheDialPinned) {
			target = addr
		}
		c, err := f.o.Dialer.DialContext(ctx, network, target)
		if err == nil {
			return c, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		last = fail(ReasonFetchFailed, SubConnect)
	}
	return nil, last
}

// checkRedirect follows a redirect only to a URL the allow-list allows, at
// most DefaultMaxRedirects hops.
func (f *Fetcher) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > DefaultMaxRedirects && !guard.Off(guard.CacheRedirectLimit) {
		return fail(ReasonSourceNotAllowed, SubRedirect)
	}
	if guard.Off(guard.CacheRedirectRecheck) {
		return nil
	}
	if _, err := f.o.Allow.Match(req.URL.String()); err != nil {
		return fail(ReasonSourceNotAllowed, SubRedirect)
	}
	return nil
}

// noProxy is the transport's proxy function: none, whatever the
// environment says.
func noProxy(r *http.Request) (*url.URL, error) {
	if guard.Off(guard.CacheNoProxyEnv) {
		return httpproxy.FromEnvironment().ProxyFunc()(r.URL)
	}
	return nil, nil
}

// Response is an open download: the headers are checked, the body is not
// read yet. Close it.
type Response struct {
	f      *Fetcher
	resp   *http.Response
	tr     *http.Transport
	ctx    context.Context
	cancel context.CancelCauseFunc
	stop   context.CancelFunc
	idle   *time.Timer
	// Length is the declared length, or -1 when unknown.
	Length int64
}

// Open sends the request for the matched URL and checks the response's
// status, content encoding and declared length. The download is bounded by
// ctx, the total timeout and the idle timeout from here on.
func (f *Fetcher) Open(ctx context.Context, m *Match) (*Response, error) {
	if m == nil || m.URL == nil {
		return nil, denied()
	}
	tctx, stop := context.WithCancel(ctx)
	if !guard.Off(guard.CacheTotalTimeout) {
		tctx, stop = context.WithTimeoutCause(ctx, f.o.TotalTimeout, errTotal)
	}
	rctx, cancel := context.WithCancelCause(tctx)
	r := &Response{f: f, ctx: rctx, cancel: cancel, stop: stop, Length: -1}
	if !guard.Off(guard.CacheIdleTimeout) {
		r.idle = time.AfterFunc(f.o.IdleTimeout, func() { cancel(errIdle) })
	}
	r.tr = &http.Transport{
		Proxy:                  noProxy,
		DialContext:            f.dial,
		TLSClientConfig:        &tls.Config{RootCAs: f.o.RootCAs, MinVersion: tls.VersionTLS12},
		DisableCompression:     !guard.Off(guard.CacheDisableCompression),
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: maxHeaderBytes,
		ResponseHeaderTimeout:  f.o.IdleTimeout,
		TLSHandshakeTimeout:    f.o.IdleTimeout,
	}
	client := &http.Client{Transport: r.tr, CheckRedirect: f.checkRedirect}
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, m.URL.String(), nil)
	if err != nil {
		r.Close()
		return nil, denied()
	}
	resp, err := client.Do(req)
	if err != nil {
		e := r.classify(err)
		r.Close()
		return nil, e
	}
	r.resp = resp
	r.progress()
	if resp.StatusCode != http.StatusOK {
		r.Close()
		return nil, fail(ReasonFetchFailed, SubHTTPStatus)
	}
	if ce := strings.TrimSpace(resp.Header.Get("Content-Encoding")); ce != "" && !strings.EqualFold(ce, identity) &&
		!guard.Off(guard.CacheRefuseContentEncoding) {
		r.Close()
		return nil, fail(ReasonFormatUnsupported, SubEncoding)
	}
	if resp.ContentLength >= 0 {
		r.Length = resp.ContentLength
		if uint64(resp.ContentLength) > f.o.MaxBytes && !guard.Off(guard.CacheContentLengthCap) {
			r.Close()
			return nil, fail(ReasonTooLarge, "")
		}
	}
	return r, nil
}

// progress re-arms the idle timer.
func (r *Response) progress() {
	if r.idle != nil {
		r.idle.Reset(r.f.o.IdleTimeout)
	}
}

// progressReader re-arms the idle timer on every read that returns bytes,
// and remembers a body that ended early (a truncated chunked body is
// reported by the transport as io.ErrUnexpectedEOF, which io.ReadFull would
// otherwise pass off as a short last chunk).
type progressReader struct {
	r         *Response
	truncated bool
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.resp.Body.Read(b)
	if n > 0 {
		p.r.progress()
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		p.truncated = true
	}
	return n, err
}

// Close releases the download: the body, the connection, the timers.
func (r *Response) Close() {
	if r.idle != nil {
		r.idle.Stop()
	}
	if r.resp != nil {
		_ = r.resp.Body.Close()
	}
	r.cancel(context.Canceled)
	r.stop()
	r.tr.CloseIdleConnections()
}

// classify maps a transport error to a closed reason. The error itself is
// dropped: a *url.Error quotes the full URL.
func (r *Response) classify(err error) *Error {
	var ce *Error
	if errors.As(err, &ce) {
		return ce
	}
	cause := context.Cause(r.ctx)
	if errors.Is(cause, errIdle) || errors.Is(cause, errTotal) {
		return fail(ReasonFetchFailed, SubTimeout)
	}
	if r.ctx.Err() != nil {
		return fail(ReasonFetchFailed, SubTimeout)
	}
	var cve *tls.CertificateVerificationError
	var rhe tls.RecordHeaderError
	var ae tls.AlertError
	var uae x509.UnknownAuthorityError
	var he x509.HostnameError
	var cie x509.CertificateInvalidError
	if errors.As(err, &cve) || errors.As(err, &rhe) || errors.As(err, &ae) || errors.As(err, &uae) || errors.As(err, &he) || errors.As(err, &cie) {
		return fail(ReasonFetchFailed, SubTLS)
	}
	return fail(ReasonFetchFailed, SubConnect)
}

// Sink receives the image bytes. *fsx.File satisfies it.
type Sink interface {
	WriteAt(p []byte, off int64) (int, error)
	Truncate(size int64) error
}

// SinkError is a local write failure while streaming: it is about the pool,
// not the source, and it keeps the underlying error for the caller to
// classify (no space, an I/O fault).
type SinkError struct {
	// Err is the write or truncate error.
	Err error
}

// Error implements error.
func (e *SinkError) Error() string { return "write the image: " + e.Err.Error() }

// Unwrap returns the underlying error.
func (e *SinkError) Unwrap() error { return e.Err }

// Stream copies the body into sink, hashing the bytes exactly as received.
// Aligned all-zero chunks are not written (the file stays sparse); the file
// is truncated to the full length at the end. It returns the length, or a
// closed reason: the size cap, a timeout, a digest that differs from want.
func (r *Response) Stream(sink Sink, want [sha256.Size]byte) (uint64, error) {
	h := sha256.New()
	buf := make([]byte, chunkSize)
	zero := make([]byte, chunkSize)
	var n uint64
	body := &progressReader{r: r}
	for {
		k, err := io.ReadFull(body, buf)
		if k > 0 {
			n += uint64(k) // #nosec G115 -- k >= 0
			if n > r.f.o.MaxBytes && !guard.Off(guard.CacheSizeCap) {
				return n, fail(ReasonTooLarge, "")
			}
			_, _ = h.Write(buf[:k])
			if k != chunkSize || !bytes.Equal(buf, zero) {
				if _, werr := sink.WriteAt(buf[:k], int64(n)-int64(k)); werr != nil { // #nosec G115 -- n is capped
					return n, &SinkError{Err: werr}
				}
			}
		}
		if body.truncated && !guard.Off(guard.CacheTruncatedBody) {
			return n, fail(ReasonFetchFailed, SubConnect)
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			break
		}
		if err != nil {
			return n, r.classify(err)
		}
	}
	if r.Length >= 0 && n != uint64(r.Length) {
		// A body shorter than declared: the connection ended early.
		return n, fail(ReasonFetchFailed, SubConnect)
	}
	if err := sink.Truncate(int64(n)); err != nil { // #nosec G115 -- n is capped
		return n, &SinkError{Err: err}
	}
	var got [sha256.Size]byte
	copy(got[:], h.Sum(nil))
	if got != want && !guard.Off(guard.CacheDigestVerify) {
		return n, fail(ReasonDigestMismatch, "")
	}
	return n, nil
}
