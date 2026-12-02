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
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os/signal"
	"syscall"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/signer"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/pool"
)

const poolUsage = `usage: vrtg-agent pool <command> [flags]

Local storage pool administration (development builds only). Run as root on
the host: the command talks to the running agent over its admin socket, which
serves root only and audits every command with your login uid and session.

commands:
  register    --name <n> --path <mount point>
              register an empty, mounted XFS or ext4 filesystem as the pool n
  reregister  --name <n> --i-understand-ops-become-lost
              [--take-over-from-host <host> [--confirm-host-down]]
              [--no-marker --confirm-host-down] [--replaced-device]
              register the pool again after its identity changed or its marker
              became invalid; its open storage operations and bindings are held.
              A missing or invalid marker needs --no-marker and
              --confirm-host-down; a new filesystem UUID needs --replaced-device
  adopt       --name <n> --purge [--take-over-from-host <host> [--confirm-host-down]]
              re-attach a pool of a lost agent store: everything on it goes to
              the trash, binding by binding, only where no VM can be running
  ack-fault   --name <n>
              acknowledge a latched fsync fault after checking the pool
  resume-grow --vm-uid <uid> --binding <id>
              run a disk grow held for a retryable reason (an fsync fault, a
              pool that was not ready, a read that failed, a missing binding
              directory) again now, on a ready pool. It may end done, not
              performed, or held again, possibly for a hard reason when it finds
              new evidence. A grow held for any other reason, or of a frozen or
              retired enrolment, is refused: only a fenced Delete of the binding
              resolves it. A busy binding is refused too: try again
  status      show every configured pool's status

common flags:
  --socket <path>      the agent's admin socket (default ` + pool.DefaultAdminSocket + `)
  --agent-user <user>  the agent's user, a name or a uid (default ` + defaultAgentUser + `): the
                       command talks only to a socket served by that user
`

// defaultAgentUser is the agent's default user.
const defaultAgentUser = "virtrigaud-agent"

// poolTimeout bounds one command; a registration probes the filesystem and
// an adoption moves every entry of the pool.
const poolTimeout = 30 * time.Minute

// poolCommand runs "vrtg-agent pool ...".
func poolCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, poolUsage)
		return 2
	}
	cmd := args[0]
	fs := flag.NewFlagSet("pool "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	socket := fs.String("socket", pool.DefaultAdminSocket, "the agent's admin socket")
	agentUser := fs.String("agent-user", defaultAgentUser, "the agent's user, a name or a uid: the only server the command talks to")
	req := pool.AdminRequest{Command: cmd}
	switch cmd {
	case pool.CmdRegister:
		fs.StringVar(&req.Name, "name", "", "pool name")
		fs.StringVar(&req.Path, "path", "", "pool mount point")
	case pool.CmdReregister:
		fs.StringVar(&req.Name, "name", "", "pool name")
		fs.BoolVar(&req.ConfirmOpsLost, "i-understand-ops-become-lost", false, "acknowledge that open storage operations become lost")
		fs.StringVar(&req.TakeOverFromHost, "take-over-from-host", "", "the other host the marker names")
		fs.BoolVar(&req.ConfirmHostDown, "confirm-host-down", false, "confirm that the other host (or, with --no-marker, any other host) is down")
		fs.BoolVar(&req.NoMarker, "no-marker", false, "acknowledge that the pool's marker is missing or invalid")
		fs.BoolVar(&req.ReplacedDevice, "replaced-device", false, "acknowledge that the filesystem UUID changed because the device or filesystem was replaced")
	case pool.CmdAdopt:
		fs.StringVar(&req.Name, "name", "", "pool name")
		fs.BoolVar(&req.Purge, "purge", false, "acknowledge that the pool's content goes to the trash")
		fs.StringVar(&req.TakeOverFromHost, "take-over-from-host", "", "the other host the marker names")
		fs.BoolVar(&req.ConfirmHostDown, "confirm-host-down", false, "confirm that the other host is down")
	case pool.CmdAckFault:
		fs.StringVar(&req.Name, "name", "", "pool name")
	case pool.CmdResumeGrow:
		fs.StringVar(&req.VMUID, "vm-uid", "", "the VM uid of the binding")
		fs.StringVar(&req.BindingID, "binding", "", "the binding id (32 lower-case hex digits)")
	case pool.CmdStatus:
	case "help", "-h", "--help":
		_, _ = fmt.Fprint(stdout, poolUsage)
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "unknown pool command %q\n%s", cmd, poolUsage)
		return 2
	}
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintf(stderr, "unexpected arguments: %v\n", fs.Args())
		return 2
	}
	switch {
	case cmd == pool.CmdResumeGrow && (req.VMUID == "" || req.BindingID == ""):
		_, _ = fmt.Fprintln(stderr, "--vm-uid and --binding are required")
		return 2
	case cmd != pool.CmdStatus && cmd != pool.CmdResumeGrow && req.Name == "":
		_, _ = fmt.Fprintln(stderr, "--name is required")
		return 2
	}
	if cmd == pool.CmdRegister && req.Path == "" {
		_, _ = fmt.Fprintln(stderr, "--path is required")
		return 2
	}
	if req.ConfirmHostDown && req.TakeOverFromHost == "" && !req.NoMarker {
		_, _ = fmt.Fprintln(stderr, "--confirm-host-down needs --take-over-from-host or --no-marker")
		return 2
	}
	agentUID, err := signer.ResolveUID(*agentUser)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "vrtg-agent pool %s: %v\n", cmd, err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, poolTimeout)
	defer cancel()
	resp, err := pool.CallAdmin(ctx, *socket, req, agentUID)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "vrtg-agent pool %s: %v\n", cmd, err)
		return 1
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(resp)
	if !resp.OK {
		_, _ = fmt.Fprintf(stderr, "vrtg-agent pool %s: %s\n", cmd, resp.Error)
		return 1
	}
	return 0
}
