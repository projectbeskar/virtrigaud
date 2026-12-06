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

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/test/agent-lab/harness"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/storage/check"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/storage/lwlog"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/storage/replay"
)

// call runs one command and returns its exit code and output.
func call(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	code := run(ctx, args[0], args[1:], &out, &errb)
	return code, out.String(), errb.String()
}

// writeLog writes the log of b to dir/name.
func writeLog(t *testing.T, dir, name string, b *lwlog.Builder) string {
	t.Helper()
	raw, err := b.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// fixtureRecording writes a record and the two device logs of a recording
// with the record's marks.
func fixtureRecording(t *testing.T, dir string) (rec, jLog, pLog string) {
	t.Helper()
	r := &check.Record{Version: check.RecordVersion, Topology: replay.TopologyTwoDevice, Image: check.Image{Seed: 1, Size: 4096},
		Ops:   []check.Op{{Name: "reg", Kind: check.OpRegister}},
		Marks: []string{check.MarkStart, check.MarkText(1, check.MarkSubmit, "reg"), check.MarkText(2, check.MarkAck, "reg"), check.MarkEnd}}
	raw, _ := json.Marshal(r)
	rec = filepath.Join(dir, "record.json")
	if err := os.WriteFile(rec, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	blk := func(c byte, n int) []byte { return bytes.Repeat([]byte{c}, 512*n) }
	j := lwlog.NewBuilder(512).Write(0, blk('b', 2), 0).Flush().Mark(r.Marks[0]).Write(2, blk('j', 1), 0).Mark(r.Marks[1]).
		Write(3, blk('k', 9), 0).Flush().Mark(r.Marks[2]).Write(2, blk('l', 1), lwlog.FlagFUA).Mark(r.Marks[3])
	p := lwlog.NewBuilder(512).Write(0, blk('c', 1), 0).Flush().Mark(r.Marks[0]).Mark(r.Marks[1]).Write(1, blk('p', 1), 0).
		Write(2, blk('q', 1), 0).Flush().Mark(r.Marks[2]).Mark(r.Marks[3])
	return rec, writeLog(t, dir, "j.log", j), writeLog(t, dir, "p.log", p)
}

// readLines reads the JSON lines of path.
func readLines[T any](t *testing.T, path string) []T {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var out []T
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var v T
		if err := json.Unmarshal(sc.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

func TestPlanImagePointsAndSummary(t *testing.T) {
	dir := t.TempDir()
	rec, jLog, pLog := fixtureRecording(t, dir)
	out := filepath.Join(dir, "plan")
	if code, _, errs := call(t, "plan", "-record", rec, "-j-log", jLog, "-p-log", pLog, "-out", out, "-random", "4", "-corrupt-every", "3"); code != 0 {
		t.Fatalf("plan: %d %s", code, errs)
	}
	cases := readLines[Case](t, filepath.Join(out, "plan.jsonl"))
	var sj StatesFile
	if err := readJSON(filepath.Join(out, "states-j.json"), &sj); err != nil {
		t.Fatal(err)
	}
	if len(cases) < len(sj.States) || len(sj.States) == 0 || sj.Start != 2 {
		t.Fatalf("%d cases, %d j states, start %d", len(cases), len(sj.States), sj.Start)
	}
	corrupted := 0
	for i, c := range cases {
		if c.Case != i || len(c.States) != 2 {
			t.Fatalf("case %d: %+v", i, c)
		}
		if c.Corruption != "" {
			corrupted++
		}
	}
	if corrupted == 0 {
		t.Fatal("no corrupted case")
	}

	// The image of a state, from the empty device, equals the image on the
	// base.
	img := filepath.Join(dir, "a.img")
	last := strconv.Itoa(len(sj.States) - 1)
	if code, _, errs := call(t, "image", "-log", jLog, "-states", filepath.Join(out, "states-j.json"), "-id", last, "-out", img); code != 0 {
		t.Fatalf("image: %d %s", code, errs)
	}
	base := filepath.Join(dir, "b.img")
	if code, _, errs := call(t, "image", "-log", jLog, "-upto", strconv.Itoa(sj.Start), "-out", base); code != 0 {
		t.Fatalf("image -upto: %d %s", code, errs)
	}
	if code, _, errs := call(t, "image", "-log", jLog, "-states", filepath.Join(out, "states-j.json"), "-id", last, "-out", base, "-assume-base"); code != 0 {
		t.Fatalf("image -assume-base: %d %s", code, errs)
	}
	a, _ := os.ReadFile(img)
	b, _ := os.ReadFile(base)
	if !bytes.Equal(a, b) || len(a) != 12*512 {
		t.Fatalf("images differ (%d, %d bytes)", len(a), len(b))
	}
	if code, _, _ := call(t, "image", "-log", jLog, "-out", img); code != exitUsage {
		t.Fatal("image without a state or -upto")
	}

	code, pts, _ := call(t, "points", "-log", jLog)
	if code != 0 || strings.Count(pts, "\n") != 4 || !strings.Contains(pts, `"kind":"barrier"`) {
		t.Fatalf("points %d:\n%s", code, pts)
	}

	results := filepath.Join(dir, "results.jsonl")
	if code, _, errs := call(t, "check", "-harness", dir, "-record", rec, "-plan", filepath.Join(out, "plan.jsonl"), "-case", "0",
		"-results", results, "-fs", "xfs", "-mount-failed", "wrong fs type"); code != 0 {
		t.Fatalf("check -mount-failed: %d %s", code, errs)
	}
	if code, sum, _ := call(t, "summary", "-results", results); code != exitDetected || !strings.Contains(sum, `"FAIL": 1`) {
		t.Fatalf("summary %d %s", code, sum)
	}
	if code, _, _ := call(t, "plan", "-record", rec, "-out", out); code != exitUsage {
		t.Fatal("plan without logs")
	}
	if code, _, _ := call(t, "nope"); code != exitUsage {
		t.Fatal("unknown command")
	}
}

// One case through the real agent: the harness's pristine state and pool,
// as the image of the start mark, pass.
func TestCheckRunsTheAgent(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("the in-process agent refuses root")
	}
	dir := t.TempDir()
	hdir := filepath.Join(dir, "h")
	f, err := harness.Init(context.Background(), hdir, harness.InitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rec, jLog, pLog := fixtureRecording(t, dir)
	out := filepath.Join(dir, "plan")
	if code, _, errs := call(t, "plan", "-record", rec, "-j-log", jLog, "-p-log", pLog, "-out", out); code != 0 {
		t.Fatalf("plan: %d %s", code, errs)
	}
	state, pool := filepath.Join(dir, "state"), filepath.Join(dir, "pool")
	if err := replay.CopyTree(f.StateDir(), state); err != nil {
		t.Fatal(err)
	}
	if err := replay.CopyTree(f.PoolDir(), pool); err != nil {
		t.Fatal(err)
	}
	results := filepath.Join(dir, "results.jsonl")
	if code, _, errs := call(t, "check", "-harness", hdir, "-record", rec, "-plan", filepath.Join(out, "plan.jsonl"), "-case", "0",
		"-state", state, "-pool", pool, "-results", results); code != 0 {
		t.Fatalf("check: %d %s", code, errs)
	}
	if code, sum, errs := call(t, "summary", "-results", results); code != 0 {
		t.Fatalf("summary %d %s %s", code, sum, errs)
	}
	lines := readLines[check.Result](t, results)
	if len(lines) != 1 || lines[0].Verdict != check.VerdictPass || lines[0].Observation == nil || lines[0].Observation.State != harness.StateReady {
		t.Fatalf("result %v", lines)
	}
}

// summary tells a detection (3) from cases it could not judge (4).
func TestSummaryExitCodes(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, verdicts ...string) string {
		var buf bytes.Buffer
		for i, v := range verdicts {
			if err := check.WriteResult(&buf, &check.Result{Case: i, Classification: check.Classification{Verdict: v}}); err != nil {
				t.Fatal(err)
			}
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, c := range []struct {
		verdicts []string
		want     int
	}{
		{[]string{check.VerdictPass, check.VerdictNotApplicable}, exitOK},
		{[]string{check.VerdictPass, check.VerdictSilentWrong, check.VerdictError}, exitDetected},
		{[]string{check.VerdictPass, check.VerdictError}, exitNotJudged},
		{[]string{check.VerdictNotApplicable}, exitNotJudged},
	} {
		p := write(strings.Join(c.verdicts, "-")+".jsonl", c.verdicts...)
		if code, _, errs := call(t, "summary", "-results", p); code != c.want {
			t.Errorf("%v: exit %d, want %d (%s)", c.verdicts, code, c.want, errs)
		}
	}
}

// summary -min-applied fails a run whose corruptions were not applied
// often enough per shape.
func TestSummaryMinApplied(t *testing.T) {
	var buf bytes.Buffer
	for i, sh := range []string{"zero-suffix", "bit-flip", "stale-page"} {
		v := check.VerdictPass
		if sh == "stale-page" {
			v = check.VerdictNotApplicable
		}
		_ = check.WriteResult(&buf, &check.Result{Case: i, Corruption: sh, Classification: check.Classification{Verdict: v}})
	}
	p := filepath.Join(t.TempDir(), "r.jsonl")
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := call(t, "summary", "-results", p); code != exitOK {
		t.Fatalf("no minimum: exit %d", code)
	}
	if code, _, errs := call(t, "summary", "-results", p, "-min-applied", "1"); code != exitNotJudged || !strings.Contains(errs, "stale-page") {
		t.Fatalf("minimum 1: exit %d %s", code, errs)
	}
}
