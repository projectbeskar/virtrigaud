//go:build virtrigaud_dev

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
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/test/agent-lab/harness"
)

// events decodes the JSON lines of out.
func events(t *testing.T, out string) []harness.Event {
	t.Helper()
	var evs []harness.Event
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		var ev harness.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("line %q: %v", line, err)
		}
		evs = append(evs, ev)
	}
	return evs
}

// copyTree copies the regular files and directories of src into dst,
// keeping their modes.
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	if err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			if err := os.MkdirAll(to, fi.Mode().Perm()); err != nil {
				return err
			}
			return os.Chmod(to, fi.Mode().Perm())
		case fi.Mode().IsRegular():
			data, err := os.ReadFile(p) // #nosec G304 -- a test directory
			if err != nil {
				return err
			}
			return os.WriteFile(to, data, fi.Mode().Perm())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// call runs realMain and returns its exit code and output.
func call(args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := realMain(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// TestInitRunStatusServe: init creates a harness directory; run starts the
// agent on it, attests it and reports READY then stopped, exit 0; run with
// the pristine ledger also reaches READY; run with -no-attest leaves an
// agent that serve attests; status reports a running agent's state; a ledger
// ahead of the store quarantines it (exit 3).
func TestInitRunStatusServe(t *testing.T) {
	if os.Getuid() == 0 {
		// On CI a root runner would silently skip the harness suite: fail.
		if os.Getenv("CI") != "" {
			t.Fatal("running as root on CI: the in-process agent and signer refuse root, so this suite cannot run; use an unprivileged runner")
		}
		t.Skip("the in-process agent and signer refuse root; run as an unprivileged user")
	}
	dir := filepath.Join(t.TempDir(), "h")
	code, out, errOut := call("init", dir)
	if code != exitOK {
		t.Fatalf("init: exit %d\n%s\n%s", code, out, errOut)
	}
	if evs := events(t, out); len(evs) != 1 || evs[0].Event != eventInitialised || evs[0].Position == nil {
		t.Fatalf("init events %+v", evs)
	}

	code, out, errOut = call("run", dir, "-timeout", "1m")
	if code != exitOK {
		t.Fatalf("run: exit %d\n%s\n%s", code, out, errOut)
	}
	evs := events(t, out)
	kinds := []string{}
	for _, e := range evs {
		kinds = append(kinds, e.Event)
	}
	if strings.Join(kinds, ",") != "awaiting,attested,started,stopped" || evs[2].State != harness.StateReady || evs[2].Addr == "" {
		t.Fatalf("run events %+v", evs)
	}

	if code, out, errOut = call("run", dir, "-ledger", "pristine"); code != exitOK {
		t.Fatalf("run -ledger pristine: exit %d\n%s\n%s", code, out, errOut)
	}

	// A position file beyond the store's chain.
	f, err := harness.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	ahead := *f.Manifest.Pristine
	ahead.Seq += 1000
	raw, err := json.Marshal(ahead)
	if err != nil {
		t.Fatal(err)
	}
	stateCopy := filepath.Join(t.TempDir(), "state")
	copyTree(t, f.StateDir(), stateCopy)
	posFile := filepath.Join(t.TempDir(), "ledger.json")
	if err := os.WriteFile(posFile, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = call("run", dir, "-state", stateCopy, "-ledger", posFile)
	if code != exitNotReady || !strings.Contains(out, `"state":"QUARANTINED"`) {
		t.Fatalf("run ahead: exit %d\n%s\n%s", code, out, errOut)
	}

	// An agent left awaiting, attested by serve; status then reads READY.
	p, err := harness.NewProvider(f, harness.ProviderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	a, ev, err := harness.RunToStart(ctx, p, harness.AgentOptions{}, harness.RunOptions{NoAttest: true})
	if err != nil || ev.Event != harness.EventAwaiting {
		t.Fatalf("start: %+v %v", ev, err)
	}
	t.Cleanup(func() { _ = a.Stop() })
	if code, out, _ = call("status", dir, "-addr", a.Addr()); code != exitNotReady || !strings.Contains(out, `"state":"UNATTESTED"`) {
		t.Fatalf("status while awaiting: exit %d %s", code, out)
	}
	code, out, errOut = call("serve", dir, "-addr", a.Addr(), "-once", "-every", "50ms", "-timeout", "1m")
	if code != exitOK || !strings.Contains(out, `"outcome":"APPLIED"`) {
		t.Fatalf("serve: exit %d\n%s\n%s", code, out, errOut)
	}
	if code, out, _ = call("status", dir, "-addr", a.Addr()); code != exitOK || !strings.Contains(out, `"state":"READY"`) {
		t.Fatalf("status: exit %d %s", code, out)
	}
}

// TestUsage: bad arguments exit 2 without starting anything.
func TestUsage(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{
		{}, {"frobnicate"}, {"init"}, {"init", "-host", "x"}, {"run", dir}, {"run", dir, "extra"},
		{"serve", dir}, {"status", dir}, {"run", dir, "-ledger", filepath.Join(dir, "none.json")},
	} {
		if code, out, errOut := call(args...); code != exitUsage {
			t.Errorf("%v: exit %d\n%s\n%s", args, code, out, errOut)
		}
	}
	if code, out, _ := call("help"); code != exitOK || !strings.Contains(out, "usage") {
		t.Errorf("help: exit %d", code)
	}
}

// TestExitFor maps final events to exit codes.
func TestExitFor(t *testing.T) {
	for _, c := range []struct {
		ev   harness.Event
		want int
	}{
		{harness.Event{Event: harness.EventStarted, State: harness.StateReady}, exitOK},
		{harness.Event{Event: harness.EventObserved, State: harness.StateReady}, exitOK},
		{harness.Event{Event: harness.EventStarted, State: harness.StateQuarantined}, exitNotReady},
		{harness.Event{Event: harness.EventAttested, Outcome: harness.OutcomeRefused}, exitNotReady},
		{harness.Event{Event: harness.EventRefused, Error: "refused"}, exitRefused},
		{harness.Event{Event: harness.EventTimeout, Error: "late"}, exitError},
		{harness.Event{Event: harness.EventUnreachable, Error: "down"}, exitError},
	} {
		if got := exitFor(c.ev); got != c.want {
			t.Errorf("%+v: exit %d, want %d", c.ev, got, c.want)
		}
	}
}
