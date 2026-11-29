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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mirrorList(t *testing.T) *AllowList {
	t.Helper()
	a, err := NewAllowList([]Source{
		{ID: "mirror", Host: "mirror.example.org", PathPrefix: "/images/"},
		{ID: "plain", Scheme: SchemeHTTP, Host: "plain.example.org", Port: 8080, PathPrefix: "/pub/"},
	})
	require.NoError(t, err)
	return a
}

// The structured allow-list: exact host, scheme, port and decoded path
// prefix; userinfo, fragments, encoded slashes, dot segments and
// non-canonical hosts are refused before matching; nothing matches an empty
// list.
func TestAllowListMatch(t *testing.T) {
	a := mirrorList(t)
	for _, ok := range []struct{ url, id string }{
		{"https://mirror.example.org/images/ubuntu.raw", "mirror"},
		{"https://mirror.example.org:443/images/a/b.raw?token=x", "mirror"},
		{"https://MIRROR.example.org/images/a.raw", "mirror"},
		{"http://plain.example.org:8080/pub/a.raw", "plain"},
		{"https://mirror.example.org/images//a.raw", "mirror"},
	} {
		m, err := a.Match(ok.url)
		if assert.NoError(t, err, ok.url) {
			assert.Equal(t, ok.id, m.SourceID, ok.url)
		}
	}
	for _, bad := range []struct{ name, url string }{
		{"suffix host", "https://mirror.example.org.evil.net/images/a.raw"},
		{"other host", "https://evil.example.org/images/a.raw"},
		{"other scheme", "http://mirror.example.org/images/a.raw"},
		{"plain over https", "https://plain.example.org:8080/pub/a.raw"},
		{"other port", "https://mirror.example.org:8443/images/a.raw"},
		{"outside the prefix", "https://mirror.example.org/imagesX/a.raw"},
		{"prefix without slash", "https://mirror.example.org/images"},
		{"userinfo", "https://user:pass@mirror.example.org/images/a.raw"},
		{"user only", "https://user@mirror.example.org/images/a.raw"},
		{"fragment", "https://mirror.example.org/images/a.raw#frag"},
		{"empty fragment", "https://mirror.example.org/images/a.raw#"},
		{"encoded slash", "https://mirror.example.org/images/a%2Fb.raw"},
		{"encoded slash lower", "https://mirror.example.org/images/a%2fb.raw"},
		{"encoded backslash", "https://mirror.example.org/images/a%5Cb.raw"},
		{"dot dot", "https://mirror.example.org/images/../etc/shadow"},
		{"encoded dot dot", "https://mirror.example.org/images/%2e%2e/etc/shadow"},
		{"dot", "https://mirror.example.org/images/./a.raw"},
		{"trailing dot dot", "https://mirror.example.org/images/a/.."},
		{"full-width host", "https://ｍirror.example.org/images/a.raw"},
		{"cyrillic host", "https://mirrоr.example.org/images/a.raw"},
		{"trailing dot host", "https://mirror.example.org./images/a.raw"},
		{"empty host", "https:///images/a.raw"},
		{"relative", "/images/a.raw"},
		{"opaque", "https:mirror.example.org/images/a.raw"},
		{"bad port", "https://mirror.example.org:99999/images/a.raw"},
		{"unparseable", "https://mirror.example.org/images/%zz"},
	} {
		_, err := a.Match(bad.url)
		requireReason(t, err, ReasonSourceNotAllowed, SubURL)
	}
	var empty AllowList
	_, err := empty.Match("https://mirror.example.org/images/a.raw")
	requireReason(t, err, ReasonSourceNotAllowed, SubURL)
	var nilList *AllowList
	_, err = nilList.Match("https://mirror.example.org/images/a.raw")
	requireReason(t, err, ReasonSourceNotAllowed, SubURL)
}

// A refusal never quotes the URL (it may carry a token).
func TestAllowListErrorsHaveNoURL(t *testing.T) {
	a := mirrorList(t)
	for _, u := range []string{"https://evil.example.org/x?token=CANARY-TOKEN", "https://u:CANARY-TOKEN@mirror.example.org/images/a", "https://mirror.example.org/images/%zz?CANARY-TOKEN"} {
		_, err := a.Match(u)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "CANARY")
		assert.NotContains(t, err.Error(), "example.org")
	}
}

// Configuration: an invalid entry refuses the whole list.
func TestAllowListValidation(t *testing.T) {
	good := Source{ID: "a", Host: "mirror.example.org", PathPrefix: "/i/"}
	_, err := NewAllowList([]Source{good, {ID: "b", Host: "192.0.2.1", PathPrefix: "/", AllowedCIDRs: []string{"192.0.2.0/24"}}})
	require.NoError(t, err)
	for _, bad := range []Source{
		{ID: "", Host: "mirror.example.org", PathPrefix: "/i/"},
		{ID: "Upper", Host: "mirror.example.org", PathPrefix: "/i/"},
		{ID: "a", Scheme: "ftp", Host: "mirror.example.org", PathPrefix: "/i/"},
		{ID: "a", Host: "Mirror.example.org", PathPrefix: "/i/"},
		{ID: "a", Host: "", PathPrefix: "/i/"},
		{ID: "a", Host: "ｍirror.example.org", PathPrefix: "/i/"},
		{ID: "a", Host: "mirror.example.org", PathPrefix: "/i"},
		{ID: "a", Host: "mirror.example.org", PathPrefix: "i/"},
		{ID: "a", Host: "mirror.example.org", PathPrefix: "/i/../"},
		{ID: "a", Host: "mirror.example.org", PathPrefix: "/i%2f/"},
		{ID: "a", Host: "mirror.example.org", PathPrefix: "/i/", Port: 70000},
		{ID: "a", Host: "mirror.example.org", PathPrefix: "/i/", AllowedCIDRs: []string{"nope"}},
	} {
		_, err := NewAllowList([]Source{bad})
		assert.Error(t, err, "%+v", bad)
	}
	_, err = NewAllowList([]Source{good, good})
	assert.Error(t, err, "duplicate id")
}

// Entries for one host and port must name the same address ranges: the
// dialled address belongs to the host, so one entry's ranges must not be
// widened (or a loopback range lent) by another entry's path.
func TestAllowListCIDRsPerHost(t *testing.T) {
	a := Source{ID: "a", Host: "mirror.example.org", PathPrefix: "/a/", AllowedCIDRs: []string{"203.0.113.0/24"}}
	for _, b := range []Source{
		{ID: "b", Host: "mirror.example.org", PathPrefix: "/b/"},
		{ID: "b", Host: "mirror.example.org", PathPrefix: "/b/", AllowedCIDRs: []string{"127.0.0.0/8"}},
		{ID: "b", Scheme: SchemeHTTP, Host: "mirror.example.org", Port: 443, PathPrefix: "/b/"},
	} {
		_, err := NewAllowList([]Source{a, b})
		assert.Error(t, err, "%+v", b)
	}
	for _, b := range []Source{
		{ID: "b", Host: "mirror.example.org", PathPrefix: "/b/", AllowedCIDRs: []string{"203.0.113.7/24"}},
		{ID: "b", Host: "mirror.example.org", Port: 8443, PathPrefix: "/b/"},
		{ID: "b", Host: "other.example.org", PathPrefix: "/b/"},
	} {
		_, err := NewAllowList([]Source{a, b})
		assert.NoError(t, err, "%+v", b)
	}
}

// Spellings of one source share one canonical form.
func TestMatchCanonical(t *testing.T) {
	a := mirrorList(t)
	var want string
	for i, u := range []string{
		"https://mirror.example.org/images/a.raw?t=1",
		"HTTPS://MIRROR.example.org/images/a.raw?t=1",
		"https://mirror.example.org:443/images/a.raw?t=1",
	} {
		m, err := a.Match(u)
		require.NoError(t, err)
		if i == 0 {
			want = m.Canonical
			assert.Equal(t, "https://mirror.example.org:443/images/a.raw?t=1", want)
		}
		assert.Equal(t, want, m.Canonical, u)
	}
	m, err := a.Match("https://mirror.example.org/images/a.raw?t=2")
	require.NoError(t, err)
	assert.NotEqual(t, want, m.Canonical)
}
