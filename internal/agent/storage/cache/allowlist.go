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
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/idna"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// Schemes an allow-list entry may name.
const (
	// SchemeHTTPS is the default and recommended scheme.
	SchemeHTTPS = "https"
	// SchemeHTTP is accepted only when an entry names it explicitly; the
	// digest still protects the image's integrity.
	SchemeHTTP = "http"
)

// Source is one entry of the image source allow-list, as configured.
type Source struct {
	// ID names the entry in audit records (lower-case letters, digits and
	// dashes). The URL itself is never recorded.
	ID string `json:"id"`
	// Scheme is https (the default when empty) or http.
	Scheme string `json:"scheme,omitempty"`
	// Host is the exact host name (or IP literal), in its canonical ASCII
	// form. No suffix matching: "mirror.example.org" never matches
	// "mirror.example.org.evil.net".
	Host string `json:"host"`
	// Port is the port; 0 means the scheme's default.
	Port int `json:"port,omitempty"`
	// PathPrefix is the path prefix a URL's decoded path must start with.
	// It starts and ends with "/".
	PathPrefix string `json:"pathPrefix"`
	// AllowedCIDRs, when set, restricts the addresses the agent dials for
	// this entry to these ranges, and then also admits addresses that are
	// otherwise refused (loopback, link-local, private ranges named here).
	AllowedCIDRs []string `json:"allowedCIDRs,omitempty"`
}

// entry is a validated Source.
type entry struct {
	id     string
	scheme string
	host   string
	port   int
	prefix string
	cidrs  []netip.Prefix
}

// AllowList is the validated image source allow-list. The zero value (and
// an empty list) allows nothing: the default is deny.
type AllowList struct {
	entries []entry
}

var sourceIDRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// defaultPort returns the default port of a scheme.
func defaultPort(scheme string) int {
	if scheme == SchemeHTTP {
		return 80
	}
	return 443
}

// NewAllowList validates the configured sources. An invalid source refuses
// the whole list: a typo must not silently widen or narrow it.
func NewAllowList(srcs []Source) (*AllowList, error) {
	a := &AllowList{}
	seen := map[string]bool{}
	for i, s := range srcs {
		e, err := validateSource(s)
		if err != nil {
			return nil, fmt.Errorf("image source %d: %w", i, err)
		}
		if seen[e.id] {
			return nil, fmt.Errorf("image source %d: duplicate id %q", i, e.id)
		}
		seen[e.id] = true
		for _, o := range a.entries {
			// The dialled address belongs to the host, not to a path: two
			// entries for one host and port with different address ranges
			// would let one widen the other (the dial sees only the host and
			// port, whatever the scheme).
			if o.host == e.host && o.port == e.port && !sameCIDRs(o.cidrs, e.cidrs) && !guard.Off(guard.CacheAllowCIDRsConsistent) {
				return nil, fmt.Errorf("image source %d: %q and %q name the same host and port with different allowed CIDRs", i, o.id, e.id)
			}
		}
		a.entries = append(a.entries, e)
	}
	return a, nil
}

// sameCIDRs reports whether a and b are the same set of ranges.
func sameCIDRs(a, b []netip.Prefix) bool {
	in := func(p netip.Prefix, set []netip.Prefix) bool {
		for _, q := range set {
			if p == q {
				return true
			}
		}
		return false
	}
	for _, p := range a {
		if !in(p, b) {
			return false
		}
	}
	for _, p := range b {
		if !in(p, a) {
			return false
		}
	}
	return true
}

func validateSource(s Source) (entry, error) {
	e := entry{id: s.ID, scheme: s.Scheme, port: s.Port, prefix: s.PathPrefix}
	if !sourceIDRE.MatchString(s.ID) {
		return entry{}, fmt.Errorf("id %q: lower-case letters, digits and dashes, at most 63", s.ID)
	}
	if e.scheme == "" {
		e.scheme = SchemeHTTPS
	}
	if e.scheme != SchemeHTTPS && e.scheme != SchemeHTTP {
		return entry{}, fmt.Errorf("source %q: scheme must be https or http", s.ID)
	}
	host, ok := canonicalHost(s.Host)
	if !ok || host != s.Host {
		return entry{}, fmt.Errorf("source %q: host must be a non-empty host name in canonical lower-case ASCII form, or an IP literal", s.ID)
	}
	e.host = host
	if e.port == 0 {
		e.port = defaultPort(e.scheme)
	}
	if e.port < 1 || e.port > 65535 {
		return entry{}, fmt.Errorf("source %q: port outside 1..65535", s.ID)
	}
	if !strings.HasPrefix(e.prefix, "/") || !strings.HasSuffix(e.prefix, "/") || strings.ContainsAny(e.prefix, "%\\?#") || hasDotSegment(e.prefix) {
		return entry{}, fmt.Errorf("source %q: path prefix must start and end with /, without dot segments, escapes, a query or a fragment", s.ID)
	}
	for _, c := range s.AllowedCIDRs {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			return entry{}, fmt.Errorf("source %q: allowed CIDR %q does not parse", s.ID, c)
		}
		e.cidrs = append(e.cidrs, p.Masked())
	}
	return e, nil
}

// canonicalHost returns the canonical form of a host: an IP literal as
// netip formats it, or a host name as IDNA (UTS-46, lookup profile) maps it
// to ASCII. ok is false for an empty or unmappable host.
func canonicalHost(h string) (string, bool) {
	if h == "" {
		return "", false
	}
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		if ip.Zone() != "" {
			return "", false
		}
		return ip.Unmap().String(), true
	}
	a, err := idna.Lookup.ToASCII(h)
	if err != nil || a == "" || strings.HasSuffix(a, ".") {
		return "", false
	}
	return a, true
}

// hasDotSegment reports whether a decoded path has a "." or ".." segment.
func hasDotSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// Match is the allow-list entry a URL matched, with the parsed URL. It is
// held in memory only.
type Match struct {
	// SourceID is the entry's id, for audit.
	SourceID string
	// URL is the parsed URL. Never log or record it.
	URL *url.URL
	// Canonical is the URL in canonical form (lower-case scheme and host,
	// explicit port, escaped path, query): two spellings of one source
	// share it. Never log or record it; its digest keys downloads.
	Canonical string
}

// denied is the error of every refused URL: one closed reason, nothing
// about the URL.
func denied() *Error { return fail(ReasonSourceNotAllowed, SubURL) }

// Match checks raw against the allow-list and returns the entry it matches.
// The URL is parsed and normalised first, and refused before matching when
// it carries userinfo, a fragment, an encoded slash or backslash, a dot
// segment (raw or encoded), a host whose canonical form differs from what it
// says (non-ASCII or an IDNA variant) or no host. The error never holds the
// URL or a parse error (which would quote it).
func (a *AllowList) Match(raw string) (*Match, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || !u.IsAbs() {
		return nil, denied()
	}
	if u.User != nil && !guard.Off(guard.CacheURLNoUserinfo) {
		return nil, denied()
	}
	if (u.Fragment != "" || strings.Contains(raw, "#")) && !guard.Off(guard.CacheURLNoFragment) {
		return nil, denied()
	}
	esc := strings.ToLower(u.EscapedPath())
	if (strings.Contains(esc, "%2f") || strings.Contains(esc, "%5c") || strings.Contains(u.Path, "\\")) && !guard.Off(guard.CacheURLNoEncodedSlash) {
		return nil, denied()
	}
	if hasDotSegment(u.Path) && !guard.Off(guard.CacheURLNoDotSegments) {
		return nil, denied()
	}
	hn := u.Hostname()
	host, ok := canonicalHost(hn)
	if !ok {
		return nil, denied()
	}
	if host != strings.ToLower(hn) && !guard.Off(guard.CacheURLHostCanonical) {
		return nil, denied()
	}
	scheme := strings.ToLower(u.Scheme)
	port := defaultPort(scheme)
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return nil, denied()
		}
		port = n
	}
	if a != nil {
		for _, e := range a.entries {
			if e.scheme != scheme && !guard.Off(guard.CacheAllowScheme) {
				continue
			}
			if e.host != host && !guard.Off(guard.CacheAllowHost) {
				continue
			}
			if e.port != port && !guard.Off(guard.CacheAllowPort) {
				continue
			}
			if !strings.HasPrefix(u.Path, e.prefix) && !guard.Off(guard.CacheAllowPathPrefix) {
				continue
			}
			return &Match{SourceID: e.id, URL: u, Canonical: canonicalURL(scheme, host, port, u)}, nil
		}
	}
	if guard.Off(guard.CacheAllowDefaultDeny) {
		return &Match{SourceID: "", URL: u, Canonical: canonicalURL(scheme, host, port, u)}, nil
	}
	return nil, denied()
}

// entriesFor returns the entries that name host and port: the dial check
// admits an address when one of them does.
func (a *AllowList) entriesFor(host string, port int) []entry {
	var out []entry
	if a == nil {
		return nil
	}
	for _, e := range a.entries {
		if e.host == host && e.port == port {
			out = append(out, e)
		}
	}
	return out
}

// canonicalURL is the canonical spelling of a matched URL.
func canonicalURL(scheme, host string, port int, u *url.URL) string {
	h := host
	if strings.Contains(h, ":") {
		h = "[" + h + "]"
	}
	c := scheme + "://" + h + ":" + strconv.Itoa(port) + u.EscapedPath()
	if u.RawQuery != "" {
		c += "?" + u.RawQuery
	}
	return c
}
