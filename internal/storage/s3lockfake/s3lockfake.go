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

// Package s3lockfake is an in-process S3 server for tests of clients that
// depend on a versioned bucket with object lock: path-style HEAD, GET, PUT
// and DELETE of object versions in one bucket, conditional create
// (If-None-Match: *), per-version retention in COMPLIANCE or GOVERNANCE
// mode, retention reads and extensions, delete markers, version listings,
// and the bucket's object-lock, versioning and lifecycle configurations. It
// checks no signature, keeps its own clock (retention expires on it), and
// has switches that break each property a careful client relies on, so a
// test can prove that the client notices.
//
// It serves loopback only (httptest) and keeps everything in memory.
package s3lockfake

import (
	"crypto/md5" // #nosec G501 -- Content-MD5 is what S3 requires on object-lock writes; not a security use
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Retention modes.
const (
	// ModeCompliance is the S3 COMPLIANCE retention mode: no one can shorten
	// the retention or delete the version before it ends.
	ModeCompliance = "COMPLIANCE"
	// ModeGovernance is the S3 GOVERNANCE retention mode: a caller with the
	// bypass permission can.
	ModeGovernance = "GOVERNANCE"
)

// S3 header names the fake reads and writes.
const (
	headerVersionID    = "x-amz-version-id"
	headerDeleteMarker = "x-amz-delete-marker"
	headerLockMode     = "x-amz-object-lock-mode"
	headerRetainUntil  = "x-amz-object-lock-retain-until-date"
	headerBypass       = "x-amz-bypass-governance-retention" // #nosec G101 -- an S3 header name, not a credential
	headerContentSHA   = "x-amz-content-sha256"
	streamingPayload   = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	xmlNamespace       = "http://s3.amazonaws.com/doc/2006-03-01/"
	queryVersionID     = "versionId"
	queryRetention     = "retention"
)

// defaultMaxKeys is a listing's page size when the request names none.
const defaultMaxKeys = 1000

// Request is one request the server received.
type Request struct {
	// Method is the HTTP method.
	Method string
	// Key is the object key ("" for a bucket request).
	Key string
	// Query is the raw query string.
	Query string
	// Header holds the request's headers.
	Header http.Header
}

// Version is one stored version of a key: an object or a delete marker.
type Version struct {
	// ID is the version id.
	ID string
	// Body is the object's content (empty for a delete marker).
	Body []byte
	// DeleteMarker reports a delete marker.
	DeleteMarker bool
	// LastModified is when the version was written, on the fake's clock.
	LastModified time.Time
	// Mode is the retention mode ("" for none).
	Mode string
	// RetainUntil is the end of the retention.
	RetainUntil time.Time
}

// retained reports whether v is under retention at now.
func (v *Version) retained(now time.Time) bool {
	return v.Mode != "" && now.Before(v.RetainUntil)
}

// Server is a fake S3 endpoint with versioning and object lock. Create it
// with New and Close it when done.
type Server struct {
	srv    *httptest.Server
	bucket string

	mu       sync.Mutex
	now      time.Time
	versions map[string][]*Version // oldest first
	nextID   int
	requests []Request

	lockEnabled        bool
	defaultMode        string
	versioning         string
	lifecycleXML       string
	ignoreIfNoneMatch  bool
	allowShorten       bool
	ignoreRetention    bool
	ignoreRetUpdates   bool
	hideDeleteMarkers  bool
	unversionedList    bool
	maxKeys            int
	failCode           int
	failMethod         string
	lagNewKeys         time.Duration
	reportedRetainSkew time.Duration
}

// New starts a fake S3 server holding the one bucket named bucket, created
// with object lock enabled (no default retention), versioning enabled and no
// lifecycle configuration: a bucket that qualifies.
func New(bucket string) *Server {
	s := &Server{
		bucket: bucket, versions: map[string][]*Version{}, lockEnabled: true, versioning: "Enabled",
		now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// Close stops the server.
func (s *Server) Close() { s.srv.Close() }

// Endpoint is the server's base URL ("http://127.0.0.1:<port>"), usable as an
// S3 endpoint with path-style addressing.
func (s *Server) Endpoint() string { return s.srv.URL }

// Now returns the fake's clock.
func (s *Server) Now() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now
}

// Advance moves the fake's clock forward by d.
func (s *Server) Advance(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = s.now.Add(d)
}

// SetObjectLock configures the bucket's object lock: enabled or not, and the
// default retention mode ("" for no default rule).
func (s *Server) SetObjectLock(enabled bool, defaultMode string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lockEnabled, s.defaultMode = enabled, defaultMode
}

// SetVersioning sets the bucket's versioning status ("Enabled",
// "Suspended", or "" for never enabled).
func (s *Server) SetVersioning(status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.versioning = status
}

// SetLifecycleXML sets the bucket's lifecycle configuration document (""
// removes it).
func (s *Server) SetLifecycleXML(doc string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lifecycleXML = doc
}

// IgnoreIfNoneMatch makes PUT ignore If-None-Match (a store without atomic
// create-if-absent).
func (s *Server) IgnoreIfNoneMatch(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ignoreIfNoneMatch = on
}

// AllowShortenRetention makes a retention change that shortens or weakens a
// COMPLIANCE retention succeed (a store that does not keep extend-only
// retention).
func (s *Server) AllowShortenRetention(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.allowShorten = on
}

// IgnoreRetention makes PUT drop the object-lock headers (a store that
// silently writes without retention).
func (s *Server) IgnoreRetention(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ignoreRetention = on
}

// IgnoreRetentionUpdates makes a retention change answer success without
// changing anything (a store whose extensions do not take effect).
func (s *Server) IgnoreRetentionUpdates(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ignoreRetUpdates = on
}

// HideDeleteMarkers makes listings leave delete markers out.
func (s *Server) HideDeleteMarkers(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hideDeleteMarkers = on
}

// UnversionedListing makes version listings report every version with the
// version id "null" (a store that lists without versions).
func (s *Server) UnversionedListing(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unversionedList = on
}

// SetMaxKeys bounds a listing page (0: the request's or 1000).
func (s *Server) SetMaxKeys(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.maxKeys = n
}

// LagNewKeys makes a key created less than d ago (on the fake's clock) read
// as absent (a store without read-after-write consistency for new keys).
func (s *Server) LagNewKeys(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lagNewKeys = d
}

// ReportRetainSkew makes reads report every retention as ending d earlier
// than it does (a store that reports less retention than it applied).
func (s *Server) ReportRetainSkew(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reportedRetainSkew = d
}

// FailWith makes every following request with method answer HTTP code
// ("" method: every method; code 0 stops failing).
func (s *Server) FailWith(method string, code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failMethod, s.failCode = method, code
}

// PutVersion stores a new version of key outside any condition (as a writer
// with direct access to the store would), with the given retention.
func (s *Server) PutVersion(key string, body []byte, mode string, retainUntil time.Time) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addVersion(key, &Version{Body: append([]byte(nil), body...), Mode: mode, RetainUntil: retainUntil})
}

// PutDeleteMarker places a delete marker on key (as a DELETE without a
// version id would) and returns its version id.
func (s *Server) PutDeleteMarker(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addVersion(key, &Version{DeleteMarker: true})
}

// RemoveVersion removes version id of key regardless of its retention (an
// expiry, or a store administrator).
func (s *Server) RemoveVersion(key, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.removeVersion(key, id)
}

// removeVersion removes version id of key. s.mu is held.
func (s *Server) removeVersion(key, id string) bool {
	vs := s.versions[key]
	for i, v := range vs {
		if v.ID == id {
			s.versions[key] = append(vs[:i:i], vs[i+1:]...)
			if len(s.versions[key]) == 0 {
				delete(s.versions, key)
			}
			return true
		}
	}
	return false
}

// Versions returns a copy of every version of key, oldest first.
func (s *Server) Versions(key string) []Version {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Version, 0, len(s.versions[key]))
	for _, v := range s.versions[key] {
		c := *v
		c.Body = append([]byte(nil), v.Body...)
		out = append(out, c)
	}
	return out
}

// Keys returns every key with at least one version, sorted.
func (s *Server) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.versions))
	for k := range s.versions {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Requests returns every request received so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// addVersion appends v to key with a fresh id and the current time. s.mu is
// held.
func (s *Server) addVersion(key string, v *Version) string {
	s.nextID++
	v.ID = fmt.Sprintf("v%08d", s.nextID)
	v.LastModified = s.now
	s.versions[key] = append(s.versions[key], v)
	return v.ID
}

// latest is key's current version, or nil. s.mu is held.
func (s *Server) latest(key string) *Version {
	vs := s.versions[key]
	if len(vs) == 0 {
		return nil
	}
	return vs[len(vs)-1]
}

// find is version id of key, or the latest when id is "". s.mu is held.
func (s *Server) find(key, id string) *Version {
	if id == "" {
		return s.latest(key)
	}
	for _, v := range s.versions[key] {
		if v.ID == id {
			return v
		}
	}
	return nil
}

// lagging reports whether v is too new to be read (LagNewKeys) as the only
// version of its key. s.mu is held.
func (s *Server) lagging(key string, v *Version) bool {
	return s.lagNewKeys > 0 && len(s.versions[key]) == 1 && s.now.Sub(v.LastModified) < s.lagNewKeys
}

// serve handles one request.
func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, _ := strings.Cut(path, "/")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, Request{Method: r.Method, Key: key, Query: r.URL.RawQuery, Header: r.Header.Clone()})
	if s.failCode != 0 && (s.failMethod == "" || s.failMethod == r.Method) {
		writeError(w, s.failCode, failureCodeName(s.failCode))
		return
	}
	if bucket != s.bucket {
		writeError(w, http.StatusNotFound, "NoSuchBucket")
		return
	}
	q := r.URL.Query()
	if key == "" {
		s.serveBucket(w, r, q)
		return
	}
	switch {
	case q.Has(queryRetention) && r.Method == http.MethodPut:
		s.putRetention(w, r, key, q.Get(queryVersionID))
	case q.Has(queryRetention) && r.Method == http.MethodGet:
		s.getRetention(w, key, q.Get(queryVersionID))
	case r.Method == http.MethodPut:
		s.putObject(w, r, key)
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		s.getObject(w, r, key, q.Get(queryVersionID))
	case r.Method == http.MethodDelete:
		s.deleteObject(w, r, key, q.Get(queryVersionID))
	default:
		writeError(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
	}
}

// serveBucket answers the bucket configuration and listing requests.
func (s *Server) serveBucket(w http.ResponseWriter, r *http.Request, q map[string][]string) {
	has := func(k string) bool { _, ok := q[k]; return ok }
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
		return
	}
	switch {
	case has("versions"):
		s.listVersions(w, r)
	case has("object-lock"):
		if !s.lockEnabled {
			writeError(w, http.StatusNotFound, "ObjectLockConfigurationNotFoundError")
			return
		}
		doc := `<ObjectLockConfiguration xmlns="` + xmlNamespace + `"><ObjectLockEnabled>Enabled</ObjectLockEnabled>`
		if s.defaultMode != "" {
			doc += `<Rule><DefaultRetention><Mode>` + s.defaultMode + `</Mode><Days>1</Days></DefaultRetention></Rule>`
		}
		writeXML(w, doc+`</ObjectLockConfiguration>`)
	case has("versioning"):
		doc := `<VersioningConfiguration xmlns="` + xmlNamespace + `">`
		if s.versioning != "" {
			doc += `<Status>` + s.versioning + `</Status>`
		}
		writeXML(w, doc+`</VersioningConfiguration>`)
	case has("lifecycle"):
		if s.lifecycleXML == "" {
			writeError(w, http.StatusNotFound, "NoSuchLifecycleConfiguration")
			return
		}
		writeXML(w, s.lifecycleXML)
	case has("location"):
		writeXML(w, `<LocationConstraint xmlns="`+xmlNamespace+`">us-east-1</LocationConstraint>`)
	default:
		writeError(w, http.StatusNotImplemented, "NotImplemented")
	}
}

// readBody reads a request body, refusing a streaming-signed one (the fake
// does not decode aws-chunked framing) and checking Content-MD5 when sent.
func readBody(r *http.Request) ([]byte, string) {
	if r.Header.Get(headerContentSHA) == streamingPayload {
		return nil, "the fake does not decode streaming-signed bodies"
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, "unreadable body"
	}
	if m := r.Header.Get("Content-Md5"); m != "" {
		sum := md5.Sum(body) // #nosec G401 -- S3's Content-MD5 integrity check
		if base64.StdEncoding.EncodeToString(sum[:]) != m {
			return nil, "BadDigest"
		}
	}
	return body, ""
}

// hasChecksum reports whether r carries the integrity header S3 requires on
// a write with object-lock parameters.
func hasChecksum(r *http.Request) bool {
	if r.Header.Get("Content-Md5") != "" {
		return true
	}
	for k := range r.Header {
		if strings.HasPrefix(strings.ToLower(k), "x-amz-checksum-") {
			return true
		}
	}
	return false
}

// putObject stores a new version of key.
func (s *Server) putObject(w http.ResponseWriter, r *http.Request, key string) {
	body, bad := readBody(r)
	if bad != "" {
		writeError(w, http.StatusBadRequest, "InvalidRequest")
		return
	}
	if r.Header.Get("If-None-Match") == "*" && !s.ignoreIfNoneMatch {
		if cur := s.latest(key); cur != nil && !cur.DeleteMarker {
			writeError(w, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
	}
	v := &Version{Body: body}
	mode, until := r.Header.Get(headerLockMode), r.Header.Get(headerRetainUntil)
	if mode != "" || until != "" {
		if !s.lockEnabled {
			writeError(w, http.StatusBadRequest, "InvalidRequest")
			return
		}
		if !hasChecksum(r) {
			writeError(w, http.StatusBadRequest, "InvalidRequest")
			return
		}
		t, err := time.Parse(time.RFC3339, until)
		if err != nil || (mode != ModeCompliance && mode != ModeGovernance) {
			writeError(w, http.StatusBadRequest, "InvalidArgument")
			return
		}
		if !s.ignoreRetention {
			v.Mode, v.RetainUntil = mode, t
		}
	} else if s.lockEnabled && s.defaultMode != "" && !s.ignoreRetention {
		v.Mode, v.RetainUntil = s.defaultMode, s.now.Add(24*time.Hour)
	}
	if s.versioning != "Enabled" {
		// Unversioned: the write replaces the key's only version.
		if cur := s.latest(key); cur != nil && cur.retained(s.now) {
			writeError(w, http.StatusForbidden, "AccessDenied")
			return
		}
		delete(s.versions, key)
	}
	id := s.addVersion(key, v)
	w.Header().Set("ETag", etag(body))
	if s.versioning == "Enabled" {
		w.Header().Set(headerVersionID, id)
	}
	w.WriteHeader(http.StatusOK)
}

// etag is a version's ETag.
func etag(body []byte) string {
	sum := md5.Sum(body) // #nosec G401 -- an ETag, not a security use
	return `"` + fmt.Sprintf("%x", sum) + `"`
}

// getObject answers HEAD or GET of a version.
func (s *Server) getObject(w http.ResponseWriter, r *http.Request, key, id string) {
	v := s.find(key, id)
	if v == nil || (id == "" && s.lagging(key, v)) {
		code := "NoSuchKey"
		if id != "" {
			code = "NoSuchVersion"
		}
		writeError(w, http.StatusNotFound, code)
		return
	}
	if v.DeleteMarker {
		w.Header().Set(headerDeleteMarker, "true")
		w.Header().Set(headerVersionID, v.ID)
		if id != "" {
			writeError(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
			return
		}
		writeError(w, http.StatusNotFound, "NoSuchKey")
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Length", strconv.Itoa(len(v.Body)))
	h.Set("ETag", etag(v.Body))
	h.Set("Last-Modified", v.LastModified.UTC().Format(http.TimeFormat))
	h.Set(headerVersionID, v.ID)
	if v.Mode != "" {
		h.Set(headerLockMode, v.Mode)
		h.Set(headerRetainUntil, v.RetainUntil.Add(-s.reportedRetainSkew).UTC().Format(time.RFC3339))
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(v.Body)
	}
}

// deleteObject places a delete marker (no version id) or removes a version
// that is not under retention.
func (s *Server) deleteObject(w http.ResponseWriter, r *http.Request, key, id string) {
	if id == "" {
		if s.versioning == "Enabled" {
			mid := s.addVersion(key, &Version{DeleteMarker: true})
			w.Header().Set(headerDeleteMarker, "true")
			w.Header().Set(headerVersionID, mid)
		} else if cur := s.latest(key); cur != nil && cur.retained(s.now) {
			writeError(w, http.StatusForbidden, "AccessDenied")
			return
		} else {
			delete(s.versions, key)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	v := s.find(key, id)
	if v == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	bypass := r.Header.Get(headerBypass) == "true" && v.Mode == ModeGovernance
	if v.retained(s.now) && !bypass {
		writeError(w, http.StatusForbidden, "AccessDenied")
		return
	}
	s.removeVersion(key, id)
	w.WriteHeader(http.StatusNoContent)
}

// retentionDoc is the XML of an object's retention.
type retentionDoc struct {
	XMLName         xml.Name `xml:"Retention"`
	Mode            string   `xml:"Mode,omitempty"`
	RetainUntilDate string   `xml:"RetainUntilDate,omitempty"`
}

// putRetention sets a version's retention: a COMPLIANCE retention may only
// be extended (unless AllowShortenRetention), a GOVERNANCE one only with the
// bypass header.
func (s *Server) putRetention(w http.ResponseWriter, r *http.Request, key, id string) {
	body, bad := readBody(r)
	if bad != "" || !hasChecksum(r) {
		writeError(w, http.StatusBadRequest, "InvalidRequest")
		return
	}
	if !s.lockEnabled {
		writeError(w, http.StatusBadRequest, "InvalidRequest")
		return
	}
	var doc retentionDoc
	if err := xml.Unmarshal(body, &doc); err != nil {
		writeError(w, http.StatusBadRequest, "MalformedXML")
		return
	}
	t, err := time.Parse(time.RFC3339, doc.RetainUntilDate)
	if err != nil || (doc.Mode != ModeCompliance && doc.Mode != ModeGovernance) {
		writeError(w, http.StatusBadRequest, "InvalidArgument")
		return
	}
	v := s.find(key, id)
	if v == nil || v.DeleteMarker {
		writeError(w, http.StatusNotFound, "NoSuchVersion")
		return
	}
	if v.retained(s.now) && !s.allowShorten {
		weaker := v.Mode == ModeCompliance && (doc.Mode != ModeCompliance || t.Before(v.RetainUntil))
		governed := v.Mode == ModeGovernance && t.Before(v.RetainUntil) && r.Header.Get(headerBypass) != "true"
		if weaker || governed {
			writeError(w, http.StatusForbidden, "AccessDenied")
			return
		}
	}
	if !s.ignoreRetUpdates {
		v.Mode, v.RetainUntil = doc.Mode, t
	}
	w.WriteHeader(http.StatusOK)
}

// getRetention answers a version's retention.
func (s *Server) getRetention(w http.ResponseWriter, key, id string) {
	v := s.find(key, id)
	if v == nil || v.DeleteMarker {
		writeError(w, http.StatusNotFound, "NoSuchVersion")
		return
	}
	if v.Mode == "" {
		writeError(w, http.StatusNotFound, "NoSuchObjectLockConfiguration")
		return
	}
	writeXML(w, `<Retention xmlns="`+xmlNamespace+`"><Mode>`+v.Mode+`</Mode><RetainUntilDate>`+
		v.RetainUntil.Add(-s.reportedRetainSkew).UTC().Format(time.RFC3339)+`</RetainUntilDate></Retention>`)
}

// listEntry is one version in listing order.
type listEntry struct {
	key    string
	v      *Version
	latest bool
}

// listVersions answers ListObjectVersions: keys in order, each key's
// versions newest first, from key-marker (and version-id-marker) on, paged.
func (s *Server) listVersions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	prefix, keyMarker, vidMarker := q.Get("prefix"), q.Get("key-marker"), q.Get("version-id-marker")
	maxKeys := defaultMaxKeys
	if n, err := strconv.Atoi(q.Get("max-keys")); err == nil && n > 0 {
		maxKeys = n
	}
	if s.maxKeys > 0 {
		maxKeys = min(maxKeys, s.maxKeys)
	}
	keys := make([]string, 0, len(s.versions))
	for k := range s.versions {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var entries []listEntry
	for _, k := range keys {
		if k < keyMarker {
			continue
		}
		vs := s.versions[k]
		skipping := k == keyMarker
		if skipping && vidMarker == "" {
			continue
		}
		for i := len(vs) - 1; i >= 0; i-- {
			if skipping {
				if vs[i].ID == vidMarker {
					skipping = false
				}
				continue
			}
			if s.lagging(k, vs[i]) {
				continue
			}
			if vs[i].DeleteMarker && s.hideDeleteMarkers {
				continue
			}
			entries = append(entries, listEntry{key: k, v: vs[i], latest: i == len(vs)-1})
		}
	}
	truncated := len(entries) > maxKeys
	if truncated {
		entries = entries[:maxKeys]
	}
	var b strings.Builder
	b.WriteString(`<ListVersionsResult xmlns="` + xmlNamespace + `"><Name>` + html.EscapeString(s.bucket) + `</Name><Prefix>` +
		html.EscapeString(prefix) + `</Prefix><KeyMarker>` + html.EscapeString(keyMarker) + `</KeyMarker><VersionIdMarker>` +
		html.EscapeString(vidMarker) + `</VersionIdMarker><MaxKeys>` + strconv.Itoa(maxKeys) + `</MaxKeys><IsTruncated>` +
		strconv.FormatBool(truncated) + `</IsTruncated>`)
	if truncated {
		last := entries[len(entries)-1]
		b.WriteString(`<NextKeyMarker>` + html.EscapeString(last.key) + `</NextKeyMarker><NextVersionIdMarker>` +
			html.EscapeString(last.v.ID) + `</NextVersionIdMarker>`)
	}
	for _, e := range entries {
		id := e.v.ID
		if s.unversionedList {
			id = "null"
		}
		common := `<Key>` + html.EscapeString(e.key) + `</Key><VersionId>` + id + `</VersionId><IsLatest>` +
			strconv.FormatBool(e.latest) + `</IsLatest><LastModified>` + e.v.LastModified.UTC().Format("2006-01-02T15:04:05.000Z") +
			`</LastModified>`
		if e.v.DeleteMarker {
			b.WriteString(`<DeleteMarker>` + common + `</DeleteMarker>`)
			continue
		}
		b.WriteString(`<Version>` + common + `<ETag>` + html.EscapeString(etag(e.v.Body)) + `</ETag><Size>` +
			strconv.Itoa(len(e.v.Body)) + `</Size><StorageClass>STANDARD</StorageClass></Version>`)
	}
	b.WriteString(`</ListVersionsResult>`)
	writeXML(w, b.String())
}

// writeXML answers 200 with an XML document.
func writeXML(w http.ResponseWriter, doc string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>`+doc)
}

// failureCodeName is the S3 error code a request failed with FailWith(code)
// carries.
func failureCodeName(code int) string {
	switch code {
	case http.StatusForbidden:
		return "AccessDenied"
	case http.StatusNotFound:
		return "NoSuchKey"
	case http.StatusBadRequest:
		return "BadRequest"
	case http.StatusServiceUnavailable:
		return "ServiceUnavailable"
	}
	return "InternalError"
}

// writeError answers an S3 XML error.
func writeError(w http.ResponseWriter, code int, s3Code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>`+s3Code+`</Code><Message>`+s3Code+`</Message></Error>`)
}
