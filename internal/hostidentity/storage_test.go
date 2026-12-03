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
	"errors"
	"fmt"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

const (
	poolReady    = providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_READY
	poolNotReady = providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_NOT_READY
)

func readyPool(name string) *providerv1.StoragePoolState {
	return &providerv1.StoragePoolState{Name: name, State: poolReady, FsType: "xfs", Reflink: true, CapacityBytes: 100 << 30,
		FreeBytes: 60 << 30, CacheBytes: 2 << 30, Bindings: 3, HeldBindings: 1}
}

func hostStorage(pools ...*providerv1.StoragePoolState) *providerv1.HostStorage {
	return &providerv1.HostStorage{RequestedVersion: hostidentity.StorageVersion, Version: hostidentity.StorageVersion, Pools: pools}
}

// storageAnswer is a host answer of a current agent carrying s, and an
// expectation that asked for the storage state.
func (f *answerFixture) storageAnswer(s *providerv1.HostStorage) (*providerv1.HostAnswer, hostidentity.AnswerExpectation) {
	exp := f.exp(hostidentity.BodyTypeHostAnswer)
	exp.StorageVersion = hostidentity.StorageVersion
	return &providerv1.HostAnswer{Context: f.ctx(), AgentApiVersion: hostidentity.StorageAgentAPIVersion, GrantVersions: []uint32{1},
		Mode: providerv1.AgentMode_AGENT_MODE_IDENTITY, Storage: s}, exp
}

func TestVerifyAnswer_Storage(t *testing.T) {
	f := newAnswerFixture(t)
	notReady := readyPool("slow")
	notReady.State, notReady.Reason, notReady.CapacityBytes, notReady.FreeBytes = poolNotReady, hostidentity.StoragePoolFsyncFault, 0, 0
	for _, s := range []*providerv1.HostStorage{
		hostStorage(),
		hostStorage(readyPool("default")),
		hostStorage(readyPool("default"), notReady),
	} {
		ha, exp := f.storageAnswer(s)
		v, err := hostidentity.VerifyAnswer(f.sign(t, ha), exp)
		if err != nil {
			t.Fatalf("%v: %v", s, err)
		}
		if !proto.Equal(v.Host.GetStorage(), s) {
			t.Errorf("verified storage = %v, want %v", v.Host.GetStorage(), s)
		}
	}
	// An older agent answers without the field: verified, no storage state.
	ha, exp := f.storageAnswer(nil)
	ha.AgentApiVersion = hostidentity.StorageAgentAPIVersion - 1
	v, err := hostidentity.VerifyAnswer(f.sign(t, ha), exp)
	if err != nil || v.Host.GetStorage() != nil {
		t.Fatalf("an answer of an older agent without a storage state: %v, %v", v.Host.GetStorage(), err)
	}
}

// TestVerifyAnswer_StorageEveryReason: every reason of the closed set is
// accepted on a not-ready pool, and each is a distinct upper-case word.
func TestVerifyAnswer_StorageEveryReason(t *testing.T) {
	f := newAnswerFixture(t)
	if len(hostidentity.StoragePoolReasons) != 14 {
		t.Fatalf("%d reasons, want the 14 of the contract", len(hostidentity.StoragePoolReasons))
	}
	seen := map[string]bool{}
	for _, r := range hostidentity.StoragePoolReasons {
		if seen[r] || r != strings.ToUpper(r) || strings.ContainsAny(r, "/ .") {
			t.Fatalf("reason %q is repeated or not an upper-case word", r)
		}
		seen[r] = true
		p := readyPool("default")
		p.State, p.Reason = poolNotReady, r
		ha, exp := f.storageAnswer(hostStorage(p))
		if _, err := hostidentity.VerifyAnswer(f.sign(t, ha), exp); err != nil {
			t.Errorf("reason %s: %v", r, err)
		}
	}
}

func TestVerifyAnswer_StorageRules(t *testing.T) {
	f := newAnswerFixture(t)
	pool := func(edit func(*providerv1.StoragePoolState)) *providerv1.HostStorage {
		p := readyPool("default")
		edit(p)
		return hostStorage(p)
	}
	tooMany := hostStorage()
	for i := 0; i <= hostidentity.MaxStoragePools; i++ {
		tooMany.Pools = append(tooMany.Pools, readyPool(fmt.Sprintf("p%d", i)))
	}
	for name, tc := range map[string]struct {
		s    *providerv1.HostStorage
		sent uint32
		want string
	}{
		"not asked for":                {hostStorage(readyPool("a")), 0, "asked for none"},
		"version above":                {nil, hostidentity.StorageVersion + 1, "above"},
		"echo 0":                       {&providerv1.HostStorage{Version: 1}, 1, "echoes version 0"},
		"echo above":                   {&providerv1.HostStorage{RequestedVersion: 2, Version: 1}, 1, "echoes version 2"},
		"version 0":                    {&providerv1.HostStorage{RequestedVersion: 1}, 1, "uses version 0"},
		"version above the request":    {&providerv1.HostStorage{RequestedVersion: 1, Version: 2}, 1, "uses version 2"},
		"missing from a current agent": {nil, 1, "answered without it"},
		"too many pools":               {tooMany, 1, "above 32"},
		"repeated name":                {hostStorage(readyPool("a"), readyPool("a")), 1, "repeated"},
		"name is a path": {pool(func(p *providerv1.StoragePoolState) { p.Name = "/var/lib/pool" }), 1,
			"not a DNS label"},
		"empty name":       {pool(func(p *providerv1.StoragePoolState) { p.Name = "" }), 1, "not a DNS label"},
		"upper-case name":  {pool(func(p *providerv1.StoragePoolState) { p.Name = "Fast" }), 1, "not a DNS label"},
		"fs type path":     {pool(func(p *providerv1.StoragePoolState) { p.FsType = "/dev/sda" }), 1, "filesystem type"},
		"free above cap":   {pool(func(p *providerv1.StoragePoolState) { p.FreeBytes = p.CapacityBytes + 1 }), 1, "free bytes"},
		"held above count": {pool(func(p *providerv1.StoragePoolState) { p.HeldBindings = p.Bindings + 1 }), 1, "held bindings"},
		"ready with reason": {pool(func(p *providerv1.StoragePoolState) { p.Reason = hostidentity.StoragePoolLowSpace }), 1,
			"ready pool carries a reason"},
		"not ready without reason": {pool(func(p *providerv1.StoragePoolState) { p.State = poolNotReady }), 1, "closed set"},
		"not ready, open reason": {pool(func(p *providerv1.StoragePoolState) {
			p.State, p.Reason = poolNotReady, "NOT_MOUNTED: /srv/pool"
		}), 1, "closed set"},
		"not ready, agent-internal reason": {pool(func(p *providerv1.StoragePoolState) {
			p.State, p.Reason = poolNotReady, "RECOVERY_FAILED"
		}), 1, "closed set"},
		"unspecified state": {pool(func(p *providerv1.StoragePoolState) { p.State = 0 }), 1, "not READY or NOT_READY"},
		"undefined state":   {pool(func(p *providerv1.StoragePoolState) { p.State = 9 }), 1, "undefined value"},
	} {
		t.Run(name, func(t *testing.T) {
			ha, exp := f.storageAnswer(tc.s)
			exp.StorageVersion = tc.sent
			_, err := hostidentity.VerifyAnswer(f.sign(t, ha), exp)
			if !errors.Is(err, hostidentity.ErrAnswer) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("VerifyAnswer = %v, want a refusal containing %q", err, tc.want)
			}
		})
	}
}

// TestVerifyAnswer_StorageSigned: the storage state is part of the signed
// body; altering, adding or stripping it after signing fails verification.
func TestVerifyAnswer_StorageSigned(t *testing.T) {
	f := newAnswerFixture(t)
	failing := readyPool("default")
	failing.State, failing.Reason = poolNotReady, hostidentity.StoragePoolFsyncFault
	ha, exp := f.storageAnswer(hostStorage(failing))
	blob := f.sign(t, ha)
	if _, err := hostidentity.VerifyAnswer(blob, exp); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*providerv1.HostAnswer){
		"marked ready": func(a *providerv1.HostAnswer) { a.Storage = hostStorage(readyPool("default")) },
		"stripped":     func(a *providerv1.HostAnswer) { a.Storage = nil },
		"pools dropped": func(a *providerv1.HostAnswer) {
			a.Storage = hostStorage()
		},
		"free raised": func(a *providerv1.HostAnswer) {
			a.Storage = proto.CloneOf(a.Storage)
			a.Storage.Pools[0].FreeBytes++
		},
	} {
		t.Run(name, func(t *testing.T) {
			body := &providerv1.HostAnswer{}
			if err := proto.Unmarshal(blob.GetBody(), body); err != nil {
				t.Fatal(err)
			}
			edit(body)
			raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			tampered := proto.CloneOf(blob)
			tampered.Body = raw
			_, err = hostidentity.VerifyAnswer(tampered, exp)
			if !errors.Is(err, hostidentity.ErrAnswer) || !strings.Contains(err.Error(), "signature does not verify") {
				t.Fatalf("VerifyAnswer of a tampered storage state = %v, want a signature failure", err)
			}
		})
	}
}

// TestVerifyAnswer_StorageRequestStripped: a relay that strips
// storage_version from the request makes a current agent answer without a
// storage state (as it was asked for none); the manager, which asked, refuses
// that answer instead of reading it as "not reported". An agent older than
// StorageAgentAPIVersion is not held to it.
func TestVerifyAnswer_StorageRequestStripped(t *testing.T) {
	f := newAnswerFixture(t)
	ha, exp := f.storageAnswer(nil)
	_, err := hostidentity.VerifyAnswer(f.sign(t, ha), exp)
	if !errors.Is(err, hostidentity.ErrAnswer) || !strings.Contains(err.Error(), "altered in transit") {
		t.Fatalf("VerifyAnswer of an answer to a stripped request = %v, want a refusal", err)
	}
	exp.StorageVersion = 0 // the manager asked for none: nothing to miss
	if _, err := hostidentity.VerifyAnswer(f.sign(t, ha), exp); err != nil {
		t.Fatal(err)
	}
	if err := hostidentity.VerifyStorage(nil, 1, hostidentity.StorageAgentAPIVersion-1); err != nil {
		t.Fatalf("an older agent without a storage state: %v", err)
	}
	if err := hostidentity.VerifyStorage(nil, 1, hostidentity.StorageAgentAPIVersion+1); !errors.Is(err, hostidentity.ErrAnswer) {
		t.Fatalf("a newer agent without a storage state: %v, want a refusal", err)
	}
}

func TestVerifyStorage_Versions(t *testing.T) {
	s := func(requested, version uint32) *providerv1.HostStorage {
		return &providerv1.HostStorage{RequestedVersion: requested, Version: version}
	}
	if err := hostidentity.VerifyStorage(s(3, 1), 3, hostidentity.StorageAgentAPIVersion); err != nil {
		t.Fatalf("a version 1 answer to a version 3 request: %v", err)
	}
	for name, tc := range map[string]struct{ requested, version, sent uint32 }{
		"above the supported version": {3, hostidentity.StorageVersion + 1, 3},
		"above the request":           {1, 2, 1},
		"zero":                        {3, 0, 3},
		"echo differs":                {2, 1, 3},
	} {
		if err := hostidentity.VerifyStorage(s(tc.requested, tc.version), tc.sent, hostidentity.StorageAgentAPIVersion); !errors.Is(err, hostidentity.ErrAnswer) {
			t.Errorf("%s: VerifyStorage = %v, want a refusal", name, err)
		}
	}
}

func TestDefaultStoragePool(t *testing.T) {
	if hostidentity.DefaultStoragePool(nil) != nil || hostidentity.DefaultStoragePool(hostStorage()) != nil {
		t.Fatal("a default pool without pools")
	}
	if got := hostidentity.DefaultStoragePool(hostStorage(readyPool("a"), readyPool("b"))); got.GetName() != "a" {
		t.Fatalf("default pool = %q, want the first", got.GetName())
	}
}
