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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/wire"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// The host-wide VMM scan (SCAN_VMM) is corroboration only: a process it
// reports is evidence that a VMM may run outside its leaf, never proof that
// none runs. Its second list (vmms) is the processes inside VM leaves, for
// an agent to adopt a VMM it lost track of (its pid and start time, to
// pin with a pidfd and check again). It reads, per process, only stat, status and cgroup (never exe
// or fd, which need ptrace access), skips kernel threads, and reports a
// process when its uid is in the VM or slot range, or when it runs as root
// under a known workload name, and it is not in the leaf such a process
// belongs in. A process of another uid is never reported by its command
// name alone: any process can set its own name. The scan is bounded in
// entries and time, and callers within a second share one scan.

// Scan bounds.
const (
	// DefaultScanBudget bounds one scan; past it the answer is unknown.
	DefaultScanBudget = 2 * time.Second
	// DefaultScanEvery is the shortest time between two scans.
	DefaultScanEvery = time.Second
	// maxScanEntries bounds the processes reported.
	maxScanEntries = 256
	// defaultProc is the proc file system.
	defaultProc = "/proc"
	// pfKthread is PF_KTHREAD in a stat flags field.
	pfKthread = 0x00200000
	// maxProcFile bounds a /proc file read.
	maxProcFile = 16 << 10
	// statFlagsField and statStartField index the fields after the command
	// name: field 9 (flags) and field 22 (start time) of stat.
	statFlagsField = 6
	statStartField = 19
)

// knownWorkloads are the command names (truncated to 15 bytes by the
// kernel) of the workloads the helpers start.
var knownWorkloads = []string{"cloud-hyperviso", "qemu-img", "vrtg-launcher"}

// procInfo is what the scan reads of one process.
type procInfo struct {
	pid    int
	start  uint64
	uids   [4]uint32
	comm   string
	cgroup string
	kernel bool
}

// invalidateScan drops the shared scan result: a VMM start calls it once its
// process is in its leaf, so that no scan asked after the start answers
// from a result read before it.
func (v *vmmBackend) invalidateScan() {
	v.scanMu.Lock()
	v.lastScan = nil
	v.scanMu.Unlock()
}

// scanWalk is one walk of the proc file system: the host-wide answer
// (bounded to one response) and, apart from it, the processes of each VM
// leaf, for an answer about one VM that no other VM can crowd out.
type scanWalk struct {
	// res is the host-wide answer.
	res *pb.ScanResult
	// perVM holds, by VM leaf name, the processes in that leaf (at most
	// maxVMProcs each); perVMOver marks a leaf with more.
	perVM     map[string][]*pb.ScanEntry
	perVMOver map[string]bool
	// vmsOver: processes in more VM leaves than the walk keeps apart; an
	// answer about any VM is then unknown.
	vmsOver bool
}

// scan serves SCAN_VMM; vm, when set, asks about that VM leaf alone.
func (v *vmmBackend) scan(vm string) *pb.ScanResult {
	v.scanMu.Lock()
	defer v.scanMu.Unlock()
	// The starts in flight before the walk and after it: a start that ends
	// during the walk is in the first set, one that begins during it in the
	// second (and its process, once born, in the next walk).
	before := v.vms.inFlight()
	now := v.o.Now()
	w := v.lastScan
	if w == nil || now.Sub(v.lastAt) >= v.o.ScanEvery {
		w = walkProc(v.o.Proc, v.cfg, now.Add(v.o.ScanBudget), v.o.Now)
		v.lastScan, v.lastAt = w, now
	}
	if vm != "" && !guard.Off(guard.VMMScanPerVM) {
		return v.scanOne(w, vm, before)
	}
	return v.withStarting(w.res, before)
}

// scanOne is the answer about the VM leaf vm alone: the processes in its
// leaf and its start in flight (pid 0), with no escape entries. However many
// other VMs the host runs, they never make this answer overflow: only an
// incomplete walk, more than maxVMProcs processes in this leaf, or more VM
// leaves than the walk keeps apart do (vmms_overflow, unknown).
func (v *vmmBackend) scanOne(w *scanWalk, vm string, before []string) *pb.ScanResult {
	out := &pb.ScanResult{Unknown: w.res.GetUnknown(), VmmsOverflow: w.res.GetUnknown() || w.perVMOver[vm] || w.vmsOver}
	for _, e := range w.perVM[vm] {
		if c, ok := proto.Clone(e).(*pb.ScanEntry); ok {
			out.Vmms = append(out.Vmms, c)
		}
	}
	if !guard.Off(guard.VMMVMStartInFlight) && (slices.Contains(before, vm) || slices.Contains(v.vms.inFlight(), vm)) {
		out.Vmms = append(out.Vmms, &pb.ScanEntry{Cgroup: layout.ScopeCgroupPath + "/" + layout.VMsDir + "/" + vm})
	}
	return out
}

// withStarting adds, to a copy of res, one entry with pid 0 for every VMM
// start in flight before the walk (before) or after it: an agent never
// reads a VM as without a VMM while one is being started for it (pid 0:
// ask again).
func (v *vmmBackend) withStarting(res *pb.ScanResult, before []string) *pb.ScanResult {
	names := before
	for _, n := range v.vms.inFlight() {
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	if guard.Off(guard.VMMVMStartInFlight) {
		names = nil
	}
	if len(names) == 0 {
		return res
	}
	out, ok := proto.Clone(res).(*pb.ScanResult)
	if !ok {
		return res
	}
	slack := inFlightSlack
	for _, n := range names {
		e := &pb.ScanEntry{Cgroup: layout.ScopeCgroupPath + "/" + layout.VMsDir + "/" + n}
		if slack -= proto.Size(e) + 3; slack < 0 {
			out.VmmsOverflow = true
			break
		}
		out.Vmms = append(out.Vmms, e)
	}
	return out
}

// scanProc walks a proc file system until deadline: the host-wide answer.
func scanProc(proc string, cfg *config.Config, deadline time.Time, now func() time.Time) *pb.ScanResult {
	return walkProc(proc, cfg, deadline, now).res
}

// walkProc walks a proc file system until deadline.
func walkProc(proc string, cfg *config.Config, deadline time.Time, now func() time.Time) *scanWalk {
	res := &pb.ScanResult{}
	w := &scanWalk{res: res, perVM: map[string][]*pb.ScanEntry{}, perVMOver: map[string]bool{}}
	// Two bounds: the entries (escapes) and the VMMs inside their leaves.
	// A full list of either only marks its own overflow; the walk goes on
	// (each VM's processes are kept apart too).
	size, vmmSize := 0, 0
	maxVMs := cfg.VMLeafCapacity()
	defer func() {
		if res.Unknown {
			res.VmmsOverflow = true
		}
	}()
	ents, err := os.ReadDir(proc)
	if err != nil {
		res.Unknown = true
		return w
	}
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		if !now().Before(deadline) {
			res.Unknown = true
			return w
		}
		p, err := readProcess(proc, pid)
		if procGone(err) {
			continue // the process exited
		}
		if err != nil {
			res.Unknown = true
			continue
		}
		if p.kernel {
			continue
		}
		// A process that is reportable (outside the leaf it belongs in) is
		// an entry; any other process inside a VM leaf is a VMM to adopt.
		inVMLeaf := !reportable(p, cfg) && inLeaf(p.cgroup, layout.VMsDir)
		if !inVMLeaf && !reportable(p, cfg) {
			continue
		}
		e := &pb.ScanEntry{
			Pid: int32(p.pid), StartTime: p.start, Uid: p.uids[0], // #nosec G115 -- a pid fits in int32
			Cgroup: safeString(p.cgroup, readbackValueMaxBytes), Comm: safeString(p.comm, maxComm),
		}
		// Each entry costs its own size plus its tag and length (at most 3
		// bytes for an entry under 16 KiB).
		n := proto.Size(e) + 3
		if inVMLeaf {
			w.keep(p.cgroup, e, maxVMs)
			if len(res.Vmms) == maxVMMEntries || vmmSize+n > vmmScanBudget {
				res.VmmsOverflow = true
				if guard.Off(guard.VMMScanVMMBudgetApart) {
					break
				}
				continue
			}
			vmmSize += n
			res.Vmms = append(res.Vmms, e)
			continue
		}
		if len(res.Entries) == maxScanEntries {
			res.Overflow = true
			continue
		}
		if size+n > scanBudget && !guard.Off(guard.VMMScanEncodedSize) {
			res.Overflow = true
			continue
		}
		size += n
		res.Entries = append(res.Entries, e)
	}
	return w
}

// keep records e, a process in the VM leaf its cgroup names, apart for
// answers about that VM: at most maxVMProcs per leaf and maxVMs leaves.
func (w *scanWalk) keep(cgroup string, e *pb.ScanEntry, maxVMs int) {
	rest, _ := strings.CutPrefix(cgroup, layout.ScopeCgroupPath+"/"+layout.VMsDir+"/")
	name, _, _ := strings.Cut(rest, "/")
	if !layout.ValidName(layout.KindVM, name) {
		return
	}
	if _, seen := w.perVM[name]; !seen && len(w.perVM) >= maxVMs {
		w.vmsOver = true
		return
	}
	if len(w.perVM[name]) == maxVMProcs {
		w.perVMOver[name] = true
		return
	}
	w.perVM[name] = append(w.perVM[name], e)
}

// The scan's bounds within one response (the response bound less room for
// the request id, status, reason and flags): the entries (escapes) and the
// VMMs in their leaves each get their own half, and a reserve is kept for
// the starts in flight added to the VMMs.
const (
	scanBudget    = (wire.MaxResponse - 256) / 2
	inFlightSlack = 2048
	vmmScanBudget = (wire.MaxResponse-256)/2 - inFlightSlack
	maxVMMEntries = 128
	// maxVMProcs bounds the processes kept of one VM leaf for an answer
	// about that VM (a VMM is one process: the launcher execs it, and the
	// filter lets it create threads only).
	maxVMProcs = 8
)

// maxComm bounds a rendered command name (15 bytes, each escaped to 4).
const maxComm = 64

// safeString renders s as valid UTF-8, bounded to max bytes. Valid text is
// kept as it is (cut at a rune boundary). Otherwise every byte of an
// invalid sequence is written as \xNN and every backslash as \x5c, so the
// rendering is unambiguous (a name holding the text "\xff" differs from one
// holding the byte 0xff), and the cut falls between two escapes or runes,
// never inside an escape.
func safeString(s string, max int) string {
	if utf8.ValidString(s) {
		return truncate(s, max)
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		tok := s[i : i+n]
		switch {
		case r == utf8.RuneError && n <= 1:
			tok, n = fmt.Sprintf(`\x%02x`, s[i]), 1
		case r == '\\' && !guard.Off(guard.VMMScanEscapeUnambiguous):
			tok = `\x5c`
		}
		if b.Len()+len(tok) > max {
			break
		}
		b.WriteString(tok)
		i += n
	}
	return b.String()
}

// inRange reports whether id is in r.
func inRange(id uint32, r config.Range) bool {
	return r.Count > 0 && id >= r.Base && uint64(id) < uint64(r.Base)+uint64(r.Count)
}

// reportable applies the match rule and the expected-leaf rule.
func reportable(p procInfo, cfg *config.Config) bool {
	vm, slot, root := false, false, true
	for _, id := range p.uids {
		vm = vm || inRange(id, cfg.VMUIDs)
		slot = slot || inRange(id, cfg.SlotUIDs)
		root = root && id == 0
	}
	known := slices.Contains(knownWorkloads, p.comm)
	if guard.Off(guard.VMMScanMatchRule) {
		root = true
	}
	rootWorkload := root && known
	if !vm && !slot && !rootWorkload {
		return false
	}
	vmLeaf := inLeaf(p.cgroup, layout.VMsDir)
	helperLeaf := inLeaf(p.cgroup, layout.HelpersDir)
	switch {
	case vm:
		return !vmLeaf
	case slot:
		return !helperLeaf
	}
	return !vmLeaf && !helperLeaf
}

// procGone reports whether a read of a process's /proc files failed because
// the process exited during the read: its directory is gone (ENOENT), or a
// file of a process being reaped answers ESRCH. Every walk of /proc
// (walkProc, vmUIDsRunning, slotsInUse) skips such a process: it holds
// nothing any more.
func procGone(err error) bool {
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	return errors.Is(err, syscall.ESRCH) && !guard.Off(guard.VMMProcExitRaceSkipped)
}

// readProcess reads one process for the walks of /proc. It is readProc; a
// test replaces it to make a read race the process's exit.
var readProcess = readProc

// inLeaf reports whether a cgroup path is a leaf (or below one) of the
// scope directory parent.
func inLeaf(cgroup, parent string) bool {
	rest, ok := strings.CutPrefix(cgroup, layout.ScopeCgroupPath+"/"+parent+"/")
	return ok && rest != ""
}

// readProc reads stat, status and cgroup of one process.
func readProc(proc string, pid int) (procInfo, error) {
	dir := filepath.Join(proc, strconv.Itoa(pid))
	p := procInfo{pid: pid}
	stat, err := readBounded(filepath.Join(dir, "stat"))
	if err != nil {
		return p, err
	}
	if err := parseStat(stat, &p); err != nil {
		return p, err
	}
	status, err := readBounded(filepath.Join(dir, "status"))
	if err != nil {
		return p, err
	}
	if p.uids, err = statusIDs(status, "Uid:"); err != nil {
		return p, err
	}
	cg, err := readBounded(filepath.Join(dir, "cgroup"))
	if err != nil {
		return p, err
	}
	for _, line := range strings.Split(string(cg), "\n") {
		if rest, ok := strings.CutPrefix(line, "0::"); ok {
			p.cgroup = rest
		}
	}
	return p, nil
}

// parseStat reads the command name, flags and start time of a stat line.
// The command name may hold any byte, ')' included: it ends at the last
// ')'.
func parseStat(b []byte, p *procInfo) error {
	s := string(b)
	open, end := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
	if open < 0 || end < open {
		return errors.New("malformed stat")
	}
	p.comm = s[open+1 : end]
	f := strings.Fields(s[end+1:])
	if len(f) <= statStartField {
		return errors.New("short stat")
	}
	flags, err := strconv.ParseUint(f[statFlagsField], 10, 64)
	if err != nil {
		return fmt.Errorf("stat flags: %w", err)
	}
	if p.start, err = strconv.ParseUint(f[statStartField], 10, 64); err != nil {
		return fmt.Errorf("stat start time: %w", err)
	}
	p.kernel = flags&pfKthread != 0
	return nil
}

// readBounded reads a small file.
func readBounded(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxProcFile))
	if err != nil {
		return nil, err
	}
	return b, nil
}
