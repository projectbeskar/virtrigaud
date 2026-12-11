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

package opstore_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// TestListOwnerVMs_RefusedFromAQuarantinedStore: a store whose journal is
// lost lists nothing (ErrStoreQuarantined), whatever it records, and does
// not read its records at all.
func TestListOwnerVMs_RefusedFromAQuarantinedStore(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	h.mustAccept(h.ownedCreate("uid-web", "team-a", "web"))
	h.s.Journal().Quarantine(journal.LostLedgerAhead, "test")
	reads := 0
	opstore.SetOwnerListAfterRead(func() { reads++ })
	t.Cleanup(func() { opstore.SetOwnerListAfterRead(nil) })
	if _, err := h.s.ListOwnerVMs(context.Background(), h.provider, "team-a", "web"); !errors.Is(err, opstore.ErrStoreQuarantined) {
		t.Fatalf("%v, want ErrStoreQuarantined", err)
	}
	if reads != 0 {
		t.Fatalf("a quarantined store's records were read %d times", reads)
	}
}

// TestListOwnerVMs_RefusedBeforeRecovery: a store whose recovery has not run
// lists nothing (ErrNotReady); once it has, it lists again.
func TestListOwnerVMs_RefusedBeforeRecovery(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	h.mustAccept(h.ownedCreate("uid-web", "team-a", "web"))
	_ = h.s.Close()
	s := h.open()
	if err := s.EstablishContinuity(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ListOwnerVMs(context.Background(), h.provider, "team-a", "web"); !errors.Is(err, opstore.ErrNotReady) {
		t.Fatalf("before recovery: %v, want ErrNotReady", err)
	}
	if _, err := s.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if l := h.listOwner("team-a", "web"); len(l.VMs) != 1 {
		t.Fatalf("after recovery: %+v", l)
	}
}

// TestListOwnerVMs_QuarantineDuringTheReadVoidsTheAnswer: a quarantine that
// lands while the records are read voids the answer.
func TestListOwnerVMs_QuarantineDuringTheReadVoidsTheAnswer(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	h.mustAccept(h.ownedCreate("uid-web", "team-a", "web"))
	opstore.SetOwnerListAfterRead(func() { h.s.Journal().Quarantine(journal.LostLedgerAhead, "test") })
	t.Cleanup(func() { opstore.SetOwnerListAfterRead(nil) })
	if _, err := h.s.ListOwnerVMs(context.Background(), h.provider, "team-a", "web"); !errors.Is(err, opstore.ErrStoreQuarantined) {
		t.Fatalf("%v, want ErrStoreQuarantined", err)
	}
}

// ownedCreate is a Create of vm for the VirtualMachine namespace/name.
func (h *harness) ownedCreate(vm, namespace, name string) opstore.Request {
	r := h.req(vm, rid(), kCreate, 1)
	r.OwnerNamespace, r.OwnerName = namespace, name
	return r
}

func (h *harness) listOwner(namespace, name string) opstore.OwnerListing {
	h.t.Helper()
	l, err := h.s.ListOwnerVMs(context.Background(), h.provider, namespace, name)
	if err != nil {
		h.t.Fatalf("list owner %s/%s: %v", namespace, name, err)
	}
	return l
}

// TestListOwnerVMs_FiltersOnTheRecordedOwner: an accepted Create records its
// owner, so the listing of that namespace and name reports the VM (Creating
// until the Create completes) and the listing of another name, or of the
// same name in another namespace, does not; a completed Delete removes it.
func TestListOwnerVMs_FiltersOnTheRecordedOwner(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	web := h.ownedCreate("uid-web", "team-a", "web")
	h.mustAccept(web)
	h.mustAccept(h.ownedCreate("uid-db", "team-a", "db"))
	h.mustAccept(h.ownedCreate("uid-web-b", "team-b", "web"))

	l := h.listOwner("team-a", "web")
	if len(l.VMs) != 1 || l.Truncated {
		t.Fatalf("listing of team-a/web: %+v, want exactly uid-web", l)
	}
	got := l.VMs[0]
	if got.VMUID != "uid-web" || got.OwnerNamespace != "team-a" || got.OwnerName != "web" || got.Unreadable || !got.Creating {
		t.Fatalf("candidate: %+v", got)
	}
	if l.Enrolment == nil || l.Enrolment.ProviderUID != h.provider {
		t.Fatalf("the listing reads the active enrolment: %+v", l.Enrolment)
	}
	h.run(web)
	if l := h.listOwner("team-a", "web"); len(l.VMs) != 1 || l.VMs[0].Creating {
		t.Fatalf("after the Create completed: %+v", l)
	}
	if l := h.listOwner("team-a", "cache"); len(l.VMs) != 0 {
		t.Fatalf("a name no record has: %+v", l)
	}
	del := h.req("uid-web", web.BindingID, kDelete, 1)
	h.do(del)
	if l := h.listOwner("team-a", "web"); len(l.VMs) != 0 {
		t.Fatalf("after the Delete completed: %+v", l)
	}
}

// TestListOwnerVMs_Empty: a store with no VM records lists nothing, and is
// not truncated.
func TestListOwnerVMs_Empty(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	l := h.listOwner("team-a", "web")
	if len(l.VMs) != 0 || l.Truncated || l.Enrolment == nil {
		t.Fatalf("empty store: %+v", l)
	}
}

// TestListOwnerVMs_UnreadableOwnerReported: a record that names no owner
// (here, a Create whose owner name Kubernetes would not admit) is reported
// unreadable to every listing: whose VM it is cannot be told.
func TestListOwnerVMs_UnreadableOwnerReported(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	h.mustAccept(h.ownedCreate("uid-odd", "team-a", "Not_A_Name"))
	h.mustAccept(h.ownedCreate("uid-none", "", ""))
	for _, q := range [][2]string{{"team-a", "web"}, {"team-z", "other"}} {
		l := h.listOwner(q[0], q[1])
		if len(l.VMs) != 2 {
			t.Fatalf("listing of %s/%s: %+v, want both records reported unreadable", q[0], q[1], l)
		}
		for _, v := range l.VMs {
			if !v.Unreadable || v.OwnerNamespace != "" || v.OwnerName != "" {
				t.Fatalf("record without an owner: %+v", v)
			}
		}
	}
}

// TestListOwnerVMs_Bounded: more candidates than MaxOwnerListVMs report
// MaxOwnerListVMs of them, marked Truncated.
func TestListOwnerVMs_Bounded(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	for i := 0; i < opstore.MaxOwnerListVMs+4; i++ {
		h.mustAccept(h.ownedCreate(fmt.Sprintf("uid-%02d", i), "team-a", "web"))
	}
	l := h.listOwner("team-a", "web")
	if len(l.VMs) != opstore.MaxOwnerListVMs || !l.Truncated {
		t.Fatalf("listing: %d records, truncated %v; want %d, truncated", len(l.VMs), l.Truncated, opstore.MaxOwnerListVMs)
	}
	h2 := newHarness(t)
	h2.fresh()
	for i := 0; i < opstore.MaxOwnerListVMs; i++ {
		h2.mustAccept(h2.ownedCreate(fmt.Sprintf("uid-%02d", i), "team-a", "web"))
	}
	if l := h2.listOwner("team-a", "web"); len(l.VMs) != opstore.MaxOwnerListVMs || l.Truncated {
		t.Fatalf("exactly the bound: %d records, truncated %v", len(l.VMs), l.Truncated)
	}
}

// TestListOwnerVMs_MalformedFilterRefused: an owner filter Kubernetes would
// not admit, or no Provider, is refused before the store is read.
func TestListOwnerVMs_MalformedFilterRefused(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	for _, q := range []struct{ provider, ns, name string }{
		{h.provider, "", "web"}, {h.provider, "team-a", ""}, {h.provider, "Team-A", "web"},
		{h.provider, "team-a", strings.Repeat("a", 254)}, {h.provider, strings.Repeat("a", 64), "web"},
		{"", "team-a", "web"},
	} {
		if _, err := h.s.ListOwnerVMs(context.Background(), q.provider, q.ns, q.name); !errors.Is(err, opstore.ErrInvalidRequest) {
			t.Fatalf("%+v: %v, want ErrInvalidRequest", q, err)
		}
	}
}

// TestValidOwnerName: the namespace is a DNS-1123 label, the name a
// DNS-1123 subdomain.
func TestValidOwnerName(t *testing.T) {
	for _, tc := range []struct {
		ns, name string
		ok       bool
	}{
		{"default", "web", true},
		{"team-a", "web.v2", true},
		{strings.Repeat("a", 63), strings.Repeat("b", 253), true},
		{"team.a", "web", false},
		{"team-a", "web_1", false},
		{"team-a", "-web", false},
		{"team-a", "web.", false},
		{"", "web", false},
		{"team-a", "", false},
	} {
		if got := opstore.ValidOwnerName(tc.ns, tc.name); got != tc.ok {
			t.Errorf("ValidOwnerName(%q, %q) = %v, want %v", tc.ns, tc.name, got, tc.ok)
		}
	}
}
