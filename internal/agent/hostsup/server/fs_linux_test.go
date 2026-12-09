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

package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/fsident"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/fsverb"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/wire"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/label"
)

const (
	fsTestB32  = "0123456789abcdef0123456789abcdef"
	fsTestOp32 = "fedcba9876543210fedcba9876543210"
	fsTestPool = "default"
	fsTestFS   = "11111111-2222-3333-4444-555555555555"
	fsTestMark = "aaaaaaaaaaaaaaaabbbbbbbbbbbbbbbb"
)

var fsTestStaging = "staging/vm-1." + fsTestB32 + "." + fsTestOp32

// fsFake is the privileged part of the filesystem role, recorded: the
// project ids and labels per inode, the quota requests, and what the
// filesystem identity ioctls answer.
type fsFake struct {
	mu        sync.Mutex
	superOpts string
	// quotaOff and quotaStateErr are the live quota state's answer.
	quotaOff      bool
	quotaStateErr error
	uuid          [16]byte
	uuidErr       error
	fsType        int64
	fsid          [2]int32
	xfsUUID       [16]byte
	projects      map[uint64]fsxattr
	quotas        []fsDiskQuota
	usage         map[uint32]fsDiskQuota
	labels        map[uint64][]byte
	readback      func([]byte) []byte
	setErr        error
	uidOf         map[uint64]uint32
	statxHook     func(st *unix.Statx_t)
	notRoot       bool
	mtab          string
	// mountType is the pool mount's type in the default mount table
	// ("xfs" when empty).
	mountType string
}

func inodeOf(fd int) uint64 {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return 0
	}
	return st.Ino
}

// ops returns the real calls with the privileged ones replaced.
func (f *fsFake) ops() *fsOps {
	o := realFSOps()
	o.mountOf = func(int) (uint64, bool, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return 42, !f.notRoot, nil
	}
	o.quotaState = func(int) (bool, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return !f.quotaOff, f.quotaStateErr
	}
	o.mountinfo = func() ([]byte, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.mtab != "" {
			return []byte(f.mtab), nil
		}
		mt := f.mountType
		if mt == "" {
			mt = fsident.FSTypeXFS
		}
		so := f.superOpts
		if so == "" {
			so = "rw,prjquota"
		}
		return []byte("1 0 8:1 / / rw - ext4 /dev/sda1 rw\n42 1 8:2 / /srv/pool rw shared:7 - " + mt + " /dev/sdb " + so + "\n"), nil
	}
	o.ident = fsident.Ops{
		GetFSUUID: func(int) ([16]byte, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.uuid, f.uuidErr
		},
		XFSGeometryUUID: func(int) ([16]byte, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.xfsUUID, nil
		},
		Statfs: func(int) (int64, [2]int32, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.fsType, f.fsid, nil
		},
	}
	realStatx := o.statx
	o.statx = func(fd int, st *unix.Statx_t) error {
		if err := realStatx(fd, st); err != nil {
			return err
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if uid, ok := f.uidOf[st.Ino]; ok {
			st.Uid = uid
		}
		if f.statxHook != nil {
			f.statxHook(st)
		}
		return nil
	}
	o.getProject = func(fd int) (fsxattr, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.projects[inodeOf(fd)], nil
	}
	o.setProject = func(fd int, a fsxattr) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.setErr != nil {
			return f.setErr
		}
		f.projects[inodeOf(fd)] = a
		return nil
	}
	o.setQuota = func(_ int, q *fsDiskQuota) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.quotas = append(f.quotas, *q)
		return nil
	}
	o.getQuota = func(_ int, id uint32) (fsDiskQuota, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		q, ok := f.usage[id]
		if !ok {
			return q, unix.ENOENT
		}
		return q, nil
	}
	o.setLabel = func(fd int, v []byte) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.labels[inodeOf(fd)] = append([]byte(nil), v...)
		return nil
	}
	o.getLabel = func(fd int) ([]byte, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		v, ok := f.labels[inodeOf(fd)]
		if !ok {
			return nil, unix.ENODATA
		}
		if f.readback != nil {
			return f.readback(v), nil
		}
		return v, nil
	}
	return o
}

// fsh is a filesystem role server over a temporary pool.
type fsh struct {
	*harness
	pool string
	fake *fsFake
	uid  uint32
}

// fsUUIDBytes parses a test UUID.
func fsUUIDBytes(t *testing.T, s string) [16]byte {
	t.Helper()
	u, err := fsverb.ParseUUID(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// startFS runs a filesystem role server over a fresh pool directory with
// its marker, the configuration naming the pool's identity, the project id
// range and the label map, and the agent being the test's own user.
func startFS(t *testing.T, mod func(c *config.Config)) *fsh {
	t.Helper()
	return startFSOn(t, mod, true)
}

// startFSOn is startFS on a host with or without SELinux.
func startFSOn(t *testing.T, mod func(c *config.Config), selinux bool) *fsh {
	t.Helper()
	uid := uint32(os.Getuid()) // #nosec G115 -- a uid
	pool := t.TempDir()
	marker := fmt.Sprintf(`{"v":1,"pool_uuid":%q,"pool_name":"default"}`, fsTestMark)
	if err := os.WriteFile(filepath.Join(pool, fsverb.MarkerName), []byte(marker), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"staging", "vms", "trash"} {
		if err := os.Mkdir(filepath.Join(pool, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	fake := &fsFake{uuid: fsUUIDBytes(t, fsTestFS), projects: map[uint64]fsxattr{}, labels: map[uint64][]byte{}, uidOf: map[uint64]uint32{}, usage: map[uint32]fsDiskQuota{}}
	cfg := testConfig(t, func(c *config.Config) {
		c.Agent.UID = uid
		c.Pools = []config.Pool{{Name: fsTestPool, Mount: pool, FSUUID: fsTestFS, PoolUUID: fsTestMark}}
		c.ProjectIDs = config.ProjectIDs{Base: 1000, Count: 100, MaxBytesPerBinding: 1 << 40}
		c.SELinux = config.SELinux{User: "system_u", Role: "object_r", Sensitivity: "s0",
			Types: config.SELinuxTypes{VMImage: "vrtg_vm_image_t", VMDir: "vrtg_vm_dir_t"}, Categories: config.CategoryRange{Min: 0, Max: 1023}}
		if mod != nil {
			mod(c)
		}
	})
	h := start(t, role.FS, func(o *Options) {
		o.Config = cfg
		o.fs = fake.ops()
		o.SELinuxEnabled = func() bool { return selinux }
	})
	p := agentPeer()
	p.UID = uid
	h.peers.set(p, nil)
	return &fsh{harness: h, pool: pool, fake: fake, uid: uid}
}

// send sends req on a new connection, with fds, and returns the response.
func (h *fsh) send(t *testing.T, req *pb.Request, fds []int) *pb.Response {
	t.Helper()
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		t.Fatal(err)
	}
	req.RequestId = id
	b, err := wire.EncodeRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: h.path, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	if err := wire.Send(c, b, fds); err != nil {
		t.Fatal(err)
	}
	msg, _, err := wire.Recv(c, wire.MaxResponse, 0)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := wire.DecodeResponse(msg)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// mkdir creates a directory under the pool and returns its target.
func (h *fsh) mkdir(t *testing.T, rel string) *pb.Target {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(h.pool, rel), 0o700); err != nil {
		t.Fatal(err)
	}
	return h.target(t, rel, fsverb.KindDir)
}

// mkfile creates a regular file under the pool and returns its target.
func (h *fsh) mkfile(t *testing.T, rel string) *pb.Target {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(h.pool, rel)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.pool, rel), []byte("disk"), 0o600); err != nil {
		t.Fatal(err)
	}
	return h.target(t, rel, fsverb.KindFile)
}

// target is the request's view of an inode under the pool, as the agent
// reads it on its own descriptor.
func (h *fsh) target(t *testing.T, rel string, kind uint32) *pb.Target {
	t.Helper()
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, filepath.Join(h.pool, rel), unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BASIC_STATS|unix.STATX_BTIME, &st); err != nil {
		t.Fatal(err)
	}
	if st.Mask&unix.STATX_BTIME == 0 {
		t.Skip("the test filesystem reports no birth time")
	}
	return &pb.Target{Pool: fsTestPool, Rel: rel, Dev: unix.Mkdev(st.Dev_major, st.Dev_minor), Ino: st.Ino,
		BtimeNs: st.Btime.Sec*1_000_000_000 + int64(st.Btime.Nsec), Kind: kind}
}

func setQuotaReq(tg *pb.Target, id uint32, hard uint64) *pb.Request {
	return &pb.Request{Verb: &pb.Request_SetQuota{SetQuota: &pb.SetProjectQuota{Target: tg, ProjectId: id, HardBytes: hard}}}
}

func clearQuotaReq(tg *pb.Target, id uint32) *pb.Request {
	return &pb.Request{Verb: &pb.Request_ClearQuota{ClearQuota: &pb.ClearProjectQuota{Target: tg, ProjectId: id}}}
}

func relabelReq(tg *pb.Target, typ pb.LabelType, c1, c2 uint32) *pb.Request {
	return &pb.Request{Verb: &pb.Request_Relabel{Relabel: &pb.Relabel{Target: tg, Type: typ, C1: c1, C2: c2}}}
}

func (h *fsh) quotas() []fsDiskQuota {
	h.fake.mu.Lock()
	defer h.fake.mu.Unlock()
	return append([]fsDiskQuota(nil), h.fake.quotas...)
}

func (h *fsh) project(tg *pb.Target) fsxattr {
	h.fake.mu.Lock()
	defer h.fake.mu.Unlock()
	return h.fake.projects[tg.GetIno()]
}

// TestFSSetQuota: a staged binding directory gets the project id with
// inheritance and a hard limit in 512-byte blocks rounded up, with the
// block and inode soft and hard limits all set; a grow raises the limit of
// a published binding; the record names the target and is always written.
func TestFSSetQuota(t *testing.T) {
	h := startFS(t, nil)
	tg := h.mkdir(t, fsTestStaging)
	expect(t, "set", h.send(t, setQuotaReq(tg, 1005, 1<<30+1), nil), pb.Status_OK, "")
	q := h.quotas()
	if len(q) != 1 {
		t.Fatalf("%d quota requests", len(q))
	}
	if q[0].ID != 1005 || q[0].BlkHardlimit != 1<<21+1 || q[0].BlkSoftlimit != 0 || q[0].InoHardlimit != 0 || q[0].InoSoftlimit != 0 ||
		q[0].Fieldmask != fsDqAllLimits || q[0].Version != fsDquotVersion || q[0].Flags != fsProjQuota {
		t.Errorf("quota request %+v", q[0])
	}
	if p := h.project(tg); p.Projid != 1005 || p.Xflags&fsXflagProjinherit == 0 {
		t.Errorf("project %+v", p)
	}
	// Idempotent: the same id again.
	expect(t, "again", h.send(t, setQuotaReq(tg, 1005, 1<<30), nil), pb.Status_OK, "")
	grow := h.mkdir(t, "vms/vm-1/"+fsTestB32)
	h.fake.mu.Lock()
	h.fake.projects[grow.GetIno()] = fsxattr{Projid: 1006, Xflags: fsXflagProjinherit}
	h.fake.mu.Unlock()
	expect(t, "grow", h.send(t, setQuotaReq(grow, 1006, 2<<30), nil), pb.Status_OK, "")
	recs := h.logs.records(msgRequest)
	if len(recs) == 0 || recs[len(recs)-1]["target"] != fsTestPool+":vms/vm-1/"+fsTestB32 || recs[len(recs)-1]["state_changing"] != true {
		t.Errorf("last record %v", recs[len(recs)-1])
	}
}

// TestFSSetQuotaNeedsEnforcement: a pool whose mount has no project quotas,
// or only accounts them (pqnoenforce), is refused UNSUPPORTED_HOST
// (quota_not_enforced) before any limit is set: a limit there would bound
// nothing (guard helper-fs-quota-enforced).
func TestFSSetQuotaNeedsEnforcement(t *testing.T) {
	for _, so := range []string{"rw", "rw,prjquota,pqnoenforce", "rw,usrquota"} {
		h := startFS(t, nil)
		h.fake.mu.Lock()
		h.fake.superOpts = so
		h.fake.mu.Unlock()
		tg := h.mkdir(t, fsTestStaging)
		expect(t, so, h.send(t, setQuotaReq(tg, 1005, 1<<30), nil), pb.Status_UNSUPPORTED_HOST, role.ReasonQuotaNotEnforced)
		if q := h.quotas(); len(q) != 0 {
			t.Errorf("%s: quota set on an unenforced mount: %+v", so, q)
		}
	}
	// The mount options say prjquota while the filesystem's live state says
	// limits are off (ext4 after quotaoff -P), or cannot be read: refused
	// (guard helper-fs-quota-live).
	for _, tc := range []struct {
		off bool
		err error
	}{{true, nil}, {false, unix.EPERM}} {
		h := startFS(t, nil)
		h.fake.mu.Lock()
		h.fake.quotaOff, h.fake.quotaStateErr = tc.off, tc.err
		h.fake.mu.Unlock()
		tg := h.mkdir(t, fsTestStaging)
		expect(t, "live state", h.send(t, setQuotaReq(tg, 1005, 1<<30), nil), pb.Status_UNSUPPORTED_HOST, role.ReasonQuotaNotEnforced)
		if q := h.quotas(); len(q) != 0 {
			t.Errorf("quota set with enforcement off: %+v", q)
		}
	}
	if n := unsafe.Sizeof(fsQuotaStatV{}); n != 160 {
		t.Errorf("fs_quota_statv is %d bytes, want 160", n)
	}
	for _, so := range []string{"rw,pquota", "rw,prjjquota"} {
		h := startFS(t, nil)
		h.fake.mu.Lock()
		h.fake.superOpts = so
		h.fake.mu.Unlock()
		tg := h.mkdir(t, fsTestStaging)
		expect(t, so, h.send(t, setQuotaReq(tg, 1005, 1<<30), nil), pb.Status_OK, "")
	}
}

// TestFSSetQuotaRefusals: a zero limit (the kernel's unlimited), a limit
// above the maximum, an id outside the range, a directory of another
// project, a path outside the grammar and an unconfigured range are
// refused before any quota is set.
func TestFSSetQuotaRefusals(t *testing.T) {
	h := startFS(t, nil)
	tg := h.mkdir(t, fsTestStaging)
	expect(t, "zero", h.send(t, setQuotaReq(tg, 1005, 0), nil), pb.Status_OUT_OF_RANGE, role.ReasonRange)
	expect(t, "above max", h.send(t, setQuotaReq(tg, 1005, 1<<40+1), nil), pb.Status_OUT_OF_RANGE, role.ReasonRange)
	expect(t, "id 0", h.send(t, setQuotaReq(tg, 0, 1<<20), nil), pb.Status_OUT_OF_RANGE, role.ReasonRange)
	expect(t, "id above", h.send(t, setQuotaReq(tg, 1100, 1<<20), nil), pb.Status_OUT_OF_RANGE, role.ReasonRange)
	h.fake.mu.Lock()
	h.fake.projects[tg.GetIno()] = fsxattr{Projid: 1001}
	h.fake.mu.Unlock()
	expect(t, "other project", h.send(t, setQuotaReq(tg, 1005, 1<<20), nil), pb.Status_TARGET_MISMATCH, role.ReasonProject)
	trash := h.mkdir(t, "trash/"+fsTestOp32)
	expect(t, "trash", h.send(t, setQuotaReq(trash, 1005, 1<<20), nil), pb.Status_BAD_REQUEST, role.ReasonGrammar)
	file := h.mkfile(t, fsTestStaging+"/disk.raw")
	expect(t, "a file", h.send(t, setQuotaReq(file, 1005, 1<<20), nil), pb.Status_BAD_REQUEST, role.ReasonGrammar)
	// A grow never assigns an id to a published binding.
	grow := h.mkdir(t, "vms/vm-1/"+fsTestB32)
	expect(t, "grow without id", h.send(t, setQuotaReq(grow, 1005, 1<<20), nil), pb.Status_TARGET_MISMATCH, role.ReasonProject)
	if q := h.quotas(); len(q) != 0 {
		t.Errorf("quota set by a refused request: %+v", q)
	}
	h2 := startFS(t, func(c *config.Config) { c.ProjectIDs = config.ProjectIDs{} })
	tg2 := h2.mkdir(t, fsTestStaging)
	expect(t, "no range", h2.send(t, setQuotaReq(tg2, 1005, 1<<20), nil), pb.Status_UNSUPPORTED_HOST, role.ReasonUnconfigured)
}

// TestFSClearQuota: clearing sets every limit of the directory's own
// project id to unlimited; a directory of another id, or of none, is
// refused.
func TestFSClearQuota(t *testing.T) {
	h := startFS(t, nil)
	tg := h.mkdir(t, "trash/"+fsTestOp32+"/"+fsTestB32)
	expect(t, "no project", h.send(t, clearQuotaReq(tg, 1005), nil), pb.Status_TARGET_MISMATCH, role.ReasonProject)
	h.fake.mu.Lock()
	h.fake.projects[tg.GetIno()] = fsxattr{Projid: 1004}
	h.fake.mu.Unlock()
	expect(t, "another project", h.send(t, clearQuotaReq(tg, 1005), nil), pb.Status_TARGET_MISMATCH, role.ReasonProject)
	h.fake.mu.Lock()
	h.fake.projects[tg.GetIno()] = fsxattr{Projid: 1005, Xflags: fsXflagProjinherit}
	h.fake.mu.Unlock()
	expect(t, "clear", h.send(t, clearQuotaReq(tg, 1005), nil), pb.Status_OK, "")
	q := h.quotas()
	if len(q) != 1 || q[0].ID != 1005 || q[0].BlkHardlimit != 0 || q[0].Fieldmask != fsDqAllLimits {
		t.Errorf("quota requests %+v", q)
	}
	expect(t, "staged", h.send(t, clearQuotaReq(h.mkdir(t, fsTestStaging), 1005), nil), pb.Status_TARGET_MISMATCH, role.ReasonProject)
	expect(t, "published", h.send(t, clearQuotaReq(h.mkdir(t, "vms/vm-1/"+fsTestB32), 1005), nil), pb.Status_BAD_REQUEST, role.ReasonGrammar)
}

// TestFSPoolIdentity: the filesystem under the mount point must be the
// configured one, by the shared fsident chain: FS_IOC_GETFSUUID, else the
// XFS geometry's UUID, else for ext4 (by magic and mount table type) the
// statfs fsid derived from the UUID; any other filesystem without the
// ioctl, a pool without a configured identity and an unknown pool are
// refused.
func TestFSPoolIdentity(t *testing.T) {
	want := fsUUIDBytes(t, fsTestFS)
	other := fsUUIDBytes(t, "99999999-2222-3333-4444-555555555555")
	ext4 := fsident.Ext4Fsid(want)
	noIoctl := unix.ENOTTY
	for _, c := range []struct {
		name           string
		uuid           [16]byte
		uuidErr        error
		fsType         int64
		mountType      string
		fsid           [2]int32
		xfs            [16]byte
		status         pb.Status
		reason         string
		wantQuotaCalls int
	}{
		{"ioctl match", want, nil, 0, "", [2]int32{}, other, pb.Status_OK, "", 1},
		{"ioctl mismatch", other, nil, 0, "", [2]int32{}, want, pb.Status_TARGET_MISMATCH, role.ReasonPoolIdentity, 0},
		{"xfs match", other, noIoctl, fsident.MagicXFS, "", [2]int32{}, want, pb.Status_OK, "", 1},
		{"xfs mismatch", want, noIoctl, fsident.MagicXFS, "", [2]int32{}, other, pb.Status_TARGET_MISMATCH, role.ReasonPoolIdentity, 0},
		{"xfs magic, other mount type", want, noIoctl, fsident.MagicXFS, "tmpfs", [2]int32{}, want, pb.Status_UNSUPPORTED_HOST, role.ReasonUnsupportedProbe, 0},
		{"ext4 match", other, noIoctl, fsident.MagicExt4, fsident.FSTypeExt4, ext4, other, pb.Status_OK, "", 1},
		{"ext4 mismatch", want, noIoctl, fsident.MagicExt4, fsident.FSTypeExt4, [2]int32{ext4[0], ext4[1] ^ 1}, want, pb.Status_TARGET_MISMATCH, role.ReasonPoolIdentity, 0},
		{"ext4 magic, other mount type", other, noIoctl, fsident.MagicExt4, "ext3", ext4, other, pb.Status_UNSUPPORTED_HOST, role.ReasonUnsupportedProbe, 0},
		{"tmpfs", want, noIoctl, 0x01021994, "tmpfs", [2]int32{}, want, pb.Status_UNSUPPORTED_HOST, role.ReasonUnsupportedProbe, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := startFS(t, nil)
			h.fake.mu.Lock()
			h.fake.uuid, h.fake.uuidErr, h.fake.fsType, h.fake.mountType, h.fake.fsid, h.fake.xfsUUID = c.uuid, c.uuidErr, c.fsType, c.mountType, c.fsid, c.xfs
			h.fake.mu.Unlock()
			tg := h.mkdir(t, fsTestStaging)
			expect(t, c.name, h.send(t, setQuotaReq(tg, 1005, 1<<20), nil), c.status, c.reason)
			if n := len(h.quotas()); n != c.wantQuotaCalls {
				t.Errorf("%d quota requests, want %d", n, c.wantQuotaCalls)
			}
		})
	}
	h := startFS(t, func(c *config.Config) { c.Pools[0].PoolUUID = "" })
	expect(t, "no marker uuid", h.send(t, setQuotaReq(h.mkdir(t, fsTestStaging), 1005, 1<<20), nil), pb.Status_UNSUPPORTED_HOST, role.ReasonUnconfigured)
	h = startFS(t, func(c *config.Config) { c.Pools[0].FSUUID = "" })
	expect(t, "no fs uuid", h.send(t, setQuotaReq(h.mkdir(t, fsTestStaging), 1005, 1<<20), nil), pb.Status_UNSUPPORTED_HOST, role.ReasonUnconfigured)
	h = startFS(t, nil)
	tg := h.mkdir(t, fsTestStaging)
	tg.Pool = "other"
	expect(t, "unknown pool", h.send(t, setQuotaReq(tg, 1005, 1<<20), nil), pb.Status_BAD_REQUEST, role.ReasonGrammar)
}

// TestFSPoolMarker: the marker must be an agent-owned regular file with one
// link whose pool_uuid is the configured one.
func TestFSPoolMarker(t *testing.T) {
	marker := func(h *fsh) string { return filepath.Join(h.pool, fsverb.MarkerName) }
	for _, c := range []struct {
		name string
		prep func(t *testing.T, h *fsh)
	}{
		{"missing", func(t *testing.T, h *fsh) { _ = os.Remove(marker(h)) }},
		{"other pool", func(t *testing.T, h *fsh) {
			_ = os.WriteFile(marker(h), []byte(`{"v":1,"pool_uuid":"cccccccccccccccccccccccccccccccc"}`), 0o600)
		}},
		{"garbage", func(t *testing.T, h *fsh) { _ = os.WriteFile(marker(h), []byte(`not json`), 0o600) }},
		{"other version", func(t *testing.T, h *fsh) {
			_ = os.WriteFile(marker(h), []byte(`{"v":2,"pool_uuid":"`+fsTestMark+`"}`), 0o600)
		}},
		{"too large", func(t *testing.T, h *fsh) {
			_ = os.WriteFile(marker(h), append([]byte(`{"v":1,"pool_uuid":"`+fsTestMark+`"}`), bytes.Repeat([]byte(" "), fsverb.MaxMarker)...), 0o600)
		}},
		{"directory", func(t *testing.T, h *fsh) { _ = os.Remove(marker(h)); _ = os.Mkdir(marker(h), 0o700) }},
		{"symlink", func(t *testing.T, h *fsh) {
			real := filepath.Join(h.pool, "real-marker")
			_ = os.Rename(marker(h), real)
			_ = os.Symlink("real-marker", marker(h))
		}},
		{"two links", func(t *testing.T, h *fsh) { _ = os.Link(marker(h), filepath.Join(h.pool, "second")) }},
		{"other owner", func(t *testing.T, h *fsh) {
			var st unix.Stat_t
			_ = unix.Stat(marker(h), &st)
			h.fake.mu.Lock()
			h.fake.uidOf[st.Ino] = h.uid + 1
			h.fake.mu.Unlock()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := startFS(t, nil)
			tg := h.mkdir(t, fsTestStaging)
			c.prep(t, h)
			expect(t, c.name, h.send(t, setQuotaReq(tg, 1005, 1<<20), nil), pb.Status_TARGET_MISMATCH, role.ReasonPoolIdentity)
			if n := len(h.quotas()); n != 0 {
				t.Errorf("%d quota requests", n)
			}
		})
	}
	// The dashed spelling of the marker UUID in the configuration works.
	h := startFS(t, func(c *config.Config) { c.Pools[0].PoolUUID = "aaaaaaaa-aaaa-aaaa-bbbb-bbbbbbbbbbbb" })
	expect(t, "dashed", h.send(t, setQuotaReq(h.mkdir(t, fsTestStaging), 1005, 1<<20), nil), pb.Status_OK, "")
}

// TestFSTargetIdentity: the target must be the request's inode: device,
// inode and birth time; a symbolic link, a replaced entry, a path escaping
// the pool and a missing entry are refused.
func TestFSTargetIdentity(t *testing.T) {
	h := startFS(t, nil)
	base := h.mkdir(t, fsTestStaging)
	for name, mod := range map[string]func(tg *pb.Target){
		"device": func(tg *pb.Target) { tg.Dev++ },
		"inode":  func(tg *pb.Target) { tg.Ino++ },
		"btime":  func(tg *pb.Target) { tg.BtimeNs++ },
	} {
		tg := &pb.Target{Pool: base.Pool, Rel: base.Rel, Dev: base.Dev, Ino: base.Ino, BtimeNs: base.BtimeNs, Kind: base.Kind}
		mod(tg)
		expect(t, name, h.send(t, setQuotaReq(tg, 1005, 1<<20), nil), pb.Status_TARGET_MISMATCH, role.ReasonTarget)
	}
	// Replaced after the agent read it: same name, another inode.
	if err := os.Rename(filepath.Join(h.pool, fsTestStaging), filepath.Join(h.pool, "staging", "old")); err != nil {
		t.Fatal(err)
	}
	h.mkdir(t, fsTestStaging)
	expect(t, "replaced", h.send(t, setQuotaReq(base, 1005, 1<<20), nil), pb.Status_TARGET_MISMATCH, role.ReasonTarget)
	// A symbolic link in the grammar's place.
	link := "vms/vm-2/" + fsTestB32
	_ = os.MkdirAll(filepath.Join(h.pool, "vms", "vm-2"), 0o700)
	if err := os.Symlink(filepath.Join(h.pool, "staging", "old"), filepath.Join(h.pool, link)); err != nil {
		t.Fatal(err)
	}
	expect(t, "symlink", h.send(t, setQuotaReq(&pb.Target{Pool: fsTestPool, Rel: link, Dev: base.Dev, Ino: base.Ino, BtimeNs: base.BtimeNs, Kind: fsverb.KindDir}, 1005, 1<<20), nil),
		pb.Status_TARGET_MISMATCH, role.ReasonTarget)
	missing := &pb.Target{Pool: fsTestPool, Rel: "vms/vm-3/" + fsTestB32, Kind: fsverb.KindDir}
	expect(t, "missing", h.send(t, setQuotaReq(missing, 1005, 1<<20), nil), pb.Status_TARGET_MISMATCH, role.ReasonTarget)
	if n := len(h.quotas()); n != 0 {
		t.Errorf("%d quota requests", n)
	}
}

// TestFSTargetOwnerAndLinks: a target not owned by the agent, and a file
// with a second link, are refused.
func TestFSTargetOwnerAndLinks(t *testing.T) {
	h := startFS(t, nil)
	tg := h.mkdir(t, fsTestStaging)
	h.fake.mu.Lock()
	h.fake.uidOf[tg.GetIno()] = 0
	h.fake.mu.Unlock()
	expect(t, "owner", h.send(t, setQuotaReq(tg, 1005, 1<<20), nil), pb.Status_TARGET_MISMATCH, role.ReasonTarget)
	h.fake.mu.Lock()
	delete(h.fake.uidOf, tg.GetIno())
	h.fake.mu.Unlock()
	file := h.mkfile(t, fsTestStaging+"/disk.raw")
	if err := os.Link(filepath.Join(h.pool, file.Rel), filepath.Join(h.pool, "staging", "hardlink")); err != nil {
		t.Fatal(err)
	}
	expect(t, "links", h.send(t, relabelReq(file, pb.LabelType_LABEL_TYPE_VM_IMAGE, 5, 9), nil), pb.Status_TARGET_MISMATCH, role.ReasonTarget)
}

// TestFSTargetFIFO: a FIFO in a file's place is refused on its path-only
// descriptor and never opened, so it cannot wedge the helper.
func TestFSTargetFIFO(t *testing.T) {
	h := startFS(t, nil)
	h.mkdir(t, fsTestStaging)
	rel := fsTestStaging + "/disk.raw.part"
	if err := unix.Mkfifo(filepath.Join(h.pool, rel), 0o600); err != nil {
		t.Fatal(err)
	}
	tg := h.target(t, rel, fsverb.KindFile)
	start := time.Now()
	expect(t, "fifo", h.send(t, relabelReq(tg, pb.LabelType_LABEL_TYPE_VM_IMAGE, 5, 9), nil), pb.Status_TARGET_MISMATCH, role.ReasonTarget)
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("the refusal took %s", d)
	}
	// A directory where a file is expected, and a file where a directory is.
	dir := h.mkdir(t, fsTestStaging+"/seed.iso")
	dir.Kind = fsverb.KindFile
	expect(t, "dir as file", h.send(t, relabelReq(dir, pb.LabelType_LABEL_TYPE_VM_IMAGE, 5, 9), nil), pb.Status_TARGET_MISMATCH, role.ReasonTarget)
	file := h.mkfile(t, "vms/vm-1/"+fsTestB32)
	file.Kind = fsverb.KindDir
	expect(t, "file as dir", h.send(t, setQuotaReq(file, 1005, 1<<20), nil), pb.Status_TARGET_MISMATCH, role.ReasonTarget)
}

// TestFSReopenFIFODoesNotBlock: the reopen of a checked path-only
// descriptor is non-blocking, so even a FIFO (which the type check keeps
// away) would not block it.
func TestFSReopenFIFODoesNotBlock(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "fifo")
	if err := unix.Mkfifo(p, 0o600); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(p, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS, &st); err != nil {
		t.Fatal(err)
	}
	f := &fsRole{ops: realFSOps()}
	done := make(chan error, 1)
	go func() {
		rfd, err := f.reopen(fd, &st, false)
		if err == nil {
			_ = unix.Close(rfd)
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
	case <-time.After(5 * time.Second):
		// Release the blocked open, then fail.
		w, err := unix.Open(p, unix.O_WRONLY|unix.O_CLOEXEC, 0)
		if err == nil {
			defer func() { _ = unix.Close(w) }()
		}
		<-done
		t.Fatal("the reopen of a FIFO blocked")
	}
}

// TestFSRelabel: the helper renders the label from its own map and the
// request's type and categories, sets it with a trailing NUL, and accepts
// the kernel's spelling of adjacent categories on read-back.
func TestFSRelabel(t *testing.T) {
	h := startFS(t, nil)
	h.fake.mu.Lock()
	h.fake.readback = func(v []byte) []byte {
		// The kernel may spell a pair of adjacent categories as a list.
		return bytes.ReplaceAll(bytes.TrimSuffix(v, []byte{0}), []byte("c5.c6"), []byte("c5,c6"))
	}
	h.fake.mu.Unlock()
	dir := h.mkdir(t, fsTestStaging)
	expect(t, "dir", h.send(t, relabelReq(dir, pb.LabelType_LABEL_TYPE_VM_DIR, 5, 6), nil), pb.Status_OK, "")
	file := h.mkfile(t, fsTestStaging+"/data-logs.raw.part")
	expect(t, "file", h.send(t, relabelReq(file, pb.LabelType_LABEL_TYPE_VM_IMAGE, 5, 900), nil), pb.Status_OK, "")
	h.fake.mu.Lock()
	defer h.fake.mu.Unlock()
	if got := string(h.fake.labels[dir.GetIno()]); got != "system_u:object_r:vrtg_vm_dir_t:s0:c5.c6\x00" {
		t.Errorf("directory label %q", got)
	}
	if got := string(h.fake.labels[file.GetIno()]); got != "system_u:object_r:vrtg_vm_image_t:s0:c5,c900\x00" {
		t.Errorf("file label %q", got)
	}
}

// TestFSRelabelRefusals: without SELinux, with a type that does not fit
// the kind, outside staging, with categories out of order or range, with an
// unconfigured map, or when the label does not read back, the relabel is
// refused.
func TestFSRelabelRefusals(t *testing.T) {
	h := startFS(t, func(c *config.Config) { c.SELinux.Categories = config.CategoryRange{Min: 10, Max: 20} })
	dir := h.mkdir(t, fsTestStaging)
	file := h.mkfile(t, fsTestStaging+"/disk.raw")
	expect(t, "type/kind", h.send(t, relabelReq(file, pb.LabelType_LABEL_TYPE_VM_DIR, 11, 12), nil), pb.Status_BAD_REQUEST, role.ReasonGrammar)
	expect(t, "type/kind dir", h.send(t, relabelReq(dir, pb.LabelType_LABEL_TYPE_VM_IMAGE, 11, 12), nil), pb.Status_BAD_REQUEST, role.ReasonGrammar)
	expect(t, "published", h.send(t, relabelReq(h.mkdir(t, "vms/vm-1/"+fsTestB32), pb.LabelType_LABEL_TYPE_VM_DIR, 11, 12), nil), pb.Status_BAD_REQUEST, role.ReasonGrammar)
	expect(t, "order", h.send(t, relabelReq(file, pb.LabelType_LABEL_TYPE_VM_IMAGE, 12, 11), nil), pb.Status_OUT_OF_RANGE, role.ReasonRange)
	expect(t, "range", h.send(t, relabelReq(file, pb.LabelType_LABEL_TYPE_VM_IMAGE, 9, 12), nil), pb.Status_OUT_OF_RANGE, role.ReasonRange)
	expect(t, "huge", h.send(t, relabelReq(file, pb.LabelType_LABEL_TYPE_VM_IMAGE, 11, 70000), nil), pb.Status_OUT_OF_RANGE, role.ReasonRange)
	h.fake.mu.Lock()
	h.fake.readback = func([]byte) []byte { return []byte("system_u:object_r:vrtg_vm_image_t:s0:c11,c13") }
	h.fake.mu.Unlock()
	expect(t, "readback", h.send(t, relabelReq(file, pb.LabelType_LABEL_TYPE_VM_IMAGE, 11, 12), nil), pb.Status_INTERNAL, role.ReasonLabelReadback)

	h2 := startFS(t, func(c *config.Config) { c.SELinux.Types.VMImage = "" })
	expect(t, "unconfigured", h2.send(t, relabelReq(h2.mkfile(t, fsTestStaging+"/disk.raw"), pb.LabelType_LABEL_TYPE_VM_IMAGE, 1, 2), nil),
		pb.Status_UNSUPPORTED_HOST, role.ReasonUnconfigured)

	h3 := startFSOn(t, nil, false)
	f3 := h3.mkfile(t, fsTestStaging+"/disk.raw")
	expect(t, "no selinux", h3.send(t, relabelReq(f3, pb.LabelType_LABEL_TYPE_VM_IMAGE, 1, 2), nil), pb.Status_UNSUPPORTED_HOST, role.ReasonUnsupportedProbe)
	h3.fake.mu.Lock()
	defer h3.fake.mu.Unlock()
	if len(h3.fake.labels) != 0 {
		t.Errorf("a label was set without SELinux: %v", h3.fake.labels)
	}
}

// TestFSNoAgentDescriptor: the filesystem role takes no descriptor from the
// agent; a request carrying one is refused and nothing is done.
func TestFSNoAgentDescriptor(t *testing.T) {
	h := startFS(t, nil)
	tg := h.mkdir(t, fsTestStaging)
	fds := pipes(t, 1)
	resp := h.send(t, setQuotaReq(tg, 1005, 1<<20), fds[:1])
	if resp.GetStatus() == pb.Status_OK {
		t.Fatal("a request with a descriptor was served")
	}
	if n := len(h.quotas()); n != 0 {
		t.Errorf("%d quota requests", n)
	}
}

// TestFSClassify: system errors map to their closed outcome.
func TestFSClassify(t *testing.T) {
	for _, c := range []struct {
		err    error
		status pb.Status
		reason string
	}{
		{fmt.Errorf("x: %w", unix.EROFS), pb.Status_UNSUPPORTED_HOST, role.ReasonMount},
		{fmt.Errorf("x: %w", unix.ESRCH), pb.Status_UNSUPPORTED_HOST, role.ReasonUnsupportedProbe},
		{fmt.Errorf("x: %w: %w", errIoctlUnsupported, unix.ENOTTY), pb.Status_UNSUPPORTED_HOST, role.ReasonUnsupportedProbe},
		{fmt.Errorf("x: %w", unix.EXDEV), pb.Status_TARGET_MISMATCH, role.ReasonTarget},
		{fmt.Errorf("x: %w", unix.ENOENT), pb.Status_TARGET_MISMATCH, role.ReasonTarget},
		{fmt.Errorf("x: %w", unix.EIO), pb.Status_INTERNAL, role.ReasonInternal},
		{refuse(pb.Status_TARGET_MISMATCH, role.ReasonProject, errors.New("x")), pb.Status_TARGET_MISMATCH, role.ReasonProject},
	} {
		s, r := classify(c.err)
		if s != c.status || r != c.reason || !role.ValidReason(s, r) {
			t.Errorf("classify(%v) = %s/%s, want %s/%s", c.err, s, r, c.status, c.reason)
		}
	}
	// A read-only pool mount (not in the unit's ReadWritePaths=) is
	// reported as a mount problem.
	h := startFS(t, nil)
	h.fake.mu.Lock()
	h.fake.setErr = fmt.Errorf("FS_IOC_FSSETXATTR: %w", unix.EROFS)
	h.fake.mu.Unlock()
	expect(t, "read-only", h.send(t, setQuotaReq(h.mkdir(t, fsTestStaging), 1005, 1<<20), nil), pb.Status_UNSUPPORTED_HOST, role.ReasonMount)
}

// TestFSKernelLayouts: the structures and command numbers match the
// kernel's.
func TestFSKernelLayouts(t *testing.T) {
	if n := unsafe.Sizeof(fsDiskQuota{}); n != 112 {
		t.Errorf("fs_disk_quota is %d bytes, want 112", n)
	}
	if n := unsafe.Sizeof(fsxattr{}); n != 28 {
		t.Errorf("fsxattr is %d bytes, want 28", n)
	}
	if o := unsafe.Offsetof(fsDiskQuota{}.BlkHardlimit); o != 8 {
		t.Errorf("d_blk_hardlimit at %d, want 8", o)
	}
	if o := unsafe.Offsetof(fsDiskQuota{}.RtbHardlimit); o != 72 {
		t.Errorf("d_rtb_hardlimit at %d, want 72", o)
	}
	if quotaCmdXSetQLim != 0x580402 {
		t.Errorf("QCMD(Q_XSETQLIM, PRJQUOTA) = %#x", quotaCmdXSetQLim)
	}
	if quotaCmdXGetQuota != 0x580302 {
		t.Errorf("QCMD(Q_XGETQUOTA, PRJQUOTA) = %#x", quotaCmdXGetQuota)
	}
	// The ioctl numbers, computed as the kernel's _IOR/_IOW from type,
	// number and the size of the structure, so a structure edit cannot
	// leave them stale.
	const iocRead, iocWrite = 2, 1
	ioc := func(dir, typ, nr, size uintptr) uintptr { return dir<<30 | size<<16 | typ<<8 | nr }
	for name, c := range map[string]struct{ got, want uintptr }{
		"FS_IOC_FSGETXATTR": {fsIocFSGetXattr, ioc(iocRead, 'X', 31, unsafe.Sizeof(fsxattr{}))},
		"FS_IOC_FSSETXATTR": {fsIocFSSetXattr, ioc(iocWrite, 'X', 32, unsafe.Sizeof(fsxattr{}))},
	} {
		if c.got != c.want {
			t.Errorf("%s = %#x, want %#x", name, c.got, c.want)
		}
	}
}

// TestFSOpenPoolRefusesSymlink: a pool mount point reached through a
// symbolic link is refused.
func TestFSOpenPoolRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	fd, err := openPool(real)
	if err != nil {
		t.Fatalf("openPool: %v", err)
	}
	_ = unix.Close(fd)
	if fd, err := openPool(filepath.Join(dir, "link")); err == nil || !strings.Contains(err.Error(), "open pool") {
		_ = unix.Close(fd)
		t.Errorf("a symbolic link was followed: %v", err)
	}
}

// TestFSClientEndToEnd: the agent's client and the helper agree on the
// wire: a quota set, a relabel and a refusal travel end to end.
func TestFSClientEndToEnd(t *testing.T) {
	h := startFS(t, nil)
	dir := t.TempDir()
	if err := os.Symlink(h.path, filepath.Join(dir, "fs.sock")); err != nil {
		t.Fatal(err)
	}
	c := client.New(client.Options{Dir: dir,
		ServerUID:   func(*net.UnixConn) (uint32, error) { return 0, nil },
		ServerLabel: func(*net.UnixConn) (string, error) { return "", nil }})
	ct := func(tg *pb.Target) client.Target {
		return client.Target{Pool: tg.Pool, Rel: tg.Rel, Dev: tg.Dev, Ino: tg.Ino, BtimeNs: tg.BtimeNs, Kind: tg.Kind}
	}
	ctx := context.Background()
	stg := h.mkdir(t, fsTestStaging)
	if err := c.SetProjectQuota(ctx, ct(stg), 1007, 10<<20); err != nil {
		t.Fatal(err)
	}
	if p := h.project(stg); p.Projid != 1007 {
		t.Errorf("project %+v", p)
	}
	file := h.mkfile(t, fsTestStaging+"/seed.iso.part")
	if err := c.Relabel(ctx, ct(file), label.Key{Type: label.TypeVMImage, C1: 1, C2: 2}); err != nil {
		t.Fatal(err)
	}
	err := c.ClearProjectQuota(ctx, ct(stg), 1008)
	var se *client.StatusError
	if !errors.As(err, &se) || se.Status != pb.Status_TARGET_MISMATCH || se.Reason != role.ReasonProject {
		t.Errorf("clear another id: %v", err)
	}
}

// TestFSSetQuotaNotBelowUsage: a limit that lowers the current one below the
// project's usage is refused; a raise, a lower limit that still covers the
// usage, and a first limit on an unused id are accepted. An unlimited id
// counts as the highest limit.
func TestFSSetQuotaNotBelowUsage(t *testing.T) {
	h := startFS(t, nil)
	tg := h.mkdir(t, "vms/vm-1/"+fsTestB32)
	h.fake.mu.Lock()
	h.fake.projects[tg.GetIno()] = fsxattr{Projid: 1005}
	h.fake.usage[1005] = fsDiskQuota{ID: 1005, BlkHardlimit: 4096, Bcount: 2048} // 2 MiB limit, 1 MiB used
	h.fake.mu.Unlock()
	expect(t, "below usage", h.send(t, setQuotaReq(tg, 1005, 1<<20-512), nil), pb.Status_OUT_OF_RANGE, role.ReasonBelowUsage)
	if n := len(h.quotas()); n != 0 {
		t.Fatalf("%d quota requests after a refusal", n)
	}
	expect(t, "lower, still covers", h.send(t, setQuotaReq(tg, 1005, 1<<20), nil), pb.Status_OK, "")
	expect(t, "raise", h.send(t, setQuotaReq(tg, 1005, 4<<20), nil), pb.Status_OK, "")
	h.fake.mu.Lock()
	h.fake.usage[1005] = fsDiskQuota{ID: 1005, BlkHardlimit: 0, Bcount: 2048} // unlimited
	h.fake.mu.Unlock()
	expect(t, "unlimited, below usage", h.send(t, setQuotaReq(tg, 1005, 512), nil), pb.Status_OUT_OF_RANGE, role.ReasonBelowUsage)
	stg := h.mkdir(t, fsTestStaging)
	expect(t, "unused id", h.send(t, setQuotaReq(stg, 1006, 512), nil), pb.Status_OK, "")
}

// TestFSPoolFilesystemRoot: the pool must be the root of a mount that shows
// the root of its filesystem; a mount point that is not mounted (its
// self-bind shows a directory of the root filesystem), a bind of a
// sub-directory and a path that is no mount root are refused.
func TestFSPoolFilesystemRoot(t *testing.T) {
	for name, set := range map[string]func(f *fsFake){
		"not a mount root": func(f *fsFake) { f.notRoot = true },
		"unmounted mount point": func(f *fsFake) {
			f.mtab = "1 0 8:1 / / rw - ext4 /dev/sda1 rw\n42 1 8:1 /srv/pool /srv/pool rw - ext4 /dev/sda1 rw\n"
		},
		"sub-directory bind": func(f *fsFake) { f.mtab = "42 1 8:2 /images /srv/pool rw - xfs /dev/sdb rw\n" },
		"not in the table":   func(f *fsFake) { f.mtab = "1 0 8:1 / / rw - ext4 /dev/sda1 rw\n" },
	} {
		t.Run(name, func(t *testing.T) {
			h := startFS(t, nil)
			h.fake.mu.Lock()
			set(h.fake)
			h.fake.mu.Unlock()
			expect(t, name, h.send(t, setQuotaReq(h.mkdir(t, fsTestStaging), 1005, 1<<20), nil), pb.Status_TARGET_MISMATCH, role.ReasonPoolIdentity)
			if n := len(h.quotas()); n != 0 {
				t.Errorf("%d quota requests", n)
			}
		})
	}
	if root, e, ok := mountByID([]byte("7 1 0:5 / /x rw - tmpfs t rw\n70 7 0:6 /a\\040b /y rw master:3 - xfs d rw,prjquota\n"), 70); !ok || root != "/a\\040b" || e.fsType != "xfs" || e.superOpts != "rw,prjquota" {
		t.Errorf("mountByID = %q, %+v, %v", root, e, ok)
	}
	if _, _, ok := mountByID([]byte("70 7 0:6 / /y rw\n"), 70); ok {
		t.Error("a line without the separator was accepted")
	}
	// The real calls: / is a mount root on any host, and its mount is in
	// the table.
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	id, isRoot, err := mountOf(fd)
	if errors.Is(err, errIoctlUnsupported) {
		t.Skip("the kernel reports no mount id")
	}
	if err != nil || !isRoot {
		t.Fatalf("mountOf(/) = %d, %v, %v", id, isRoot, err)
	}
	info, err := readMountinfo()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := mountByID(info, id); !ok {
		t.Errorf("mount %d of / is not in the mount table", id)
	}
}

// TestFSAuditTargetOnlyAfterGrammar: a request refused by the grammar, or
// naming an unknown pool, leaves no target (no agent text) in the audit
// record or the refusal log; an accepted one names it.
func TestFSAuditTargetOnlyAfterGrammar(t *testing.T) {
	h := startFS(t, nil)
	evil := "vms/\"injected\"\nline"
	expect(t, "grammar", h.send(t, setQuotaReq(&pb.Target{Pool: fsTestPool, Rel: evil, Kind: fsverb.KindDir}, 1005, 1<<20), nil),
		pb.Status_BAD_REQUEST, role.ReasonGrammar)
	tg := h.mkdir(t, fsTestStaging)
	tg.Pool = "evil-pool"
	expect(t, "pool", h.send(t, setQuotaReq(tg, 1005, 1<<20), nil), pb.Status_BAD_REQUEST, role.ReasonGrammar)
	h.logs.mu.Lock()
	for _, l := range h.logs.lines {
		for k, v := range l {
			if str, ok := v.(string); ok && (strings.Contains(str, "injected") || strings.Contains(str, "evil-pool")) {
				t.Errorf("agent text in the journal: %s=%q", k, str)
			}
		}
	}
	h.logs.mu.Unlock()
	tg.Pool = fsTestPool
	expect(t, "accepted", h.send(t, setQuotaReq(tg, 1005, 1<<20), nil), pb.Status_OK, "")
	recs := h.logs.records(msgRequest)
	if got := recs[len(recs)-1]["target"]; got != fsTestPool+":"+fsTestStaging {
		t.Errorf("target %v", got)
	}
}

// TestFSPoolMountMissing: a configured mount point that is missing, or
// reached through a symbolic link, is a host problem (UNSUPPORTED_HOST,
// mount), not a mismatch of the agent's target.
func TestFSPoolMountMissing(t *testing.T) {
	gone := filepath.Join(t.TempDir(), "gone")
	h := startFS(t, nil)
	tg := h.mkdir(t, fsTestStaging)
	h2 := startFS(t, func(c *config.Config) { c.Pools[0].Mount = gone })
	expect(t, "missing", h2.send(t, setQuotaReq(tg, 1005, 1<<20), nil), pb.Status_UNSUPPORTED_HOST, role.ReasonMount)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(h.pool, link); err != nil {
		t.Fatal(err)
	}
	h3 := startFS(t, func(c *config.Config) { c.Pools[0].Mount = link })
	expect(t, "symlink", h3.send(t, setQuotaReq(tg, 1005, 1<<20), nil), pb.Status_UNSUPPORTED_HOST, role.ReasonMount)
}
