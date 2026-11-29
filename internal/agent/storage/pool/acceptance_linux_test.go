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

package pool

import (
	"context"
	"encoding/json"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
)

// TestPoolAcceptance is the agent side of the pool acceptance run on real
// block devices and filesystems. It does nothing unless POOL_ACCEPT_PHASE is
// set, and it is meant to run inside a disposable guest, driven by
// hack/pool-acceptance.sh, which builds the device stacks (LVM, dm-crypt,
// loop devices and partitions, snapshots), mounts them and checks the
// results. The identity probe reads the guest's real sysfs, udev database
// and mount table.
//
// Environment:
//
//	POOL_ACCEPT_PHASE    register | status | bump | reregister | adopt | ack |
//	                     serve | call | hold-lock
//	POOL_ACCEPT_STATE    the agent store's directory (kept across phases)
//	POOL_ACCEPT_NAME     pool name
//	POOL_ACCEPT_POOL     pool mount point
//	POOL_ACCEPT_HOST     enrolled host identity (default host-accept)
//	POOL_ACCEPT_PROFILE  standard | regulated
//	POOL_ACCEPT_EXPECT   ok, or REASON or REASON:detail (status: a reason)
//	POOL_ACCEPT_REFLINK  true | false: expected reflink probe (register)
//	POOL_ACCEPT_QUOTA    true | false: expected project-quota probe (register)
//	POOL_ACCEPT_KIND     expected device identity kind (register)
//	POOL_ACCEPT_TAKEOVER host to take over from (reregister, adopt)
//	POOL_ACCEPT_SCOPE    cgroup v2 VM scope directory (adopt)
//	POOL_ACCEPT_SKIPPED  expected number of skipped bindings (adopt)
//	POOL_ACCEPT_SOCKET   admin socket path (serve, call)
//	POOL_ACCEPT_AUDIT    file the server appends audit events to (serve)
//	POOL_ACCEPT_COMMAND  admin command (call)
//	POOL_ACCEPT_AGENT_UID the uid the admin socket's server must run as (call)
//	POOL_ACCEPT_FILE     file to hold an OFD lock on until killed (hold-lock)
func TestPoolAcceptance(t *testing.T) {
	phase := os.Getenv("POOL_ACCEPT_PHASE")
	if phase == "" {
		t.Skip("POOL_ACCEPT_PHASE is not set: this test runs only in the acceptance guest")
	}
	ctx := context.Background()
	env := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return def
	}
	switch phase {
	case "hold-lock":
		fd, err := unix.Open(env("POOL_ACCEPT_FILE", ""), unix.O_RDONLY|unix.O_CLOEXEC, 0)
		require.NoError(t, err)
		lk := unix.Flock_t{Type: unix.F_RDLCK}
		require.NoError(t, unix.FcntlFlock(uintptr(fd), unix.F_OFD_SETLK, &lk))
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
		<-sig
		return
	case "call":
		agentUID, err := strconv.ParseUint(env("POOL_ACCEPT_AGENT_UID", ""), 10, 32)
		require.NoError(t, err, "POOL_ACCEPT_AGENT_UID")
		resp, err := CallAdmin(ctx, env("POOL_ACCEPT_SOCKET", ""), AdminRequest{Command: env("POOL_ACCEPT_COMMAND", CmdStatus), Name: env("POOL_ACCEPT_NAME", "")}, uint32(agentUID))
		if env("POOL_ACCEPT_EXPECT", "ok") == "error" {
			require.ErrorIs(t, err, ErrNotAgent)
			return
		}
		require.NoError(t, err)
		out, _ := json.Marshal(resp)
		t.Logf("response: %s", out)
		accExpect(t, env("POOL_ACCEPT_EXPECT", "ok"), resp.OK, resp.Reason, "")
		return
	}

	st, err := opstore.Open(ctx, opstore.Options{Journal: storage.JournalOptions(journal.Options{Dir: env("POOL_ACCEPT_STATE", ""), OpenTimeout: 5 * time.Second}),
		Executor: nopExec{}})
	require.NoError(t, err)
	defer func() { _ = st.Close() }()
	require.NoError(t, st.EstablishContinuity(ctx))
	_, err = st.Recover(ctx)
	require.NoError(t, err)
	host := env("POOL_ACCEPT_HOST", "host-accept")
	enrolled := false
	require.NoError(t, st.Journal().View(ctx, func(tx *journal.Tx) error {
		_, _, enrolled, err = opstore.ActiveEnrolmentTx(tx)
		return err
	}))
	if !enrolled {
		require.NoError(t, st.Enrol(ctx, opstore.Enrolment{HostID: "host-accept", ID: rid(), ProviderUID: "accept", InstallID: rid(), StartEpoch: 2}))
	}
	name := env("POOL_ACCEPT_NAME", "pool-accept")
	o := Options{Journal: st.Journal(), Pools: []Config{{Name: name, Path: env("POOL_ACCEPT_POOL", "")}}, Profile: Profile(env("POOL_ACCEPT_PROFILE", "standard")),
		HostID: func(context.Context) (string, error) { return host, nil }, Log: logr.Discard(),
		Audit: func(ev AuditEvent) {
			b, _ := json.Marshal(ev)
			t.Logf("audit: %s", b)
			if p := os.Getenv("POOL_ACCEPT_AUDIT"); p != "" {
				f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
				if err == nil {
					_, _ = f.Write(append(b, '\n'))
					_ = f.Close()
				}
			}
		}}
	if scope := os.Getenv("POOL_ACCEPT_SCOPE"); scope != "" {
		o.Evidence = CgroupScope{Path: scope}
	}
	m, err := Open(ctx, o)
	require.NoError(t, err)
	defer m.Close()
	m.RecoveryDone()
	status := func() Status {
		s, ok := m.PoolStatus(name)
		require.True(t, ok)
		b, _ := json.Marshal(s)
		t.Logf("status: %s", b)
		return s
	}
	peer := &Peer{UID: 0, PID: int32(os.Getpid()), AdvisoryLoginUID: "acceptance", AdvisorySessionID: "acceptance"} // #nosec G115 -- pid fits
	to := TakeOver{FromHost: os.Getenv("POOL_ACCEPT_TAKEOVER"), ConfirmHostDown: os.Getenv("POOL_ACCEPT_TAKEOVER") != ""}
	expect := env("POOL_ACCEPT_EXPECT", "ok")

	switch phase {
	case "register":
		err := m.Register(ctx, peer, name, env("POOL_ACCEPT_POOL", ""))
		accExpectErr(t, expect, err)
		if err != nil {
			return
		}
		s := status()
		rec, _, rerr := m.readRecord(ctx, name)
		require.NoError(t, rerr)
		t.Logf("device %s:%s, chain %v", rec.GetDevice().GetKind(), rec.GetDevice().GetId(), rec.GetDeviceChain())
		if v := os.Getenv("POOL_ACCEPT_REFLINK"); v != "" {
			require.Equal(t, v == "true", s.Reflink, "reflink")
		}
		if v := os.Getenv("POOL_ACCEPT_QUOTA"); v != "" {
			require.Equal(t, v == "true", s.Quota, "project quota")
		}
		if v := os.Getenv("POOL_ACCEPT_KIND"); v != "" {
			require.Equal(t, v, rec.GetDevice().GetKind(), "device identity kind")
		}
		require.Equal(t, ReasonReady, s.Reason)
	case "status":
		s := status()
		require.Equal(t, Reason(expect), s.Reason, s.Detail)
	case "bump":
		ref := opstore.OpRef{EnrolmentID: rid(), OpID: rid()}
		_, err := st.Journal().Update(ctx, func(tx *journal.Tx) error {
			return storage.PutOp(tx, ref, 1, &pb.StorageOp{Kind: pb.StorageOpKind_STORAGE_OP_KIND_CREATE, Pool: name, VmUid: "vm-accept",
				BindingId: rid(), SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_PUBLISHED, LastSeq: tx.Seq()})
		})
		require.NoError(t, err)
		before := status().EpochHW
		e, err := m.Bump(ctx, name, BumpRequest{Ref: ref, Step: 1})
		accExpectErr(t, expect, err)
		if err == nil {
			require.Equal(t, before+1, e)
		}
	case "reregister":
		accExpectErr(t, expect, m.Reregister(ctx, peer, name, ReregisterOptions{ConfirmOpsLost: true, TakeOver: to}))
		status()
	case "adopt":
		rep, err := m.Adopt(ctx, peer, name, true, to)
		b, _ := json.Marshal(rep)
		t.Logf("adopt: %s", b)
		accExpectErr(t, expect, err)
		if v := os.Getenv("POOL_ACCEPT_SKIPPED"); v != "" {
			require.Equal(t, v, strconv.Itoa(len(rep.Skipped)), "skipped bindings")
		}
		status()
	case "ack":
		accExpectErr(t, expect, m.AckFault(ctx, peer, name))
		status()
	case "serve":
		srv, err := m.ListenAdmin(env("POOL_ACCEPT_SOCKET", ""))
		require.NoError(t, err)
		sctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		require.NoError(t, srv.Serve(sctx))
	default:
		t.Fatalf("unknown POOL_ACCEPT_PHASE %q", phase)
	}
}

// accExpect checks an outcome against "ok", "REASON" or "REASON:detail".
func accExpect(t *testing.T, expect string, ok bool, reason Reason, detail string) {
	t.Helper()
	if expect == "ok" {
		require.True(t, ok, "expected success, got %s %s", reason, detail)
		return
	}
	require.False(t, ok, "expected %s, got success", expect)
	r, d, hasDetail := strings.Cut(expect, ":")
	require.Equal(t, Reason(r), reason, detail)
	if hasDetail {
		require.Equal(t, d, detail)
	}
}

func accExpectErr(t *testing.T, expect string, err error) {
	t.Helper()
	var re *RefusedError
	detail := ""
	if err != nil {
		require.ErrorAs(t, err, &re, "%v", err)
		detail = re.Detail
	}
	accExpect(t, expect, err == nil, ReasonOf(err), detail)
}
