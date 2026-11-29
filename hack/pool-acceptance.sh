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

# Storage pool acceptance run for internal/agent/storage/pool. It builds real
# block-device stacks (loop devices, LVM, dm-crypt, a partitioned loop
# device, an LVM snapshot), real XFS and ext4 filesystems and a cgroup v2 VM
# scope, so it runs ONLY as root inside a disposable guest, never on a shared
# host.
#
# SIDE EFFECTS (all on the guest; the EXIT trap undoes them unless stated):
#   - creates sparse images under WORK, loop devices for them, a volume group
#     named vrtgacc<pid> with its logical volumes and one snapshot, two
#     dm-crypt mappings (vrtgacc<pid>-c1, -c2, keyed by a random key file
#     under WORK) and mounts under WORK/mnt; the trap unmounts, closes,
#     removes the key file and the volume group and detaches the loop
#     devices;
#   - creates the cgroup /sys/fs/cgroup/vrtg-accept-<pid> and its VM leaves,
#     and briefly runs a sleep process inside one leaf; the trap kills it by
#     exact pid and removes the cgroups;
#   - adds the user poolagent (61101), kept after the run.
#
# Guards: it refuses to run unless it is root, systemd-detect-virt reports a
# virtual machine, POOL_ACCEPT_DISPOSABLE_GUEST=yes is set, and WORK is a new
# or empty directory under /srv or /var/tmp (WORK defaults to a fresh, unique
# name). The agent side is the compiled pool test (TestPoolAcceptance), run as
# the unprivileged agent user against the guest's real sysfs, udev database
# and mount table; processes it starts in the background are stopped by
# exact pid.
#
# Usage: pool-acceptance.sh
#   POOL_TEST  compiled test binary (default /opt/pool-accept/pool.test), built with
#              CGO_ENABLED=0 go test -c -tags virtrigaud_dev ./internal/agent/storage/pool
#   WORK       scratch directory, new or empty, under /srv or /var/tmp
#              (default /srv/pool-accept.<epoch>.<pid>)
#
# What it covers: registration on XFS (reflink) and ext4 (degraded) over LVM,
# the device identity of an LVM volume and of a dm-crypt mapping, refusal of
# a bare loop device and of a partition of one (no stable identity), the
# regulated profile (refused without dm-crypt, refused without project
# quotas, accepted with both), project-quota detection on ext4, refusal of a
# default ACL, the marker bump, the duplicate-pool scan with an LVM snapshot
# mounted beside the pool, NOT_MOUNTED and IDENTITY_MISMATCH after an unmount
# or a file-level copy of the marker, the foreign-host rule of reregister, an
# adoption of a pool of a lost store (refused while a VM leaf is populated,
# a binding skipped while a process holds an OFD lock on its disk, then
# completed), and the root-only admin socket with its audit record and the
# command's check of the server's uid. Markers are written 0600, owned by
# the agent's user.
set -euo pipefail

POOL_TEST=${POOL_TEST:-/opt/pool-accept/pool.test}
WORK=${WORK:-/srv/pool-accept.$(date +%s).$$}

die() { echo "pool-acceptance: refusing to run: $*" >&2; exit 2; }
[ "$(id -u)" -eq 0 ] || die "must run as root"
command -v systemd-detect-virt >/dev/null 2>&1 || die "systemd-detect-virt not found"
systemd-detect-virt --vm -q || die "not inside a virtual machine"
[ "${POOL_ACCEPT_DISPOSABLE_GUEST:-}" = yes ] || die "set POOL_ACCEPT_DISPOSABLE_GUEST=yes to confirm this guest is disposable"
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
for c in losetup pvcreate vgcreate lvcreate cryptsetup mkfs.xfs mkfs.ext4 sfdisk setfacl setpriv findmnt; do
	command -v "$c" >/dev/null 2>&1 || die "$c not found"
done
[ -x "$POOL_TEST" ] || die "POOL_TEST $POOL_TEST is not executable"

AGENT_UID=61101
VG=vrtgacc$$
SCOPE=/sys/fs/cgroup/vrtg-accept-$$
OUT=$WORK/out
LOOPS=()
CRYPTS=()
BG_PIDS=()
pass=0
fail=0

mkdir -p "$WORK/mnt" "$OUT"
exec > >(tee -a "$OUT/run.log") 2>&1

say() { echo "[$(date -u +%T)] $*"; }
ok() { pass=$((pass + 1)); say "PASS: $*"; }
bad() { fail=$((fail + 1)); say "FAIL: $*"; }
check() { # check "description" cmd...
	local d=$1; shift
	if "$@"; then ok "$d"; else bad "$d"; fi
}

cleanup() {
	local p m
	for p in "${BG_PIDS[@]}"; do kill "$p" 2>/dev/null || true; done
	for p in "${BG_PIDS[@]}"; do wait "$p" 2>/dev/null || true; done
	# A fixed-string prefix match: WORK is a path, not a pattern.
	findmnt -rno TARGET | sort -r | while read -r m; do
		case "$m" in
		"$WORK/mnt/"*) umount "$m" || true ;;
		esac
	done
	for m in "${CRYPTS[@]}"; do cryptsetup close "$m" 2>/dev/null || true; done
	rm -f "$WORK/luks.key"
	vgremove -f "$VG" >/dev/null 2>&1 || true
	for p in "${LOOPS[@]}"; do losetup -d "$p" 2>/dev/null || true; done
	if [ -d "$SCOPE" ]; then
		find "$SCOPE" -depth -type d -exec rmdir {} \; 2>/dev/null || true
	fi
}
trap cleanup EXIT

# agent <state> <pool> <phase> [VAR=value...]: run the agent side as the
# agent user; its log goes to $OUT.
n_agent=0
agent() {
	local state=$1 pool=$2 phase=$3; shift 3
	n_agent=$((n_agent + 1))
	setpriv --reuid="$AGENT_UID" --regid="$AGENT_UID" --clear-groups env POOL_ACCEPT_STATE="$state" POOL_ACCEPT_POOL="$pool" \
		POOL_ACCEPT_NAME="${NAME:-pool-accept}" POOL_ACCEPT_PHASE="$phase" "$@" \
		"$POOL_TEST" -test.run '^TestPoolAcceptance$' -test.v -test.count=1 >"$OUT/agent-$n_agent-$phase.log" 2>&1
}

newstate() { # newstate <name>: a fresh store directory for the agent user
	install -d -m 0700 -o "$AGENT_UID" -g "$AGENT_UID" "$WORK/state-$1"
	echo "$WORK/state-$1"
}

mountpool() { # mountpool <device> <name> [mount options]: mount for the agent
	local mnt=$WORK/mnt/$2
	mkdir -p "$mnt"
	mount ${3:+-o "$3"} "$1" "$mnt"
	chown "$AGENT_UID:$AGENT_UID" "$mnt"
	chmod 0711 "$mnt"
	echo "$mnt"
}

# newloop <name> <size> [-P]: a loop device over a new sparse image, in
# LOOP_DEV (not echoed: a command substitution would lose the LOOPS entry the
# EXIT trap needs).
LOOP_DEV=""
newloop() {
	truncate -s "$2" "$WORK/$1.img"
	LOOP_DEV=$(losetup --show -f ${3:-} "$WORK/$1.img")
	LOOPS+=("$LOOP_DEV")
}

setup() {
	id poolagent >/dev/null 2>&1 || useradd -M -r -u "$AGENT_UID" -s /usr/sbin/nologin poolagent
	chmod 0755 "$WORK" "$WORK/mnt"
	say "kernel: $(uname -r)"
	newloop pv 8G
	pvcreate -q "$LOOP_DEV"
	vgcreate -q "$VG" "$LOOP_DEV"
	for lv in x e r c1 c2 d q f; do lvcreate -q -y -L 768M -n "$lv" "$VG"; done
	head -c 64 /dev/urandom >"$WORK/luks.key"
	chmod 0600 "$WORK/luks.key"
	for c in c1 c2; do
		cryptsetup -q luksFormat --type luks2 --key-file "$WORK/luks.key" "/dev/$VG/$c"
		cryptsetup open --key-file "$WORK/luks.key" "/dev/$VG/$c" "$VG-$c"
		CRYPTS+=("$VG-$c")
	done
	mkfs.xfs -q -f -m reflink=1,crc=1 "/dev/$VG/x"
	mkfs.ext4 -q -F "/dev/$VG/e"
	mkfs.xfs -q -f -m reflink=1 "/dev/$VG/r"
	mkfs.xfs -q -f -m reflink=1 "/dev/mapper/$VG-c1"
	mkfs.xfs -q -f -m reflink=1 "/dev/mapper/$VG-c2"
	mkfs.ext4 -q -F "/dev/$VG/d"
	mkfs.ext4 -q -F -O quota,project "/dev/$VG/q"
	mkfs.ext4 -q -F "/dev/$VG/f"
	udevadm settle || true
}

main() {
	setup

	say "== registration: XFS on LVM (reflink), ext4 on LVM (degraded)"
	SX=$(newstate x); PX=$(mountpool "/dev/$VG/x" x)
	check "XFS on an LVM volume registers, dm-uuid identity, reflink" agent "$SX" "$PX" register POOL_ACCEPT_REFLINK=true POOL_ACCEPT_KIND=dm-uuid
	check "the registered XFS pool is ready at the next start" agent "$SX" "$PX" status POOL_ACCEPT_EXPECT=READY
	check "a marker bump on the XFS pool" agent "$SX" "$PX" bump
	check "ready after the bump" agent "$SX" "$PX" status POOL_ACCEPT_EXPECT=READY
	SE=$(newstate e); PE=$(mountpool "/dev/$VG/e" e)
	check "ext4 on an LVM volume registers in the degraded, copying mode" agent "$SE" "$PE" register POOL_ACCEPT_REFLINK=false POOL_ACCEPT_KIND=dm-uuid

	say "== devices without a stable identity"
	local bare part
	newloop bare 512M
	bare=$LOOP_DEV
	mkfs.ext4 -q -F "$bare"
	udevadm settle || true
	PB=$(mountpool "$bare" bare)
	check "a bare loop device is refused" agent "$(newstate bare)" "$PB" register POOL_ACCEPT_EXPECT=UNSUPPORTED_FS:unstable_device
	newloop part 512M -P
	part=$LOOP_DEV
	echo ',,L' | sfdisk -q -X gpt "$part"
	partprobe "$part" 2>/dev/null || true
	udevadm settle || true
	mkfs.ext4 -q -F "${part}p1"
	udevadm settle || true
	PP=$(mountpool "${part}p1" part)
	check "a partition of a loop device is refused" agent "$(newstate part)" "$PP" register POOL_ACCEPT_EXPECT=UNSUPPORTED_FS:unstable_device

	say "== regulated profile"
	PR=$(mountpool "/dev/$VG/r" r prjquota)
	check "regulated: an unencrypted pool is refused" agent "$(newstate r)" "$PR" register POOL_ACCEPT_PROFILE=regulated POOL_ACCEPT_EXPECT=UNSUPPORTED_FS:not_encrypted
	PC2=$(mountpool "/dev/mapper/$VG-c2" c2)
	check "regulated: an encrypted pool without project quotas is refused" agent "$(newstate c2)" "$PC2" register POOL_ACCEPT_PROFILE=regulated POOL_ACCEPT_EXPECT=UNSUPPORTED_FS:no_prjquota
	SC1=$(newstate c1); PC1=$(mountpool "/dev/mapper/$VG-c1" c1 prjquota)
	check "regulated: an encrypted pool with project quotas registers" agent "$SC1" "$PC1" register POOL_ACCEPT_PROFILE=regulated POOL_ACCEPT_QUOTA=true POOL_ACCEPT_KIND=dm-uuid
	grep -h 'device dm-uuid:CRYPT-' "$OUT"/agent-*-register.log | tail -1 | sed 's/^/    /' || true
	PQ=$(mountpool "/dev/$VG/q" q prjquota)
	check "ext4 with the project feature reports project quotas" agent "$(newstate q)" "$PQ" register POOL_ACCEPT_QUOTA=true

	say "== default ACL"
	PD=$(mountpool "/dev/$VG/d" d)
	setfacl -d -m u::rwx,g::---,o::--- "$PD"
	check "a default ACL on the pool root is refused" agent "$(newstate d)" "$PD" register POOL_ACCEPT_EXPECT=UNSUPPORTED_FS:probe_no_default_acl

	say "== duplicate pool: an LVM snapshot of the ext4 pool mounted beside it"
	lvcreate -q -y -s -L 256M -n esnap "/dev/$VG/e"
	mkdir -p "$WORK/mnt/esnap"
	mount -o ro "/dev/$VG/esnap" "$WORK/mnt/esnap"
	check "the pool and its mounted snapshot are DUPLICATE_POOL" agent "$SE" "$PE" status POOL_ACCEPT_EXPECT=DUPLICATE_POOL
	umount "$WORK/mnt/esnap"
	lvremove -q -y "$VG/esnap"
	check "ready again once the snapshot is unmounted" agent "$SE" "$PE" status POOL_ACCEPT_EXPECT=READY

	say "== not mounted, and a file-level copy of the marker"
	umount "$PE"
	check "an unmounted pool path is NOT_MOUNTED" agent "$SE" "$PE" status POOL_ACCEPT_EXPECT=NOT_MOUNTED
	mount "/dev/$VG/e" "$PE"
	cp -p "$PX/.vrtg-pool" "$WORK/marker-x"
	umount "$PX"
	mount "/dev/$VG/f" "$PX"
	chown "$AGENT_UID:$AGENT_UID" "$PX"
	cp -p "$WORK/marker-x" "$PX/.vrtg-pool"
	check "a copied marker on another filesystem is IDENTITY_MISMATCH" agent "$SX" "$PX" status POOL_ACCEPT_EXPECT=IDENTITY_MISMATCH
	umount "$PX"
	mount "/dev/$VG/x" "$PX"
	check "ready on its own filesystem again" agent "$SX" "$PX" status POOL_ACCEPT_EXPECT=READY

	say "== foreign host: reregister needs the take-over flags"
	check "another host sees FOREIGN_HOST" agent "$SE" "$PE" status POOL_ACCEPT_HOST=host-other POOL_ACCEPT_EXPECT=FOREIGN_HOST
	check "reregister without take-over is refused" agent "$SE" "$PE" reregister POOL_ACCEPT_HOST=host-other POOL_ACCEPT_EXPECT=FOREIGN_HOST
	check "reregister taking over from the named, confirmed-down host" agent "$SE" "$PE" reregister POOL_ACCEPT_HOST=host-other POOL_ACCEPT_TAKEOVER=host-accept
	check "ready for the new host" agent "$SE" "$PE" status POOL_ACCEPT_HOST=host-other POOL_ACCEPT_EXPECT=READY

	say "== adoption of a pool of a lost store"
	if [ "$(stat -fc %T /sys/fs/cgroup)" != cgroup2fs ]; then
		bad "cgroup v2 is not mounted at /sys/fs/cgroup; adoption not run"
	else
		local b1=00112233445566778899aabbccddeeff b2=ffeeddccbbaa99887766554433221100 sleeper holder
		for d in "vms/vm-a/$b1" "vms/vm-b/$b2" "staging/vm-a.$b1.0011"; do
			install -d -m 0700 -o "$AGENT_UID" -g "$AGENT_UID" "$PX/$d"
		done
		chown "$AGENT_UID:$AGENT_UID" "$PX/vms/vm-a" "$PX/vms/vm-b"
		chmod 0711 "$PX/vms/vm-a" "$PX/vms/vm-b"
		for f in "vms/vm-a/$b1/disk.raw" "vms/vm-a/$b1/seed.iso" "vms/vm-b/$b2/disk.raw"; do
			install -m 0600 -o "$AGENT_UID" -g "$AGENT_UID" /dev/null "$PX/$f"
		done
		mkdir -p "$SCOPE/vms/vm-a" "$SCOPE/vms/vm-b"
		SXA=$(newstate x-adopt)
		check "a fresh store sees NOT_REGISTERED (foreign store)" agent "$SXA" "$PX" status POOL_ACCEPT_EXPECT=NOT_REGISTERED
		sleep 600 &
		sleeper=$!
		BG_PIDS+=("$sleeper")
		echo "$sleeper" >"$SCOPE/vms/vm-b/cgroup.procs"
		check "adoption is refused while a VM leaf is populated" agent "$SXA" "$PX" adopt POOL_ACCEPT_SCOPE="$SCOPE" POOL_ACCEPT_EXPECT=REFUSED
		kill "$sleeper"; wait "$sleeper" 2>/dev/null || true
		setpriv --reuid="$AGENT_UID" --regid="$AGENT_UID" --clear-groups env POOL_ACCEPT_PHASE=hold-lock POOL_ACCEPT_FILE="$PX/vms/vm-a/$b1/disk.raw" \
			"$POOL_TEST" -test.run '^TestPoolAcceptance$' -test.count=1 >"$OUT/holder.log" 2>&1 &
		holder=$!
		BG_PIDS+=("$holder")
		sleep 1
		check "a binding whose disk a process holds is skipped" agent "$SXA" "$PX" adopt POOL_ACCEPT_SCOPE="$SCOPE" POOL_ACCEPT_EXPECT=NOT_REGISTERED POOL_ACCEPT_SKIPPED=1
		check "the held binding is still in place" test -e "$PX/vms/vm-a/$b1/disk.raw"
		kill "$holder"; wait "$holder" 2>/dev/null || true
		check "the adoption completes once nothing holds the binding" agent "$SXA" "$PX" adopt POOL_ACCEPT_SCOPE="$SCOPE" POOL_ACCEPT_SKIPPED=0
		check "every binding and staging entry is in the purge's trash" test "$(find "$PX/trash" -mindepth 2 -maxdepth 2 | wc -l)" -eq 3
		check "the adopted pool is ready" agent "$SXA" "$PX" status POOL_ACCEPT_EXPECT=READY
	fi

	say "== the root-only admin socket"
	local server
	setpriv --reuid="$AGENT_UID" --regid="$AGENT_UID" --clear-groups env POOL_ACCEPT_PHASE=serve POOL_ACCEPT_STATE="$SE" POOL_ACCEPT_POOL="$PE" \
		POOL_ACCEPT_NAME=pool-accept POOL_ACCEPT_HOST=host-other POOL_ACCEPT_SOCKET="$WORK/admin.sock" POOL_ACCEPT_AUDIT="$OUT/audit.jsonl" \
		"$POOL_TEST" -test.run '^TestPoolAcceptance$' -test.count=1 >"$OUT/server.log" 2>&1 &
	server=$!
	BG_PIDS+=("$server")
	for _ in $(seq 1 50); do [ -S "$WORK/admin.sock" ] && break; sleep 0.1; done
	check "the socket is mode 0600" test "$(stat -c %a "$WORK/admin.sock")" = 600
	check "the agent user itself (not root) is refused" setpriv --reuid="$AGENT_UID" --regid="$AGENT_UID" --clear-groups env POOL_ACCEPT_PHASE=call \
		POOL_ACCEPT_SOCKET="$WORK/admin.sock" POOL_ACCEPT_AGENT_UID="$AGENT_UID" POOL_ACCEPT_EXPECT=REFUSED "$POOL_TEST" -test.run '^TestPoolAcceptance$' -test.count=1
	check "root gets the status" env POOL_ACCEPT_PHASE=call POOL_ACCEPT_SOCKET="$WORK/admin.sock" POOL_ACCEPT_AGENT_UID="$AGENT_UID" "$POOL_TEST" -test.run '^TestPoolAcceptance$' -test.count=1
	check "root refuses a socket not served by the agent's user" env POOL_ACCEPT_PHASE=call POOL_ACCEPT_SOCKET="$WORK/admin.sock" POOL_ACCEPT_AGENT_UID=0 POOL_ACCEPT_EXPECT=error "$POOL_TEST" -test.run '^TestPoolAcceptance$' -test.count=1
	check "the audit records the login uid of the caller" grep -q "\"AdvisoryLoginUID\":\"$(cat /proc/self/loginuid)\"" "$OUT/audit.jsonl"
	kill "$server"; wait "$server" 2>/dev/null || true

	say "== summary: $pass passed, $fail failed (logs in $OUT)"
	[ "$fail" -eq 0 ]
}

main
