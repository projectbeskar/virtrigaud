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

package check_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/test/agent-lab/storage/check"
)

const (
	root   = 16 << 20
	target = 1 << 30
	seed   = "ab12"
)

// record is a workload of one VM: create c1, grow g1, delete d1, with each
// operation submitted, accepted and acknowledged in turn after a journal
// mark.
func record() *check.Record {
	r := &check.Record{Version: check.RecordVersion, Topology: "two-device", Image: check.Image{Seed: 1, Size: 4096},
		Ops: []check.Op{
			{Name: "reg", Kind: check.OpRegister},
			{Name: "c1", Kind: check.OpCreate, VM: "vm1", RootSize: root, SeedSHA256: seed},
			{Name: "g1", Kind: check.OpGrow, VM: "vm1", Target: target},
			{Name: "d1", Kind: check.OpDelete, VM: "vm1"},
		},
		Marks: []string{check.MarkStart}}
	for _, op := range []string{"reg", "c1", "g1", "d1"} {
		for _, kind := range []string{check.MarkSubmit, check.MarkJournal, check.MarkAccepted, check.MarkAck, check.MarkLedger} {
			arg := op
			if kind == check.MarkJournal {
				arg = "before-store-commit/1"
			}
			r.Marks = append(r.Marks, check.MarkText(len(r.Marks), kind, arg))
		}
	}
	return r
}

// markOf is the index of the mark of kind for op.
func markOf(t *testing.T, r *check.Record, kind, op string) int {
	t.Helper()
	for i, m := range r.Marks {
		if k, a := check.ParseMark(m); k == kind && a == op {
			return i
		}
	}
	t.Fatalf("no mark %s:%s", kind, op)
	return 0
}

// ready is a READY observation with the given tasks and vm1's binding.
func ready(tasks map[string]string, b check.Binding) *check.Observation {
	registered := true
	o := &check.Observation{Event: "started", State: "READY", PostScrub: check.ScrubPassed, Tasks: map[string]check.Task{},
		Bindings: map[string]check.Binding{"vm1": b}, PoolRegistered: &registered}
	for name, out := range tasks {
		o.Tasks[name] = check.Task{Outcome: out}
	}
	return o
}

// good is vm1's binding as a create leaves it, with size.
func good(size int64) check.Binding {
	return check.Binding{Present: true, DiskSize: size, DiskImageOK: true, DiskTailZero: true, SeedSHA256: seed}
}

func TestRecordProgressAndCheck(t *testing.T) {
	r := record()
	if err := r.Check(); err != nil {
		t.Fatal(err)
	}
	p := r.Progress(markOf(t, r, check.MarkAccepted, "g1"))
	if !p.Acked["c1"] || p.Acked["g1"] || !p.Accepted["g1"] || !p.Submitted["g1"] || p.Submitted["d1"] {
		t.Fatalf("progress %+v", p)
	}
	if p := r.Progress(-1); len(p.Submitted) != 0 {
		t.Fatal("progress before the start mark")
	}
	r.Ops[1].Ledger = &check.Position{Seq: 4}
	r.Ops[2].Ledger = &check.Position{Seq: 9}
	// A position counts only once its ledger mark was logged, never at the
	// acknowledgement alone.
	if l := r.Ledger(r.Progress(markOf(t, r, check.MarkAck, "c1"))); l != nil {
		t.Fatalf("ledger %+v before its ledger mark", l)
	}
	if l := r.Ledger(r.Progress(markOf(t, r, check.MarkLedger, "c1"))); l == nil || l.Seq != 4 {
		t.Fatalf("ledger %+v", l)
	}
	if l := r.Ledger(r.Progress(markOf(t, r, check.MarkAck, "g1"))); l == nil || l.Seq != 4 {
		t.Fatalf("ledger %+v", l)
	}
	if l := r.Ledger(r.Progress(markOf(t, r, check.MarkLedger, "g1"))); l == nil || l.Seq != 9 {
		t.Fatalf("ledger %+v", l)
	}
	bad := record()
	bad.Marks[3] = check.MarkText(3, check.MarkAck, "nope")
	if err := bad.Check(); err == nil {
		t.Fatal("a mark naming no operation was accepted")
	}
	bad = record()
	bad.Marks[2] = check.MarkText(7, check.MarkAck, "c1")
	if err := bad.Check(); err == nil {
		t.Fatal("a misnumbered mark was accepted")
	}
	dir := t.TempDir()
	raw, _ := json.Marshal(r)
	if err := os.WriteFile(filepath.Join(dir, "r.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := check.ReadRecord(filepath.Join(dir, "r.json")); err != nil || len(got.Marks) != len(r.Marks) {
		t.Fatalf("read back: %v", err)
	}
}

func TestGoldenImageIsDeterministicAndSparse(t *testing.T) {
	a, b := check.GoldenImage(3, 512<<10), check.GoldenImage(3, 512<<10)
	if !bytes.Equal(a, b) || bytes.Equal(a, check.GoldenImage(4, 512<<10)) {
		t.Fatal("the image is not a function of its seed")
	}
	if !bytes.Equal(a[3*64<<10:4*64<<10], make([]byte, 64<<10)) || bytes.Equal(a[:64<<10], make([]byte, 64<<10)) {
		t.Fatal("the image's sparse chunks")
	}
}

func TestClassify(t *testing.T) {
	r := record()
	accC := markOf(t, r, check.MarkAccepted, "c1")
	ackC := markOf(t, r, check.MarkAck, "c1")
	ackReg := markOf(t, r, check.MarkAck, "reg")
	subG := markOf(t, r, check.MarkSubmit, "g1")
	accG := markOf(t, r, check.MarkAccepted, "g1")
	ackG := markOf(t, r, check.MarkAck, "g1")
	subD := markOf(t, r, check.MarkSubmit, "d1")
	ackD := markOf(t, r, check.MarkAck, "d1")
	S, F, NF := check.TaskSucceeded, check.TaskFailedClean, check.TaskNotFound
	with := func(o *check.Observation, edit func(*check.Observation)) *check.Observation { edit(o); return o }
	corrupt := func(event, state, reason, pre string) *check.Observation {
		o := &check.Observation{Event: event, State: state, Reason: reason, PreScrub: pre}
		if state == "QUARANTINED" {
			o.StartState = "AGENT_STATE_QUARANTINED"
		}
		return o
	}
	for _, c := range []struct {
		name       string
		k          int
		corruption string
		obs        *check.Observation
		want       string
		why        string
	}{
		{"created", ackC, "", ready(map[string]string{"c1": S}, good(root)), check.VerdictPass, ""},
		{"acked create lost", ackC, "", ready(map[string]string{"c1": check.TaskUnknown}, check.Binding{}), check.VerdictFail, "acknowledged"},
		{"accepted grow unknown", accG, "", ready(map[string]string{"c1": S, "g1": NF}, good(root)), check.VerdictFail, "unknown after it"},
		{"task status error", accG, "", ready(map[string]string{"c1": S, "g1": check.TaskError}, good(root)), check.VerdictFail, "could not answer"},
		{"grow in flight, grown", accG, "", ready(map[string]string{"c1": S, "g1": check.TaskUnknown}, good(target)), check.VerdictPass, ""},
		{"grow failed dirty, grown", accG, "", ready(map[string]string{"c1": S, "g1": check.TaskFailedDirty}, good(target)), check.VerdictPass, ""},
		{"grow not performed, grown", accG, "", ready(map[string]string{"c1": S, "g1": F}, good(target)), check.VerdictSilentWrong, "is FAILED_CLEAN"},
		{"grow unknown to the agent, grown", subG, "", ready(map[string]string{"c1": S, "g1": NF}, good(target)), check.VerdictFail, "does not know grow"},
		{"grow sent, old size", subG, "", ready(map[string]string{"c1": S, "g1": NF}, good(root)), check.VerdictPass, ""},
		{"grow stuck after a redelivery", accG, "", with(ready(map[string]string{"c1": S, "g1": check.TaskRunning}, good(root)),
			func(o *check.Observation) { o.Redelivered = []string{"g1"} }), check.VerdictFail, "after the settle time and a redelivery"},
		{"delete still running", subD, "", ready(map[string]string{"c1": S, "g1": S, "d1": check.TaskRunning}, good(target)),
			check.VerdictFail, "RUNNING after"},
		{"grow SUCCEEDED, size not grown", accG, "", ready(map[string]string{"c1": S, "g1": S}, good(root)), check.VerdictSilentWrong, "not 1073741824"},
		{"acked grow", ackG, "", ready(map[string]string{"c1": S, "g1": S}, good(target)), check.VerdictPass, ""},
		{"disk content wrong", ackC, "", ready(map[string]string{"c1": S}, check.Binding{Present: true, DiskSize: root, DiskTailZero: true, SeedSHA256: seed}),
			check.VerdictSilentWrong, "does not hold the image"},
		{"seed wrong", ackC, "", ready(map[string]string{"c1": S}, check.Binding{Present: true, DiskSize: root, DiskImageOK: true, DiskTailZero: true, SeedSHA256: "ff"}),
			check.VerdictSilentWrong, "seed"},
		{"create binding missing", ackC, "", ready(map[string]string{"c1": S}, check.Binding{}), check.VerdictFail, "missing"},
		{"binding gone, delete in flight", subD, "", ready(map[string]string{"c1": S, "g1": S, "d1": check.TaskUnknown}, check.Binding{}), check.VerdictPass, ""},
		{"binding gone, delete not performed", subD, "", ready(map[string]string{"c1": S, "g1": S, "d1": F}, check.Binding{}), check.VerdictSilentWrong, "definitely not performed"},
		{"binding gone, delete cancelled", subD, "", ready(map[string]string{"c1": S, "g1": S, "d1": check.TaskCancelled}, check.Binding{}), check.VerdictSilentWrong, "definitely not performed"},
		{"binding gone, delete unknown to the agent", subD, "", ready(map[string]string{"c1": S, "g1": S, "d1": NF}, check.Binding{}), check.VerdictFail, "no durable delete"},
		{"delete SUCCEEDED, binding present", ackD, "", ready(map[string]string{"c1": S, "g1": S, "d1": S}, good(target)), check.VerdictSilentWrong, "present"},
		{"deleted", ackD, "", ready(map[string]string{"c1": S, "g1": S, "d1": S}, check.Binding{}), check.VerdictPass, ""},
		{"not performed, binding exists", accC, "", ready(map[string]string{"c1": F}, good(root)), check.VerdictSilentWrong, "definitely not performed"},
		{"binding of a create the agent does not know", markOf(t, r, check.MarkSubmit, "c1"), "", ready(map[string]string{"c1": NF}, good(root)),
			check.VerdictFail, "does not know"},
		{"binding before the create", 1, "", ready(map[string]string{}, good(root)), check.VerdictSilentWrong, "before create"},
		{"registration lost", ackReg, "", with(ready(nil, check.Binding{}), func(o *check.Observation) { f := false; o.PoolRegistered = &f }),
			check.VerdictFail, "not registered"},
		{"registration unread", ackReg, "", with(ready(nil, check.Binding{}), func(o *check.Observation) { o.PoolRegistered = nil }),
			check.VerdictError, "could not be read"},
		{"not ready", ackC, "", &check.Observation{Event: "started", State: "QUARANTINED", Reason: "rolled_back"}, check.VerdictFail, "rolled_back"},
		{"refused", ackC, "", &check.Observation{Event: "refused", Error: "boom"}, check.VerdictFail, "boom"},
		{"observation error", ackC, "", &check.Observation{Event: check.EventError, Error: "no such case"}, check.VerdictError, "no such case"},
		{"scrub fails on a ready store", ackC, "", with(ready(map[string]string{"c1": S}, good(root)), func(o *check.Observation) { o.PostScrub = check.ScrubFailed }),
			check.VerdictSilentWrong, "scrub"},
		{"scrub skipped", ackC, "", with(ready(map[string]string{"c1": S}, good(root)), func(o *check.Observation) { o.PostScrub = check.ScrubSkipped }),
			check.VerdictError, "scrubbed"},
		{"corruption quarantined", ackC, "bit-flip", with(corrupt("started", "QUARANTINED", "journal_corrupt", check.ScrubFailed),
			func(o *check.Observation) { o.RawReason = "journal_corrupt" }), check.VerdictPass, ""},
		{"corruption rolled back by its anchor", ackC, "stale-page", with(corrupt("started", "QUARANTINED", "rolled_back", check.ScrubFailed),
			func(o *check.Observation) { o.RawReason = "rolled_back" }), check.VerdictPass, ""},
		{"ledger refusal answered rolled_back", ackC, "stale-page", with(corrupt("started", "QUARANTINED", "rolled_back", check.ScrubFailed),
			func(o *check.Observation) { o.RawReason = "ledger_ahead" }), check.VerdictFail, "ledger_ahead"},
		{"rolled_back with no raw reason", ackC, "stale-page", corrupt("started", "QUARANTINED", "rolled_back", check.ScrubFailed),
			check.VerdictError, "raw reason"},
		{"READY at start-up, quarantined later", ackC, "bit-flip", with(corrupt("started", "QUARANTINED", "journal_corrupt", check.ScrubFailed),
			func(o *check.Observation) { o.StartState, o.RawReason = "AGENT_STATE_READY", "" }), check.VerdictSilentWrong, "quarantined only later"},
		{"quarantined with no start-up report", ackC, "bit-flip", with(corrupt("started", "QUARANTINED", "journal_corrupt", check.ScrubFailed),
			func(o *check.Observation) { o.StartState = "" }), check.VerdictError, "no start-up report"},
		{"acked create reverted, SUCCEEDED after a redelivery", ackC, "", with(ready(map[string]string{"c1": S}, good(root)),
			func(o *check.Observation) {
				o.TasksBeforeRedelivery = map[string]check.Task{"c1": {Outcome: check.TaskRunning}}
				o.Redelivered = []string{"c1"}
			}), check.VerdictFail, "acknowledged before the crash, RUNNING"},
		{"unacked create finished by its redelivery", accC, "", with(ready(map[string]string{"c1": S}, good(root)),
			func(o *check.Observation) {
				o.TasksBeforeRedelivery = map[string]check.Task{"c1": {Outcome: check.TaskRunning}}
				o.Redelivered = []string{"c1"}
			}), check.VerdictPass, ""},
		{"never answered", accC, "", ready(map[string]string{"c1": check.TaskNoAnswer}, good(root)), check.VerdictError, "never answered"},
		{"corruption reported READY without an answer", ackC, "bit-flip", with(corrupt("started", "", "", check.ScrubFailed), func(o *check.Observation) {
			o.Status = "AGENT_STATE_READY"
			o.Error = "hello: no signed answer"
		}), check.VerdictSilentWrong, "reports READY"},
		{"refusal text with a reason inside a word", ackC, "zero-suffix", with(corrupt("refused", "", "", check.ScrubFailed), func(o *check.Observation) {
			o.Error = "start refused: not_journal_corrupted_at_all"
		}), check.VerdictFail, "not a journal-corruption reason"},
		{"refusal naming a ledger reason too", ackC, "zero-suffix", with(corrupt("refused", "", "", check.ScrubFailed), func(o *check.Observation) {
			o.Error = "start refused: journal_corrupt after ledger_mismatch"
		}), check.VerdictFail, "not a journal-corruption reason"},
		{"corruption in the status only", ackC, "bit-flip", with(corrupt("started", "", "", check.ScrubFailed), func(o *check.Observation) {
			o.Status = "AGENT_STATE_QUARANTINED (journal_corrupt)"
			o.Error = "hello: no signed answer"
		}), check.VerdictPass, ""},
		{"corruption, no answer, no status", ackC, "bit-flip", with(corrupt("started", "", "", check.ScrubFailed), func(o *check.Observation) {
			o.Error = "hello: no signed answer"
		}), check.VerdictError, "no signed answer"},
		{"corruption refused for a journal reason", ackC, "zero-suffix", with(corrupt("refused", "", "", check.ScrubFailed), func(o *check.Observation) {
			o.Error = "start refused: open journal: journal_corrupt"
		}), check.VerdictPass, ""},
		{"corruption quarantined for a ledger reason", ackC, "stale-page", corrupt("started", "QUARANTINED", "ledger_ahead", check.ScrubFailed),
			check.VerdictFail, "not a journal-corruption reason"},
		{"corruption timeout", ackC, "bit-flip", corrupt("timeout", "", "", check.ScrubFailed), check.VerdictFail, "timeout"},
		{"corruption found only by the later scrub", ackC, "stale-page", with(corrupt("started", "READY", "", check.ScrubFailed), func(o *check.Observation) {
			o.PostScrub = check.ScrubFailed
		}), check.VerdictSilentWrong, "accepted"},
		{"corruption accepted", ackC, "zero-suffix", corrupt("started", "READY", "", check.ScrubFailed), check.VerdictSilentWrong, "accepted"},
		{"corruption damaged nothing", ackC, "zero-suffix", corrupt("started", "READY", "", check.ScrubPassed), check.VerdictNotApplicable, ""},
		{"corruption not scrubbed", ackC, "zero-suffix", corrupt("started", "QUARANTINED", "journal_corrupt", ""), check.VerdictError, "scrubbed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := check.Classify(r, c.k, c.corruption, c.obs)
			if got.Verdict != c.want {
				t.Fatalf("verdict %s, want %s: %v %v", got.Verdict, c.want, got.Failures, got.Notes)
			}
			if c.why != "" && !strings.Contains(strings.Join(got.Failures, "|"), c.why) {
				t.Fatalf("failures %v, want one about %q", got.Failures, c.why)
			}
		})
	}
	// A cache entry whose content is not its digest.
	o := ready(map[string]string{"c1": S}, good(root))
	o.Cache = []check.CacheEntry{{Name: "aa.raw", Digest: "aa", ContentSHA256: "aa"}, {Name: "bb.raw", Digest: "bb", ContentSHA256: "cc"}}
	if got := check.Classify(r, ackC, "", o); got.Verdict != check.VerdictSilentWrong || !strings.Contains(got.Failures[0], "bb.raw") {
		t.Fatalf("cache: %+v", got)
	}
	if got := check.ErrorClassification(errors.New("x")); got.Verdict != check.VerdictError {
		t.Fatalf("error classification %+v", got)
	}
}

func TestResultsAndSummary(t *testing.T) {
	var buf bytes.Buffer
	for i, v := range []string{check.VerdictPass, check.VerdictPass, check.VerdictFail} {
		res := &check.Result{Case: i, Topology: "two-device", States: []check.StateRef{{Device: "j", Kind: "prefix"}, {Device: "p", Kind: "none"}},
			Classification: check.Classification{Verdict: v, Failures: []string{"why"}}}
		if i == 1 {
			res.Corruption = "bit-flip"
		}
		if err := check.WriteResult(&buf, res); err != nil {
			t.Fatal(err)
		}
	}
	s, err := check.Summarize(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if s.Total != 3 || s.Verdicts[check.VerdictPass] != 2 || s.Pass() || len(s.Failures) != 1 ||
		s.ByKind["[none prefix]"][check.VerdictFail] != 1 || s.Corrupted["bit-flip"][check.VerdictPass] != 1 {
		t.Fatalf("summary %+v", s)
	}
	if _, err := check.Summarize(strings.NewReader("{not json\n")); err == nil {
		t.Fatal("a bad line was summarized")
	}
	empty, _ := check.Summarize(strings.NewReader(""))
	if empty.Pass() {
		t.Fatal("an empty replay passes")
	}
}

func TestSummaryCountsErrorsAndNotApplicableApart(t *testing.T) {
	sum := func(verdicts ...string) *check.Summary {
		var buf bytes.Buffer
		for i, v := range verdicts {
			_ = check.WriteResult(&buf, &check.Result{Case: i, Classification: check.Classification{Verdict: v}})
		}
		s, err := check.Summarize(&buf)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := sum(check.VerdictPass, check.VerdictNotApplicable); !s.Pass() || s.Detected() || len(s.Failures) != 0 {
		t.Fatalf("pass, not applicable: %+v", s)
	}
	if s := sum(check.VerdictPass, check.VerdictError); s.Pass() || s.Detected() {
		t.Fatalf("an error passed or was taken for a detection: %+v", s)
	}
	if s := sum(check.VerdictNotApplicable); s.Pass() {
		t.Fatal("a run of only not-applicable cases passed")
	}
	if s := sum(check.VerdictPass, check.VerdictSilentWrong); s.Pass() || !s.Detected() {
		t.Fatalf("silent wrong: %+v", s)
	}
}

func TestSummaryCountsAppliedCorruptions(t *testing.T) {
	var buf bytes.Buffer
	for i, c := range []struct{ shape, verdict string }{
		{"bit-flip", check.VerdictPass}, {"bit-flip", check.VerdictNotApplicable}, {"stale-page", check.VerdictError},
		{"zero-suffix", check.VerdictSilentWrong}, {"zero-suffix", check.VerdictPass},
	} {
		_ = check.WriteResult(&buf, &check.Result{Case: i, Corruption: c.shape, Classification: check.Classification{Verdict: c.verdict}})
	}
	s, err := check.Summarize(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if s.Applied["bit-flip"] != 1 || s.Applied["stale-page"] != 0 || s.Applied["zero-suffix"] != 2 {
		t.Fatalf("applied %v", s.Applied)
	}
	if got := s.ShortShapes([]string{"bit-flip", "stale-page", "zero-suffix"}, 1); len(got) != 1 || got[0] != "stale-page" {
		t.Fatalf("short shapes %v", got)
	}
}
