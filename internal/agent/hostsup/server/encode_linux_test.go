//go:build virtrigaud_dev && linux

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
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/wire"
)

// TestScanInvalidUTF8: a command name of arbitrary bytes is escaped, and
// the answer encodes.
func TestScanInvalidUTF8(t *testing.T) {
	p := procTree{t: t, root: t.TempDir()}
	p.add(10, "\xff\xfeqemu", 0, 10, 1000001, "/user.slice/\xc3")
	res := scanProc(p.root, testConfig(t, nil), time.Now().Add(time.Minute), time.Now)
	if len(res.GetEntries()) != 1 {
		t.Fatalf("entries %v", res.GetEntries())
	}
	e := res.GetEntries()[0]
	if e.GetComm() != `\xff\xfeqemu` || !utf8.ValidString(e.GetCgroup()) || !strings.Contains(e.GetCgroup(), `\xc3`) {
		t.Errorf("comm %q cgroup %q", e.GetComm(), e.GetCgroup())
	}
	if _, err := wire.EncodeResponse(&pb.Response{RequestId: make([]byte, 16), Status: pb.Status_OK, Result: &pb.Response_Scan{Scan: res}}); err != nil {
		t.Errorf("the answer does not encode: %v", err)
	}
	if got := safeString("ok", 10); got != "ok" {
		t.Errorf("safeString changed valid text: %q", got)
	}
}

// TestScanEncodedSize: many processes with long cgroup paths fill the
// answer up to its bound, never past it, with the overflow flag set.
func TestScanEncodedSize(t *testing.T) {
	p := procTree{t: t, root: t.TempDir()}
	long := "/user.slice/" + strings.Repeat("x", 300)
	for i := 0; i < 256; i++ {
		p.add(100+i, "longcomm-xxxxxx", 0, uint64(i), 1000000+uint32(i), long)
	}
	res := scanProc(p.root, testConfig(t, nil), time.Now().Add(time.Minute), time.Now)
	if !res.GetOverflow() || len(res.GetEntries()) == 0 || len(res.GetEntries()) == 256 {
		t.Errorf("%d entries, overflow %v", len(res.GetEntries()), res.GetOverflow())
	}
	b, err := wire.EncodeResponse(&pb.Response{RequestId: make([]byte, 16), Status: pb.Status_OK, Result: &pb.Response_Scan{Scan: res}})
	if err != nil || len(b) > wire.MaxResponse {
		t.Errorf("the answer does not encode within %d bytes: %d, %v", wire.MaxResponse, len(b), err)
	}
}

// TestEncodeFailureAnswersInternal: an answer that cannot be encoded is
// replaced by a fixed INTERNAL answer, which is what the audit records.
func TestEncodeFailureAnswersInternal(t *testing.T) {
	h := start(t, role.Scope, func(o *Options) {
		o.beforeEncode = func(r *pb.Response) {
			if id := r.GetIdentity(); id != nil {
				id.HelperVersion = "\xff"
			}
		}
	})
	expect(t, "identify that cannot be encoded", h.call(t, role.VerbIdentify, nil), pb.Status_INTERNAL, role.ReasonInternal)
	var found bool
	for _, r := range h.logs.records(msgRequest) {
		if r["verb"] == "IDENTIFY" {
			found = true
			if r["status"] != "INTERNAL" {
				t.Errorf("audited as %v", r["status"])
			}
		}
	}
	if !found {
		t.Error("no audit record")
	}
}

// TestSafeStringUnambiguous: once anything is escaped, backslashes are
// escaped too, and the cut falls between escapes, never inside one.
func TestSafeStringUnambiguous(t *testing.T) {
	for _, tc := range []struct {
		in   string
		max  int
		want string
	}{
		{`a\xffb`, 64, `a\xffb`},         // valid text is kept, backslash and all
		{"\xff", 64, `\xff`},             // the byte
		{"\\xff\xfe", 64, `\x5cxff\xfe`}, // the text "\xff" followed by the byte 0xfe
		{"\xff\xff", 6, `\xff`},          // not "\xff\x"
		{"\xff\\", 7, `\xff`},            // not "\xff\x5"
		{"ab\xff", 3, "ab"},              // not "ab\"
		{"é\xff", 64, `é\xff`},           // valid runes kept around an escape
	} {
		got := safeString(tc.in, tc.max)
		if got != tc.want || len(got) > tc.max || !utf8.ValidString(got) {
			t.Errorf("safeString(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
		}
	}
}
