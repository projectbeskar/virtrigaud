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

package replay

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/harness"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/storage/check"
)

// Workload defaults.
const (
	// DefaultImageSize is the image size: large enough for several 4 KiB
	// and 64 KiB extents, small enough for a tmpfs-backed test VM.
	DefaultImageSize = 8 << 20
	// DefaultGrowGiB is the grow target in GiB (the request's unit).
	DefaultGrowGiB = 1
	// DefaultOpTimeout bounds one operation.
	DefaultOpTimeout = 5 * time.Minute
	// pollEvery is the task status poll period.
	pollEvery = 50 * time.Millisecond
	// imagePath is the image's path on the workload's image server.
	imagePath   = "/img/"
	imageName   = "golden.raw"
	sourceID    = "replay"
	ownerNS     = "replay"
	callTimeout = 30 * time.Second
	// markTimeout bounds one mark and one registration: a helper that hangs
	// (a dmsetup that never returns) must not hold the agent's journal lock
	// for ever.
	markTimeout = 30 * time.Second
	idSize      = 16
	saltSize    = 32
)

// Topologies.
const (
	// TopologyTwoDevice: the state directory and the pool each on its own
	// dm-log-writes device.
	TopologyTwoDevice = "two-device"
	// TopologySingleDevice: both on one dm-log-writes device.
	TopologySingleDevice = "single-device"
)

// WorkloadOptions configures Workload.
type WorkloadOptions struct {
	// Fixture is the harness whose lab identity the agent runs with.
	Fixture *harness.Fixture
	// StateDir is the live state directory (on the state device): a copy
	// of the fixture's pristine state.
	StateDir string
	// PoolDir is the live pool's mount point (on the pool device).
	PoolDir string
	// Marker writes the marks.
	Marker Marker
	// Admin registers the pool.
	Admin Admin
	// Topology is recorded in the record (Topology* constants).
	Topology string
	// ImageSeed and ImageSize make the image (check.GoldenImage); zero
	// size means DefaultImageSize.
	ImageSeed uint64
	ImageSize int64
	// GrowGiB is the grow target; zero means DefaultGrowGiB.
	GrowGiB int32
	// OpTimeout bounds each operation; zero means DefaultOpTimeout.
	OpTimeout time.Duration
	// Log is the agent's logger.
	Log logr.Logger
}

// marks numbers and writes the marks, and records their texts.
type marks struct {
	mu     sync.Mutex
	m      Marker
	texts  []string
	err    error
	armed  bool
	commit int
}

// write writes text as the next mark.
func (k *marks) write(ctx context.Context, text string) error {
	if err := k.m.Mark(ctx, text); err != nil {
		k.err = errors.Join(k.err, fmt.Errorf("mark %q: %w", text, err))
		return err
	}
	k.texts = append(k.texts, text)
	return nil
}

// mark writes the next numbered mark of kind with arg.
func (k *marks) mark(ctx context.Context, kind, arg string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.write(ctx, check.MarkText(len(k.texts), kind, arg))
}

// journalPoint is the agent's journal point hook: before a commit writes a
// page and after its anchor is durable, the agent waits while the marks are
// written. A failed mark is recorded and fails the workload at its end.
func (k *marks) journalPoint(ctx context.Context) func(journal.Point) {
	return func(p journal.Point) {
		k.mu.Lock()
		defer k.mu.Unlock()
		if !k.armed || k.err != nil {
			return
		}
		switch p {
		case journal.PointBeforeStoreCommit:
			k.commit++
		case journal.PointAfterAnchor:
		default:
			return // the other points add no cross-device order
		}
		mctx, cancel := context.WithTimeout(ctx, markTimeout)
		defer cancel()
		_ = k.write(mctx, check.MarkText(len(k.texts), check.MarkJournal, string(p)+"/"+strconv.Itoa(k.commit)))
	}
}

// wop is one operation of the workload as it runs.
type wop struct {
	op      check.Op
	kind    providerv1.OperationKind
	request proto.Message
	binding []byte
}

// Workload runs the storage workload through the real agent and returns its
// record. It writes the start mark (after a sync, so that the base is
// durable), starts the agent in process on o.StateDir and o.PoolDir with
// the journal point hook (a mark before every commit and after every anchor
// append) and an image server on the loopback, attests it, registers the
// pool, then runs three phases of two concurrent operations each, as the
// manager would send them (signed grants under the fixture's grant anchor):
//
//  1. create vm1 and create vm2 (one image download and cache publish,
//     shared, and two disk creates);
//  2. grow vm1 offline and delete vm2;
//  3. create vm3 (a cache hit) and delete vm1.
//
// Every operation is marked when it is sent (submit), when the agent
// answered it with a task (accepted) and when the agent reported it
// SUCCEEDED (ack). It stops the agent gracefully and writes the end mark.
// Any operation that does not succeed fails the workload.
func Workload(ctx context.Context, o WorkloadOptions) (*check.Record, error) {
	if o.ImageSize <= 0 {
		o.ImageSize = DefaultImageSize
	}
	if o.GrowGiB <= 0 {
		o.GrowGiB = DefaultGrowGiB
	}
	if o.OpTimeout <= 0 {
		o.OpTimeout = DefaultOpTimeout
	}
	if o.Topology == "" {
		o.Topology = TopologyTwoDevice
	}
	img := check.GoldenImage(o.ImageSeed, o.ImageSize)
	rec := &check.Record{Version: check.RecordVersion, Topology: o.Topology,
		Image: check.Image{Seed: o.ImageSeed, Size: o.ImageSize, Digest: check.Digest(img)}}

	imageURL, stopServer, err := serveImage(img)
	if err != nil {
		return nil, err
	}
	defer stopServer()
	port, err := portOf(imageURL)
	if err != nil {
		return nil, err
	}

	k := &marks{m: o.Marker}
	unix.Sync()
	k.mu.Lock()
	err = k.write(ctx, check.MarkStart)
	k.armed = err == nil
	k.mu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("workload: %w", err)
	}

	p, err := harness.NewProvider(o.Fixture, harness.ProviderOptions{})
	if err != nil {
		return nil, fmt.Errorf("workload: %w", err)
	}
	a, ev, err := harness.RunToStart(ctx, p, harness.AgentOptions{StateDir: o.StateDir, PoolDir: o.PoolDir, Log: o.Log,
		JournalPoint: k.journalPoint(ctx),
		ImageSources: []config.ImageSource{{ID: sourceID, Scheme: "http", Host: "127.0.0.1", Port: port, PathPrefix: imagePath,
			AllowedCIDRs: []string{"127.0.0.0/8"}}}}, harness.RunOptions{})
	if err != nil {
		return nil, fmt.Errorf("workload: start the agent: %w", err)
	}
	if ev.Event != harness.EventStarted || ev.State != harness.StateReady {
		_ = a.Stop()
		return nil, fmt.Errorf("workload: the agent did not start ready: %+v", ev)
	}
	w := &workload{o: o, p: p, a: a, k: k, rec: rec, imageURL: imageURL, digest: rec.Image.Digest}
	runErr := w.run(ctx)
	stopErr := a.Stop()
	k.mu.Lock()
	defer k.mu.Unlock()
	// The marks the agent's stop wrote are part of the recording.
	k.armed = false
	if err := errors.Join(runErr, stopErr, k.err); err != nil {
		rec.Marks = append([]string(nil), k.texts...)
		return rec, fmt.Errorf("workload: %w", err)
	}
	err = k.write(ctx, check.MarkEnd)
	rec.Marks = append([]string(nil), k.texts...)
	if err != nil {
		return rec, fmt.Errorf("workload: %w", err)
	}
	return rec, rec.Check()
}

// workload is one run of the operations.
type workload struct {
	o        WorkloadOptions
	p        *harness.Provider
	a        *harness.Agent
	k        *marks
	rec      *check.Record
	cc       *grpc.ClientConn
	s        *sender
	holder   []byte
	imageURL string
	digest   string
}

// run registers the pool and runs the three phases.
func (w *workload) run(ctx context.Context) (err error) {
	if w.cc, err = w.p.Dial(w.a.Addr()); err != nil {
		return err
	}
	defer func() { _ = w.cc.Close() }()
	if w.s, err = newSender(w.o.Fixture); err != nil {
		return err
	}
	w.holder = randomID()

	reg := check.Op{Name: "reg", Kind: check.OpRegister}
	w.rec.Ops = append(w.rec.Ops, reg)
	if err := w.k.mark(ctx, check.MarkSubmit, reg.Name); err != nil {
		return err
	}
	uid := uint32(os.Getuid()) // #nosec G115 -- a uid is 32 bits
	rctx, cancel := context.WithTimeout(ctx, markTimeout)
	defer cancel()
	if err := w.o.Admin.Register(rctx, w.a.AdminSocket(), harness.PoolName, w.o.PoolDir, uid); err != nil {
		return fmt.Errorf("register the pool: %w", err)
	}
	if err := w.k.mark(ctx, check.MarkAck, reg.Name); err != nil {
		return err
	}

	b1, b2, b3 := randomID(), randomID(), randomID()
	grow := fmt.Sprintf(`{"Class":{"DiskDefaults":{"SizeGiB":%d}}}`, w.o.GrowGiB)
	phases := [][]*wop{
		{w.create("c1", "vm1", b1), w.create("c2", "vm2", b2)},
		{w.reconfigure("g1", "vm1", b1, grow, int64(w.o.GrowGiB)<<30), w.delete("d2", "vm2", b2)},
		{w.create("c3", "vm3", b3), w.delete("d1", "vm1", b1)},
	}
	for _, ph := range phases {
		if err := w.phase(ctx, ph); err != nil {
			return err
		}
	}
	return nil
}

// owner is the owner identity of vm.
func owner(vm string) *providerv1.ObjectIdentity {
	return &providerv1.ObjectIdentity{Uid: vm, Namespace: ownerNS, Name: vm}
}

// create is a Create of vm on binding b from the workload's image.
func (w *workload) create(name, vm string, b []byte) *wop {
	img, _ := json.Marshal(map[string]string{"URL": w.imageURL, "Format": "raw", "Checksum": "sha256:" + w.digest, "ChecksumType": "sha256"})
	return &wop{op: check.Op{Name: name, Kind: check.OpCreate, VM: vm, Binding: hex.EncodeToString(b), RootSize: w.rec.Image.Size},
		kind: providerv1.OperationKind_OPERATION_KIND_CREATE, binding: b,
		request: &providerv1.CreateRequest{Name: vm, TargetHostId: w.o.Fixture.Record.Host, Owner: owner(vm), ImageJson: string(img),
			UserData: []byte("#cloud-config\nhostname: " + vm + "\n")}}
}

// reconfigure is a Reconfigure of vm that grows its root disk to target.
func (w *workload) reconfigure(name, vm string, b []byte, desired string, target int64) *wop {
	return &wop{op: check.Op{Name: name, Kind: check.OpGrow, VM: vm, Binding: hex.EncodeToString(b), Target: target},
		kind: providerv1.OperationKind_OPERATION_KIND_RECONFIGURE, binding: b,
		request: &providerv1.ReconfigureRequest{Id: vm, TargetHostId: w.o.Fixture.Record.Host, Owner: owner(vm), DesiredJson: desired}}
}

// delete is a Delete of vm.
func (w *workload) delete(name, vm string, b []byte) *wop {
	return &wop{op: check.Op{Name: name, Kind: check.OpDelete, VM: vm, Binding: hex.EncodeToString(b)},
		kind: providerv1.OperationKind_OPERATION_KIND_DELETE, binding: b,
		request: &providerv1.DeleteRequest{Id: vm, TargetHostId: w.o.Fixture.Record.Host, Owner: owner(vm)}}
}

// phase sends every operation of ph, then waits for all of them, marking
// each acknowledgement as it is observed.
func (w *workload) phase(ctx context.Context, ph []*wop) error {
	for _, x := range ph {
		if err := w.send(ctx, x); err != nil {
			return err
		}
	}
	client := providerv1.NewProviderClient(w.cc)
	wait, cancel := context.WithTimeout(ctx, w.o.OpTimeout)
	defer cancel()
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	pending := append([]*wop(nil), ph...)
	for len(pending) > 0 {
		var still []*wop
		for _, x := range pending {
			st, err := client.TaskStatus(wait, &providerv1.TaskStatusRequest{Task: &providerv1.TaskRef{Id: x.op.Task}})
			if err != nil {
				return fmt.Errorf("%s: task status: %w", x.op.Name, err)
			}
			switch st.GetOutcome() {
			case providerv1.TaskOutcome_TASK_OUTCOME_RUNNING:
				still = append(still, x)
			case providerv1.TaskOutcome_TASK_OUTCOME_SUCCEEDED:
				if err := w.ack(ctx, x); err != nil {
					return err
				}
			default:
				return fmt.Errorf("%w: %s ended %s %s: %s", ErrOperation, x.op.Name, st.GetOutcome(), st.GetOutcomeReason(), st.GetError())
			}
		}
		pending = still
		if len(pending) == 0 {
			break
		}
		select {
		case <-wait.Done():
			names := make([]string, 0, len(pending))
			for _, x := range pending {
				names = append(names, x.op.Name)
			}
			return fmt.Errorf("operations %s did not end in time: %w", strings.Join(names, ", "), wait.Err())
		case <-tick.C:
		}
	}
	return nil
}

// send sends x as a new attempt (a fresh op id and salt) and records it,
// with what a later delivery of the same attempt needs.
func (w *workload) send(ctx context.Context, x *wop) error {
	reqBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(x.request)
	if err != nil {
		return fmt.Errorf("%s: %w", x.op.Name, err)
	}
	salt := make([]byte, saltSize)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	opID := randomID()
	x.op.OpID, x.op.Request, x.op.Salt, x.op.EpochHolder = hex.EncodeToString(opID), reqBytes, salt, w.holder
	w.rec.Ops = append(w.rec.Ops, x.op)
	if err := w.k.mark(ctx, check.MarkSubmit, x.op.Name); err != nil {
		return err
	}
	task, err := w.s.send(ctx, w.cc, attempt{vm: x.op.VM, binding: x.binding, opID: opID, salt: salt, holder: w.holder,
		request: reqBytes, kind: x.kind})
	if err != nil {
		return fmt.Errorf("%s: %w", x.op.Name, err)
	}
	x.op.Task = task
	w.setOp(x.op)
	return w.k.mark(ctx, check.MarkAccepted, x.op.Name)
}

// ack marks x acknowledged, then records the seed digest of a create and the
// store position the agent signs now, and marks that the position was read
// (a crash state uses the position only once that mark is logged).
func (w *workload) ack(ctx context.Context, x *wop) error {
	if err := w.k.mark(ctx, check.MarkAck, x.op.Name); err != nil {
		return err
	}
	if x.op.Kind == check.OpCreate {
		sum, err := fileSHA256(filepath.Join(w.o.PoolDir, poolVMs, x.op.VM, x.op.Binding, seedName))
		if err != nil {
			return fmt.Errorf("%s: read the seed: %w", x.op.Name, err)
		}
		x.op.SeedSHA256 = sum
	}
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	obs, err := w.p.Hello(cctx, w.cc)
	if err != nil {
		return fmt.Errorf("%s: hello: %w", x.op.Name, err)
	}
	if obs.Position != nil {
		x.op.Ledger = &check.Position{StoreID: obs.Position.StoreID, Seq: obs.Position.Seq, Head: obs.Position.Head}
	}
	w.setOp(x.op)
	return w.k.mark(ctx, check.MarkLedger, x.op.Name)
}

// setOp replaces the record's operation of the same name.
func (w *workload) setOp(op check.Op) {
	for i := range w.rec.Ops {
		if w.rec.Ops[i].Name == op.Name {
			w.rec.Ops[i] = op
		}
	}
}

// serveImage serves img on the loopback and returns its URL and the
// function that stops the server.
func serveImage(img []byte) (string, func(), error) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, fmt.Errorf("image server: %w", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc(imagePath+imageName, func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Length", strconv.Itoa(len(img)))
		_, _ = rw.Write(img)
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: callTimeout}
	done := make(chan struct{})
	go func() {
		// Serve returns when stop shuts the server down.
		_ = srv.Serve(lis)
		close(done)
	}()
	stop := func() {
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-done
	}
	return "http://" + lis.Addr().String() + imagePath + imageName, stop, nil
}

// portOf is the port of an http://host:port/... URL.
func portOf(u string) (int, error) {
	hostPort := strings.TrimPrefix(u, "http://")
	hostPort, _, _ = strings.Cut(hostPort, "/")
	_, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		return 0, fmt.Errorf("image server address: %w", err)
	}
	return strconv.Atoi(port)
}

// randomID draws a 16-byte identifier.
func randomID() []byte {
	b := make([]byte, idSize)
	_, _ = rand.Read(b)
	return b
}
