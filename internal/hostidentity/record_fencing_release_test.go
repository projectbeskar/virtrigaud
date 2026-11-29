//go:build !virtrigaud_dev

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
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
)

// TestFencingRecord_ReleaseRefuses: a release build refuses a fencing-mode
// record and a fencing floor URI, as an older agent does.
func TestFencingRecord_ReleaseRefuses(t *testing.T) {
	const hostURI = "spiffe://example.test/virtrigaud/host/hosts/h1"
	r := hostidentity.Record{EnrolmentID: []byte("0123456789abcdef"), ProviderUID: "11111111-2222-3333-4444-555555555555",
		InstallID: []byte("fedcba9876543210"), Mode: hostidentity.ModeFencing, FenceFloor: 42}
	if err := r.Validate(); err == nil {
		t.Fatal("a fencing-mode record validates in a release build")
	}
	parse := func(s []string) error {
		uris := make([]*url.URL, 0, len(s))
		for _, v := range s {
			u, err := url.Parse(v)
			if err != nil {
				t.Fatal(err)
			}
			uris = append(uris, u)
		}
		_, err := hostidentity.RecordFromURIs(uris, hostURI)
		return err
	}
	if err := parse(hostidentity.RequestURIs(hostURI, r)); err == nil {
		t.Fatal("a fencing-mode record parses in a release build")
	}
	id := r
	id.Mode, id.FenceFloor = hostidentity.ModeIdentity, 0
	uris := append(hostidentity.RequestURIs(hostURI, id), "spiffe://example.test/virtrigaud/record/fencefloor/42")
	if err := parse(uris); err == nil {
		t.Fatal("an identity-mode record with a fencing floor URI parses in a release build")
	}
}
