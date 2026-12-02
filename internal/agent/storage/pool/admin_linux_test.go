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
	"encoding/hex"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// selfUID is this process's uid: the test serves the admin socket itself.
func selfUID() uint32 { return uint32(os.Getuid()) } // #nosec G115 -- a uid is 32 bits

// serve starts the admin server of h's manager on a socket in a fresh
// directory, serving uid.
func serve(t *testing.T, h *hx, uid uint32) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700)) // the test umask may leave it group-writable
	sock := filepath.Join(dir, "admin.sock")
	srv, err := h.m.ListenAdmin(sock)
	require.NoError(t, err)
	srv.requiredUID = uid
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
		_ = srv.Close()
	})
	return sock
}

// procFixture gives this process a login uid and session in h's /proc
// fixture (the peer of the admin socket is the test process itself).
func procFixture(t *testing.T, h *hx) {
	t.Helper()
	d := filepath.Join(h.sys.paths.Proc, strconv.Itoa(os.Getpid()))
	require.NoError(t, os.MkdirAll(d, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(d, "loginuid"), []byte("1000\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(d, "sessionid"), []byte("42\n"), 0o644))
}

// The admin socket serves root only: any other peer is refused and audited
// with its uid, login uid and session (guard pool-admin-root-only).
func TestAdminSocketServesRootOnly(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("runs as root: the refusal of a non-root peer cannot be shown")
	}
	h := newHx(t)
	procFixture(t, h)
	sock := serve(t, h, 0)
	fi, err := os.Stat(sock)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm(), "the socket is mode 0600")
	resp, err := CallAdmin(context.Background(), sock, AdminRequest{Command: CmdRegister, Name: testPool, Path: h.dir}, selfUID())
	require.NoError(t, err)
	assert.False(t, resp.OK)
	assert.Equal(t, ReasonRefused, resp.Reason)
	assert.Contains(t, resp.Error, "root only")
	assert.Equal(t, ReasonNotRegistered, h.status().Reason, "nothing ran")
	evs := h.auditEvents()
	require.NotEmpty(t, evs)
	last := evs[len(evs)-1]
	assert.Equal(t, resultRefused, last.Result)
	require.NotNil(t, last.Peer)
	assert.Equal(t, int32(os.Getuid()), last.Peer.UID) // #nosec G115 -- test uid
	assert.Equal(t, "1000", last.Peer.AdvisoryLoginUID)
	assert.Equal(t, "42", last.Peer.AdvisorySessionID)
	t.Logf("pid verified through a pidfd: %t", last.Peer.PIDVerified)
}

// The admin commands over the socket, with the peer audited.
func TestAdminSocketCommands(t *testing.T) {
	h := newHx(t)
	procFixture(t, h)
	sock := serve(t, h, uint32(os.Getuid())) // #nosec G115 -- test uid
	ctx := context.Background()

	resp, err := CallAdmin(ctx, sock, AdminRequest{Command: CmdStatus}, selfUID())
	require.NoError(t, err)
	require.True(t, resp.OK)
	require.Len(t, resp.Status, 1)
	assert.Equal(t, ReasonNotRegistered, resp.Status[0].Reason)

	resp, err = CallAdmin(ctx, sock, AdminRequest{Command: CmdRegister, Name: testPool, Path: h.dir}, selfUID())
	require.NoError(t, err)
	require.True(t, resp.OK, resp.Error)
	assert.Equal(t, ReasonRecovering, resp.Status[0].Reason)
	var reg *AuditEvent
	for _, ev := range h.auditEvents() {
		if ev.Event == CmdRegister {
			reg = &ev
		}
	}
	require.NotNil(t, reg)
	assert.Equal(t, "1000", reg.Peer.AdvisoryLoginUID, "the command is audited with the human behind it")

	resp, err = CallAdmin(ctx, sock, AdminRequest{Command: CmdReregister, Name: testPool}, selfUID())
	require.NoError(t, err)
	assert.False(t, resp.OK)
	assert.Equal(t, ReasonRefused, resp.Reason)

	resp, err = CallAdmin(ctx, sock, AdminRequest{Command: CmdAckFault, Name: testPool}, selfUID())
	require.NoError(t, err)
	assert.False(t, resp.OK)

	resp, err = CallAdmin(ctx, sock, AdminRequest{Command: CmdAdopt, Name: testPool, Purge: true}, selfUID())
	require.NoError(t, err)
	assert.False(t, resp.OK)
	assert.NotNil(t, resp.Adopt)

	resp, err = CallAdmin(ctx, sock, AdminRequest{Command: "format"}, selfUID())
	require.NoError(t, err)
	assert.False(t, resp.OK)
	assert.Contains(t, resp.Error, "unknown command")

	c, err := net.Dial("unix", sock)
	require.NoError(t, err)
	_, _ = c.Write([]byte(`{"command":"status","extra":1}`))
	uc, ok := c.(*net.UnixConn)
	require.True(t, ok)
	_ = uc.CloseWrite()
	b := make([]byte, 4096)
	n, _ := c.Read(b)
	_ = c.Close()
	assert.Contains(t, string(b[:n]), "malformed request")
}

// The client talks only to a socket served by the agent's user (guard
// pool-admin-server-peer).
func TestCallAdminChecksTheServer(t *testing.T) {
	h := newHx(t)
	sock := serve(t, h, selfUID())
	_, err := CallAdmin(context.Background(), sock, AdminRequest{Command: CmdStatus}, selfUID()+1)
	require.ErrorIs(t, err, ErrNotAgent)
	evs := h.auditEvents()
	for _, ev := range evs {
		assert.NotEqual(t, CmdStatus, ev.Event, "the command was not sent")
	}
}

// The socket is created mode 0600 under a restrictive umask, in a directory
// owned by the agent's user or root that no group or other can write (guard
// pool-admin-socket-dir).
func TestListenAdminDirectory(t *testing.T) {
	h := newHx(t)
	open := t.TempDir()
	require.NoError(t, os.Chmod(open, 0o777))
	_, err := h.m.ListenAdmin(filepath.Join(open, "admin.sock"))
	assert.Error(t, err, "a world-writable directory is refused")
	require.NoError(t, os.Chmod(open, 0o770))
	_, err = h.m.ListenAdmin(filepath.Join(open, "admin.sock"))
	assert.Error(t, err, "a group-writable directory is refused")
	require.NoError(t, os.Chmod(open, 0o750))
	h.m.agentUID = os.Geteuid() + 1
	_, err = h.m.ListenAdmin(filepath.Join(open, "admin.sock"))
	assert.Error(t, err, "a directory of another user is refused")
	h.m.agentUID = os.Geteuid()
	srv, err := h.m.ListenAdmin(filepath.Join(open, "admin.sock"))
	require.NoError(t, err)
	fi, err := os.Stat(filepath.Join(open, "admin.sock"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	ents, err := os.ReadDir(open)
	require.NoError(t, err)
	require.Len(t, ents, 1, "the private bind directory is removed")
	srv2, err := h.m.ListenAdmin(filepath.Join(open, "admin.sock"))
	require.NoError(t, err, "a socket at the path is a stale one to this agent and is replaced")
	require.NoError(t, srv.Close())
	_, err = os.Stat(filepath.Join(open, "admin.sock"))
	require.NoError(t, err, "closing the first server leaves the second one's socket")
	require.NoError(t, srv2.Close())
	_, err = os.Stat(filepath.Join(open, "admin.sock"))
	assert.True(t, os.IsNotExist(err))
}

// The package never changes the process umask: it is process-wide, and
// other goroutines would create their files under it.
func TestNoUmaskChange(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err)
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "Umask" {
				t.Errorf("%s: calls Umask", fset.Position(sel.Pos()))
			}
			return true
		})
	}
}

// A stale socket is replaced; any other file in the way is refused.
func TestListenAdminPath(t *testing.T) {
	h := newHx(t)
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	_, err := h.m.ListenAdmin("relative.sock")
	assert.Error(t, err)
	file := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	_, err = h.m.ListenAdmin(file)
	assert.Error(t, err)

	stale := filepath.Join(dir, "stale.sock")
	ln, err := net.Listen("unix", stale)
	require.NoError(t, err)
	ul, ok := ln.(*net.UnixListener)
	require.True(t, ok)
	ul.SetUnlinkOnClose(false)
	require.NoError(t, ln.Close())
	srv, err := h.m.ListenAdmin(stale)
	require.NoError(t, err)
	require.NoError(t, srv.Close())
	_, err = os.Stat(stale)
	assert.True(t, os.IsNotExist(err), "the socket is removed on close")
}

// CgroupScope reads the VM scope's leaves: unverifiable unless on cgroup v2
// with the recorded inode; a leaf is empty when absent or unpopulated.
func TestCgroupScope(t *testing.T) {
	dir := t.TempDir()
	cg := CgroupScope{Path: dir, statfsType: func(string) (int64, error) { return unix.CGROUP2_SUPER_MAGIC, nil }}
	ctx := context.Background()
	events := func(d, v string) {
		require.NoError(t, os.MkdirAll(d, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(d, "cgroup.events"), []byte(v), 0o644))
	}
	events(dir, "populated 0\nfrozen 0\n")
	quiet, err := cg.ScopeQuiet(ctx)
	require.NoError(t, err)
	assert.True(t, quiet)
	ok, err := cg.LeafEmpty(ctx, "vm-a")
	require.NoError(t, err)
	assert.True(t, ok, "an absent leaf is empty")

	// A process anywhere under the scope, not only in a VM leaf, makes it
	// not quiet (guard pool-scope-root-populated).
	events(dir, "populated 1\n")
	events(filepath.Join(dir, "helpers", "x"), "populated 1\n")
	quiet, err = cg.ScopeQuiet(ctx)
	require.NoError(t, err)
	assert.False(t, quiet)

	leaf := filepath.Join(dir, "vms", "vm-a")
	events(leaf, "populated 1\nfrozen 0\n")
	ok, err = cg.LeafEmpty(ctx, "vm-a")
	require.NoError(t, err)
	assert.False(t, ok)
	events(leaf, "populated 0\n")
	ok, err = cg.LeafEmpty(ctx, "vm-a")
	require.NoError(t, err)
	assert.True(t, ok)

	events(leaf, "frozen 0\n")
	_, err = cg.LeafEmpty(ctx, "vm-a")
	assert.ErrorIs(t, err, errScope, "an unreadable leaf is unknown, never empty")
	events(dir, "frozen 0\n")
	_, err = cg.ScopeQuiet(ctx)
	assert.ErrorIs(t, err, errScope, "an unreadable scope is unknown, never quiet")
	_, err = cg.LeafEmpty(ctx, "../etc")
	assert.ErrorIs(t, err, errScope)

	var st unix.Stat_t
	require.NoError(t, unix.Stat(dir, &st))
	cg.Ino = st.Ino + 1
	_, err = cg.ScopeQuiet(ctx)
	assert.ErrorIs(t, err, errScope, "another inode than the recorded scope")
	cg.Ino = st.Ino
	cg.statfsType = func(string) (int64, error) { return unix.EXT4_SUPER_MAGIC, nil }
	_, err = cg.LeafEmpty(ctx, "vm-a")
	assert.ErrorIs(t, err, errScope, "not on cgroup v2")
	cg.statfsType = func(string) (int64, error) { return 0, errors.New("EACCES") }
	_, err = cg.ScopeQuiet(ctx)
	assert.ErrorIs(t, err, errScope)
}

// Every fsync of the package goes through syncPoint, so that each
// durability point has a named guard: a static check over the sources.
func TestEveryFsyncIsANamedDurabilityPoint(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	banned := map[string]bool{"Sync": true, "Datasync": true, "WritePrealloc": true, "PreallocateMarker": true, "RenameDurable": true, "Fsync": true, "Fdatasync": true}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err)
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil || fn.Name.Name == "syncPoint" {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && banned[sel.Sel.Name] {
					t.Errorf("%s: %s calls %s outside syncPoint", fset.Position(call.Pos()), fn.Name.Name, sel.Sel.Name)
				}
				return true
			})
		}
	}
}

// Private bind directories a crash left beside the socket are removed at
// start: only directories of the agent's user named with the prefix, never
// through a symbolic link (guard pool-admin-socket-cleanup).
func TestListenAdminRemovesLeftoverBindDirs(t *testing.T) {
	h := newHx(t)
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	left := filepath.Join(dir, privateBindPrefix+"123")
	require.NoError(t, os.Mkdir(left, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(left, "admin.sock"), nil, 0o600))
	target := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(target, "keep"), nil, 0o600))
	require.NoError(t, os.Symlink(target, filepath.Join(dir, privateBindPrefix+"link")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, privateBindPrefix+"file"), nil, 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "other"), 0o700))

	srv, err := h.m.ListenAdmin(filepath.Join(dir, "admin.sock"))
	require.NoError(t, err)
	defer func() { _ = srv.Close() }()
	_, err = os.Lstat(left)
	assert.True(t, os.IsNotExist(err), "the leftover private directory is removed")
	for _, keep := range []string{privateBindPrefix + "link", privateBindPrefix + "file", "other"} {
		_, err := os.Lstat(filepath.Join(dir, keep))
		assert.NoError(t, err, "%s is kept", keep)
	}
	_, err = os.Stat(filepath.Join(target, "keep"))
	assert.NoError(t, err, "a symbolic link is never followed")
}

// resume-grow is served through the resumer the bindings install: it is
// refused before the bindings see it unless it names a well-formed VM uid
// and binding id (guard pool-admin-resume-input), refused with no resumer,
// passes the bindings' refusal (a hard hold) through, and is audited with
// the peer, the binding's pool and the binding it named, like ack-fault. A
// peer that is not root is refused before any command runs (guard
// pool-admin-root-only).
func TestResumeGrowCommand(t *testing.T) {
	h := newHx(t)
	ctx := context.Background()
	peer := &Peer{UID: 0, PID: 1, AdvisoryLoginUID: "1000", AdvisorySessionID: "42"}
	const bid = "0123456789abcdef0123456789abcdef"

	resp := h.m.Exec(ctx, peer, AdminRequest{Command: CmdResumeGrow, VMUID: "vm-a", BindingID: bid})
	assert.False(t, resp.OK)
	assert.Equal(t, ReasonRefused, resp.Reason)
	assert.Contains(t, resp.Error, "not available")

	type call struct {
		vm string
		b  []byte
	}
	var calls []call
	answer := func(string, []byte) (string, string, error) { return testPool, "the grow is done", nil }
	h.m.SetGrowResumer(func(_ context.Context, vm string, b []byte) (string, string, error) {
		calls = append(calls, call{vm, b})
		return answer(vm, b)
	})
	for _, bad := range []AdminRequest{
		{Command: CmdResumeGrow, VMUID: "vm-a", BindingID: "0123"},
		{Command: CmdResumeGrow, VMUID: "vm-a", BindingID: strings.ToUpper(bid)},
		{Command: CmdResumeGrow, VMUID: "VM\nforged=1", BindingID: bid},
		{Command: CmdResumeGrow, VMUID: strings.Repeat("a", 129), BindingID: bid},
		{Command: CmdResumeGrow, BindingID: bid},
	} {
		resp := h.m.Exec(ctx, peer, bad)
		assert.False(t, resp.OK, "%+v", bad)
		assert.Equal(t, ReasonRefused, resp.Reason)
	}
	assert.Empty(t, calls, "a malformed request never reaches the bindings")

	h.mu.Lock()
	h.audits = nil
	h.mu.Unlock()
	resp = h.m.Exec(ctx, peer, AdminRequest{Command: CmdResumeGrow, VMUID: "vm-a", BindingID: bid})
	require.True(t, resp.OK, resp.Error)
	require.Len(t, calls, 1)
	assert.Equal(t, "vm-a", calls[0].vm)
	assert.Equal(t, bid, hex.EncodeToString(calls[0].b))
	evs := h.auditEvents()
	require.Len(t, evs, 1)
	assert.Equal(t, CmdResumeGrow, evs[0].Event)
	assert.Equal(t, resultOK, evs[0].Result)
	assert.Equal(t, testPool, evs[0].Pool)
	assert.Equal(t, peer, evs[0].Peer, "audited with the human behind it")
	assert.Equal(t, "vm vm-a binding "+bid+": the grow is done", evs[0].Detail)

	answer = func(string, []byte) (string, string, error) {
		return testPool, "", &RefusedError{Pool: testPool, Reason: ReasonGrowHardHold, Detail: "only a fenced Delete of the binding resolves it"}
	}
	resp = h.m.Exec(ctx, peer, AdminRequest{Command: CmdResumeGrow, VMUID: "vm-a", BindingID: bid})
	assert.False(t, resp.OK)
	assert.Equal(t, ReasonGrowHardHold, resp.Reason)
	assert.Contains(t, resp.Error, "fenced Delete")
	evs = h.auditEvents()
	last := evs[len(evs)-1]
	assert.Equal(t, resultRefused, last.Result)
	assert.Equal(t, ReasonGrowHardHold, last.Reason)
	assert.Contains(t, last.Detail, "vm vm-a binding "+bid)

	answer = func(string, []byte) (string, string, error) {
		return testPool, "", errors.New("the grow is held again: fsync_error")
	}
	resp = h.m.Exec(ctx, peer, AdminRequest{Command: CmdResumeGrow, VMUID: "vm-a", BindingID: bid})
	assert.False(t, resp.OK)
	evs = h.auditEvents()
	last = evs[len(evs)-1]
	assert.Equal(t, resultError, last.Result)
	assert.Contains(t, last.Detail, "vm vm-a binding "+bid)

	if os.Geteuid() == 0 {
		return
	}
	procFixture(t, h)
	sock := serve(t, h, 0)
	n := len(calls)
	resp, err := CallAdmin(ctx, sock, AdminRequest{Command: CmdResumeGrow, VMUID: "vm-a", BindingID: bid}, selfUID())
	require.NoError(t, err)
	assert.False(t, resp.OK)
	assert.Contains(t, resp.Error, "root only")
	assert.Len(t, calls, n, "a peer that is not root never reaches the bindings")
}
