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

// Package hostsup is the per-host agent's side of its privileged host
// helpers (development builds only): the protocol (hostsuppb), the roles
// (role), the helper configuration (config), the cgroup layout (layout), the
// helpers themselves (server) and the agent's client (client). This file
// holds no code: it is the contract an agent follows to run a VM's VMM
// through the helpers.
//
// # Running a VM's VMM
//
// Host prerequisites. helper.json enables VM leaves (vmLeaves, with the cap
// on VM leaves, the largest memory.max and pids.max of one) and names
// kvmGID, the group of /dev/kvm; without both every VM verb answers NOT_YET
// leaf_kind_vm. The static Cloud Hypervisor v54.0 release binary is
// installed root-owned, mode 0711, at profile.CloudHypervisorPath and its
// firmware root-owned, mode 0644, at profile.CloudHypervisorFirmwarePath;
// the launcher was built with both digests (hack/cloud-hypervisor-static.sh,
// hack/launcher.sh) and the vmm helper with the launcher's (make
// build-helper). The host has KVM and Landlock (the profile requires it).
//
// The agent sends, per VM, in this order (gen is the VM scope's cgroup id,
// ScopeInfo.cgroup_id, sent as Request.scope_generation on every vmm verb;
// <vm> is the VM's name in the leaf grammar ^[0-9a-z-]{1,128}$, the
// VirtualMachine uid; <uid> is the VM's uid from the agent's per-host uid
// claim):
//
//  1. ENSURE_SCOPE (scope role), once per host: a scope made before VM leaves
//     were configured is repaired to give vms/ room for them.
//
//  2. CREATE_LEAF{kind: LEAF_KIND_VM, name: <vm>, limits, vm_uid} (vmm
//     role; client.CreateLeaf with layout.KindVM). limits.memory_max must
//     cover the guest memory and the VMM's own (guest MiB << 20 plus a few
//     hundred MiB; 0 asks for the configured maximum), pids_max the vCPUs
//     and the VMM's threads (vCPUs + 64 at least), cpu_weight is 0 or
//     1..10000. vm_uid is optional here: 0 leaves the binding as it is, <uid>
//     binds it now. LeafInfo.vm_uid answers the leaf's binding (0 for none).
//     A CREATE_LEAF while the leaf holds a process answers LEAF_BUSY and
//     changes nothing.
//
//  3. The binding: the helper binds <uid> to the leaf (at CREATE_LEAF with a
//     vm_uid, else at the first SPAWN), written durably before it answers,
//     only when <uid> is inside the configured VM uid range (and never root,
//     the agent's, the signer's, the anchor's or a slot uid, whatever the
//     configuration says), bound to no
//     other VM leaf and run by no process of another VM leaf; a leaf already
//     bound accepts only the same uid (TARGET_MISMATCH otherwise). The
//     binding lasts until REMOVE_LEAF finds the leaf gone.
//
//  4. The agent's files, as itself (no capability), on a configured pool: the
//     VM's binding directory (the root disk, the data disks and the NoCloud
//     seed, raw images, inside it), with exactly one named-user access ACL
//     entry for <uid>, search only (--x; the owning group and others nothing,
//     the mask no more); the disks with one entry for <uid> rw-, the seed r--.
//     It opens the binding directory O_RDONLY|O_DIRECTORY (never O_PATH).
//     Every directory above it must let <uid> search it: the VMM opens the
//     disks by path.
//
//  5. The API socket: the agent's own AF_UNIX stream socket, already bound
//     (in a directory only it can reach) and already listening
//     (VMSpawn.APIListener). The agent passes the listening descriptor; the
//     VMM serves it as is (--api-socket fd=3: Cloud Hypervisor v54.0 wraps
//     the inherited descriptor without binding it) and never binds, listens,
//     creates or removes a socket path: the launcher's filter denies bind
//     and leaves listen unlisted, so a second listen() that would reset the
//     socket's peer credentials cannot happen. The VMM needs no access to
//     the socket's directory; the agent connects through its own permissions.
//     The helper clears O_NONBLOCK on the received descriptor, past every
//     check and right before the start, so a refused SPAWN leaves it as it
//     was (a Go listener's file is non-blocking; the flag belongs to the
//     open file description the agent shares, so the agent must not accept
//     on its copy afterwards).
//
//  6. SPAWN (vmm role, the only verb that carries descriptors; client.Spawn
//     with SpawnRequest.VM and SpawnRequest.VMUID):
//
//     Request{request_id, op_id: empty or the agent operation (audit only),
//     scope_generation: gen, spawn: Spawn{kind: LEAF_KIND_VM, leaf: <vm>,
//     vm_uid: <uid>, profile: PROFILE_CLOUD_HYPERVISOR (4),
//     profile_version: 1, params: [{slot: 0, number: vCPUs 1..64},
//     {slot: 1, number: guest memory in MiB 128..1048576}], fd_count: 4}}
//     with no reservation_id and no limits, and the four descriptors of the
//     VMM's spawn (listed below) by SCM_RIGHTS. The two parameters size the
//     VMM's limits (RLIMIT_AS, RLIMIT_NPROC) and must be the ones vm.create
//     names.
//
//     The VMM's command line is `cloud-hypervisor --api-socket fd=3` and
//     nothing else; it waits for vm.create. The answer Started{pid,
//     start_time, vm_uid, slot_uid: 0, readiness} comes with one
//     descriptor, a pidfd of the VMM, which the caller owns (client.Spawn
//     checks it is a pidfd of pid and that vm_uid is <uid>). The helper
//     answers OK only after the launcher reported the VMM's credentials,
//     filter and Landlock ABI and it sampled the running VMM from /proc (uid,
//     gid, the kvm group alone, no capability, no new privileges, its
//     filters, its leaf, its limits). There is no WAIT for a VMM: the helper
//     reaps it and keeps no exit status. The pidfd polls readable once the
//     VMM exited; (pid, start_time) identify it.
//
//  7. vm.create through the API socket: cpus (boot = the vCPUs), memory
//     (size = the memory MiB << 20), payload.firmware =
//     profile.CloudHypervisorFirmwarePath, which the VMM opens again by path
//     (not through the launcher's descriptor): Landlock's rule is keyed on
//     the file the launcher verified, so the open succeeds only while the
//     path still names that file, and no other firmware is readable), disks by path
//     inside the binding directory (the root disk raw read-write, data disks
//     raw read-write, the seed raw readonly; image_type raw; io_uring and
//     asynchronous I/O may be disabled, the filter denies them anyway),
//     serial Tty (written to the VMM's standard output), console Off, no net,
//     rng left at its default (/dev/urandom). Then vm.boot. Landlock lets the
//     VMM read and write existing files beneath the binding directory only
//     (and /dev/kvm, /dev/urandom and the firmware); it can create, remove or
//     truncate none.
//
//  8. While it runs: vm.info, vm.power-button, vm.shutdown, vmm.shutdown, ...
//     over the API. The VMM does not honour SIGTERM (it may not create the
//     socket pair its signal thread needs): a graceful stop is
//     vm.power-button or vm.shutdown, then vmm.shutdown, followed by the
//     pidfd.
//
//  9. Stop by force (the fence): KILL_LEAF{kind: LEAF_KIND_VM, name: <vm>,
//     deadline_ms}: every process of the leaf is killed and the answer comes
//     once the leaf is empty (an absent leaf is already dead); the agent then
//     re-reads cgroup.events itself (storage/vmmfence).
//
//  10. Teardown: KILL_LEAF, then REMOVE_LEAF{kind: LEAF_KIND_VM, name: <vm>},
//     which is refused LEAF_BUSY while the leaf holds a process or the helper
//     knows the VMM runs, and releases the binding once the leaf is gone (an
//     absent leaf releases it too). Remove the VM's files, or their entries
//     for <uid>, first: another VM may then claim <uid>.
//
// # The descriptors of a VMM's spawn
//
// In this order (the workload sees them as 1, 2, 3 and 4; the firmware,
// which the launcher opens and verifies itself, is 5):
//
//	serial console     a pipe's write end (O_WRONLY) the agent drains into
//	                   its bounded serial file (the serial port in Tty mode
//	                   writes to standard output); never a file, which the
//	                   helper refuses: an undrained pipe stalls or fails the
//	                   writer instead of filling a file system
//	VMM log            another pipe's write end, drained by the agent
//	API socket         the agent's bound, listening AF_UNIX stream socket
//	binding directory  the VM's binding directory, O_RDONLY|O_DIRECTORY, on
//	                   a pool, one search-only ACL entry for <uid>
//
// Standard input is /dev/null (the helper's).
//
// # One VMM per VM
//
// A SPAWN while the leaf holds a process, or while the helper knows the
// VM's VMM runs (one that left its leaf included), answers LEAF_BUSY
// leaf_populated and starts nothing. KILL_LEAF, REMOVE_LEAF, CREATE_LEAF and
// SPAWN of one VM are serialised in the helper.
//
// # Restarts
//
// A VMM lives in its VM leaf, not in a helper's or the agent's unit, and
// outlives both. A restarted vmm helper adopts the VMMs it finds in VM
// leaves (pidfds, start times checked; every uid of the process the one
// durably bound to the VM, and the process still in the VM's leaf once
// pinned) and keeps refusing a second VMM for them; a process it does not
// adopt still keeps the leaf populated. An agent that lost its pidfd re-adopts through SCAN_VMM: VMMs
// (client.ScanResult.VMMs) holds every process inside a VM leaf with its
// pid, start time, uid and cgroup (/vrtg.slice/vrtg-vms.scope/vms/<vm>); the
// agent opens a pidfd of the pid and scans again to see the same (pid,
// start time) before trusting it. A scan about one VM (ScanVMM.vm,
// client.ScanVMMFor) lists only that VM leaf's processes and its start in
// flight, so no other VM can crowd its VMM out of the answer.
//
// # Refusals
//
// Of the VM verbs (Status/reason; nothing was started):
//
//	NOT_YET/leaf_kind_vm         VM leaves are not configured on this host
//	BAD_REQUEST/invalid          a name outside the grammar, a parameter out of
//	                             range or missing, a reservation or limits on
//	                             a VMM spawn, a profile that is not a VM's
//	BAD_REQUEST/fd_map           a descriptor missing, of the wrong type or
//	                             access mode, or an API socket that is not a
//	                             listening AF_UNIX stream socket
//	OUT_OF_RANGE/range           <uid> outside the VM uid range, or a limit
//	                             above the configured maximum
//	TARGET_MISMATCH/target       <uid> is not the leaf's binding, or is bound
//	                             to or runs in another VM leaf, or the binding
//	                             directory is not on a configured pool
//	TARGET_MISMATCH/slot_acl     the binding directory's access ACL is not
//	                             exactly one search entry for <uid>
//	LEAF_UNKNOWN/leaf_missing    SPAWN before CREATE_LEAF, or the leaf is gone
//	LEAF_BUSY/leaf_populated     the VM's VMM runs (SPAWN, CREATE_LEAF,
//	                             REMOVE_LEAF)
//	OUT_OF_RANGE/leaf_count      the VM leaf (or binding) cap is reached
//	SCOPE_GENERATION/generation  gen is not the live scope
//	LAUNCHER_UNVERIFIED/...      the launcher or the helper's own binary
//	BUSY/draining                the helper drains for a restart
//	READINESS_FAILED/readiness   the report or the sample did not show the
//	                             expected VMM (it was killed)
//	SPAWN_FAILED/exec            the launcher refused a step or the exec
//	INTERNAL/internal            the VM uid record could not be read or written
package hostsup
