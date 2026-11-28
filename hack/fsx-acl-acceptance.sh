#!/usr/bin/env bash
# Copyright 2026.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# ACL-model acceptance run for internal/agent/storage/fsx. It creates real
# filesystems on loop devices, so it runs ONLY as root inside a disposable
# guest, never on a shared host.
#
# SIDE EFFECTS (all on the guest; none are undone except where stated):
#   - creates loop devices, a filesystem image (3 GiB, sparse) and mounts, all
#     under WORK; the EXIT trap unmounts and detaches them;
#   - adds the users fsxagent (61001), fsxvm (62001) and fsxother (63001),
#     kept after the run;
#   - sets /dev/kvm to mode 0666 so the unprivileged per-VM uid can run the
#     VMM; the EXIT trap restores the previous mode;
#   - with "selinux": loads the policy modules vrtg_test, vrtg_perm and
#     vrtg_ch_harvest, disables dontaudit rules (semodule -DB), relabels files
#     under WORK and the VMM binary, and runs a permissive domain for a while;
#     the EXIT trap removes the vrtg_* modules and runs semodule -B.
#
# Guards: it refuses to run unless it is root, systemd-detect-virt reports a
# virtual machine, FSX_ACCEPT_DISPOSABLE_GUEST=yes is set, and WORK is a new or
# empty directory under /srv or /var/tmp (WORK defaults to a fresh, unique
# name, so a repeat run in the same guest gets its own). It drives the agent side (the compiled fsx
# test, run as an unprivileged agent user) and the other actors: the per-VM
# uid, an unrelated uid and a real Cloud Hypervisor.
#
# Usage: fsx-acl-acceptance.sh <xfs|ext4> [selinux]
#   FSX_TEST     compiled test binary (default /opt/fsx-accept/fsx.test), built with
#                CGO_ENABLED=0 go test -c -tags virtrigaud_dev ./internal/agent/storage/fsx
#   CH           cloud-hypervisor binary (default /opt/spike/cloud-hypervisor)
#   CH_REMOTE    ch-remote binary (default /opt/spike/ch-remote)
#   FIRMWARE     CLOUDHV.fd (default /opt/spike/CLOUDHV.fd)
#   WORK         scratch directory, new or empty, under /srv or /var/tmp
#                (default /srv/fsx-accept.<epoch>.<pid>)
#
# With "selinux" the guest must be enforcing; the script builds a small test
# policy, runs Cloud Hypervisor in a confined domain with per-VM categories
# and checks that only files labelled for that VM can be opened. See
# selinux_phase below.
set -euo pipefail

FSTYPE=${1:?usage: $0 <xfs|ext4> [selinux]}
MODE=${2:-plain}
FSX_TEST=${FSX_TEST:-/opt/fsx-accept/fsx.test}
CH=${CH:-/opt/spike/cloud-hypervisor}
CH_REMOTE=${CH_REMOTE:-/opt/spike/ch-remote}
FIRMWARE=${FIRMWARE:-/opt/spike/CLOUDHV.fd}
WORK=${WORK:-/srv/fsx-accept.$(date +%s).$$}

die() { echo "fsx-acl-acceptance: refusing to run: $*" >&2; exit 2; }
[ "$(id -u)" -eq 0 ] || die "must run as root"
command -v systemd-detect-virt >/dev/null 2>&1 || die "systemd-detect-virt not found"
systemd-detect-virt --vm -q || die "not inside a virtual machine"
[ "${FSX_ACCEPT_DISPOSABLE_GUEST:-}" = yes ] || die "set FSX_ACCEPT_DISPOSABLE_GUEST=yes to confirm this guest is disposable"
# Resolve symlinks first, so a symlinked parent cannot satisfy the prefix test.
WORK=$(realpath -m -- "$WORK") || die "cannot resolve WORK"
case "$WORK" in
*/../* | */.. | *'
'*) die "WORK contains a dot-dot component" ;;
/srv/?* | /var/tmp/?*) ;;
*) die "WORK must be under /srv or /var/tmp" ;;
esac
if [ -e "$WORK" ]; then
	[ -d "$WORK" ] && [ ! -L "$WORK" ] || die "WORK exists and is not a directory"
	[ -z "$(ls -A "$WORK")" ] || die "WORK exists and is not empty"
fi

AGENT_UID=61001
VM_UID=62001
OTHER_UID=63001
POOL=$WORK/mnt/$FSTYPE
IMG=$WORK/$FSTYPE.img
OUT=$WORK/out-$FSTYPE-$MODE
CH_PID=""
LOOP=""
KVM_MODE=$(stat -c %a /dev/kvm 2>/dev/null || true)
pass=0
fail=0

mkdir -p "$WORK/mnt/$FSTYPE" "$OUT" "$WORK/sock"
exec > >(tee -a "$OUT/run.log") 2>&1

say() { echo "[$(date -u +%T)] $*"; }
ok() { pass=$((pass + 1)); say "PASS: $*"; }
bad() { fail=$((fail + 1)); say "FAIL: $*"; }
check() { # check "description" cmd...
	local d=$1; shift
	if "$@" >/dev/null 2>&1; then ok "$d"; else bad "$d"; fi
}
check_denied() { # check_denied "description" cmd...
	local d=$1; shift
	if "$@" >/dev/null 2>&1; then bad "$d (was allowed)"; else ok "$d"; fi
}

as() { # as uid cmd... : run with only that uid/gid, no supplementary groups
	local u=$1; shift
	setpriv --reuid="$u" --regid="$u" --clear-groups "$@"
}

cleanup() {
	if [ -n "$CH_PID" ] && kill -0 "$CH_PID" 2>/dev/null; then kill "$CH_PID" 2>/dev/null || true; fi
	mountpoint -q "$POOL" && umount "$POOL" || true
	[ -n "$LOOP" ] && losetup -d "$LOOP" 2>/dev/null || true
	[ -n "$KVM_MODE" ] && chmod "$KVM_MODE" /dev/kvm 2>/dev/null || true
	if [ "$MODE" = selinux ]; then
		local m
		for m in vrtg_perm vrtg_ch_harvest vrtg_test; do semodule -r "$m" >/dev/null 2>&1 || true; done
		semodule -B >/dev/null 2>&1 || true
	fi
}
trap cleanup EXIT

ensure_users() {
	for spec in "fsxagent:$AGENT_UID" "fsxvm:$VM_UID" "fsxother:$OTHER_UID"; do
		id "${spec%%:*}" >/dev/null 2>&1 || useradd -M -r -u "${spec##*:}" -s /usr/sbin/nologin "${spec%%:*}"
	done
	chmod 666 /dev/kvm
	chown "$VM_UID" "$WORK/sock"
	chmod 755 "$WORK" "$WORK/mnt"
}

mkpool() {
	[ -f "$IMG" ] || truncate -s 3G "$IMG"
	LOOP=$(losetup --show -f "$IMG")
	case $FSTYPE in
	xfs) mkfs.xfs -q -f -m reflink=1,crc=1 "$LOOP" ;;
	ext4) mkfs.ext4 -q -F "$LOOP" ;;
	*) echo "unsupported fs $FSTYPE" >&2; exit 2 ;;
	esac
	mount "$LOOP" "$POOL"
	chown "$AGENT_UID:$AGENT_UID" "$POOL"
	chmod 0711 "$POOL"
	say "pool: $(findmnt -no SOURCE,FSTYPE,OPTIONS "$POOL")"
	say "kernel: $(uname -r)"
}

agent() { # agent phase [expect]
	as "$AGENT_UID" env FSX_ACCEPT_POOL="$POOL" FSX_ACCEPT_VMUID="$VM_UID" FSX_ACCEPT_PHASE="$1" \
		FSX_ACCEPT_EXPECT="${2:-}" FSX_ACCEPT_LABEL="${LABEL:-}" FSX_ACCEPT_DIRLABEL="${DIRLABEL:-}" \
		"$FSX_TEST" -test.run '^TestACLModelAcceptance$' -test.v -test.count=1 >"$OUT/agent-$1-${2:-none}.log" 2>&1
}

BIND=$POOL/vms/vm-acc/00112233445566778899aabbccddeeff
DISK=$BIND/disk.raw
SEED=$BIND/seed.iso

# start_ch runs Cloud Hypervisor in the background behind the command words
# given as arguments (for example setpriv ...). The prefix must exec the
# binary so that $! is the exact Cloud Hypervisor pid; a shell function as
# prefix would leave $! naming a subshell.
start_ch() {
	rm -f "$WORK/sock/ch.sock"
	"$@" "$CH" --api-socket path="$WORK/sock/ch.sock" --firmware "$FIRMWARE" \
		--disk path="${CH_DISK:-$DISK}",image_type=raw,direct=on path="${CH_SEED:-$SEED}",image_type=raw,readonly=on \
		--cpus boot=1 --memory size=256M --serial null --console off >"$OUT/ch.out" 2>&1 &
	CH_PID=$!
	local i
	for i in $(seq 1 40); do
		if [ -S "$WORK/sock/ch.sock" ] && "$CH_REMOTE" --api-socket "$WORK/sock/ch.sock" info 2>/dev/null | grep -q '"state":"Running"'; then
			return 0
		fi
		kill -0 "$CH_PID" 2>/dev/null || { say "CH exited early:"; sed 's/^/    /' "$OUT/ch.out" | head -20; CH_PID=""; return 1; }
		sleep 0.5
	done
	say "CH did not reach Running:"; sed 's/^/    /' "$OUT/ch.out" | head -20
	return 1
}

stop_ch() {
	[ -n "$CH_PID" ] || return 0
	kill "$CH_PID" 2>/dev/null || true
	wait "$CH_PID" 2>/dev/null || true
	CH_PID=""
}

ch_has_odirect() { # the disk fd of the running CH carries O_DIRECT (040000 octal)
	local fd flags
	for fd in /proc/"$CH_PID"/fd/*; do
		[ "$(readlink "$fd")" = "$DISK" ] || continue
		flags=$(awk '/^flags:/{print $2}' "/proc/$CH_PID/fdinfo/$(basename "$fd")")
		[ $((8#$flags & 8#40000)) -ne 0 ] && return 0
	done
	return 1
}

ch_holds_locks() { # /proc/locks lists OFD locks for the disk and the seed inodes
	local d s
	d=$(stat -c %i "$DISK"); s=$(stat -c %i "$SEED")
	grep -q ":$d " /proc/locks && grep -q ":$s " /proc/locks
}

plain_phase() {
	say "== create (agent, model A order)"
	check "agent creates the tree in model A order and verifies it" agent create
	grep -h 'ACC' "$OUT/agent-create-none.log" || sed 's/^/    /' "$OUT/agent-create-none.log" | tail -20
	getfacl -p "$BIND" "$DISK" "$SEED" 2>&1 | tee "$OUT/getfacl-1.txt"
	stat -c '%n %U %a' "$POOL" "$POOL/vms" "$BIND" "$DISK" "$SEED"

	say "== DAC: per-VM uid, another uid, no capabilities for the agent"
	check "vm uid reads disk with O_DIRECT" as "$VM_UID" dd if="$DISK" of=/dev/null bs=4096 count=1 iflag=direct
	check "vm uid writes disk with O_DIRECT" as "$VM_UID" dd of="$DISK" bs=4096 count=1 oflag=direct conv=notrunc if=/dev/zero
	check "vm uid reads seed" as "$VM_UID" dd if="$SEED" of=/dev/null bs=4096 count=1
	check_denied "vm uid cannot write seed" as "$VM_UID" dd of="$SEED" bs=1 count=1 conv=notrunc if=/dev/zero
	check_denied "vm uid cannot create files in the binding directory" as "$VM_UID" touch "$BIND/new"
	check_denied "vm uid cannot list the binding directory" as "$VM_UID" ls "$BIND"
	check_denied "vm uid cannot chmod the disk" as "$VM_UID" chmod 0777 "$DISK"
	check_denied "vm uid cannot rename the disk" as "$VM_UID" mv "$DISK" "$BIND/x"
	check_denied "vm uid cannot unlink the disk" as "$VM_UID" rm "$DISK"
	check_denied "vm uid cannot remove the ACL" as "$VM_UID" setfacl -b "$DISK"
	check_denied "other uid cannot read the disk" as "$OTHER_UID" dd if="$DISK" of=/dev/null bs=4096 count=1
	check_denied "other uid cannot read the seed" as "$OTHER_UID" dd if="$SEED" of=/dev/null bs=4096 count=1
	check_denied "other uid cannot traverse the binding directory" as "$OTHER_UID" stat "$DISK"
	check "agent still owns and can reopen the disk read-write" as "$AGENT_UID" dd if="$DISK" of=/dev/null bs=4096 count=1
	check "no default ACL on the pool tree" bash -c "! getfacl -p -R '$POOL' 2>/dev/null | grep -q '^default:'"

	say "== pins with the VMM stopped"
	check "write pins on seed and disk succeed with no VMM" agent pin ok

	say "== Cloud Hypervisor $("$CH" --version) as the per-VM uid"
	if start_ch setpriv --reuid="$VM_UID" --regid="$VM_UID" --clear-groups; then
		ok "CH opened disk (O_DIRECT) and seed through the ACL and reached Running"
		check "CH holds OFD locks on the disk and the seed" ch_holds_locks
		grep -E "$(stat -c %i "$DISK")|$(stat -c %i "$SEED")" /proc/locks | tee "$OUT/proc-locks.txt" || true
		check "disk fd of CH carries O_DIRECT" ch_has_odirect
		say "== pins with the VMM running"
		check "write pins on seed and disk are refused while CH runs" agent pin busy
		stop_ch
		check "write pins succeed again after CH stopped" agent pin ok
	else
		bad "CH did not start through the ACL"
		sed 's/^/    ch.out: /' "$OUT/ch.out" | head
	fi

	say "== remount: exact ACL entry set"
	umount "$POOL"
	mount "$LOOP" "$POOL"
	check "exact ACL entry set after remount (agent verify)" agent verify
	grep -h 'ACC' "$OUT/agent-verify-none.log" || true
	getfacl -p "$BIND" "$DISK" "$SEED" 2>&1 | tee "$OUT/getfacl-2.txt"
	check "ACL listing unchanged by the remount" diff "$OUT/getfacl-1.txt" "$OUT/getfacl-2.txt"
}

main() {
	ensure_users
	mkpool
	if [ "$MODE" = selinux ]; then
		selinux_phase
	else
		plain_phase
	fi
	say "RESULT $FSTYPE/$MODE: $pass passed, $fail failed"
	[ "$fail" -eq 0 ]
}

# ---------------------------------------------------------------------------
# SELinux variant. The guest must be enforcing. A small test policy gives
# Cloud Hypervisor its own domain with per-VM categories and a VM image type;
# the rules the VMM itself needs (kvm, procfs, memfd, ...) are harvested with
# audit2allow from a run in a permissive domain, so only the rules about the
# pool files are written by hand. The checks:
#   - files labelled for the VM (type and categories) open through the ACL;
#   - a disk that carries its parent directory's default label is denied;
#   - a disk labelled with another VM's categories is denied.
# ---------------------------------------------------------------------------
IMG_TYPE=vrtg_vm_image_t
DIR_TYPE=vrtg_vm_dir_t
CATS_OWN=s0:c10,c20
CATS_OTHER=s0:c30,c40
CH_DOMAIN=vrtg_ch_t

write_policy() {
	cat >"$OUT/vrtg_test.te" <<'TE'
module vrtg_test 1.0;

require {
	type unconfined_t;
	role unconfined_r;
	attribute domain, mcs_constrained_type, file_type, exec_type, non_security_file_type;
	class process { transition noatsecure siginh rlimitinh };
	class file { read write open getattr ioctl lock append execute entrypoint map create unlink rename setattr relabelfrom relabelto execute_no_trans };
	class dir { search getattr read open add_name remove_name write create };
	class sock_file { create write unlink getattr setattr };
}

type vrtg_ch_t;
typeattribute vrtg_ch_t domain, mcs_constrained_type;
type vrtg_ch_exec_t;
typeattribute vrtg_ch_exec_t file_type, exec_type, non_security_file_type;
type vrtg_vm_image_t;
typeattribute vrtg_vm_image_t file_type, non_security_file_type;
type vrtg_vm_dir_t;
typeattribute vrtg_vm_dir_t file_type, non_security_file_type;
type vrtg_run_t;
typeattribute vrtg_run_t file_type, non_security_file_type;

role unconfined_r types vrtg_ch_t;

allow unconfined_t vrtg_ch_t:process { transition noatsecure siginh rlimitinh };
allow vrtg_ch_t vrtg_ch_exec_t:file { entrypoint read execute open getattr map };
allow unconfined_t vrtg_ch_exec_t:file { read execute open getattr map execute_no_trans };

# The only rules about the pool: the VMM may open VM images and traverse the
# directories; the categories decide which VM's files.
allow vrtg_ch_t vrtg_vm_image_t:file { open read write getattr ioctl lock append map };
allow vrtg_ch_t vrtg_vm_dir_t:dir { search getattr };
TE
	checkmodule -M -m -o "$OUT/vrtg_test.mod" "$OUT/vrtg_test.te"
	semodule_package -o "$OUT/vrtg_test.pp" -m "$OUT/vrtg_test.mod"
	semodule -i "$OUT/vrtg_test.pp"
	cat >"$OUT/vrtg_perm.te" <<'TE'
module vrtg_perm 1.0;
require { type vrtg_ch_t; }
permissive vrtg_ch_t;
TE
	checkmodule -M -m -o "$OUT/vrtg_perm.mod" "$OUT/vrtg_perm.te"
	semodule_package -o "$OUT/vrtg_perm.pp" -m "$OUT/vrtg_perm.mod"
}

label_tree() {
	chcon -t "$DIR_TYPE" "$WORK" "$WORK/mnt" "$POOL" "$POOL/vms" "$POOL/vms/vm-acc"
	chcon -t vrtg_run_t "$WORK/sock"
	chcon -t vrtg_ch_exec_t "$CH"
}

avc_count() { # avc_count name: enforcing denials naming the file for the CH domain
	grep -h 'type=AVC' /var/log/audit/audit.log | grep 'permissive=0' | grep -c "name=\"$1[^\"]*\".*$CH_DOMAIN" || true
}

ch_running_confined() { # ch_running_confined categories
	start_ch setpriv --reuid="$VM_UID" --regid="$VM_UID" --clear-groups \
		runcon -t "$CH_DOMAIN" -l "$1" --
}

selinux_phase() {
	[ "$(getenforce)" = Enforcing ] || { bad "guest is not enforcing"; return 1; }
	say "SELinux: $(sestatus | grep -E 'Current mode|Loaded policy' | tr '\n' ' ')"
	semodule -DB
	write_policy

	say "== create with labels (agent sets security.selinux on the fd, before publish)"
	LABEL="unconfined_u:object_r:$IMG_TYPE:$CATS_OWN"
	DIRLABEL="unconfined_u:object_r:$DIR_TYPE:$CATS_OWN"
	export LABEL DIRLABEL
	check "agent creates, labels and verifies the tree" agent create
	grep -h 'ACC' "$OUT/agent-create-none.log" || sed 's/^/    /' "$OUT/agent-create-none.log" | tail -20
	label_tree
	ls -Z "$BIND" "$POOL/vms" | tee "$OUT/ls-Z.txt"

	# Two more files in the binding directory, for the negative cases, with
	# the same DAC (ACL) as the real disk so that only SELinux can refuse.
	as "$AGENT_UID" truncate -s 64M "$BIND/disk-default.raw"
	as "$AGENT_UID" truncate -s 64M "$BIND/disk-other.raw"
	for f in disk-default.raw disk-other.raw; do
		as "$AGENT_UID" setfacl -m "u:$VM_UID:rw" "$BIND/$f"
	done
	chcon -t "$IMG_TYPE" -l "$CATS_OTHER" "$BIND/disk-other.raw"
	ls -Z "$BIND" | tee -a "$OUT/ls-Z.txt"
	check "default-labelled file inherited the directory type, not the image type" \
		bash -c "ls -Z '$BIND/disk-default.raw' | grep -q ':$DIR_TYPE:'"

	say "== harvest the VMM's own rules from a permissive run"
	semodule -i "$OUT/vrtg_perm.pp"
	if ch_running_confined "$CATS_OWN"; then
		ok "CH reaches Running in the (permissive) test domain"
		stop_ch
	else
		bad "CH did not reach Running in the permissive test domain"
		sed 's/^/    ch.out: /' "$OUT/ch.out" | head
	fi
	grep -h 'type=AVC' /var/log/audit/audit.log | grep -E "scontext=[^ ]*:$CH_DOMAIN:|tcontext=[^ ]*:$CH_DOMAIN:" |
		grep -vE "$IMG_TYPE|$DIR_TYPE" >"$OUT/harvest.avc" || true
	say "harvested $(wc -l <"$OUT/harvest.avc") AVC records"
	(cd "$OUT" && audit2allow -M vrtg_ch_harvest <"$OUT/harvest.avc" >/dev/null 2>&1) || true
	[ -f "$OUT/vrtg_ch_harvest.pp" ] && semodule -i "$OUT/vrtg_ch_harvest.pp"
	semodule -r vrtg_perm
	check "the test domain is enforcing" bash -c "! semodule -l | grep -q '^vrtg_perm'"

	say "== enforcing: confined CH with per-VM categories ($CATS_OWN)"
	if ch_running_confined "$CATS_OWN"; then
		ok "CH opens the labelled disk (O_DIRECT) and seed through ACL and label and reaches Running"
		check "CH holds OFD locks on the disk and the seed" ch_holds_locks
		check "disk fd of CH carries O_DIRECT" ch_has_odirect
		check "confined CH runs in the test domain with the VM's categories" \
			bash -c "ps -o label= -p $CH_PID | grep -q '$CH_DOMAIN:$CATS_OWN'"
		check "write pins refused while the confined CH runs" agent pin busy
		stop_ch
		check "write pins succeed after CH stopped" agent pin ok
	else
		bad "confined CH could not open the labelled files"
		sed 's/^/    ch.out: /' "$OUT/ch.out" | head
		grep -h 'type=AVC' /var/log/audit/audit.log | grep "$CH_DOMAIN" | tail -5 | sed 's/^/    avc: /'
	fi

	say "== enforcing: a disk with the directory's default label is denied"
	CH_DISK="$BIND/disk-default.raw" CH_SEED="$SEED"
	export CH_DISK CH_SEED
	n=$(avc_count disk-default)
	if ch_running_confined "$CATS_OWN"; then
		bad "CH opened a disk that is not labelled for VM images"
		stop_ch
	else
		ok "CH cannot open the default-labelled disk"
		check "the refusal is an SELinux denial for that file" test "$(avc_count disk-default)" -gt "$n"
	fi
	say "AVC for the default-labelled disk:"
	grep -h 'type=AVC' /var/log/audit/audit.log | grep 'disk-default' | tail -2 | sed 's/^/    /' || true

	say "== enforcing: a disk labelled with another VM's categories ($CATS_OTHER) is denied"
	CH_DISK="$BIND/disk-other.raw" CH_SEED="$SEED"
	n=$(avc_count disk-other)
	if ch_running_confined "$CATS_OWN"; then
		bad "CH opened another VM's disk"
		stop_ch
	else
		ok "CH cannot open a disk with another VM's categories"
		check "the refusal is an SELinux denial for that file" test "$(avc_count disk-other)" -gt "$n"
	fi
	say "AVC for the other-category disk:"
	grep -h 'type=AVC' /var/log/audit/audit.log | grep 'disk-other' | tail -2 | sed 's/^/    /' || true
	unset CH_DISK CH_SEED

	say "== remount: labels and ACLs survive"
	umount "$POOL"
	mount "$LOOP" "$POOL"
	check "exact ACL entry set and labels after remount" agent verify
	semodule -B
}

main
