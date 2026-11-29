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

package hostidentity_test

import (
	"net/url"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
)

const fencingTestHostURI = "spiffe://example.test/virtrigaud/host/hosts/h1"

// fencingRecord is a valid fencing-mode record.
func fencingRecord() hostidentity.Record {
	return hostidentity.Record{EnrolmentID: []byte("0123456789abcdef"), ProviderUID: "11111111-2222-3333-4444-555555555555",
		InstallID: []byte("fedcba9876543210"), Mode: hostidentity.ModeFencing, FenceFloor: 42}
}

// toURLs parses s.
func toURLs(t *testing.T, s []string) []*url.URL {
	t.Helper()
	out := make([]*url.URL, 0, len(s))
	for _, v := range s {
		u, err := url.Parse(v)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, u)
	}
	return out
}

// TestFencingRecord_RoundTrip: a fencing-mode record is written with its
// mode and fencing floor URIs (and the epoch URI last when it has a start
// epoch) and parses back to itself.
func TestFencingRecord_RoundTrip(t *testing.T) {
	for _, epoch := range []uint64{0, 7} {
		r := fencingRecord()
		r.StartEpoch = epoch
		uris := hostidentity.RequestURIs(fencingTestHostURI, r)
		want := 6
		if epoch > 1 {
			want = 7
		}
		if len(uris) != want {
			t.Fatalf("epoch %d: %d URIs, want %d: %v", epoch, len(uris), want, uris)
		}
		if !strings.HasSuffix(uris[4], "/virtrigaud/record/mode/fencing") || !strings.HasSuffix(uris[5], "/virtrigaud/record/fencefloor/42") {
			t.Fatalf("epoch %d: URIs %v", epoch, uris)
		}
		got, err := hostidentity.RecordFromURIs(toURLs(t, uris), fencingTestHostURI)
		if err != nil {
			t.Fatalf("epoch %d: %v", epoch, err)
		}
		if !got.Equal(r) || got.FenceFloor != 42 || got.Mode != hostidentity.ModeFencing {
			t.Fatalf("epoch %d: parsed %+v, want %+v", epoch, got, r)
		}
	}
	// A floor below the ceiling parses; at or above it the record is
	// refused.
	r := fencingRecord()
	r.FenceFloor = hostidentity.MaxFenceFloor - 1
	if _, err := hostidentity.RecordFromURIs(toURLs(t, hostidentity.RequestURIs(fencingTestHostURI, r)), fencingTestHostURI); err != nil {
		t.Fatal(err)
	}
	for _, f := range []uint64{hostidentity.MaxFenceFloor, 1<<64 - 1} {
		r.FenceFloor = f
		if _, err := hostidentity.RecordFromURIs(toURLs(t, hostidentity.RequestURIs(fencingTestHostURI, r)), fencingTestHostURI); err == nil {
			t.Fatalf("floor %d parsed", f)
		}
		if err := r.Validate(); err == nil {
			t.Fatalf("floor %d validates", f)
		}
	}
	other := fencingRecord()
	other.FenceFloor = 43
	if fencingRecord().Equal(other) {
		t.Fatal("records with different floors are equal")
	}
}

// TestFencingRecord_Refusals: a fencing-mode record needs exactly one
// fencing floor, from 1, in one spelling; an identity-mode record carries
// none.
func TestFencingRecord_Refusals(t *testing.T) {
	base := hostidentity.RequestURIs(fencingTestHostURI, fencingRecord())
	floorURI := "spiffe://example.test/virtrigaud/record/fencefloor/"
	cases := map[string][]string{
		"no floor":       append(append([]string(nil), base[:5]...), base[6:]...),
		"floor 0":        append(append([]string(nil), base[:5]...), floorURI+"0"),
		"leading zero":   append(append([]string(nil), base[:5]...), floorURI+"042"),
		"sign":           append(append([]string(nil), base[:5]...), floorURI+"+42"),
		"overflow":       append(append([]string(nil), base[:5]...), floorURI+"18446744073709551616"),
		"repeated floor": append(append([]string(nil), base...), floorURI+"43"),
		"identity with floor": func() []string {
			r := fencingRecord()
			r.Mode, r.FenceFloor = hostidentity.ModeIdentity, 0
			return append(hostidentity.RequestURIs(fencingTestHostURI, r), floorURI+"42")
		}(),
	}
	for name, uris := range cases {
		if _, err := hostidentity.RecordFromURIs(toURLs(t, uris), fencingTestHostURI); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
	r := fencingRecord()
	r.FenceFloor = 0
	if err := r.Validate(); err == nil {
		t.Error("a fencing-mode record without a floor validates")
	}
	r = fencingRecord()
	r.Mode = hostidentity.ModeIdentity
	if err := r.Validate(); err == nil {
		t.Error("an identity-mode record with a floor validates")
	}
}
