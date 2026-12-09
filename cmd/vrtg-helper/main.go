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

// Command vrtg-helper is a privileged host helper of the VirtRigaud per-host
// agent (development builds only; a release build refuses every command).
// One binary serves three roles, each from its own systemd unit and socket:
// scope (the VM scope, the only role that talks to systemd), vmm (leaf
// cgroups, kills, workload slots and spawns) and fs (project quotas and
// labels). The agent, which holds no privilege, asks a helper over a local
// SOCK_SEQPACKET socket; the helper authenticates the agent and audits every
// request.
//
// This version answers IDENTIFY in every role, the filesystem verbs
// (project quotas and labels) in the fs role, the scope role's VM scope
// verbs and the vmm role's leaf, kill, scan, slot, spawn and wait verbs.
//
// The vmm role starts workloads only through the launcher whose SHA-256
// the build embeds (-ldflags "-X main.launcherSHA256=<hex>", set by
// hack/helper-nocgo.sh from bin/vrtg-launcher); a build without it answers
// every SPAWN LAUNCHER_UNVERIFIED. When its own binary or the launcher
// changes on disk, the vmm role drains and exits with status 3, and
// systemd starts the new binary.
//
// Commands:
//
//	serve --role=scope|vmm|fs [--config=PATH]
//	          serve the role on the socket systemd passes
//	          (vrtg-helper-<role>.socket); exits 2 on a configuration or
//	          privilege error, which the unit does not restart
//	anchor    the VM scope's anchor, started by the scope role only: it
//	          holds the scope while its lifeline (descriptor 3) says so
//	version   print the version
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/anchor"
	hsconfig "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/server"
	"github.com/projectbeskar/virtrigaud/internal/version"
)

const usage = `usage: vrtg-helper <command> [flags]

commands:
  serve --role=scope|vmm|fs [--config=PATH]   serve a host helper role (systemd socket activation)
  anchor                                     the VM scope's anchor (started by the scope role only)
  version                                    print the version
`

// Exit statuses.
const (
	exitOK = 0
	// exitFailure: a runtime failure; systemd restarts the helper.
	exitFailure = 1
	// exitConfig: a configuration or privilege error; the unit does not
	// restart it (RestartPreventExitStatus=2).
	exitConfig = 2
	// exitRestart: the vmm role's binary or launcher changed on disk; the
	// unit restarts it (Restart=always) with the new binary.
	exitRestart = 3
)

// launcherSHA256 is the launcher's SHA-256 in hex, set at build time
// (-ldflags -X); empty in a build without the launcher.
var launcherSHA256 string

// launcherPin decodes the embedded launcher digest (nil when absent or
// malformed: the vmm role then verifies no launcher).
func launcherPin(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != sha256.Size {
		return nil
	}
	return b
}

func main() {
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

// realMain runs a command and returns the exit status.
func realMain(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return exitConfig
	}
	switch args[0] {
	case "serve":
		return serveCommand(args[1:], stderr, newLogger(stderr))
	case anchor.Command:
		return anchorCommand(args[1:], stderr)
	case "version":
		_, _ = fmt.Fprintln(stdout, version.String())
		return exitOK
	case "help", "-h", "--help":
		_, _ = fmt.Fprint(stdout, usage)
		return exitOK
	}
	_, _ = fmt.Fprintf(stderr, "unknown command %q\n%s", args[0], usage)
	return exitConfig
}

// serveCommand loads the configuration, checks the helper's privileges for
// its role, and serves until SIGTERM or SIGINT.
func serveCommand(args []string, stderr io.Writer, log logr.Logger) int {
	// Before anything else: bound the runtime's threads, whatever the
	// environment says (see server.MaxProcs).
	limitRuntime(server.MaxProcs)
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	roleName := fs.String("role", "", "the helper role: scope, vmm or fs")
	cfgPath := fs.String("config", "", "the helper configuration (default: "+hsconfig.EtcPath+", else "+hsconfig.ImagePath+")")
	if err := fs.Parse(args); err != nil {
		return exitConfig
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintf(stderr, "unexpected arguments %v\n", fs.Args())
		return exitConfig
	}
	r := role.Parse(*roleName)
	if r == role.Unknown {
		_, _ = fmt.Fprintf(stderr, "--role=%q is not scope, vmm or fs\n", *roleName)
		return exitConfig
	}
	// A build with cgo cannot clear the effective capability set on every
	// thread: refuse before anything else (build with make build-helper).
	if server.CgoEnabled {
		_, _ = fmt.Fprintln(stderr, "vrtg-helper was built with cgo; build it with CGO_ENABLED=0 (make build-helper)")
		return exitConfig
	}
	probe := hostcheck.System{}
	path := *cfgPath
	if path == "" {
		var err error
		if path, err = hsconfig.Find(probe, hsconfig.DefaultPaths); err != nil {
			log.Error(err, "no helper configuration", "role", r.String())
			return exitConfig
		}
	}
	cfg, err := hsconfig.Load(probe, path)
	if err != nil {
		log.Error(err, "helper configuration refused", "role", r.String())
		return exitConfig
	}
	st, err := server.SelfCheck(r, server.DefaultSelfCheckOps())
	if err != nil {
		log.Error(err, "the helper's privileges are not its role's", "role", r.String(),
			"bounding", fmt.Sprintf("%#x", st.Bnd), "permitted", fmt.Sprintf("%#x", st.Prm),
			"inheritable", fmt.Sprintf("%#x", st.Inh), "ambient", fmt.Sprintf("%#x", st.Amb),
			"effective", fmt.Sprintf("%#x", st.Eff), "securebits", st.Securebits)
		return exitConfig
	}
	ln, err := server.ListenerFromEnv()
	if err != nil {
		log.Error(err, "no listening socket from systemd", "role", r.String())
		return exitConfig
	}
	o := server.Options{
		Role: r, Config: cfg, Listener: ln, Log: log, Version: version.String(), IdleExit: role.IdleExit(r), MaxLifetime: role.MaxLifetime(r),
		SeccompFilters: uint32(max(st.SeccompFilters, 0)), // #nosec G115 -- a small non-negative count
	}
	// Only the scope role ever talks to systemd; only the vmm role touches
	// leaves.
	switch r {
	case role.Scope:
		o.Scope = server.DefaultScopeOptions(cfg)
	case role.VMM:
		pin := launcherPin(launcherSHA256)
		o.VMM = &server.VMMOptions{LauncherSHA256: pin}
		if err := server.VerifyLauncher(server.LauncherPath, pin); err != nil {
			log.Info("the launcher does not verify; every SPAWN is refused until it does", "role", r.String(), "cause", err.Error())
		}
	}
	s, err := server.New(o)
	if err != nil {
		_ = ln.Close()
		log.Error(err, "cannot start the helper server", "role", r.String())
		return exitConfig
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return serveExit(s.Serve(ctx), r, log)
}

// serveExit maps Serve's result to the exit status.
func serveExit(err error, r role.Role, log logr.Logger) int {
	switch {
	case err == nil || errors.Is(err, context.Canceled):
		return exitOK
	case errors.Is(err, server.ErrRestart):
		log.Info("exiting for a restart with the new binary", "role", r.String())
		return exitRestart
	}
	log.Error(err, "the helper server failed", "role", r.String())
	return exitFailure
}

// anchorCommand runs the VM scope's anchor. It takes no argument and no
// input but its lifeline; it refuses to run as root.
func anchorCommand(args []string, stderr io.Writer) int {
	if len(args) != 0 {
		_, _ = fmt.Fprintln(stderr, "anchor takes no argument")
		return anchor.ExitRefused
	}
	limitRuntime(anchorMaxProcs)
	lifeline, err := anchor.Lifeline()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return anchor.ExitRefused
	}
	return anchor.Run(lifeline, anchor.RunOptions{})
}

// anchorMaxProcs is the anchor's GOMAXPROCS: it only reads one byte and
// sleeps.
const anchorMaxProcs = 1

// limitRuntime sets GOMAXPROCS to n. An explicit setting also stops the
// runtime from raising it later from the CPU count or quota.
func limitRuntime(n int) { runtime.GOMAXPROCS(n) }

// newLogger returns a structured JSON logger on w, for the system journal.
func newLogger(w io.Writer) logr.Logger {
	return logr.FromSlogHandler(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo}))
}
