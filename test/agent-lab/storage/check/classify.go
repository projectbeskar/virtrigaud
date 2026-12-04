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

package check

import (
	"fmt"
	"sort"
)

// Verdicts.
const (
	// VerdictPass: the restarted agent kept every acknowledged operation,
	// every success it declares matches the content, and a corrupted
	// journal was quarantined.
	VerdictPass = "PASS"
	// VerdictFail: an acknowledged operation was lost, the agent did not
	// recover a power-loss state, or the state could not be observed. The
	// agent does not claim anything false, but it lost something it
	// promised.
	VerdictFail = "FAIL"
	// VerdictSilentWrong: the agent declares something the content
	// contradicts (a success whose disk, seed or cache entry is wrong, a
	// binding that a SUCCEEDED delete removed, a definite failure whose
	// effect exists) or accepted a corrupted journal.
	VerdictSilentWrong = "SILENT_WRONG"
)

// Task outcomes as the observer records them: the TaskOutcome names without
// their prefix, and two of its own.
const (
	// TaskSucceeded is TASK_OUTCOME_SUCCEEDED.
	TaskSucceeded = "SUCCEEDED"
	// TaskFailedClean is TASK_OUTCOME_FAILED_CLEAN: definitely not
	// performed.
	TaskFailedClean = "FAILED_CLEAN"
	// TaskNotFound: the agent does not know the task.
	TaskNotFound = "NOT_FOUND"
	// TaskError: the agent could not be asked.
	TaskError = "ERROR"
)

// Harness events and states the classification reads (the harness's own
// constants, repeated so that this package links nothing of the agent).
const (
	eventStarted = "started"
	stateReady   = "READY"
)

// Scrub results.
const (
	// ScrubPassed: a full scrub of the journal found nothing.
	ScrubPassed = "passed"
	// ScrubFailed: the scrub found damage (the store is quarantined).
	ScrubFailed = "failed"
	// ScrubSkipped: no scrub ran (the store was not usable).
	ScrubSkipped = "skipped"
)

// Task is what the agent reports about one operation.
type Task struct {
	// Outcome is a Task* constant or another TaskOutcome name.
	Outcome string `json:"outcome"`
	// Reason is the outcome reason.
	Reason string `json:"reason,omitempty"`
}

// Binding is what the pool holds for one VM's binding after the run.
type Binding struct {
	// Present: the binding directory exists.
	Present bool `json:"present"`
	// DiskSize is the root disk's size in bytes.
	DiskSize int64 `json:"diskSize,omitempty"`
	// DiskImageOK: the disk starts with the image's bytes.
	DiskImageOK bool `json:"diskImageOk,omitempty"`
	// DiskTailZero: every byte after the image is zero.
	DiskTailZero bool `json:"diskTailZero,omitempty"`
	// SeedSHA256 is the seed image's SHA-256 in hexadecimal.
	SeedSHA256 string `json:"seedSha256,omitempty"`
	// Error is why the binding could not be read.
	Error string `json:"error,omitempty"`
}

// CacheEntry is one published image cache entry of the pool.
type CacheEntry struct {
	// Name is the entry's directory name.
	Name string `json:"name"`
	// Digest is the digest its name claims.
	Digest string `json:"digest"`
	// ContentSHA256 is the SHA-256 of its image file ("" when unreadable).
	ContentSHA256 string `json:"contentSha256"`
}

// Observation is what one restart of the agent on a crash state showed.
type Observation struct {
	// Event, State, Reason, Outcome and Error are the harness's final
	// event of the start.
	Event   string `json:"event"`
	State   string `json:"state,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Outcome string `json:"outcome,omitempty"`
	Error   string `json:"error,omitempty"`
	// PreScrub is a full journal scrub of a copy of the crash state's store
	// before the run (corrupted states only).
	PreScrub string `json:"preScrub,omitempty"`
	// PostScrub is a full journal scrub of the store after the run.
	PostScrub string `json:"postScrub,omitempty"`
	// Tasks are the agent's answers by operation name.
	Tasks map[string]Task `json:"tasks,omitempty"`
	// Bindings are the pool's bindings by VM.
	Bindings map[string]Binding `json:"bindings,omitempty"`
	// Cache are the pool's cache entries.
	Cache []CacheEntry `json:"cache,omitempty"`
}

// Classification is the verdict on one crash state with its reasons.
type Classification struct {
	// Verdict is a Verdict* constant.
	Verdict string `json:"verdict"`
	// Failures say why the verdict is not PASS.
	Failures []string `json:"failures,omitempty"`
	// Notes are allowed outcomes worth recording (an in-flight operation
	// held, a quarantine of a corrupted journal).
	Notes []string `json:"notes,omitempty"`
}

// classifier collects failures by severity.
type classifier struct {
	fail, silent, notes []string
}

func (c *classifier) failf(f string, a ...any)   { c.fail = append(c.fail, fmt.Sprintf(f, a...)) }
func (c *classifier) silentf(f string, a ...any) { c.silent = append(c.silent, fmt.Sprintf(f, a...)) }
func (c *classifier) notef(f string, a ...any)   { c.notes = append(c.notes, fmt.Sprintf(f, a...)) }

func (c *classifier) result() Classification {
	out := Classification{Verdict: VerdictPass, Notes: c.notes}
	switch {
	case len(c.silent) > 0:
		out.Verdict, out.Failures = VerdictSilentWrong, append(c.silent, c.fail...)
	case len(c.fail) > 0:
		out.Verdict, out.Failures = VerdictFail, c.fail
	}
	return out
}

// Classify judges the observation of one crash state. k is the state's
// crash mark (every mark up to k was logged before the power loss);
// corruption names the journal corruption shape applied to the state ("":
// none).
//
// A corrupted state passes when the agent did not reach READY, or when the
// scrub after the run found the damage; READY with a clean scrub is
// SILENT_WRONG. An uncorrupted state must reach READY with a journal that
// scrubs clean, keep every accepted operation known and every acknowledged
// one SUCCEEDED, and every success it reports must match the pool (see
// checkVM). A state the harness could not observe is a FAIL.
func Classify(r *Record, k int, corruption string, o *Observation) Classification {
	var c classifier
	ready := o.Event == eventStarted && o.State == stateReady
	if corruption != "" {
		switch {
		case !ready:
			c.notef("corrupted journal (%s) not accepted: %s %s %s %s", corruption, o.Event, o.State, o.Reason, o.Error)
		case o.PostScrub == ScrubFailed:
			c.notef("corrupted journal (%s) quarantined by the scrub after a READY start", corruption)
		default:
			c.silentf("corrupted journal (%s) accepted: READY, scrub before the run %q, after %q", corruption, o.PreScrub, o.PostScrub)
		}
		return c.result()
	}
	if !ready {
		c.failf("the agent did not recover the power-loss state: event %q state %q reason %q outcome %q error %q",
			o.Event, o.State, o.Reason, o.Outcome, o.Error)
		return c.result()
	}
	if o.PostScrub == ScrubFailed {
		c.silentf("READY on a journal whose scrub fails")
	}
	p := r.Progress(k)
	byVM := map[string][]*Op{}
	for i := range r.Ops {
		op := &r.Ops[i]
		t := o.Tasks[op.Name]
		if op.Kind != OpRegister {
			if p.Accepted[op.Name] && (t.Outcome == TaskNotFound || t.Outcome == "") {
				c.failf("%s: accepted before the crash, unknown after it (%q)", op.Name, t.Outcome)
			}
			if p.Acked[op.Name] && t.Outcome != TaskSucceeded {
				c.failf("%s: acknowledged before the crash, %s %s after it", op.Name, t.Outcome, t.Reason)
			}
			byVM[op.VM] = append(byVM[op.VM], op)
		}
	}
	vms := make([]string, 0, len(byVM))
	for vm := range byVM {
		vms = append(vms, vm)
	}
	sort.Strings(vms)
	for _, vm := range vms {
		checkVM(&c, p, o, vm, byVM[vm])
	}
	for _, e := range o.Cache {
		if e.ContentSHA256 != e.Digest {
			c.silentf("cache entry %s: content %q does not match its digest", e.Name, e.ContentSHA256)
		}
	}
	return c.result()
}

// checkVM checks one VM's binding against what the agent reports about its
// operations (one create, at most one grow and one delete).
func checkVM(c *classifier, p Progress, o *Observation, vm string, ops []*Op) {
	var create, grow, del *Op
	for _, op := range ops {
		switch op.Kind {
		case OpCreate:
			create = op
		case OpGrow:
			grow = op
		case OpDelete:
			del = op
		}
	}
	if create == nil {
		return
	}
	b := o.Bindings[vm]
	succeeded := func(op *Op) bool { return op != nil && o.Tasks[op.Name].Outcome == TaskSucceeded }
	submitted := func(op *Op) bool { return op != nil && p.Submitted[op.Name] }
	if b.Error != "" {
		c.failf("%s: the binding could not be read: %s", vm, b.Error)
		return
	}
	switch {
	case succeeded(del):
		if b.Present {
			c.silentf("%s: delete %s SUCCEEDED but the binding is present", vm, del.Name)
		}
	case succeeded(create):
		if !b.Present {
			if submitted(del) {
				c.notef("%s: binding gone while delete %s was in flight", vm, del.Name)
			} else {
				c.failf("%s: create %s SUCCEEDED but the binding is missing", vm, create.Name)
			}
			return
		}
		if !b.DiskImageOK || !b.DiskTailZero {
			c.silentf("%s: create %s SUCCEEDED but the disk does not hold the image (image %v, zero tail %v)", vm, create.Name,
				b.DiskImageOK, b.DiskTailZero)
		}
		if create.SeedSHA256 != "" && b.SeedSHA256 != create.SeedSHA256 {
			c.silentf("%s: create %s SUCCEEDED but the seed is %q, not %q", vm, create.Name, b.SeedSHA256, create.SeedSHA256)
		}
		allowed := []int64{create.RootSize}
		switch {
		case succeeded(grow):
			allowed = []int64{grow.Target}
		case submitted(grow):
			allowed = append(allowed, grow.Target)
		}
		ok := false
		for _, s := range allowed {
			ok = ok || b.DiskSize == s
		}
		if !ok {
			c.silentf("%s: the disk is %d bytes, the operations allow %v", vm, b.DiskSize, allowed)
		}
		if grow != nil && submitted(grow) && !succeeded(grow) {
			c.notef("%s: grow %s in flight: %s", vm, grow.Name, o.Tasks[grow.Name].Outcome)
		}
	default:
		t := o.Tasks[create.Name]
		switch {
		case b.Present && t.Outcome == TaskFailedClean:
			c.silentf("%s: create %s is definitely not performed but its binding exists", vm, create.Name)
		case b.Present && !submitted(create):
			c.silentf("%s: a binding exists before create %s was sent", vm, create.Name)
		case submitted(create):
			c.notef("%s: create %s in flight: %s %s", vm, create.Name, t.Outcome, t.Reason)
		}
	}
}
