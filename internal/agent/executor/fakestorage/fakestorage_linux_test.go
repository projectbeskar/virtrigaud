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

package fakestorage_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/executor/fake"
	"github.com/projectbeskar/virtrigaud/internal/agent/executor/fakestorage"
	"github.com/projectbeskar/virtrigaud/internal/agent/executor/none"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/binding"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/binding/bindingtest"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/cache"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/vmmfence"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

var (
	kCreate      = providerv1.OperationKind_OPERATION_KIND_CREATE
	kDelete      = providerv1.OperationKind_OPERATION_KIND_DELETE
	kReconfigure = providerv1.OperationKind_OPERATION_KIND_RECONFIGURE
)

func rid() []byte {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return b
}

// Every plan of every development executor keeps the storage ordering rule:
// prepare-storage is the last reversible step before the first Once step.
func TestPlanOrder(t *testing.T) {
	f, err := fake.New(t.TempDir())
	require.NoError(t, err)
	fs, err := fakestorage.New(fakestorage.Options{Dir: t.TempDir(), Pool: "pool-a", UIDBase: 200000, UIDCount: 1000})
	require.NoError(t, err)
	for name, e := range map[string]executor.Executor{"none": none.Executor{}, "fake": f, "fakestorage": fs} {
		for k := range providerv1.OperationKind_name {
			plan, err := e.Plan(providerv1.OperationKind(k))
			if err != nil {
				continue
			}
			assert.NoError(t, executor.CheckPlanOrder(plan), "%s %v", name, providerv1.OperationKind(k))
		}
	}
	create, err := fs.Plan(kCreate)
	require.NoError(t, err)
	assert.Equal(t, fakestorage.StepPrepareStorage, create[0].Name)
	assert.False(t, fs.RunsWithoutRequest(kCreate))
	assert.True(t, fs.RunsWithoutRequest(kDelete))

	reconf, err := fs.Plan(kReconfigure)
	require.NoError(t, err)
	require.Len(t, reconf, 2)
	assert.Equal(t, executor.Step{Name: fakestorage.StepStorageGrow, Irreversible: true}, reconf[0])
	assert.Equal(t, "reconfigure", reconf[1].Name)
	assert.False(t, fs.RunsWithoutRequest(kReconfigure), "a reconfigure needs its disk size")
}

// hx is an agent-like harness: a store with the storage buckets over a
// crash-capable in-memory filesystem, the test pool, a loopback image
// server, the real image cache, the bindings and the executor.
type hx struct {
	t     *testing.T
	mem   *journaltest.MemFS
	dir   string
	enrol []byte
	exec  *fakestorage.Executor
	pools *bindingtest.Pools
	locks *fsx.Root
	srv   *httptest.Server
	fence vmmfence.Fence

	mu       sync.Mutex
	crash    func(journal.Point) bool
	attempts map[string]uint64

	s *opstore.Store
	c *cache.Cache
	m *binding.Manager
}

func newHx(t *testing.T) *hx {
	t.Helper()
	x := &hx{t: t, mem: journaltest.NewMemFS(), dir: journaltest.FastTempDir(t), enrol: rid()}
	var err error
	x.exec, err = fakestorage.New(fakestorage.Options{Dir: t.TempDir(), Pool: bindingtest.PoolName, UIDBase: 200000, UIDCount: 1000})
	require.NoError(t, err)
	x.pools = bindingtest.NewPools(t, nil)
	x.locks = bindingtest.LockDir(t)
	x.fence, err = vmmfence.NewDev(fakestorage.Name)
	require.NoError(t, err)
	mux := http.NewServeMux()
	x.srv = httptest.NewServer(mux)
	t.Cleanup(x.srv.Close)
	mux.HandleFunc("/img/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(image())
	})
	x.boot(true)
	t.Cleanup(func() { x.shutdown() })
	return x
}

func image() []byte {
	b := make([]byte, 256<<10)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

func (x *hx) setCrash(fn func(journal.Point) bool) {
	x.mu.Lock()
	x.crash = fn
	x.mu.Unlock()
}

// boot opens the store, establishes continuity, recovers the storage (the
// cache, then the bindings), then the operation store, and runs what
// remains runnable.
func (x *hx) boot(fresh bool) {
	t := x.t
	ctx := context.Background()
	o := opstore.Options{Journal: storage.JournalOptions(journal.Options{Dir: x.dir, FS: x.mem, OpenTimeout: 200 * time.Millisecond,
		Hooks: journal.Hooks{Crash: func(p journal.Point) bool {
			x.mu.Lock()
			defer x.mu.Unlock()
			return x.crash != nil && x.crash(p)
		}}}), Executor: x.exec}
	s, err := opstore.Open(ctx, o)
	require.NoError(t, err)
	x.s = s
	j := s.Journal()
	x.pools.SetJournal(j)
	u, err := url.Parse(x.srv.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(u.Port())
	require.NoError(t, err)
	al, err := cache.NewAllowList([]cache.Source{{ID: "test", Scheme: cache.SchemeHTTP, Host: "127.0.0.1", Port: port, PathPrefix: "/img/", AllowedCIDRs: []string{"127.0.0.1/32"}}})
	require.NoError(t, err)
	x.c, err = cache.Open(ctx, cache.Options{Journal: j, Pools: x.pools, Fetcher: cache.NewFetcher(cache.FetchOptions{Allow: al}), AgentUID: -1, HeadroomBytes: 1024, Log: logr.Discard()})
	require.NoError(t, err)
	x.m, err = binding.Open(ctx, binding.Options{Journal: j, Pools: x.pools, Images: x.c, Fence: x.fence, Locks: x.locks, AgentUID: -1, HeadroomBytes: 1024, Log: logr.Discard()})
	require.NoError(t, err)
	x.exec.Attach(x.m, j)
	require.NoError(t, s.EstablishContinuity(ctx))
	if !fresh {
		x.pools.SetState(false, true)
		require.NoError(t, x.c.Recover(ctx, bindingtest.PoolName))
		require.NoError(t, x.m.Recover(ctx, bindingtest.PoolName))
		x.pools.RecoveryDone()
	}
	refs, err := s.Recover(ctx)
	require.NoError(t, err)
	if fresh {
		require.NoError(t, s.Enrol(ctx, opstore.Enrolment{HostID: "host-1", ID: x.enrol, ProviderUID: "p", InstallID: rid(), StartEpoch: 2}))
	}
	for _, r := range refs {
		_, _ = s.Execute(ctx, r, nil)
	}
}

func (x *hx) shutdown() {
	if x.m != nil {
		x.m.Close()
	}
	if x.c != nil {
		x.c.Close()
	}
	if x.s != nil {
		_ = x.s.Close()
	}
}

// restart is a crash: everything closes, unsynced writes of the store are
// lost, the pool root is reopened, and the agent boots again.
func (x *hx) restart() {
	x.shutdown()
	x.mem.Crash()
	x.setCrash(nil)
	x.pools.Reopen()
	x.boot(false)
}

func (x *hx) payload() []byte {
	d := sha256.Sum256(image())
	img := `{"URL":"` + x.srv.URL + `/img/base.raw","Format":"raw","Checksum":"` + hex.EncodeToString(d[:]) + `","ChecksumType":"sha256"}`
	b, err := proto.Marshal(&providerv1.CreateRequest{Name: "vm", ImageJson: img, DisksJson: `[{"SizeGiB":1,"Name":"data"}]`,
		UserData: []byte("#cloud-config\n")})
	require.NoError(x.t, err)
	return b
}

func (x *hx) admit(vm string, b []byte, kind providerv1.OperationKind, payload []byte) opstore.OpRef {
	x.t.Helper()
	d := sha256.Sum256(rid())
	x.mu.Lock()
	if x.attempts == nil {
		x.attempts = map[string]uint64{}
	}
	key := vm + kind.String()
	x.attempts[key]++
	attempt := x.attempts[key]
	x.mu.Unlock()
	r := opstore.Request{ProviderUID: "p", EnrolmentID: x.enrol, OpID: rid(), VMUID: vm, BindingID: b, Kind: kind, Attempt: attempt,
		IntentDigest: d[:], MintEpoch: opstore.Epoch{Counter: 2, Holder: rid()}, Actor: "test", RequestBytes: payload}
	dec, err := x.s.Admit(context.Background(), r)
	require.NoError(x.t, err)
	require.Equal(x.t, opstore.OutcomeAccepted, dec.Outcome, "refusal %v", dec.Refusal)
	return opstore.OpRef{EnrolmentID: r.EnrolmentID, OpID: r.OpID}
}

func (x *hx) run(vm string, b []byte, kind providerv1.OperationKind, payload []byte) (opstore.OpRef, opstore.OpView) {
	x.t.Helper()
	ref := x.admit(vm, b, kind, payload)
	v, _ := x.s.Execute(context.Background(), ref, payload)
	return ref, v
}

func (x *hx) bindingDir(vm string, b []byte) string {
	return filepath.Join(x.pools.Dir(), "vms", vm, hex.EncodeToString(b))
}

// A Create through the operation store downloads the image into the cache,
// publishes the binding and defines the fake VM; a Delete destroys the VM
// and removes the binding. Both complete.
func TestCreateAndDeleteEndToEnd(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-e2e", rid()
	_, v := x.run(vm, b, kCreate, x.payload())
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.FileExists(t, filepath.Join(x.bindingDir(vm, b), "disk.raw"))
	assert.FileExists(t, filepath.Join(x.bindingDir(vm, b), "data-data.raw"))
	vr, err := x.m.Verify(context.Background(), vm, b)
	require.NoError(t, err)
	assert.True(t, vr.Verified, vr.Detail)
	st, err := x.exec.Describe(context.Background(), vm)
	require.NoError(t, err)
	assert.True(t, st.Exists)

	_, v = x.run(vm, b, kDelete, nil)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.NoDirExists(t, filepath.Join(x.pools.Dir(), "vms", vm))
	st, err = x.exec.Describe(context.Background(), vm)
	require.NoError(t, err)
	assert.False(t, st.Exists)
}

// managerPayload is a Create request whose image JSON has the shape the
// manager writes for a cloudhypervisor Create (managerImageJSON), with the
// given URL, format and hex digest.
func (x *hx) managerPayload(u, format, digest string) []byte {
	img := strings.NewReplacer(
		"https://images.example.com/noble.raw?token=canary-q", u,
		`"qcow2"`, `"`+format+`"`,
		"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", digest,
	).Replace(managerImageJSON)
	b, err := proto.Marshal(&providerv1.CreateRequest{Name: "vm", ImageJson: img, UserData: []byte("#cloud-config\n")})
	require.NoError(x.t, err)
	return b
}

// A Create from a VMImage http source completes through the image cache.
// Each refusal of the cache for such a source is its closed reason, with no
// URL in it (a digest that does not match, a format the cache does not
// support, userinfo in the URL, a host not on the allow-list), and the
// operation fails without completing. (The operation store records such a
// failure as not_performed; the closed reason is the binding step's.)
func TestManagerImageSourceThroughCache(t *testing.T) {
	x := newHx(t)
	sum := sha256.Sum256(image())
	good := hex.EncodeToString(sum[:])
	wrong := sha256.Sum256([]byte("other"))
	u, err := url.Parse(x.srv.URL)
	require.NoError(t, err)

	_, v := x.run("vm-ok", rid(), kCreate, x.managerPayload(x.srv.URL+"/img/base.raw?token=canary-q", "raw", good))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)

	for name, tc := range map[string]struct {
		url, format, digest string
		reason              cache.Reason
	}{
		"digest mismatch":    {x.srv.URL + "/img/other.raw?token=canary-q", "raw", hex.EncodeToString(wrong[:]), cache.ReasonDigestMismatch},
		"format unsupported": {x.srv.URL + "/img/base.qcow2?token=canary-q", "qcow2", good, cache.ReasonFormatUnsupported},
		"userinfo":           {"http://canary-u:canary-p@" + u.Host + "/img/base.raw", "raw", good, cache.ReasonSourceNotAllowed},
		"host not allowed":   {"http://canary-host.example.com:" + u.Port() + "/img/base.raw", "raw", good, cache.ReasonSourceNotAllowed},
	} {
		t.Run(name, func(t *testing.T) {
			p := x.managerPayload(tc.url, tc.format, tc.digest)
			vm, b := "vm-"+strings.ReplaceAll(name, " ", "-"), rid()
			spec, err := x.exec.Spec(executor.Operation{VMUID: vm, BindingID: b, Payload: p})
			require.NoError(t, err)
			_, err = x.c.Acquire(context.Background(), cache.Request{Pool: spec.Pool, URL: spec.Image.URL, Digest: spec.Image.Digest, Format: spec.Image.Format}, nil)
			require.Error(t, err)
			r, _ := cache.ReasonOf(err)
			assert.Equal(t, tc.reason, r, "%v", err)
			assert.NotContains(t, err.Error(), "canary")
			assert.NotContains(t, err.Error(), u.Host)

			_, v := x.run(vm, b, kCreate, p)
			assert.Equal(t, opstore.StateFailedClean, v.State, "reason %s", v.Reason)
		})
	}
}

// A Create whose storage step holds (a binding directory without a record)
// ends OutcomeUnknown on the live path, never FailedClean or FailedDirty.
func TestHoldIsOutcomeUnknownLive(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-held", rid()
	require.NoError(t, os.MkdirAll(x.bindingDir(vm, b), 0o700))
	_, v := x.run(vm, b, kCreate, x.payload())
	assert.Equal(t, opstore.StateOutcomeUnknown, v.State, "reason %s", v.Reason)
}

// putHold records a hold for the step at index step of op.
func (x *hx) putHold(ref opstore.OpRef, step uint16, kind pb.StorageOpKind, vm string, b []byte) {
	x.t.Helper()
	_, err := x.s.Journal().Update(context.Background(), func(tx *journal.Tx) error {
		return storage.PutOp(tx, ref, step, &pb.StorageOp{Kind: kind, Pool: bindingtest.PoolName, VmUid: vm, BindingId: b,
			SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, HoldReason: string(binding.HoldFsyncError)})
	})
	require.NoError(x.t, err)
}

// crashAtIntent makes the n-th step intent the crash point.
func (x *hx) crashAtIntent(n int) {
	count := 0
	x.setCrash(func(p journal.Point) bool {
		if p != opstore.PointAfterIntent {
			return false
		}
		count++
		return count == n
	})
}

// The same hold on the recovery path: a Create whose storage step's intent
// is durable and whose storage record holds is re-run after the restart
// and ends OutcomeUnknown; a Delete whose storage-delete step holds is
// decided by its goal, which is an error: OutcomeUnknown too, never
// FailedDirty.
func TestHoldIsOutcomeUnknownInRecovery(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-rec", rid()
	payload := x.payload()
	ref := x.admit(vm, b, kCreate, payload)
	x.putHold(ref, 0, pb.StorageOpKind_STORAGE_OP_KIND_CREATE, vm, b)
	x.crashAtIntent(1)
	_, _ = x.s.Execute(context.Background(), ref, payload)
	x.restart()
	v, _, err := x.s.Lookup(context.Background(), ref)
	require.NoError(t, err)
	assert.Equal(t, opstore.StateOutcomeUnknown, v.State, "reason %s", v.Reason)

	vm2, b2 := "vm-rec2", rid()
	_, cv := x.run(vm2, b2, kCreate, x.payload())
	require.Equal(t, opstore.StateCompleted, cv.State, "reason %s", cv.Reason)
	dref := x.admit(vm2, b2, kDelete, nil)
	x.putHold(dref, 1, pb.StorageOpKind_STORAGE_OP_KIND_DELETE, vm2, b2)
	x.crashAtIntent(2)
	_, _ = x.s.Execute(context.Background(), dref, nil)
	x.restart()
	v, _, err = x.s.Lookup(context.Background(), dref)
	require.NoError(t, err)
	assert.Equal(t, opstore.StateOutcomeUnknown, v.State, "reason %s", v.Reason)
	assert.DirExists(t, x.bindingDir(vm2, b2))
}

// A delete whose no-VMM evidence is unknown holds: OutcomeUnknown on the
// live path, the binding untouched.
func TestDeleteWithoutEvidenceIsOutcomeUnknown(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-nofence", rid()
	_, v := x.run(vm, b, kCreate, x.payload())
	require.Equal(t, opstore.StateCompleted, v.State)
	x.fence = vmmfence.Unknown{}
	x.restart()
	_, v = x.run(vm, b, kDelete, nil)
	assert.Equal(t, opstore.StateOutcomeUnknown, v.State, "reason %s", v.Reason)
	assert.DirExists(t, x.bindingDir(vm, b))
}

// A Create interrupted after its storage step's intent (before any storage
// record) is re-run after the restart without its request bytes: not
// performed (nothing was created), a clean failure.
func TestCreateInterruptedBeforeStorageRecord(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-int", rid()
	x.crashAtIntent(1)
	ref, _ := x.run(vm, b, kCreate, x.payload())
	x.restart()
	v, _, err := x.s.Lookup(context.Background(), ref)
	require.NoError(t, err)
	assert.Equal(t, opstore.StateFailedClean, v.State, "reason %s", v.Reason)
	assert.NoDirExists(t, filepath.Join(x.pools.Dir(), "vms", vm))
}

// Before Attach a storage step is unknown, never not performed.
func TestNotAttachedIsUnknown(t *testing.T) {
	e, err := fakestorage.New(fakestorage.Options{Dir: t.TempDir(), Pool: "pool-a", UIDBase: 200000, UIDCount: 1000})
	require.NoError(t, err)
	op := executor.Operation{OpID: rid(), VMUID: "vm-a", BindingID: rid(), Kind: kCreate}
	err = e.Run(context.Background(), op, executor.Step{Name: fakestorage.StepPrepareStorage})
	assert.ErrorIs(t, err, fakestorage.ErrNotAttached)
	assert.NotErrorIs(t, err, executor.ErrNotPerformed)
	ev, err := e.Inspect(context.Background(), op, executor.Step{Name: fakestorage.StepPrepareStorage})
	assert.Error(t, err)
	assert.Equal(t, executor.EvidenceUnknown, ev)
	_, err = e.Goal(context.Background(), op, executor.Step{Name: fakestorage.StepStorageDelete, Irreversible: true})
	assert.Error(t, err)
}

// The spec is built from the request: digest, data disks, root size, seed;
// a request without a sha256 digest is refused.
func TestSpecFromRequest(t *testing.T) {
	e, err := fakestorage.New(fakestorage.Options{Dir: t.TempDir(), Pool: "pool-a", UIDBase: 200000, UIDCount: 1000})
	require.NoError(t, err)
	d := sha256.Sum256([]byte("x"))
	p, err := proto.Marshal(&providerv1.CreateRequest{ImageJson: `{"URL":"https://h/img/a","Checksum":"` + hex.EncodeToString(d[:]) + `"}`,
		ClassJson: `{"DiskDefaults":{"SizeGiB":3}}`, DisksJson: `[{"SizeGiB":2,"Name":"logs"}]`})
	require.NoError(t, err)
	spec, err := e.Spec(executor.Operation{VMUID: "vm-a", BindingID: rid(), Payload: p})
	require.NoError(t, err)
	assert.Equal(t, uint64(3)<<30, spec.RootSize)
	assert.Equal(t, d, spec.Image.Digest)
	assert.Equal(t, []binding.DataDisk{{Name: "logs", Size: 2 << 30}}, spec.DataDisks)
	assert.Equal(t, "instance-id: vm-a\n", string(spec.Seed.MetaData))
	assert.GreaterOrEqual(t, spec.VMUnixUID, uint32(200000))

	p, err = proto.Marshal(&providerv1.CreateRequest{ImageJson: `{"URL":"https://h/img/a","Checksum":"abc","ChecksumType":"md5"}`})
	require.NoError(t, err)
	_, err = e.Spec(executor.Operation{VMUID: "vm-a", BindingID: rid(), Payload: p})
	assert.Error(t, err)
}

// managerImageJSON is the image JSON the manager writes for a
// cloudhypervisor Create from a VMImage http source (pinned on the manager
// side by controller.TestCloudHypervisorImage_PassesHTTPSourceThrough):
// change both together.
const managerImageJSON = `{"TemplateName":"","Path":"","URL":"https://images.example.com/noble.raw?token=canary-q",` +
	`"Format":"qcow2","Checksum":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",` +
	`"ChecksumType":"sha256","ImportedDisk":false}`

// The image of a Create the manager built from a VMImage http source reaches
// the binding spec: the URL, the format and the SHA-256 digest, which the
// image cache then fetches, verifies and refuses with its closed reasons.
func TestSpecFromManagerImageJSON(t *testing.T) {
	e, err := fakestorage.New(fakestorage.Options{Dir: t.TempDir(), Pool: "pool-a", UIDBase: 200000, UIDCount: 1000})
	require.NoError(t, err)
	want, err := hex.DecodeString("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	require.NoError(t, err)
	for format, img := range map[cache.Format]string{
		cache.FormatQCOW2: managerImageJSON,
		cache.FormatRaw:   strings.Replace(managerImageJSON, `"qcow2"`, `"raw"`, 1),
	} {
		p, err := proto.Marshal(&providerv1.CreateRequest{Name: "vm", ImageJson: img})
		require.NoError(t, err)
		spec, err := e.Spec(executor.Operation{VMUID: "vm-a", BindingID: rid(), Payload: p})
		require.NoError(t, err)
		assert.Equal(t, "https://images.example.com/noble.raw?token=canary-q", spec.Image.URL)
		assert.Equal(t, format, spec.Image.Format)
		assert.Equal(t, want, spec.Image.Digest[:])
	}
}

// reconfigurePayload is a Reconfigure request whose class names a default
// disk size of gib GiB (none when gib is 0).
func reconfigurePayload(t *testing.T, gib int) []byte {
	t.Helper()
	desired := `{"Class":{"CPU":2,"MemoryMiB":2048}}`
	if gib > 0 {
		desired = `{"Class":{"CPU":2,"MemoryMiB":2048,"DiskDefaults":{"SizeGiB":` + strconv.Itoa(gib) + `}}}`
	}
	b, err := proto.Marshal(&providerv1.ReconfigureRequest{Id: "vm", DesiredJson: desired})
	require.NoError(t, err)
	return b
}

func (x *hx) mustCreate(vm string, b []byte) {
	x.t.Helper()
	_, v := x.run(vm, b, kCreate, x.payload())
	require.Equal(x.t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
}

// A Reconfigure through the operation store grows the root disk to the
// class's default disk size and rewrites READY; one that names no disk size
// completes and changes nothing on the pool.
func TestReconfigureGrowsRootDisk(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-grow", rid()
	x.mustCreate(vm, b)
	disk := filepath.Join(x.bindingDir(vm, b), "disk.raw")

	ref, v := x.run(vm, b, kReconfigure, reconfigurePayload(t, 0))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.NotNil(t, ref.OpID)
	fi, err := os.Stat(disk)
	require.NoError(t, err)
	assert.Equal(t, int64(256<<10), fi.Size())

	_, v = x.run(vm, b, kReconfigure, reconfigurePayload(t, 1))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	fi, err = os.Stat(disk)
	require.NoError(t, err)
	assert.Equal(t, int64(1<<30), fi.Size())
	vr, err := x.m.Verify(context.Background(), vm, b)
	require.NoError(t, err)
	assert.True(t, vr.Verified, vr.Detail)
	assert.Equal(t, uint64(2), vr.Gen)

	// The same size again is done with nothing to change.
	_, v = x.run(vm, b, kReconfigure, reconfigurePayload(t, 1))
	assert.Equal(t, opstore.StateCompleted, v.State, "the same size is done: %s", v.Reason)
	vr, err = x.m.Verify(context.Background(), vm, b)
	require.NoError(t, err)
	assert.Equal(t, uint64(2), vr.Gen, "nothing was rewritten")
}

// A grow interrupted after its step's intent and before any storage record
// (nothing reached the disk) is OutcomeUnknown in recovery (the goal is not
// observed): the disk stays as it was and the binding verifies.
func TestGrowInterruptedBeforeStorageRecord(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-gi", rid()
	x.mustCreate(vm, b)
	x.crashAtIntent(1)
	ref, _ := x.run(vm, b, kReconfigure, reconfigurePayload(t, 1))
	x.restart()
	v, _, err := x.s.Lookup(context.Background(), ref)
	require.NoError(t, err)
	assert.Equal(t, opstore.StateOutcomeUnknown, v.State, "goal not observed (recovery has no request bytes): conservative, reason %s", v.Reason)
	fi, err := os.Stat(filepath.Join(x.bindingDir(vm, b), "disk.raw"))
	require.NoError(t, err)
	assert.Equal(t, int64(256<<10), fi.Size())
	vr, err := x.m.Verify(context.Background(), vm, b)
	require.NoError(t, err)
	assert.True(t, vr.Verified, vr.Detail)
}

// A grow whose storage step holds ends OutcomeUnknown on the live path and in
// recovery, never FailedDirty (the goal of a held grow is an error).
func TestGrowHoldIsOutcomeUnknown(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-gh", rid()
	x.mustCreate(vm, b)
	ref := x.admit(vm, b, kReconfigure, reconfigurePayload(t, 1))
	x.putHold(ref, 0, pb.StorageOpKind_STORAGE_OP_KIND_RESIZE, vm, b)
	v, _ := x.s.Execute(context.Background(), ref, reconfigurePayload(t, 1))
	assert.Equal(t, opstore.StateOutcomeUnknown, v.State, "live: reason %s", v.Reason)

	vm3, b3 := "vm-gh3", rid()
	x.mustCreate(vm3, b3)
	r3 := x.admit(vm3, b3, kReconfigure, reconfigurePayload(t, 1))
	x.putHold(r3, 0, pb.StorageOpKind_STORAGE_OP_KIND_RESIZE, vm3, b3)
	x.crashAtIntent(1)
	_, _ = x.s.Execute(context.Background(), r3, reconfigurePayload(t, 1))
	x.restart()
	v3, _, err := x.s.Lookup(context.Background(), r3)
	require.NoError(t, err)
	assert.Equal(t, opstore.StateOutcomeUnknown, v3.State, "recovery: reason %s", v3.Reason)
}

// A grow's request without bytes is not performed; a request that does not
// decode is not performed and its error never quotes it.
func TestGrowRequestErrors(t *testing.T) {
	e, err := fakestorage.New(fakestorage.Options{Dir: t.TempDir(), Pool: "pool-a", UIDBase: 200000, UIDCount: 1000})
	require.NoError(t, err)
	step := executor.Step{Name: fakestorage.StepStorageGrow, Irreversible: true}
	op := executor.Operation{OpID: rid(), VMUID: "vm-a", BindingID: rid(), Kind: kReconfigure}
	err = e.Run(context.Background(), op, step)
	assert.ErrorIs(t, err, executor.ErrNotPerformed)
	op.Payload = []byte("\xff\xff CANARY")
	err = e.Run(context.Background(), op, step)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.NotContains(t, err.Error(), "CANARY")
	bad, merr := proto.Marshal(&providerv1.ReconfigureRequest{DesiredJson: "{CANARY"})
	require.NoError(t, merr)
	op.Payload = bad
	err = e.Run(context.Background(), op, step)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.NotContains(t, err.Error(), "CANARY")
}

// A grow step whose request names no disk size has nothing to do: its goal
// holds (and its inspection finds it present) with the request bytes, and
// without them nothing is known (no record: false).
func TestGrowGoalOfNoOpStep(t *testing.T) {
	e, err := fakestorage.New(fakestorage.Options{Dir: t.TempDir(), Pool: "pool-a", UIDBase: 200000, UIDCount: 1000})
	require.NoError(t, err)
	x := newHx(t)
	e.Attach(x.m, x.s.Journal())
	step := executor.Step{Name: fakestorage.StepStorageGrow, Irreversible: true}
	op := executor.Operation{OpID: rid(), VMUID: "vm-a", BindingID: rid(), Kind: kReconfigure, Payload: reconfigurePayload(t, 0)}
	ok, err := e.Goal(context.Background(), op, step)
	require.NoError(t, err)
	assert.True(t, ok)
	ev, err := e.Inspect(context.Background(), op, step)
	require.NoError(t, err)
	assert.Equal(t, executor.EvidencePresent, ev)
	op.Payload = nil
	ok, err = e.Goal(context.Background(), op, step)
	require.NoError(t, err)
	assert.False(t, ok)
}
