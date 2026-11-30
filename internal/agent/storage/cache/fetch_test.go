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
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// image returns test image bytes: a data chunk, two aligned zero chunks and
// a short data tail.
func testImage() []byte {
	b := bytes.Repeat([]byte("vrtg"), chunkSize/4)
	b = append(b, make([]byte, 2*chunkSize)...)
	return append(b, []byte("tail-bytes")...)
}

func serveBytes(b []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		_, _ = w.Write(b)
	}
}

// A download hashes the bytes as received, writes data chunks and leaves
// aligned zero chunks as holes, and truncates to the full length.
func TestFetchStreamsAndHashes(t *testing.T) {
	f := newFx(t)
	img := testImage()
	f.mux.HandleFunc("/img/a.raw", serveBytes(img))
	s, err := f.fetch(context.Background(), f.fetcher(), f.url("/img/a.raw"), sha256.Sum256(img))
	require.NoError(t, err)
	assert.Equal(t, img, s.data)
	assert.Equal(t, 2, s.writes, "the two zero chunks are skipped")
}

// A digest mismatch is refused (definite).
func TestFetchDigestMismatch(t *testing.T) {
	f := newFx(t)
	f.mux.HandleFunc("/img/a.raw", serveBytes(testImage()))
	_, err := f.fetch(context.Background(), f.fetcher(), f.url("/img/a.raw"), sha256.Sum256([]byte("other")))
	requireReason(t, err, ReasonDigestMismatch, "")
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.True(t, e.Definite())
}

// A body beyond the cap is refused while streaming.
func TestFetchSizeCap(t *testing.T) {
	f := newFx(t)
	img := testImage()
	f.mux.HandleFunc("/img/a.raw", func(w http.ResponseWriter, _ *http.Request) {
		// No Content-Length: chunked, so only the stream cap can stop it.
		_ = http.NewResponseController(w).Flush()
		_, _ = w.Write(img)
	})
	f.o.MaxBytes = uint64(len(img)) - 1
	_, err := f.fetch(context.Background(), f.fetcher(), f.url("/img/a.raw"), sha256.Sum256(img))
	requireReason(t, err, ReasonTooLarge, "")
}

// A declared length beyond the cap is refused before the body is read.
func TestFetchContentLengthCap(t *testing.T) {
	f := newFx(t)
	f.mux.HandleFunc("/img/a.raw", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000000")
		_, _ = w.Write([]byte("x"))
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	})
	f.o.MaxBytes = 1000
	f.o.IdleTimeout = 5 * time.Second
	start := time.Now()
	_, err := f.fetch(context.Background(), f.fetcher(), f.url("/img/a.raw"), [32]byte{})
	requireReason(t, err, ReasonTooLarge, "")
	assert.Less(t, time.Since(start), 3*time.Second)
}

// A body that stalls is stopped by the idle timeout.
func TestFetchIdleTimeout(t *testing.T) {
	f := newFx(t)
	f.mux.HandleFunc("/img/a.raw", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, chunkSize))
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	})
	f.o.IdleTimeout = 200 * time.Millisecond
	f.o.TotalTimeout = 20 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	start := time.Now()
	_, err := f.fetch(ctx, f.fetcher(), f.url("/img/a.raw"), [32]byte{})
	requireReason(t, err, ReasonFetchFailed, SubTimeout)
	assert.Less(t, time.Since(start), 3*time.Second, "the idle timeout, not the caller, stopped it")
}

// A body that trickles forever is stopped by the total timeout.
func TestFetchTotalTimeout(t *testing.T) {
	f := newFx(t)
	f.mux.HandleFunc("/img/a.raw", func(w http.ResponseWriter, r *http.Request) {
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-tick.C:
				_, _ = w.Write([]byte("x"))
				_ = http.NewResponseController(w).Flush()
			}
		}
	})
	f.o.IdleTimeout = 2 * time.Second
	f.o.TotalTimeout = 300 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, err := f.fetch(ctx, f.fetcher(), f.url("/img/a.raw"), [32]byte{})
	requireReason(t, err, ReasonFetchFailed, SubTimeout)
	assert.Less(t, time.Since(start), 3*time.Second, "the total timeout, not the caller, stopped it")
}

// The client never asks for compression, so nothing is decoded before
// hashing.
func TestFetchNeverAsksForCompression(t *testing.T) {
	f := newFx(t)
	img := testImage()
	var asked atomic.Bool
	f.mux.HandleFunc("/img/a.raw", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			asked.Store(true)
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			_, _ = gz.Write(img)
			_ = gz.Close()
			return
		}
		_, _ = w.Write(img)
	})
	_, err := f.fetch(context.Background(), f.fetcher(), f.url("/img/a.raw"), sha256.Sum256(img))
	require.NoError(t, err)
	assert.False(t, asked.Load(), "the request asked for a compressed body")
}

// A response with a content encoding other than identity is refused and
// never decoded.
func TestFetchRefusesContentEncoding(t *testing.T) {
	f := newFx(t)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, _ = gz.Write(testImage())
	require.NoError(t, gz.Close())
	compressed := buf.Bytes()
	f.mux.HandleFunc("/img/a.raw", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(compressed)
	})
	_, err := f.fetch(context.Background(), f.fetcher(), f.url("/img/a.raw"), sha256.Sum256(compressed))
	requireReason(t, err, ReasonFormatUnsupported, SubEncoding)
}

// A redirect off the allow-list is refused and never followed.
func TestFetchRedirectOffAllowList(t *testing.T) {
	f := newFx(t)
	var evilHit atomic.Bool
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { evilHit.Store(true) }))
	defer evil.Close()
	f.res.set("evil.test", "127.0.0.1")
	_, evilPort, _ := net.SplitHostPort(strings.TrimPrefix(evil.URL, "http://"))
	f.mux.HandleFunc("/img/a.raw", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://evil.test:"+evilPort+"/img/a.raw", http.StatusFound)
	})
	f.mux.HandleFunc("/img/b.raw", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/other/b.raw", http.StatusFound)
	})
	f.mux.HandleFunc("/other/b.raw", serveBytes(testImage()))
	fe := f.fetcher()
	_, err := f.fetch(context.Background(), fe, f.url("/img/a.raw"), [32]byte{})
	requireReason(t, err, ReasonSourceNotAllowed, SubRedirect)
	assert.False(t, evilHit.Load())
	_, err = f.fetch(context.Background(), fe, f.url("/img/b.raw"), sha256.Sum256(testImage()))
	requireReason(t, err, ReasonSourceNotAllowed, SubRedirect)
}

// A redirect to an allowed host whose address is loopback (no address range
// names it) is refused at the dial.
func TestFetchRedirectToDisallowedAddress(t *testing.T) {
	f := newFx(t)
	f.res.set("lan.test", "127.0.0.1")
	f.mux.HandleFunc("/img/a.raw", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://lan.test:"+strconv.Itoa(f.port())+"/img/a.raw", http.StatusFound)
	})
	fe := f.fetcher(Source{ID: "lan", Scheme: SchemeHTTP, Host: "lan.test", Port: f.port(), PathPrefix: "/img/"})
	_, err := f.fetch(context.Background(), fe, f.url("/img/a.raw"), sha256.Sum256(testImage()))
	requireReason(t, err, ReasonSourceNotAllowed, SubAddress)
	for _, d := range f.dl.dialled() {
		assert.Equal(t, "127.0.0.1:"+strconv.Itoa(f.port()), d)
	}
	assert.Len(t, f.dl.dialled(), 1, "only the first hop was dialled")
}

// At most three redirects are followed.
func TestFetchRedirectLimit(t *testing.T) {
	f := newFx(t)
	img := testImage()
	for i := 0; i < 4; i++ {
		next := "/img/r" + strconv.Itoa(i+1)
		f.mux.HandleFunc("/img/r"+strconv.Itoa(i), func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, next, http.StatusFound) })
	}
	f.mux.HandleFunc("/img/r4", serveBytes(img))
	fe := f.fetcher()
	_, err := f.fetch(context.Background(), fe, f.url("/img/r1"), sha256.Sum256(img))
	require.NoError(t, err, "three hops")
	_, err = f.fetch(context.Background(), fe, f.url("/img/r0"), sha256.Sum256(img))
	requireReason(t, err, ReasonSourceNotAllowed, SubRedirect)
}

// Loopback, link-local and unspecified addresses are refused when no
// address range names them; nothing is dialled.
func TestFetchRefusesSpecialAddresses(t *testing.T) {
	for _, addr := range []string{"127.0.0.1", "169.254.169.254", "fe80::1", "0.0.0.0", "::1", "224.0.0.1"} {
		f := newFx(t)
		f.src.AllowedCIDRs = nil
		f.res.set(testHost, addr)
		_, err := f.fetch(context.Background(), f.fetcher(), f.url("/img/a.raw"), [32]byte{})
		requireReason(t, err, ReasonSourceNotAllowed, SubAddress)
		assert.Empty(t, f.dl.dialled(), addr)
	}
}

// The agent's own address is refused unless a range names it.
func TestFetchRefusesOwnAddress(t *testing.T) {
	f := newFx(t)
	f.src.AllowedCIDRs = nil
	f.res.set(testHost, "192.0.2.20")
	f.o.OwnAddrs = func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("192.0.2.20")} }
	_, err := f.fetch(context.Background(), f.fetcher(), f.url("/img/a.raw"), [32]byte{})
	requireReason(t, err, ReasonSourceNotAllowed, SubAddress)
	assert.Empty(t, f.dl.dialled())
}

// An entry's address ranges restrict the dialled address.
func TestFetchAllowedCIDRsRestrict(t *testing.T) {
	f := newFx(t)
	f.res.set(testHost, "192.0.2.10")
	_, err := f.fetch(context.Background(), f.fetcher(), f.url("/img/a.raw"), [32]byte{})
	requireReason(t, err, ReasonSourceNotAllowed, SubAddress)
	assert.Empty(t, f.dl.dialled())
}

// DNS rebinding: the host is resolved once and the checked address is
// dialled; a resolver that answers differently the second time is never
// asked again.
func TestFetchDialsTheCheckedAddress(t *testing.T) {
	f := newFx(t)
	img := testImage()
	f.mux.HandleFunc("/img/a.raw", serveBytes(img))
	f.res.answer = func(host string, n int) []netip.Addr {
		if host == testHost && n > 1 {
			return []netip.Addr{netip.MustParseAddr("127.0.0.66")}
		}
		return nil
	}
	_, err := f.fetch(context.Background(), f.fetcher(), f.url("/img/a.raw"), sha256.Sum256(img))
	require.NoError(t, err)
	assert.Equal(t, 1, f.res.count(testHost))
	assert.Equal(t, []string{"127.0.0.1:" + strconv.Itoa(f.port())}, f.dl.dialled())
}

// A proxy from the environment is never used.
func TestFetchIgnoresProxyEnvironment(t *testing.T) {
	f := newFx(t)
	img := testImage()
	f.mux.HandleFunc("/img/a.raw", serveBytes(img))
	t.Setenv("HTTP_PROXY", "http://proxy.test:3128")
	t.Setenv("http_proxy", "http://proxy.test:3128")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	_, err := f.fetch(context.Background(), f.fetcher(), f.url("/img/a.raw"), sha256.Sum256(img))
	require.NoError(t, err)
	for _, d := range f.dl.dialled() {
		assert.NotContains(t, d, "3128")
	}
}

// Failures map to closed reasons.
func TestFetchFailureReasons(t *testing.T) {
	f := newFx(t)
	f.mux.HandleFunc("/img/missing.raw", http.NotFound)
	f.mux.HandleFunc("/img/short.raw", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("short"))
	})
	fe := f.fetcher(Source{ID: "nodns", Scheme: SchemeHTTP, Host: "nodns.test", Port: f.port(), PathPrefix: "/img/", AllowedCIDRs: []string{"127.0.0.1/32"}})
	_, err := f.fetch(context.Background(), fe, f.url("/img/missing.raw"), [32]byte{})
	requireReason(t, err, ReasonFetchFailed, SubHTTPStatus)
	_, err = f.fetch(context.Background(), fe, f.url("/img/short.raw"), [32]byte{})
	requireReason(t, err, ReasonFetchFailed, SubConnect)
	_, err = f.fetch(context.Background(), fe, "http://nodns.test:"+strconv.Itoa(f.port())+"/img/a.raw", [32]byte{})
	requireReason(t, err, ReasonFetchFailed, SubDNS)
}

// HTTPS: the server's certificate is checked against the configured roots
// (the dial goes to the checked address, the name is still verified).
func TestFetchTLS(t *testing.T) {
	img := testImage()
	srv := httptest.NewTLSServer(serveBytes(img))
	defer srv.Close()
	_, portS, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	port, _ := strconv.Atoi(portS)
	res := newResolver()
	res.set("example.com", "127.0.0.1")
	al, err := NewAllowList([]Source{{ID: "tls", Host: "example.com", Port: port, PathPrefix: "/img/", AllowedCIDRs: []string{"127.0.0.0/8"}}})
	require.NoError(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	raw := "https://example.com:" + portS + "/img/a.raw?token=CANARY-TOKEN"
	f := &fx{t: t}
	ok := NewFetcher(FetchOptions{Allow: al, Resolver: res, Dialer: &recDialer{res: res}, RootCAs: roots})
	_, err = f.fetch(context.Background(), ok, raw, sha256.Sum256(img))
	require.NoError(t, err)
	untrusted := NewFetcher(FetchOptions{Allow: al, Resolver: res, Dialer: &recDialer{res: res}, RootCAs: x509.NewCertPool()})
	_, err = f.fetch(context.Background(), untrusted, raw, sha256.Sum256(img))
	requireReason(t, err, ReasonFetchFailed, SubTLS)
	assert.NotContains(t, err.Error(), "CANARY")
}

// No error of a failed download quotes the URL: a canary in the query
// survives none of 404, a redirect off the list, a timeout, a DNS failure.
func TestFetchErrorsCarryNoURL(t *testing.T) {
	f := newFx(t)
	f.mux.HandleFunc("/img/missing.raw", http.NotFound)
	f.mux.HandleFunc("/img/away.raw", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://evil.test/x?CANARY-TOKEN", http.StatusFound)
	})
	f.mux.HandleFunc("/img/stall.raw", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	f.o.IdleTimeout = 200 * time.Millisecond
	fe := f.fetcher(Source{ID: "nodns", Scheme: SchemeHTTP, Host: "nodns.test", Port: f.port(), PathPrefix: "/img/", AllowedCIDRs: []string{"127.0.0.1/32"}})
	for _, u := range []string{
		f.url("/img/missing.raw?token=CANARY-TOKEN"),
		f.url("/img/away.raw?token=CANARY-TOKEN"),
		f.url("/img/stall.raw?token=CANARY-TOKEN"),
		"http://nodns.test:" + strconv.Itoa(f.port()) + "/img/a.raw?token=CANARY-TOKEN",
		"http://evil.test/img/a.raw?token=CANARY-TOKEN",
	} {
		_, err := f.fetch(context.Background(), fe, u, [32]byte{})
		require.Error(t, err, u)
		assert.NotContains(t, err.Error(), "CANARY")
		assert.NotContains(t, err.Error(), ".test")
		r, _ := ReasonOf(err)
		assert.NotEmpty(t, r, "a closed reason")
	}
}

// A local write failure is reported as a sink error, not as the source's.
func TestFetchSinkError(t *testing.T) {
	f := newFx(t)
	f.mux.HandleFunc("/img/a.raw", serveBytes(testImage()))
	fe := f.fetcher()
	m, err := fe.Match(f.url("/img/a.raw"))
	require.NoError(t, err)
	r, err := fe.Open(context.Background(), m)
	require.NoError(t, err)
	defer r.Close()
	_, err = r.Stream(&memSink{err: assert.AnError}, [32]byte{})
	var se *SinkError
	require.ErrorAs(t, err, &se)
	assert.ErrorIs(t, err, assert.AnError)
}

func TestDefaultTotalTimeout(t *testing.T) {
	assert.Equal(t, fixedSlack+time.Duration(DefaultMaxImageBytes/floorRate)*time.Second, DefaultTotalTimeout(DefaultMaxImageBytes))
	assert.Equal(t, fixedSlack+24*time.Hour, DefaultTotalTimeout(1<<62))
}

// Non-global addresses are refused unless an entry's address ranges name
// them: private, unique local, shared (carrier-grade NAT), "this network",
// broadcast, reserved, and the IPv4-compatible, NAT64, 6to4 and Teredo
// forms (which could reach an internal IPv4 address through a translator).
// Private addresses are built from bytes so that no internal address is
// written out.
func TestFetchRefusesNonGlobalAddresses(t *testing.T) {
	addrs := []netip.Addr{
		netip.AddrFrom4([4]byte{10, 1, 2, 3}),
		netip.AddrFrom4([4]byte{172, 16, 0, 9}),
		netip.AddrFrom4([4]byte{192, 168, 1, 1}),
		netip.MustParseAddr("100.100.100.200"),
		netip.MustParseAddr("100.64.0.1"),
		netip.MustParseAddr("0.1.2.3"),
		netip.MustParseAddr("255.255.255.255"),
		netip.MustParseAddr("240.0.0.1"),
		netip.MustParseAddr("192.0.0.170"),
		netip.MustParseAddr("198.18.0.1"),
		netip.MustParseAddr("fd00:ec2::254"),
		netip.MustParseAddr("fc00::1"),
		netip.MustParseAddr("::7f00:1"),
		netip.MustParseAddr("64:ff9b::7f00:1"),
		netip.MustParseAddr("64:ff9b:1::1"),
		netip.MustParseAddr("2002:7f00:1::1"),
		netip.MustParseAddr("2001:0:4136:e378::1"),
		netip.MustParseAddr("100::1"),
		netip.MustParseAddr("fec0::1"),
	}
	for _, a := range addrs {
		f := newFx(t)
		f.src.AllowedCIDRs = nil
		f.res.answer = func(string, int) []netip.Addr { return []netip.Addr{a} }
		_, err := f.fetch(context.Background(), f.fetcher(), f.url("/img/a.raw"), [32]byte{})
		requireReason(t, err, ReasonSourceNotAllowed, SubAddress)
		assert.Empty(t, f.dl.dialled(), a.String())
	}
	// Named by an entry's ranges, a private address is dialled.
	f := newFx(t)
	private := netip.AddrFrom4([4]byte{10, 1, 2, 3})
	f.src.AllowedCIDRs = []string{netip.PrefixFrom(private, 32).String()}
	f.res.answer = func(string, int) []netip.Addr { return []netip.Addr{private} }
	_, err := f.fetch(context.Background(), f.fetcher(), f.url("/img/a.raw"), [32]byte{})
	requireReason(t, err, ReasonFetchFailed, SubConnect)
	assert.Equal(t, []string{net.JoinHostPort(private.String(), strconv.Itoa(f.port()))}, f.dl.dialled())
}

// IPv4-mapped answers are checked as the IPv4 address they carry: a mapped
// loopback or a mapped own address is refused.
func TestFetchUnmapsAddresses(t *testing.T) {
	f := newFx(t)
	f.src.AllowedCIDRs = nil
	f.res.set(testHost, "::ffff:192.0.2.20")
	f.o.OwnAddrs = func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("192.0.2.20")} }
	_, err := f.fetch(context.Background(), f.fetcher(), f.url("/img/a.raw"), [32]byte{})
	requireReason(t, err, ReasonSourceNotAllowed, SubAddress)
	assert.Empty(t, f.dl.dialled())

	g := newFx(t)
	img := testImage()
	g.mux.HandleFunc("/img/a.raw", serveBytes(img))
	g.res.set(testHost, "::ffff:127.0.0.1")
	_, err = g.fetch(context.Background(), g.fetcher(), g.url("/img/a.raw"), sha256.Sum256(img))
	require.NoError(t, err, "a mapped answer inside the entry's range is dialled as IPv4")
	assert.Equal(t, []string{"127.0.0.1:" + strconv.Itoa(g.port())}, g.dl.dialled())
}

// A chunked body cut short is a connection failure, not a digest mismatch.
func TestFetchTruncatedChunkedBody(t *testing.T) {
	f := newFx(t)
	img := testImage()
	f.mux.HandleFunc("/img/a.raw", func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n")
		_, _ = buf.WriteString(strconv.FormatInt(int64(len(img)), 16) + "\r\n")
		_, _ = buf.Write(img[:len(img)/2])
		_ = buf.Flush()
	})
	_, err := f.fetch(context.Background(), f.fetcher(), f.url("/img/a.raw"), sha256.Sum256(img))
	requireReason(t, err, ReasonFetchFailed, SubConnect)
}
