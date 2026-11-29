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
	"context"
	"crypto/sha256"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// testHost is the host name test URLs use; the test resolver maps it to the
// loopback server.
const testHost = "images.test"

// fakeResolver answers from a table; answer, when set, overrides it (for
// rebinding). It counts lookups per host.
type fakeResolver struct {
	mu     sync.Mutex
	table  map[string][]netip.Addr
	answer func(host string, n int) []netip.Addr
	calls  map[string]int
}

func newResolver() *fakeResolver {
	return &fakeResolver{table: map[string][]netip.Addr{}, calls: map[string]int{}}
}

func (r *fakeResolver) set(host string, addrs ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.table[host] = nil
	for _, a := range addrs {
		r.table[host] = append(r.table[host], netip.MustParseAddr(a))
	}
}

func (r *fakeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls[host]++
	if r.answer != nil {
		if a := r.answer(host, r.calls[host]); a != nil {
			return a, nil
		}
	}
	a, ok := r.table[host]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	return a, nil
}

func (r *fakeResolver) count(host string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls[host]
}

// recDialer records every address it is asked to dial. Like a real dialer
// it resolves a host name itself (through res), which is what the pinned
// dial must never let happen. It connects only to loopback addresses.
type recDialer struct {
	res *fakeResolver
	mu  sync.Mutex
	got []string
}

func (d *recDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	d.mu.Lock()
	d.got = append(d.got, address)
	d.mu.Unlock()
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		addrs, err := d.res.LookupNetIP(ctx, "ip", host)
		if err != nil || len(addrs) == 0 {
			return nil, errors.New("dialer: no address")
		}
		ip = addrs[0]
	}
	if !ip.IsLoopback() {
		return nil, errors.New("dialer: test network reaches loopback only")
	}
	var nd net.Dialer
	return nd.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
}

func (d *recDialer) dialled() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.got...)
}

// memSink is an in-memory Sink that records how many writes it took.
type memSink struct {
	mu     sync.Mutex
	data   []byte
	writes int
	err    error
}

func (s *memSink) WriteAt(p []byte, off int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return 0, s.err
	}
	s.writes++
	if end := int(off) + len(p); end > len(s.data) {
		s.data = append(s.data, make([]byte, end-len(s.data))...)
	}
	copy(s.data[off:], p)
	return len(p), nil
}

func (s *memSink) Truncate(size int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if int(size) > len(s.data) {
		s.data = append(s.data, make([]byte, int(size)-len(s.data))...)
	}
	s.data = s.data[:size]
	return nil
}

// fx is a fetch fixture: a loopback server reached as images.test through
// the test resolver and dialer, with an allow-list entry for it.
type fx struct {
	t   *testing.T
	srv *httptest.Server
	res *fakeResolver
	dl  *recDialer
	mux *http.ServeMux
	src Source
	o   FetchOptions
}

func newFx(t *testing.T) *fx {
	t.Helper()
	f := &fx{t: t, res: newResolver(), mux: http.NewServeMux()}
	f.srv = httptest.NewServer(f.mux)
	t.Cleanup(f.srv.Close)
	f.dl = &recDialer{res: f.res}
	f.res.set(testHost, "127.0.0.1")
	f.src = Source{ID: "test", Scheme: SchemeHTTP, Host: testHost, Port: f.port(), PathPrefix: "/img/", AllowedCIDRs: []string{"127.0.0.1/32"}}
	f.o = FetchOptions{Resolver: f.res, Dialer: f.dl, IdleTimeout: DefaultIdleTimeout}
	return f
}

func (f *fx) port() int {
	u, err := url.Parse(f.srv.URL)
	require.NoError(f.t, err)
	p, err := strconv.Atoi(u.Port())
	require.NoError(f.t, err)
	return p
}

// url returns the test URL of path on host (images.test by default).
func (f *fx) url(path string) string {
	return "http://" + net.JoinHostPort(testHost, strconv.Itoa(f.port())) + path
}

func (f *fx) fetcher(extra ...Source) *Fetcher {
	f.t.Helper()
	al, err := NewAllowList(append([]Source{f.src}, extra...))
	require.NoError(f.t, err)
	o := f.o
	o.Allow = al
	return NewFetcher(o)
}

// fetch opens and streams raw into a memory sink.
func (f *fx) fetch(ctx context.Context, fe *Fetcher, raw string, want [sha256.Size]byte) (*memSink, error) {
	m, err := fe.Match(raw)
	if err != nil {
		return nil, err
	}
	r, err := fe.Open(ctx, m)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	s := &memSink{}
	_, err = r.Stream(s, want)
	return s, err
}

func requireReason(t *testing.T, err error, r Reason, sub string) {
	t.Helper()
	require.Error(t, err)
	got, gotSub := ReasonOf(err)
	require.Equal(t, r, got, "error: %v", err)
	if sub != "" {
		require.Equal(t, sub, gotSub, "error: %v", err)
	}
}
