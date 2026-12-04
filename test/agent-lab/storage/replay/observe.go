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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/executor/fakestorage"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/harness"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/storage/check"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/storage/jcorrupt"
)

// Pool layout the observer reads (the binding and cache packages' layout).
const (
	poolVMs      = "vms"
	poolCache    = "cache/sha256"
	diskName     = "disk.raw"
	seedName     = "seed.iso"
	cacheImage   = "image.raw"
	stateDBName  = "state.db"
	seekData     = 3 // SEEK_DATA
	readChunk    = 1 << 20
	taskOutcomes = "TASK_OUTCOME_"
)

// Defaults of ObserveOptions.
const (
	// DefaultSettle bounds the wait for in-flight tasks after a start.
	DefaultSettle = 30 * time.Second
	// settleEvery is the period of the settle poll.
	settleEvery = 100 * time.Millisecond
)

// ObserveOptions configures Observe.
type ObserveOptions struct {
	// StateDir is the crash state's state directory, a throw-away copy:
	// the run changes it.
	StateDir string
	// PoolDir is the crash state's pool (its mount point), also
	// throw-away.
	PoolDir string
	// Corruption, when set, damages the state's journal store before the
	// run, with CorruptSeed choosing the page. A stale page comes from the
	// fixture's pristine store.
	Corruption  jcorrupt.Shape
	CorruptSeed uint64
	// Ledger is the ledger position the attestation names (nil: the
	// store's own position).
	Ledger *check.Position
	// Settle bounds the wait for the record's tasks to leave RUNNING; zero
	// means DefaultSettle.
	Settle time.Duration
	// Timeout bounds the start-up; zero means the harness default.
	Timeout time.Duration
	// Log is the agent's logger.
	Log logr.Logger
}

// Observe starts the agent on one crash state through the harness and
// returns what it showed: the final event of the start, the agent's answer
// about every operation of rec once in-flight tasks settled, a full journal
// scrub after the run (and, for a corrupted state, before it, on a copy),
// and the pool's bindings and cache entries after the agent stopped. An
// error is returned only when the observation itself could not be made
// (a corruption that does not apply, an unreadable directory); a start that
// fails is part of the observation.
func Observe(ctx context.Context, f *harness.Fixture, rec *check.Record, o ObserveOptions) (*check.Observation, error) {
	if o.Settle <= 0 {
		o.Settle = DefaultSettle
	}
	obs := &check.Observation{}
	if o.Corruption != "" {
		if _, err := jcorrupt.Apply(filepath.Join(o.StateDir, stateDBName), o.Corruption,
			filepath.Join(f.StateDir(), stateDBName), o.CorruptSeed); err != nil {
			return nil, fmt.Errorf("observe: corrupt the journal: %w", err)
		}
		pre, err := scrubCopy(ctx, o.StateDir)
		if err != nil {
			return nil, fmt.Errorf("observe: scrub before the run: %w", err)
		}
		obs.PreScrub = pre
	}
	p, err := harness.NewProvider(f, harness.ProviderOptions{})
	if err != nil {
		return nil, fmt.Errorf("observe: %w", err)
	}
	var ledger *harness.Position
	if o.Ledger != nil {
		ledger = &harness.Position{StoreID: o.Ledger.StoreID, Seq: o.Ledger.Seq, Head: o.Ledger.Head}
	}
	capture := &startCapture{}
	a, ev, runErr := harness.RunToStart(ctx, p, harness.AgentOptions{StateDir: o.StateDir, PoolDir: o.PoolDir, Log: capture.logger(o.Log)},
		harness.RunOptions{Attest: harness.AttestOptions{Ledger: ledger}, Timeout: o.Timeout})
	obs.Event, obs.State, obs.Reason, obs.Outcome, obs.Error = ev.Event, ev.State, ev.Reason, ev.Outcome, ev.Error
	if runErr != nil && obs.Error == "" {
		obs.Error = runErr.Error()
	}
	if a != nil {
		if ev.Event == harness.EventStarted && ev.State == harness.StateReady {
			obs.Tasks, obs.Redelivered = tasks(ctx, p, a, f, rec, o.Settle)
		}
		obs.Status = lastStatus(a.Notifications())
		if err := a.Stop(); err != nil && obs.Error == "" && ev.Event != harness.EventRefused {
			obs.Error = fmt.Sprintf("stop: %v", err)
		}
	}
	// The harness stops an agent whose answer did not verify before it
	// returns: its start-up log line is the report left.
	if st := capture.status(); st != "" {
		obs.Status = st
		obs.RawReason = capture.rawReason()
	}
	obs.PostScrub, obs.PoolRegistered = scrub(ctx, o.StateDir)
	if obs.Bindings, obs.Cache, err = inspectPool(o.PoolDir, rec); err != nil {
		return nil, fmt.Errorf("observe: %w", err)
	}
	return obs, nil
}

// tasks asks the agent about every operation of rec until none is RUNNING
// or settle passed. A Create or Reconfigure still RUNNING then (it keeps no
// request across a restart and waits for a redelivery) is delivered again as
// the manager would: the same attempt (op id, salt, request) with a fresh
// grant; then the agent is asked again for up to settle. It returns the last
// answers and the operations delivered again.
func tasks(ctx context.Context, p *harness.Provider, a *harness.Agent, f *harness.Fixture, rec *check.Record,
	settle time.Duration) (map[string]check.Task, []string) {
	out := map[string]check.Task{}
	cc, err := p.Dial(a.Addr())
	if err != nil {
		for _, op := range rec.Ops {
			if op.Task != "" {
				out[op.Name] = check.Task{Outcome: check.TaskError, Reason: err.Error()}
			}
		}
		return out, nil
	}
	defer func() { _ = cc.Close() }()
	client := providerv1.NewProviderClient(cc)
	poll(ctx, client, rec, out, settle)
	var again []string
	var snd *sender
	for i := range rec.Ops {
		op := &rec.Ops[i]
		if out[op.Name].Outcome != check.TaskRunning || (op.Kind != check.OpCreate && op.Kind != check.OpGrow) {
			continue
		}
		again = append(again, op.Name)
		at, err := attemptOf(op)
		if err == nil && snd == nil {
			snd, err = newSender(f)
		}
		if err == nil {
			_, err = snd.send(ctx, cc, at)
		}
		if err != nil {
			out[op.Name] = check.Task{Outcome: check.TaskRunning, Reason: "delivered again: " + err.Error()}
		}
	}
	if len(again) > 0 {
		poll(ctx, client, rec, out, settle)
	}
	return out, again
}

// poll asks the agent about every operation of rec into out until none is
// RUNNING or settle passed.
func poll(ctx context.Context, client providerv1.ProviderClient, rec *check.Record, out map[string]check.Task, settle time.Duration) {
	wait, cancel := context.WithTimeout(ctx, settle)
	defer cancel()
	tick := time.NewTicker(settleEvery)
	defer tick.Stop()
	for {
		running := false
		for _, op := range rec.Ops {
			if op.Task == "" {
				continue
			}
			resp, err := client.TaskStatus(wait, &providerv1.TaskStatusRequest{Task: &providerv1.TaskRef{Id: op.Task}})
			switch {
			case status.Code(err) == codes.NotFound:
				out[op.Name] = check.Task{Outcome: check.TaskNotFound}
			case err != nil && wait.Err() != nil:
				return // the settle time ended during the call: keep the last answer
			case err != nil:
				out[op.Name] = check.Task{Outcome: check.TaskError, Reason: err.Error()}
			default:
				out[op.Name] = check.Task{Outcome: strings.TrimPrefix(resp.GetOutcome().String(), taskOutcomes), Reason: resp.GetOutcomeReason()}
				running = running || resp.GetOutcome() == providerv1.TaskOutcome_TASK_OUTCOME_RUNNING
			}
		}
		if !running {
			return
		}
		select {
		case <-wait.Done():
			return
		case <-tick.C:
		}
	}
}

// scrub opens the store of stateDir as the agent does (its storage buckets,
// the fakestorage executor), reads whether the fixture's pool is registered,
// and scrubs the journal in full: ScrubPassed, ScrubFailed (damage found, or
// a store that is quarantined or does not open) or ScrubSkipped (the
// executor could not be made), never an error. registered is nil when the
// store could not be read.
func scrub(ctx context.Context, stateDir string) (result string, registered *bool) {
	exec, err := fakestorage.New(fakestorage.Options{Dir: filepath.Join(stateDir, config.FakeStorageExecutorDirName), Pool: harness.PoolName,
		UIDBase: harness.VMUIDBase, UIDCount: harness.VMUIDCount})
	if err != nil {
		return check.ScrubSkipped, nil
	}
	st, err := opstore.Open(ctx, opstore.Options{Executor: exec,
		Journal: storage.JournalOptions(journal.Options{Dir: stateDir, LedgerRetention: config.DevBuild})})
	if err != nil {
		return check.ScrubFailed, nil
	}
	defer func() { _ = st.Close() }()
	if state, _ := st.Journal().State(); state == journal.StateLost {
		return check.ScrubFailed, nil
	}
	if err := st.Journal().View(ctx, func(tx *journal.Tx) error {
		rec, found, err := storage.GetPool(tx, harness.PoolName)
		if err != nil {
			return err
		}
		ok := found && rec.GetPoolUuid() != ""
		registered = &ok
		return nil
	}); err != nil {
		registered = nil
	}
	if err := st.Journal().Scrub(ctx); err != nil {
		return check.ScrubFailed, registered
	}
	return check.ScrubPassed, registered
}

// statusPrefix starts the service status line of a notification.
const statusPrefix = "STATUS="

// lastStatus is the last service status line the agent sent ("" none): its
// own report of its state, for a start that gave no signed answer.
func lastStatus(notes []string) string {
	for i := len(notes) - 1; i >= 0; i-- {
		for _, line := range strings.Split(notes[i], "\n") {
			if st, ok := strings.CutPrefix(line, statusPrefix); ok {
				return st
			}
		}
	}
	return ""
}

// scrubCopy scrubs a private copy of stateDir (the copy is removed).
func scrubCopy(ctx context.Context, stateDir string) (string, error) {
	tmp, err := os.MkdirTemp("", "vrtg-scrub-")
	if err != nil {
		return "", fmt.Errorf("scrub copy: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	dst := filepath.Join(tmp, "state")
	if err := CopyTree(stateDir, dst); err != nil {
		return "", err
	}
	res, _ := scrub(ctx, dst)
	return res, nil
}

// inspectPool reads the pool after the run: each create's binding (its root
// disk against the record's image, its seed's digest) and every published
// cache entry's content digest.
func inspectPool(pool string, rec *check.Record) (map[string]check.Binding, []check.CacheEntry, error) {
	img := check.GoldenImage(rec.Image.Seed, rec.Image.Size)
	out := map[string]check.Binding{}
	for _, op := range rec.Ops {
		if op.Kind != check.OpCreate {
			continue
		}
		out[op.VM] = inspectBinding(filepath.Join(pool, poolVMs, op.VM, op.Binding), img)
	}
	ents, err := os.ReadDir(filepath.Join(pool, poolCache))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, fmt.Errorf("read the cache: %w", err)
	}
	var cache []check.CacheEntry
	for _, e := range ents {
		digest, _, _ := strings.Cut(e.Name(), ".")
		sum, err := fileSHA256(filepath.Join(pool, poolCache, e.Name(), cacheImage))
		if err != nil {
			sum = ""
		}
		cache = append(cache, check.CacheEntry{Name: e.Name(), Digest: digest, ContentSHA256: sum})
	}
	return out, cache, nil
}

// inspectBinding reads one binding directory.
func inspectBinding(dir string, img []byte) check.Binding {
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return check.Binding{}
	} else if err != nil {
		return check.Binding{Error: err.Error()}
	}
	b := check.Binding{Present: true}
	f, err := os.Open(filepath.Join(dir, diskName)) // #nosec G304 -- a pool path of the replay
	if err != nil {
		b.Error = fmt.Sprintf("disk: %v", err)
		return b
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		b.Error = fmt.Sprintf("disk: %v", err)
		return b
	}
	b.DiskSize = st.Size()
	head := make([]byte, len(img))
	n, _ := io.ReadFull(f, head)
	b.DiskImageOK = n == len(img) && bytes.Equal(head, img)
	b.DiskTailZero, err = zeroFrom(f, int64(len(img)), st.Size())
	if err != nil {
		b.Error = fmt.Sprintf("disk: %v", err)
		return b
	}
	if sum, err := fileSHA256(filepath.Join(dir, seedName)); err == nil {
		b.SeedSHA256 = sum
	}
	return b
}

// zeroFrom reports whether every byte of f in [from, size) is zero, reading
// only its data extents (SEEK_DATA): a grown disk is mostly a hole.
func zeroFrom(f *os.File, from, size int64) (bool, error) {
	buf := make([]byte, readChunk)
	for off := from; off < size; {
		data, err := f.Seek(off, seekData)
		if errors.Is(err, unix.ENXIO) {
			return true, nil // no data after off
		}
		if err != nil {
			return false, err
		}
		n, rerr := f.ReadAt(buf, data)
		if n == 0 && rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return true, nil
			}
			return false, rerr
		}
		if !bytes.Equal(buf[:n], make([]byte, n)) {
			return false, nil
		}
		off = data + int64(n)
	}
	return true, nil
}

// fileSHA256 is the SHA-256 of a file's content in hexadecimal.
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path) // #nosec G304 -- a pool path of the replay
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// CopyTree copies the directory src to dst (which must not exist), keeping
// file modes, regular files and directories only: a crash image of the
// state directory carries nothing else.
func CopyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			if err := os.Mkdir(target, info.Mode().Perm()); err != nil {
				return err
			}
			return os.Chmod(target, info.Mode().Perm())
		case info.Mode().IsRegular():
			raw, err := os.ReadFile(path) // #nosec G304 -- a replay directory
			if err != nil {
				return err
			}
			if err := os.WriteFile(target, raw, info.Mode().Perm()); err != nil {
				return err
			}
			return os.Chmod(target, info.Mode().Perm())
		}
		return nil // sockets and other special files are not part of an image
	})
}
