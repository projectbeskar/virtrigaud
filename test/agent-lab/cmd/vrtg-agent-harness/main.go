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

// Command vrtg-agent-harness is the attestation harness of the per-host
// agent (package harness): it lets a development build of the agent start
// and reach ready with no manager and no Provider, for power-loss replay
// tests. It is test tooling, built only with the virtrigaud_dev tag and never
// part of a release; every key it writes is a lab key.
//
//	vrtg-agent-harness init   <dir> [-host NAME] [-v]
//	vrtg-agent-harness run    <dir> [-state DIR] [-pool DIR] [-listen ADDR]
//	                          [-ledger own|pristine|FILE] [-no-attest] [-keep]
//	                          [-timeout D] [-v]
//	vrtg-agent-harness serve  <dir> -addr HOST:PORT [-ledger own|pristine|FILE]
//	                          [-every D] [-once] [-timeout D]
//	vrtg-agent-harness status <dir> -addr HOST:PORT
//
// Every command prints one JSON object per line on standard output (the
// harness.Event of each step); -v writes the agent's log to standard error.
// See test/agent-lab/harness/README.md for the interface and exit codes.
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
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"

	"github.com/projectbeskar/virtrigaud/test/agent-lab/harness"
)

// Exit codes.
const (
	// exitOK: the agent reached READY (init, run, serve, status).
	exitOK = 0
	// exitError: the harness failed (an I/O error, an answer that did not
	// verify, a timeout).
	exitError = 1
	// exitUsage: bad arguments.
	exitUsage = 2
	// exitNotReady: the agent reached a final state other than READY:
	// QUARANTINED, or still UNATTESTED after an attestation it did not
	// apply.
	exitNotReady = 3
	// exitRefused: the agent refused to start.
	exitRefused = 4
)

// Ledger choices of -ledger.
const (
	ledgerOwn      = "own"
	ledgerPristine = "pristine"
)

// usage is the command's usage.
const usage = `usage: vrtg-agent-harness <command> <dir> [flags]

commands:
  init   <dir>   create the fixture and the pristine enrolled state under dir
  run    <dir>   start the agent in process on a state directory and attest it
  serve  <dir>   attest an agent started elsewhere (-addr) and report its state
  status <dir>   print the agent's signed state (-addr)
`

func main() {
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

// realMain dispatches a subcommand.
func realMain(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return exitUsage
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	out := &printer{w: stdout}
	switch args[0] {
	case "init":
		return initCommand(ctx, args[1:], out, stderr)
	case "run":
		return runCommand(ctx, args[1:], out, stderr)
	case "serve":
		return serveCommand(ctx, args[1:], out, stderr)
	case "status":
		return statusCommand(ctx, args[1:], out, stderr)
	case "help", "-h", "--help":
		_, _ = fmt.Fprint(stdout, usage)
		return exitOK
	}
	_, _ = fmt.Fprintf(stderr, "unknown command %q\n%s", args[0], usage)
	return exitUsage
}

// printer writes events as JSON lines.
type printer struct{ w io.Writer }

// emit writes ev as one JSON line.
func (p *printer) emit(ev harness.Event) {
	line, err := json.Marshal(ev)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintln(p.w, string(line))
}

// parse parses a subcommand's arguments: the harness directory first, then
// the flags.
func parse(fs *flag.FlagSet, args []string, stderr io.Writer) (string, bool) {
	fs.SetOutput(stderr)
	if len(args) == 0 || len(args[0]) == 0 || args[0][0] == '-' {
		_, _ = fmt.Fprintf(stderr, "%s: the harness directory is required as the first argument\n", fs.Name())
		return "", false
	}
	if err := fs.Parse(args[1:]); err != nil {
		return "", false
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintf(stderr, "%s: unexpected arguments %v\n", fs.Name(), fs.Args())
		return "", false
	}
	return args[0], true
}

// logger is the agent's logger: standard error with -v, discarded otherwise.
func logger(verbose bool, stderr io.Writer) logr.Logger {
	if !verbose {
		return logr.Discard()
	}
	return funcr.New(func(prefix, args string) { _, _ = fmt.Fprintln(stderr, prefix, args) }, funcr.Options{})
}

// fail reports err as an event and returns exitError.
func fail(out *printer, kind string, err error) int {
	out.emit(harness.Event{Event: kind, Error: err.Error()})
	return exitError
}

// initCommand creates a harness directory.
func initCommand(ctx context.Context, args []string, out *printer, stderr io.Writer) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	host := fs.String("host", "", "the host's name in its URI identity (default host-a)")
	verbose := fs.Bool("v", false, "write the agent's log to standard error")
	dir, ok := parse(fs, args, stderr)
	if !ok {
		return exitUsage
	}
	f, err := harness.Init(ctx, dir, harness.InitOptions{Host: *host, Log: logger(*verbose, stderr)})
	if err != nil {
		return fail(out, harness.EventRefused, err)
	}
	out.emit(harness.Event{Event: eventInitialised, State: harness.StateReady, Position: f.Manifest.Pristine})
	return exitOK
}

// eventInitialised is init's final event.
const eventInitialised = "initialised"

// ledgerOf resolves -ledger: nil for the store's own position.
func ledgerOf(f *harness.Fixture, choice string) (*harness.Position, error) {
	switch choice {
	case ledgerOwn, "":
		return nil, nil
	case ledgerPristine:
		if f.Manifest.Pristine == nil {
			return nil, errors.New("the harness manifest records no pristine position")
		}
		return f.Manifest.Pristine, nil
	}
	return harness.ReadPosition(choice)
}

// exitFor is the exit code of a final event.
func exitFor(ev harness.Event) int {
	switch {
	case ev.Event == harness.EventRefused:
		return exitRefused
	case ev.Error != "" || ev.Event == harness.EventTimeout || ev.Event == harness.EventUnreachable:
		return exitError
	case ev.State == harness.StateReady:
		return exitOK
	}
	return exitNotReady
}

// runCommand starts the agent in process and drives its start-up.
func runCommand(ctx context.Context, args []string, out *printer, stderr io.Writer) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	state := fs.String("state", "", "the agent's state directory (default: the pristine state under dir)")
	pool := fs.String("pool", "", "the storage pool's directory (default: the pristine pool under dir)")
	listen := fs.String("listen", "", "the agent's listen address (default: a free loopback port)")
	ledger := fs.String("ledger", ledgerOwn, "the attestation's ledger position: own, pristine or a position file")
	noAttest := fs.Bool("no-attest", false, "leave the agent awaiting its attestation")
	keep := fs.Bool("keep", false, "keep the agent running after its start-up until SIGTERM or SIGINT")
	timeout := fs.Duration("timeout", harness.DefaultStartTimeout, "how long to wait for the end of the start-up")
	verbose := fs.Bool("v", false, "write the agent's log to standard error")
	dir, ok := parse(fs, args, stderr)
	if !ok {
		return exitUsage
	}
	f, err := harness.Load(dir)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "run:", err)
		return exitUsage
	}
	at, err := ledgerOf(f, *ledger)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "run:", err)
		return exitUsage
	}
	p, err := harness.NewProvider(f, harness.ProviderOptions{})
	if err != nil {
		return fail(out, harness.EventRefused, err)
	}
	a, ev, err := harness.RunToStart(ctx, p, harness.AgentOptions{StateDir: *state, PoolDir: *pool, ListenAddress: *listen,
		Log: logger(*verbose, stderr)}, harness.RunOptions{NoAttest: *noAttest, Attest: harness.AttestOptions{Ledger: at},
		Timeout: *timeout, Emit: out.emit})
	if err != nil {
		if a == nil && ev.Event == "" {
			return fail(out, harness.EventRefused, err)
		}
		return exitError
	}
	code := exitFor(ev)
	if *noAttest && ev.Event == harness.EventAwaiting {
		code = exitOK
	}
	if *keep {
		<-ctx.Done()
	}
	stopErr := a.Stop()
	if ev.Event != harness.EventRefused {
		stopped := harness.Event{Event: harness.EventStopped, Addr: a.Addr()}
		if stopErr != nil {
			stopped.Error = stopErr.Error()
			code = exitError
		}
		out.emit(stopped)
	}
	return code
}

// serveCommand attests an agent started elsewhere.
func serveCommand(ctx context.Context, args []string, out *printer, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := fs.String("addr", "", "the agent's address (required)")
	ledger := fs.String("ledger", ledgerOwn, "the attestations' ledger position: own, pristine or a position file")
	every := fs.Duration("every", harness.DefaultServeEvery, "how often to ask the agent")
	once := fs.Bool("once", false, "exit at the first final event (ready, quarantined, an attestation not applied)")
	timeout := fs.Duration("timeout", 0, "exit after this long (0: until SIGTERM or SIGINT)")
	dir, ok := parse(fs, args, stderr)
	if !ok {
		return exitUsage
	}
	if *addr == "" {
		_, _ = fmt.Fprintln(stderr, "serve: -addr is required")
		return exitUsage
	}
	f, err := harness.Load(dir)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "serve:", err)
		return exitUsage
	}
	at, err := ledgerOf(f, *ledger)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "serve:", err)
		return exitUsage
	}
	p, err := harness.NewProvider(f, harness.ProviderOptions{})
	if err != nil {
		return fail(out, harness.EventUnreachable, err)
	}
	if *timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *timeout)
		defer cancel()
	}
	ev, err := p.Serve(ctx, *addr, harness.ServeOptions{Every: *every, Ledger: at, Once: *once}, out.emit)
	if err != nil {
		return fail(out, harness.EventUnreachable, err)
	}
	if *once && ctx.Err() != nil {
		return fail(out, harness.EventTimeout, errors.New("no final event before the timeout"))
	}
	return exitFor(ev)
}

// statusCommand prints the agent's signed state.
func statusCommand(ctx context.Context, args []string, out *printer, stderr io.Writer) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	addr := fs.String("addr", "", "the agent's address (required)")
	timeout := fs.Duration("timeout", 30*time.Second, "call timeout")
	dir, ok := parse(fs, args, stderr)
	if !ok {
		return exitUsage
	}
	if *addr == "" {
		_, _ = fmt.Fprintln(stderr, "status: -addr is required")
		return exitUsage
	}
	f, err := harness.Load(dir)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "status:", err)
		return exitUsage
	}
	p, err := harness.NewProvider(f, harness.ProviderOptions{})
	if err != nil {
		return fail(out, harness.EventUnreachable, err)
	}
	cc, err := p.Dial(*addr)
	if err != nil {
		return fail(out, harness.EventUnreachable, err)
	}
	defer func() { _ = cc.Close() }()
	cctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	obs, err := p.Hello(cctx, cc)
	if err != nil {
		return fail(out, harness.EventUnreachable, err)
	}
	ev := harness.Event{Event: harness.EventObserved, State: obs.State, Reason: obs.Reason, Position: obs.Position}
	out.emit(ev)
	return exitFor(ev)
}
