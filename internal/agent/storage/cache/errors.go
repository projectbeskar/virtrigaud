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
	"errors"
	"fmt"
)

// Reason is a closed reason a cache request fails with. It never carries a
// URL, a header or a path.
type Reason string

// The reasons.
const (
	// ReasonSourceNotAllowed: the URL, a redirect or a dialled address is not
	// allowed by the image source allow-list.
	ReasonSourceNotAllowed Reason = "IMAGE_SOURCE_NOT_ALLOWED"
	// ReasonFetchFailed: the download failed; the sub-reason says how.
	ReasonFetchFailed Reason = "IMAGE_FETCH_FAILED"
	// ReasonDigestMismatch: the bytes received do not have the requested
	// digest.
	ReasonDigestMismatch Reason = "IMAGE_DIGEST_MISMATCH"
	// ReasonTooLarge: the image is larger than the configured cap.
	ReasonTooLarge Reason = "IMAGE_TOO_LARGE"
	// ReasonFormatUnsupported: the image format (or a content encoding) is
	// not supported.
	ReasonFormatUnsupported Reason = "IMAGE_FORMAT_UNSUPPORTED"
	// ReasonInsufficientSpace: the pool has not enough free space.
	ReasonInsufficientSpace Reason = "INSUFFICIENT_SPACE"
	// ReasonStorageNotReady: the pool is not ready (not registered,
	// recovering, faulted).
	ReasonStorageNotReady Reason = "STORAGE_NOT_READY"
	// ReasonDeadline: the requester's own deadline ended while it waited.
	ReasonDeadline Reason = "DEADLINE"
	// ReasonInternal: the cache failed for a local reason the requester can
	// only retry (an internal publish left in doubt, a lost staged image).
	ReasonInternal Reason = "CACHE_INTERNAL"
)

// Sub-reasons of ReasonFetchFailed and ReasonSourceNotAllowed.
const (
	// SubDNS: the host did not resolve.
	SubDNS = "dns"
	// SubConnect: no connection could be made.
	SubConnect = "connect"
	// SubTLS: the TLS handshake failed.
	SubTLS = "tls"
	// SubHTTPStatus: the server answered with a status other than 200.
	SubHTTPStatus = "http_status"
	// SubTimeout: the idle or the total time limit was reached.
	SubTimeout = "timeout"
	// SubRedirect: a redirect was refused (off the allow-list or too many).
	SubRedirect = "redirect"
	// SubAddress: every resolved address was refused.
	SubAddress = "address"
	// SubURL: the URL itself was refused.
	SubURL = "url"
	// SubAbandoned: the download had no waiter left for the grace period.
	SubAbandoned = "abandoned"
	// SubSuperseded: another download of the same image published it
	// first (never returned to a requester, which then finds the entry).
	SubSuperseded = "superseded"
	// SubEncoding: the server sent a content encoding other than identity.
	SubEncoding = "content_encoding"
)

// ErrCache is wrapped by every *Error.
var ErrCache = errors.New("image cache request failed")

// ErrUnsupported is returned by Open on platforms without the cache.
var ErrUnsupported = errors.New("image cache: unsupported platform")

// Error is a cache request failure: a closed reason and sub-reason. Its text
// never holds a URL; a Go *url.Error is never wrapped.
type Error struct {
	// Reason is the closed reason.
	Reason Reason
	// Sub qualifies the reason (one of the Sub constants), or is empty.
	Sub string
}

// Error implements error.
func (e *Error) Error() string {
	if e.Sub == "" {
		return fmt.Sprintf("%s: %s", ErrCache, e.Reason)
	}
	return fmt.Sprintf("%s: %s{%s}", ErrCache, e.Reason, e.Sub)
}

// Unwrap returns ErrCache.
func (e *Error) Unwrap() error { return ErrCache }

// Definite reports whether the failure is definite for the requester: no
// effect of the request exists anywhere. Every cache failure is, for a
// requester: the cache is not visible to tenants, and nothing of the
// requester's own binding exists before its image is in the cache. The
// method is here so that a caller never has to guess.
func (e *Error) Definite() bool { return true }

func fail(r Reason, sub string) *Error { return &Error{Reason: r, Sub: sub} }

// ReasonOf returns the closed reason of err, or "" when err is not a cache
// failure.
func ReasonOf(err error) (Reason, string) {
	var e *Error
	if errors.As(err, &e) {
		return e.Reason, e.Sub
	}
	return "", ""
}
