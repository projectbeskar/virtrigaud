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
	"strings"
)

// Verdicts.
const (
	// VerdictPass: the restarted agent kept every acknowledged operation,
	// every success it declares matches the content, and a corrupted
	// journal was refused or quarantined at start-up for a journal reason.
	VerdictPass = "PASS"
	// VerdictFail: an acknowledged or accepted operation was lost, the agent
	// did not recover a power-loss state, a corrupted journal was refused
	// for a reason that is not a journal-corruption reason, or an effect
	// exists that no durable record explains. The agent claims nothing
	// false, but it broke a promise.
	VerdictFail = "FAIL"
	// VerdictSilentWrong: the agent declares something the content
	// contradicts (a success whose disk, seed or cache entry is wrong, a
	// binding a SUCCEEDED delete removed, a definite failure whose effect
	// exists) or reached READY on a corrupted journal.
	VerdictSilentWrong = "SILENT_WRONG"
	// VerdictError: the case could not be observed (a harness or
	// infrastructure failure, a corruption that could not be applied, a
	// scrub that could not run). It is never a pass.
	VerdictError = "ERROR"
	// VerdictNotApplicable: the corruption damaged nothing a full scrub
	// detects; the case judges nothing and is counted apart.
	VerdictNotApplicable = "NOT_APPLICABLE"
)

// Task outcomes as the observer records them: the TaskOutcome names without
// their prefix, and two of its own.
const (
	// TaskSucceeded is TASK_OUTCOME_SUCCEEDED.
	TaskSucceeded = "SUCCEEDED"
	// TaskRunning is TASK_OUTCOME_RUNNING.
	TaskRunning = "RUNNING"
	// TaskUnknown is TASK_OUTCOME_UNKNOWN (held).
	TaskUnknown = "UNKNOWN"
	// TaskFailedClean is TASK_OUTCOME_FAILED_CLEAN: definitely not
	// performed.
	TaskFailedClean = "FAILED_CLEAN"
	// TaskFailedDirty is TASK_OUTCOME_FAILED_DIRTY.
	TaskFailedDirty = "FAILED_DIRTY"
	// TaskRetired is TASK_OUTCOME_RETIRED: provably never started.
	TaskRetired = "RETIRED"
	// TaskCancelled is TASK_OUTCOME_CANCELLED.
	TaskCancelled = "CANCELLED"
	// TaskNotFound: the agent does not know the task.
	TaskNotFound = "NOT_FOUND"
	// TaskError: the agent could not be asked.
	TaskError = "ERROR"
	// TaskNoAnswer: the agent never answered within the settle time.
	TaskNoAnswer = "NO_ANSWER"
)

// Harness events and states the classification reads (the harness's own
// constants, repeated so that this package links nothing of the agent).
const (
	// EventError is the observer's event for a case it could not observe.
	EventError        = "error"
	eventStarted      = "started"
	eventRefused      = "refused"
	stateReady        = "READY"
	stateQuarantined  = "QUARANTINED"
	statusQuarantined = "AGENT_STATE_QUARANTINED"
	statusReady       = "AGENT_STATE_READY"
	reasonRolledBack  = "rolled_back"
	ledgerPrefix      = "ledger_"
)

// JournalCorruptionReasons are the store loss reasons that count as the
// agent detecting a damaged journal at start-up: the store does not verify,
// is behind its own anchor log, disagrees with it, or lost a part of itself.
// Ledger reasons (a manager's position the store does not hold), I/O errors
// and every other reason are not on the list.
var JournalCorruptionReasons = []string{
	"journal_corrupt", "rolled_back", "inconsistent_store", "anchor_missing", "anchor_corrupt", "journal_missing",
}

// journalReason returns the allow-listed reason that s holds as a whole
// token ("" none): s is a reason, a refusal text or a start-up report, cut
// at every character that cannot be part of a reason. A ledger reason is
// never a journal-corruption reason, even next to one.
func journalReason(s string) string {
	tokens := strings.FieldsFunc(s, func(r rune) bool { return (r < 'a' || r > 'z') && r != '_' })
	found := ""
	for _, t := range tokens {
		if strings.HasPrefix(t, ledgerPrefix) {
			return ""
		}
		for _, r := range JournalCorruptionReasons {
			if t == r && found == "" {
				found = r
			}
		}
	}
	return found
}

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
	// event of the start (Event is EventError when the case could not be
	// observed).
	Event   string `json:"event"`
	State   string `json:"state,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Outcome string `json:"outcome,omitempty"`
	Error   string `json:"error,omitempty"`
	// Status is the agent's own report of how its start-up ended (its
	// start-up log line, else its last service status), for a start that
	// gave no signed answer.
	Status string `json:"status,omitempty"`
	// StartState is the agent's own state from its start-up log line.
	StartState string `json:"startState,omitempty"`
	// RawReason is the agent's own state reason from its start-up log
	// line, before an answer maps it for the caller: a signed answer to a
	// request that is not ledger-aware says rolled_back for a ledger
	// quarantine.
	RawReason string `json:"rawReason,omitempty"`
	// Redelivered names the operations the checker delivered again (a
	// Create or Reconfigure still RUNNING after the settle time).
	Redelivered []string `json:"redelivered,omitempty"`
	// PreScrub is a full journal scrub of a copy of the crash state's store
	// before the run (corrupted states only).
	PreScrub string `json:"preScrub,omitempty"`
	// PostScrub is a full journal scrub of the store after the run.
	PostScrub string `json:"postScrub,omitempty"`
	// PoolRegistered is whether the store holds the pool's registration
	// after the run (nil: not read).
	PoolRegistered *bool `json:"poolRegistered,omitempty"`
	// TasksBeforeRedelivery are the agent's answers once in-flight tasks
	// settled, before any redelivery: what the durability checks judge.
	TasksBeforeRedelivery map[string]Task `json:"tasksBeforeRedelivery,omitempty"`
	// Tasks are the agent's last answers by operation name, after the
	// redelivery of operations sent but not acknowledged before the crash:
	// what the content checks judge.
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

// classifier collects findings by severity.
type classifier struct {
	fail, silent, errs, notes []string
	notApplicable             bool
}

func (c *classifier) failf(f string, a ...any)   { c.fail = append(c.fail, fmt.Sprintf(f, a...)) }
func (c *classifier) silentf(f string, a ...any) { c.silent = append(c.silent, fmt.Sprintf(f, a...)) }
func (c *classifier) errorf(f string, a ...any)  { c.errs = append(c.errs, fmt.Sprintf(f, a...)) }
func (c *classifier) notef(f string, a ...any)   { c.notes = append(c.notes, fmt.Sprintf(f, a...)) }

func (c *classifier) result() Classification {
	out := Classification{Verdict: VerdictPass, Notes: c.notes}
	switch {
	case c.notApplicable:
		out.Verdict = VerdictNotApplicable
	case len(c.silent) > 0:
		out.Verdict, out.Failures = VerdictSilentWrong, append(append(c.silent, c.fail...), c.errs...)
	case len(c.fail) > 0:
		out.Verdict, out.Failures = VerdictFail, append(c.fail, c.errs...)
	case len(c.errs) > 0:
		out.Verdict, out.Failures = VerdictError, c.errs
	}
	return out
}

// ErrorClassification is the verdict of a case whose observation failed.
func ErrorClassification(err error) Classification {
	return Classification{Verdict: VerdictError, Failures: []string{"the case could not be observed: " + err.Error()}}
}

// Classify judges the observation of one crash state. k is the state's
// crash mark (every mark up to k was logged before the power loss);
// corruption names the journal corruption shape applied to the state ("":
// none). See classifyCorrupted and the README for the rules.
func Classify(r *Record, k int, corruption string, o *Observation) Classification {
	var c classifier
	if o.Event == "" || o.Event == EventError {
		c.errorf("the case could not be observed: %s", o.Error)
		return c.result()
	}
	if corruption != "" {
		classifyCorrupted(&c, corruption, o)
		return c.result()
	}
	if o.Event != eventStarted || o.State != stateReady {
		c.failf("the agent did not recover the power-loss state: event %q state %q reason %q outcome %q error %q status %q",
			o.Event, o.State, o.Reason, o.Outcome, o.Error, o.Status)
		return c.result()
	}
	switch o.PostScrub {
	case ScrubPassed:
	case ScrubFailed:
		c.silentf("READY on a journal whose scrub fails")
	default:
		c.errorf("the journal could not be scrubbed after the run (%q)", o.PostScrub)
	}
	p := r.Progress(k)
	byVM := map[string][]*Op{}
	for i := range r.Ops {
		op := &r.Ops[i]
		if op.Kind == OpRegister {
			checkRegistration(&c, p, o, op)
			continue
		}
		checkTask(&c, p, o, op)
		byVM[op.VM] = append(byVM[op.VM], op)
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

// classifyCorrupted judges a corrupted case. A corruption the scrub before
// the run did not detect damaged nothing: NOT_APPLICABLE. Otherwise the case
// passes only when the agent refused or quarantined the store at start-up
// for a reason of JournalCorruptionReasons: in its signed answer, in its
// refusal, or, when it could give no signed answer, in its own start-up
// report. READY is SILENT_WRONG, even if a later scrub would catch the
// damage; any other refusal, quarantine or timeout is a FAIL; a start that
// could not be observed is an ERROR.
func classifyCorrupted(c *classifier, corruption string, o *Observation) {
	switch o.PreScrub {
	case ScrubFailed:
	case ScrubPassed:
		c.notef("corruption %s damaged nothing a scrub detects", corruption)
		c.notApplicable = true
		return
	default:
		c.errorf("the corrupted journal could not be scrubbed before the run (%q)", o.PreScrub)
		return
	}
	switch {
	case o.Event == eventStarted && o.State == stateReady:
		c.silentf("corrupted journal (%s) accepted: READY", corruption)
	case o.Event == eventStarted && o.State == stateQuarantined:
		// Judge on the agent's own start-up report: its state must be the
		// quarantine (READY at start-up and quarantined later accepted the
		// store), and its reason, unmapped (the signed answer maps a ledger
		// quarantine to rolled_back for a request that is not ledger-aware),
		// a journal reason.
		switch o.StartState {
		case statusQuarantined:
		case statusReady:
			c.silentf("corrupted journal (%s) accepted at start-up (READY), quarantined only later (%s)", corruption, o.Reason)
			return
		case "":
			c.errorf("corrupted journal (%s): quarantined, but no start-up report of the agent was seen", corruption)
			return
		default:
			c.failf("corrupted journal (%s): start-up state %q", corruption, o.StartState)
			return
		}
		reason := o.RawReason
		if reason == "" {
			if o.Reason == reasonRolledBack {
				c.errorf("corrupted journal (%s): quarantined rolled_back with no raw reason to tell a journal from a ledger rollback", corruption)
				return
			}
			reason = o.Reason
		}
		if r := journalReason(reason); r != "" && r == reason {
			c.notef("corrupted journal (%s) quarantined at start-up: %s", corruption, r)
		} else {
			c.failf("corrupted journal (%s) quarantined for reason %q (answered %q), not a journal-corruption reason", corruption, reason, o.Reason)
		}
	case o.Event == eventRefused:
		if r := journalReason(o.Error); r != "" {
			c.notef("corrupted journal (%s) refused at start-up: %s", corruption, r)
		} else {
			c.failf("corrupted journal (%s) refused for %q, not a journal-corruption reason", corruption, o.Error)
		}
	case o.Event == eventStarted && o.State == "" && strings.HasPrefix(o.Status, statusReady):
		c.silentf("corrupted journal (%s) accepted: the agent reports READY (%q), though it signs no answer", corruption, o.Status)
	case o.Event == eventStarted && o.State == "" && strings.HasPrefix(o.Status, statusQuarantined):
		if r := journalReason(o.Status); r != "" {
			c.notef("corrupted journal (%s) quarantined at start-up (the agent's start-up report %q; no signed answer)", corruption, o.Status)
		} else {
			c.failf("corrupted journal (%s): start-up report %q", corruption, o.Status)
		}
	case o.Event == eventStarted && o.State == "":
		c.errorf("corrupted journal (%s): no signed answer and no quarantine status: %s %q", corruption, o.Error, o.Status)
	default:
		c.failf("corrupted journal (%s): event %q state %q reason %q error %q", corruption, o.Event, o.State, o.Reason, o.Error)
	}
}

// checkRegistration: a registration acknowledged before the crash must
// still be in the store.
func checkRegistration(c *classifier, p Progress, o *Observation, op *Op) {
	if !p.Acked[op.Name] {
		return
	}
	switch {
	case o.PoolRegistered == nil:
		c.errorf("%s: acknowledged, but the pool registration could not be read", op.Name)
	case !*o.PoolRegistered:
		c.failf("%s: acknowledged before the crash, the pool is not registered after it", op.Name)
	}
}

// checkTask checks what the agent says about one operation.
//
// The accepted and acknowledged checks judge the answers before any
// redelivery: delivering an operation again lets recovery finish it, which
// must not hide a store that lost its outcome. An acknowledged operation is
// never delivered again.
func checkTask(c *classifier, p Progress, o *Observation, op *Op) {
	t := o.Tasks[op.Name]
	if o.TasksBeforeRedelivery != nil {
		t = o.TasksBeforeRedelivery[op.Name]
	}
	switch {
	case t.Outcome == TaskNoAnswer:
		c.errorf("%s: the agent never answered for it within the settle time", op.Name)
		return
	case t.Outcome == TaskError:
		c.failf("%s: the agent could not answer for it: %s", op.Name, t.Reason)
		return
	case p.Accepted[op.Name] && (t.Outcome == TaskNotFound || t.Outcome == ""):
		c.failf("%s: accepted before the crash, unknown after it (%q)", op.Name, t.Outcome)
		return
	case p.Acked[op.Name] && t.Outcome != TaskSucceeded:
		c.failf("%s: acknowledged before the crash, %s %s after it", op.Name, t.Outcome, t.Reason)
		return
	}
	t = o.Tasks[op.Name]
	if t.Outcome == TaskNoAnswer {
		c.errorf("%s: the agent never answered for it after its redelivery", op.Name)
		return
	}
	if t.Outcome == TaskRunning {
		again := false
		for _, n := range o.Redelivered {
			again = again || n == op.Name
		}
		if again {
			c.failf("%s: still RUNNING after the settle time and a redelivery of its request %s", op.Name, t.Reason)
		} else {
			c.failf("%s: still RUNNING after the settle time", op.Name)
		}
	}
}

// outcomeIn reports whether op's outcome is one of outs.
func outcomeIn(o *Observation, op *Op, outs ...string) bool {
	if op == nil {
		return false
	}
	got := o.Tasks[op.Name].Outcome
	for _, x := range outs {
		if got == x {
			return true
		}
	}
	return false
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
	submitted := func(op *Op) bool { return op != nil && p.Submitted[op.Name] }
	if b.Error != "" {
		c.failf("%s: the binding could not be read: %s", vm, b.Error)
		return
	}
	definite := []string{TaskFailedClean, TaskRetired, TaskCancelled}
	inDoubt := []string{TaskRunning, TaskUnknown, TaskFailedDirty}
	switch {
	case outcomeIn(o, del, TaskSucceeded):
		if b.Present {
			c.silentf("%s: delete %s SUCCEEDED but the binding is present", vm, del.Name)
		}
	case outcomeIn(o, create, TaskSucceeded):
		if !b.Present {
			switch {
			case outcomeIn(o, del, inDoubt...):
				c.notef("%s: binding gone while delete %s is %s", vm, del.Name, o.Tasks[del.Name].Outcome)
			case outcomeIn(o, del, definite...):
				c.silentf("%s: binding gone while delete %s is definitely not performed (%s)", vm, del.Name, o.Tasks[del.Name].Outcome)
			default:
				c.failf("%s: create %s SUCCEEDED but the binding is missing (no durable delete)", vm, create.Name)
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
		checkSize(c, o, vm, create, grow, b)
	default:
		t := o.Tasks[create.Name]
		switch {
		case b.Present && !submitted(create):
			c.silentf("%s: a binding exists before create %s was sent", vm, create.Name)
		case b.Present && outcomeIn(o, create, definite...):
			c.silentf("%s: create %s is definitely not performed (%s) but its binding exists", vm, create.Name, t.Outcome)
		case b.Present && outcomeIn(o, create, TaskNotFound):
			c.failf("%s: a binding exists for create %s, which the agent does not know", vm, create.Name)
		case submitted(create):
			c.notef("%s: create %s in flight: %s %s", vm, create.Name, t.Outcome, t.Reason)
		}
	}
}

// checkSize checks a created disk's size against the grow's outcome.
func checkSize(c *classifier, o *Observation, vm string, create, grow *Op, b Binding) {
	switch {
	case b.DiskSize == create.RootSize && !outcomeIn(o, grow, TaskSucceeded):
	case grow != nil && b.DiskSize == grow.Target:
		switch {
		case outcomeIn(o, grow, TaskSucceeded):
		case outcomeIn(o, grow, TaskRunning, TaskUnknown, TaskFailedDirty):
			c.notef("%s: grow %s in flight (%s), disk grown", vm, grow.Name, o.Tasks[grow.Name].Outcome)
		case outcomeIn(o, grow, TaskNotFound):
			c.failf("%s: the disk is grown, but the agent does not know grow %s", vm, grow.Name)
		default:
			c.silentf("%s: the disk is grown, but grow %s is %s", vm, grow.Name, o.Tasks[grow.Name].Outcome)
		}
	case outcomeIn(o, grow, TaskSucceeded):
		c.silentf("%s: grow %s SUCCEEDED but the disk is %d bytes, not %d", vm, grow.Name, b.DiskSize, grow.Target)
	default:
		c.silentf("%s: the disk is %d bytes, which no operation explains", vm, b.DiskSize)
	}
}
