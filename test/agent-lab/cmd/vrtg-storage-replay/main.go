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

// Command vrtg-storage-replay is the Go side of the storage power-loss
// replay (test/agent-lab/storage): it runs the workload through the real
// agent, enumerates and pairs the crash states of the dm-log-writes logs,
// writes crash-state images, lists the cross-check points, starts the agent
// on each crash state and classifies it, and summarises the results. The
// guest scripts drive it inside a disposable test VM; see the README there.
//
// Development builds only (virtrigaud_dev); no shipped binary links it.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"

	"github.com/projectbeskar/virtrigaud/internal/agent/storage/pool"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/harness"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/storage/check"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/storage/jcorrupt"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/storage/lwlog"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/storage/replay"
)

const usage = `usage: vrtg-storage-replay <command> [flags]

Storage power-loss replay against the real agent (development builds only).
Run every command but "register" as an unprivileged user, inside a
disposable test VM (see test/agent-lab/storage/README.md).

commands:
  workload  -harness DIR -state DIR -pool DIR -mark-request FIFO -mark-reply FIFO
            -admin-request FIFO -admin-reply FIFO -out RECORD
            [-topology two-device|single-device] [-image-seed N] [-image-size BYTES] [-grow-gib N]
            [-image-addr 127.0.0.1:PORT] [-v]
            run the workload through the real agent, marking both device logs
            (exit 3: the agent refused an operation or did not perform it;
            exit 4: an infrastructure failure)
  register  -socket PATH -name NAME -path DIR -agent-uid UID
            register the pool through the agent's admin socket (root; the helper runs it)
  plan      -record RECORD -out DIR (-j-log LOG -p-log LOG | -log LOG)
            [-seed N] [-random N] [-exhaustive] [-drop-max N] [-subsets N] [-corrupt-every N]
            [-in-flight-marks N]
            enumerate the crash states (states-<device>.json) and the cases (plan.jsonl)
  image     -log LOG -states FILE -id N -out IMAGE [-assume-base] [-size BYTES]
  image     -log LOG -upto N -out IMAGE [-size BYTES]
            write a crash state's image (or the first N entries with nothing lost)
  points    -log LOG [-start MARK] [-end MARK]
            list the replay-log cross-check points (JSON lines)
  check     -harness DIR -record RECORD -plan PLAN -case N -state DIR -pool DIR -results FILE
            [-fs NAME] [-mount-failed MESSAGE] [-timeout D] [-v]
            start the agent on one case's images, classify it, append the result line
  summary   -results FILE [-min-applied N]
            count the results; exit 0 when every judged case passed, 3 when a
            FAIL or SILENT_WRONG was found, 4 for ERROR cases, no judged case or
            a corruption shape applied fewer than -min-applied times
`

// Exit codes.
const (
	exitOK    = 0
	exitFail  = 1
	exitUsage = 2
	// exitDetected: summary found a FAIL or SILENT_WRONG; workload ended on
	// an agent-side outcome (replay.ErrOperation).
	exitDetected = 3
	// exitNotJudged: summary found ERROR cases, or no judged case.
	exitNotJudged = 4
)

// codedError carries its exit code.
type codedError struct {
	code int
	err  error
}

func (c codedError) Error() string { return c.err.Error() }
func (c codedError) Unwrap() error { return c.err }

// Device names of the plan.
const (
	deviceJ      = "j"
	deviceP      = "p"
	deviceSingle = "d"
)

func main() {
	if len(os.Args) < 2 {
		_, _ = fmt.Fprint(os.Stderr, usage)
		os.Exit(exitUsage)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	code := run(ctx, os.Args[1], os.Args[2:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run runs one command.
func run(ctx context.Context, cmd string, args []string, stdout, stderr io.Writer) int {
	commands := map[string]func(context.Context, []string, io.Writer, io.Writer) error{
		"workload": cmdWorkload, "register": cmdRegister, "plan": cmdPlan, "image": cmdImage,
		"points": cmdPoints, "check": cmdCheck, "summary": cmdSummary,
	}
	f, ok := commands[cmd]
	if !ok {
		_, _ = fmt.Fprint(stderr, usage)
		return exitUsage
	}
	err := f(ctx, args, stdout, stderr)
	var ue usageError
	var ce codedError
	switch {
	case err == nil:
		return exitOK
	case errors.As(err, &ce):
		_, _ = fmt.Fprintf(stderr, "vrtg-storage-replay %s: %v\n", cmd, err)
		return ce.code
	case errors.Is(err, flag.ErrHelp):
		return exitUsage
	case errors.As(err, &ue):
		_, _ = fmt.Fprintf(stderr, "vrtg-storage-replay %s: %v\n", cmd, err)
		return exitUsage
	default:
		_, _ = fmt.Fprintf(stderr, "vrtg-storage-replay %s: %v\n", cmd, err)
		return exitFail
	}
}

// usageError is a bad argument.
type usageError struct{ msg string }

func (u usageError) Error() string { return u.msg }

// required checks that every named flag value is set.
func required(vals map[string]string) error {
	for name, v := range vals {
		if v == "" {
			return usageError{"-" + name + " is required"}
		}
	}
	return nil
}

// logger is the agent's logger: stderr with -v, discarded otherwise.
func logger(verbose bool, stderr io.Writer) logr.Logger {
	if !verbose {
		return logr.Discard()
	}
	return funcr.New(func(prefix, args string) { _, _ = fmt.Fprintln(stderr, prefix, args) }, funcr.Options{})
}

// writeJSON writes v to path, indented.
func writeJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o600)
}

// readJSON reads path into v.
func readJSON(path string, v any) error {
	raw, err := os.ReadFile(path) // #nosec G304 -- a replay file named on the command line
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

func cmdWorkload(ctx context.Context, args []string, _ io.Writer, stderr io.Writer) error {
	fs := flag.NewFlagSet("workload", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("harness", "", "harness directory (vrtg-agent-harness init)")
	state := fs.String("state", "", "live state directory, on the state device")
	poolDir := fs.String("pool", "", "live pool mount point, on the pool device")
	mreq := fs.String("mark-request", "", "helper mark request pipe")
	mrep := fs.String("mark-reply", "", "helper mark reply pipe")
	areq := fs.String("admin-request", "", "helper admin request pipe")
	arep := fs.String("admin-reply", "", "helper admin reply pipe")
	out := fs.String("out", "", "record file to write")
	topo := fs.String("topology", replay.TopologyTwoDevice, "two-device or single-device")
	seed := fs.Uint64("image-seed", 1, "image seed")
	size := fs.Int64("image-size", replay.DefaultImageSize, "image size in bytes")
	grow := fs.Int("grow-gib", replay.DefaultGrowGiB, "grow target in GiB")
	imageAddr := fs.String("image-addr", replay.DefaultImageAddr, "loopback host:port of the image server (recorded; the checker serves the image there again)")
	verbose := fs.Bool("v", false, "log the agent to stderr")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := required(map[string]string{"harness": *dir, "state": *state, "pool": *poolDir, "mark-request": *mreq, "mark-reply": *mrep,
		"admin-request": *areq, "admin-reply": *arep, "out": *out}); err != nil {
		return err
	}
	if *topo != replay.TopologyTwoDevice && *topo != replay.TopologySingleDevice {
		return usageError{"-topology must be two-device or single-device"}
	}
	f, err := harness.Load(*dir)
	if err != nil {
		return err
	}
	marker, err := replay.OpenPipeMarker(*mreq, *mrep)
	if err != nil {
		return err
	}
	defer func() { _ = marker.Close() }()
	admin, err := replay.OpenPipeAdmin(*areq, *arep)
	if err != nil {
		return err
	}
	defer func() { _ = admin.Close() }()
	rec, err := replay.Workload(ctx, replay.WorkloadOptions{Fixture: f, StateDir: *state, PoolDir: *poolDir, Marker: marker, Admin: admin,
		Topology: *topo, ImageSeed: *seed, ImageSize: *size, GrowGiB: int32(*grow), ImageAddr: *imageAddr, Log: logger(*verbose, stderr)}) // #nosec G115 -- a small flag
	if rec != nil {
		if werr := writeJSON(*out, rec); werr != nil {
			return errors.Join(err, werr)
		}
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, replay.ErrOperation):
		return codedError{code: exitDetected, err: err}
	default:
		// Transport, internal, authentication, helper and I/O failures.
		return codedError{code: exitNotJudged, err: err}
	}
}

func cmdRegister(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("register", flag.ContinueOnError)
	fs.SetOutput(stderr)
	socket := fs.String("socket", "", "the agent's admin socket")
	name := fs.String("name", "", "pool name")
	path := fs.String("path", "", "pool mount point")
	uid := fs.Uint("agent-uid", 0, "the agent's uid")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := required(map[string]string{"socket": *socket, "name": *name, "path": *path}); err != nil {
		return err
	}
	resp, err := pool.CallAdmin(ctx, *socket, pool.AdminRequest{Command: pool.CmdRegister, Name: *name, Path: *path}, uint32(*uid)) // #nosec G115 -- a uid flag
	if err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("registration refused: %+v", resp)
	}
	return json.NewEncoder(stdout).Encode(resp)
}

// openLog parses the log file at path; the file stays open for the
// process's life.
func openLog(path string) (*lwlog.Log, error) {
	f, err := os.Open(path) // #nosec G304 -- a log named on the command line
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	return lwlog.Parse(f, st.Size())
}

// StatesFile is a device's states as plan writes them.
type StatesFile struct {
	// Device is the device's name.
	Device string `json:"device"`
	// Start and End are the device's replay range.
	Start int `json:"start"`
	End   int `json:"end"`
	// Size is the device size the images need.
	Size int64 `json:"size"`
	// Options are the enumeration options.
	Options lwlog.Options `json:"options"`
	// InFlightMarks is the in-flight allowance the states were made with.
	InFlightMarks int `json:"inFlightMarks"`
	// States are the states.
	States []lwlog.State `json:"states"`
}

// Case is one line of plan.jsonl.
type Case struct {
	// Case numbers the case.
	Case int `json:"case"`
	// Topology is the record's topology.
	Topology string `json:"topology"`
	// States are the device states of the case.
	States []check.StateRef `json:"states"`
	// Pair is how a two-device pair was chosen.
	Pair string `json:"pair,omitempty"`
	// CrashMark is the case's crash mark.
	CrashMark int `json:"crashMark"`
	// Corruption is the journal corruption shape to apply ("" none) and
	// CorruptSeed its seed.
	Corruption  string `json:"corruption,omitempty"`
	CorruptSeed uint64 `json:"corruptSeed,omitempty"`
}

// ref is the state reference of s.
func ref(s *lwlog.State) check.StateRef {
	return check.StateRef{Device: s.Device, ID: s.ID, Kind: s.Kind, At: s.At, Seed: s.Seed}
}

func cmdPlan(_ context.Context, args []string, _ io.Writer, stderr io.Writer) error {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	recPath := fs.String("record", "", "workload record")
	out := fs.String("out", "", "output directory")
	jLog := fs.String("j-log", "", "state device log (two-device)")
	pLog := fs.String("p-log", "", "pool device log (two-device)")
	single := fs.String("log", "", "the one device's log (single-device)")
	seed := fs.Uint64("seed", 1, "seed of every random choice")
	random := fs.Int("random", 0, "further random compatible pairs (two-device)")
	exhaustive := fs.Bool("exhaustive", false, "every compatible pair (two-device)")
	dropMax := fs.Int("drop-max", lwlog.DefaultDropMax, "largest window with every single drop")
	subsets := fs.Int("subsets", lwlog.DefaultRandomSubsets, "random subsets of a larger window")
	corruptEvery := fs.Int("corrupt-every", 0, "add a corrupted copy of every Nth case (0: none)")
	inFlight := fs.Int("in-flight-marks", lwlog.DefaultInFlightMarks, "marks that may be logged while one I/O is in flight (the model's timing heuristic)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := required(map[string]string{"record": *recPath, "out": *out}); err != nil {
		return err
	}
	rec, err := check.ReadRecord(*recPath)
	if err != nil {
		return err
	}
	opts := lwlog.Options{DropMax: *dropMax, RandomSubsets: *subsets, Seed: *seed}
	enumerate := func(name, path string) (*lwlog.Device, []lwlog.State, error) {
		l, err := openLog(path)
		if err != nil {
			return nil, nil, err
		}
		d, err := lwlog.NewDeviceWith(name, l, check.MarkStart, check.MarkEnd, lwlog.DeviceOptions{InFlightMarks: *inFlight})
		if err != nil {
			return nil, nil, err
		}
		if len(d.Marks) != len(rec.Marks)-1 {
			return nil, nil, fmt.Errorf("device %s carries %d marks, the record %d", name, len(d.Marks), len(rec.Marks)-1)
		}
		st, err := lwlog.Enumerate(d, opts)
		if err != nil {
			return nil, nil, err
		}
		if err := writeJSON(filepath.Join(*out, "states-"+name+".json"),
			StatesFile{Device: name, Start: d.Start, End: d.End, Size: l.DeviceSize(), Options: opts, InFlightMarks: *inFlight, States: st}); err != nil {
			return nil, nil, err
		}
		return d, st, nil
	}
	if err := os.MkdirAll(*out, 0o700); err != nil {
		return err
	}
	var cases []Case
	switch {
	case *single != "" && *jLog == "" && *pLog == "":
		d, st, err := enumerate(deviceSingle, *single)
		if err != nil {
			return err
		}
		for i := range st {
			cases = append(cases, Case{Topology: replay.TopologySingleDevice, States: []check.StateRef{ref(&st[i])}, CrashMark: d.CrashMark(&st[i])})
		}
	case *single == "" && *jLog != "" && *pLog != "":
		dj, js, err := enumerate(deviceJ, *jLog)
		if err != nil {
			return err
		}
		dp, ps, err := enumerate(deviceP, *pLog)
		if err != nil {
			return err
		}
		top, err := lwlog.NewTopology(dj, dp)
		if err != nil {
			return err
		}
		pairs, err := top.Cross(js, ps, lwlog.CrossOptions{Exhaustive: *exhaustive, Random: *random, Seed: *seed})
		if err != nil {
			return err
		}
		for _, p := range pairs {
			cases = append(cases, Case{Topology: replay.TopologyTwoDevice, States: []check.StateRef{ref(&js[p.A]), ref(&ps[p.B])},
				Pair: p.Kind, CrashMark: top.CrashMark(&js[p.A], &ps[p.B])})
		}
	default:
		return usageError{"give -j-log and -p-log, or -log"}
	}
	if *corruptEvery > 0 {
		n := len(cases)
		for i := 0; i < n; i += *corruptEvery {
			c := cases[i]
			c.Corruption = string(jcorrupt.Shapes[(i / *corruptEvery)%len(jcorrupt.Shapes)])
			c.CorruptSeed = uint64(i) + *seed // #nosec G115 -- an index
			cases = append(cases, c)
		}
	}
	f, err := os.OpenFile(filepath.Join(*out, "plan.jsonl"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) // #nosec G304 -- the plan's directory
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	enc := json.NewEncoder(f)
	for i := range cases {
		cases[i].Case = i
		if err := enc.Encode(&cases[i]); err != nil {
			return err
		}
	}
	return f.Sync()
}

func cmdImage(_ context.Context, args []string, _ io.Writer, stderr io.Writer) error {
	fs := flag.NewFlagSet("image", flag.ContinueOnError)
	fs.SetOutput(stderr)
	logPath := fs.String("log", "", "device log")
	statesPath := fs.String("states", "", "states file (plan)")
	id := fs.Int("id", -1, "state id")
	upto := fs.Int("upto", -1, "write the first N entries with nothing lost instead of a state")
	out := fs.String("out", "", "image file")
	assumeBase := fs.Bool("assume-base", false, "the image already holds the base (the entries before the start mark)")
	size := fs.Int64("size", 0, "image size (default: what the log needs)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := required(map[string]string{"log": *logPath, "out": *out}); err != nil {
		return err
	}
	l, err := openLog(*logPath)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(*out, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- an image named on the command line
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	want := *size
	if want == 0 {
		want = l.DeviceSize()
	}
	if st, err := f.Stat(); err == nil && st.Size() < want {
		if err := f.Truncate(want); err != nil {
			return err
		}
	}
	switch {
	case *upto >= 0 && *statesPath == "":
		if err := l.ApplyPrefix(f, 0, min(*upto, len(l.Entries))); err != nil {
			return err
		}
	case *upto < 0 && *statesPath != "" && *id >= 0:
		var sf StatesFile
		if err := readJSON(*statesPath, &sf); err != nil {
			return err
		}
		if *id >= len(sf.States) {
			return usageError{"no state " + strconv.Itoa(*id)}
		}
		d, err := lwlog.NewDevice(sf.Device, l, check.MarkStart, check.MarkEnd)
		if err != nil {
			return err
		}
		assume := 0
		if *assumeBase {
			assume = d.Start
		}
		if err := d.Apply(f, &sf.States[*id], assume); err != nil {
			return err
		}
	default:
		return usageError{"give -upto, or -states and -id"}
	}
	return f.Sync()
}

func cmdPoints(_ context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("points", flag.ContinueOnError)
	fs.SetOutput(stderr)
	logPath := fs.String("log", "", "device log")
	start := fs.String("start", check.MarkStart, "start mark")
	end := fs.String("end", check.MarkEnd, "end mark (empty: the end of the log)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := required(map[string]string{"log": *logPath}); err != nil {
		return err
	}
	l, err := openLog(*logPath)
	if err != nil {
		return err
	}
	d, err := lwlog.NewDevice("x", l, *start, *end)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	for _, p := range d.CheckPoints() {
		if err := enc.Encode(p); err != nil {
			return err
		}
	}
	return nil
}

// findCase reads case n of a plan.
func findCase(path string, n int) (*Case, error) {
	f, err := os.Open(path) // #nosec G304 -- a plan named on the command line
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	dec := json.NewDecoder(f)
	for {
		var c Case
		if err := dec.Decode(&c); err != nil {
			if errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("no case %d in %s", n, path)
			}
			return nil, err
		}
		if c.Case == n {
			return &c, nil
		}
	}
}

func cmdCheck(ctx context.Context, args []string, _ io.Writer, stderr io.Writer) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("harness", "", "harness directory")
	recPath := fs.String("record", "", "workload record")
	planPath := fs.String("plan", "", "plan.jsonl")
	n := fs.Int("case", -1, "case number")
	state := fs.String("state", "", "the case's state directory (throw-away)")
	poolDir := fs.String("pool", "", "the case's pool mount point (throw-away)")
	results := fs.String("results", "", "results file (JSON lines, appended)")
	fsName := fs.String("fs", "", "filesystem of the run")
	mountFailed := fs.String("mount-failed", "", "a filesystem of the case did not mount: record a FAIL with this message")
	timeout := fs.Duration("timeout", 2*time.Minute, "start-up timeout")
	verbose := fs.Bool("v", false, "log the agent to stderr")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := required(map[string]string{"harness": *dir, "record": *recPath, "plan": *planPath, "results": *results}); err != nil {
		return err
	}
	rec, err := check.ReadRecord(*recPath)
	if err != nil {
		return err
	}
	c, err := findCase(*planPath, *n)
	if err != nil {
		return err
	}
	res := &check.Result{Case: c.Case, Topology: c.Topology, FS: *fsName, States: c.States, Pair: c.Pair, CrashMark: c.CrashMark,
		Corruption: c.Corruption}
	if *mountFailed != "" {
		res.Mount = *mountFailed
		res.Classification = check.Classification{Verdict: check.VerdictFail, Failures: []string{"a filesystem did not mount: " + *mountFailed}}
	} else {
		if err := required(map[string]string{"state": *state, "pool": *poolDir}); err != nil {
			return err
		}
		f, err := harness.Load(*dir)
		if err != nil {
			return err
		}
		obs, err := replay.Observe(ctx, f, rec, replay.ObserveOptions{StateDir: *state, PoolDir: *poolDir,
			Corruption: jcorrupt.Shape(c.Corruption), CorruptSeed: c.CorruptSeed, Ledger: rec.Ledger(rec.Progress(c.CrashMark)), CrashMark: c.CrashMark,
			Timeout: *timeout, Log: logger(*verbose, stderr)})
		if err != nil {
			res.Observation = &check.Observation{Event: check.EventError, Error: err.Error()}
			res.Classification = check.ErrorClassification(err)
		} else {
			res.Observation = obs
			res.Classification = check.Classify(rec, c.CrashMark, c.Corruption, obs)
		}
	}
	f, err := os.OpenFile(*results, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) // #nosec G304 -- a results file named on the command line
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return check.WriteResult(f, res)
}

func cmdSummary(_ context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("summary", flag.ContinueOnError)
	fs.SetOutput(stderr)
	results := fs.String("results", "", "results file")
	minApplied := fs.Int("min-applied", 0, "fail (exit 4) when any corruption shape was applied fewer times than this")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := required(map[string]string{"results": *results}); err != nil {
		return err
	}
	f, err := os.Open(*results) // #nosec G304 -- a results file named on the command line
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	s, err := check.Summarize(f)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(s); err != nil {
		return err
	}
	switch {
	case s.Detected():
		return codedError{code: exitDetected, err: fmt.Errorf("%d results: %d FAIL, %d SILENT_WRONG, %d ERROR", s.Total,
			s.Verdicts[check.VerdictFail], s.Verdicts[check.VerdictSilentWrong], s.Verdicts[check.VerdictError])}
	case !s.Pass():
		return codedError{code: exitNotJudged, err: fmt.Errorf("%d results: %d ERROR, %d judged", s.Total, s.Verdicts[check.VerdictError],
			s.Verdicts[check.VerdictPass])}
	}
	shapes := make([]string, 0, len(jcorrupt.Shapes))
	for _, sh := range jcorrupt.Shapes {
		shapes = append(shapes, string(sh))
	}
	if short := s.ShortShapes(shapes, *minApplied); len(short) > 0 {
		return codedError{code: exitNotJudged, err: fmt.Errorf("corruption shapes applied fewer than %d times: %v (applied %v)", *minApplied, short, s.Applied)}
	}
	return nil
}
