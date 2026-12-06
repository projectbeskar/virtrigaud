#!/usr/bin/env bash
# record.sh FSTYPE TOPOLOGY OUT: record the storage workload of the real agent
# through dm-log-writes.
#
#   *** RUN ONLY AS ROOT INSIDE A DISPOSABLE TEST VM. NEVER ON A SHARED HOST. ***
#   *** Refuses to run without VRTG_DISPOSABLE_GUEST=1 (see common.sh).      ***
#
# FSTYPE is xfs or ext4 (both devices). TOPOLOGY is two-device (the state
# directory and the pool each on its own loop device and dm-log-writes
# target) or single-device (one dm-log-writes target split in two by
# dm-linear). OUT receives the logs, the harness directory, the workload
# record and sizes.env.
#
# Steps: make the loop devices and dm-log-writes targets, mkfs, mount, create
# the harness (vrtg-agent-harness init, as the agent user) and copy its
# pristine state directory onto the state device; start the root helper's
# two loops, each on its own pair of named pipes (marks: written to the
# dm-log-writes devices; admin: the pool registration); run the workload as
# the agent user; tear down. VIRTRIGAUD_MUTATION, when set, is passed to the
# workload only (with VRTG_TOOL_WORKLOAD pointing at a mutation build), never
# to the helper.
#
# Exit status: the workload's (3: the agent refused or did not perform an
# operation; any other failure is an infrastructure failure).
. "$(dirname "${BASH_SOURCE[0]}")/common.sh"
guard

FST=${1:?usage: record.sh FSTYPE TOPOLOGY OUT}
TOPO=${2:?usage: record.sh FSTYPE TOPOLOGY OUT}
OUT=${3:?usage: record.sh FSTYPE TOPOLOGY OUT}
WTOOL=${VRTG_TOOL_WORKLOAD:-$TOOL}
# The image server's port: recorded, and served again by every check (a
# redelivered create fetches its image there), so it must be free then too.
IMAGE_PORT=${VRTG_IMAGE_PORT:-47380}
MUTATION=${VIRTRIGAUD_MUTATION:-}
unset VIRTRIGAUD_MUTATION
W=$WORK/rec
LOOPS=()
CREATED=()
MOUNTED=()
HELPERS=()

cleanup() {
  local p d l m
  for p in "${HELPERS[@]}"; do kill "$p" 2>/dev/null || true; done
  for m in "${MOUNTED[@]}"; do umount "$m" 2>/dev/null || true; done
  # Device-mapper targets this run created, the last first.
  for ((d = ${#CREATED[@]} - 1; d >= 0; d--)); do dmsetup remove --retry "${CREATED[d]}" 2>/dev/null || true; done
  for l in "${LOOPS[@]}"; do losetup -d "$l" 2>/dev/null || true; done
  HELPERS=() MOUNTED=() CREATED=() LOOPS=()
}
trap cleanup EXIT

# dm_create NAME TABLE: create a target and remember it for the cleanup.
dm_create() {
  dmsetup create "$1" --table "$2"
  CREATED+=("$1")
}

ensure_user
rm -rf "$W" && mkdir -p "$W" "$OUT" "$MNT_J" "$MNT_P"
chown "$VRTG_USER": "$W"
as_user "$HARNESS" init "$W/h" >"$OUT/harness-init.jsonl"

case "$TOPO" in
  two-device)
    JD=$(loopdev "$W/j.data" "$J_SIZE"); LOOPS+=("$JD")
    JL=$(loopdev "$W/j.log" "$LOG_SIZE"); LOOPS+=("$JL")
    PD=$(loopdev "$W/p.data" "$P_SIZE"); LOOPS+=("$PD")
    PL=$(loopdev "$W/p.log" "$LOG_SIZE"); LOOPS+=("$PL")
    dm_create vrtg-lwj "0 $(blockdev --getsz "$JD") log-writes $JD $JL"
    dm_create vrtg-lwp "0 $(blockdev --getsz "$PD") log-writes $PD $PL"
    JDEV=/dev/mapper/vrtg-lwj PDEV=/dev/mapper/vrtg-lwp
    MARKDEVS=(vrtg-lwp vrtg-lwj)
    ;;
  single-device)
    jsect=$(( $(numfmt --from=iec "$J_SIZE") / 512 ))
    psect=$(( $(numfmt --from=iec "$P_SIZE") / 512 ))
    DD=$(loopdev "$W/d.data" $(( (jsect + psect) * 512 ))); LOOPS+=("$DD")
    DL=$(loopdev "$W/d.log" "$LOG_SIZE"); LOOPS+=("$DL")
    dm_create vrtg-lwd "0 $(blockdev --getsz "$DD") log-writes $DD $DL"
    dm_create vrtg-j "0 $jsect linear /dev/mapper/vrtg-lwd 0"
    dm_create vrtg-p "0 $psect linear /dev/mapper/vrtg-lwd $jsect"
    JDEV=/dev/mapper/vrtg-j PDEV=/dev/mapper/vrtg-p
    MARKDEVS=(vrtg-lwd)
    echo "JSECT=$jsect PSECT=$psect" >"$OUT/split.env"
    ;;
  *) echo "topology must be two-device or single-device" >&2; exit 2 ;;
esac

mkfs_dev "$FST" "$JDEV"
mkfs_dev "$FST" "$PDEV"
mount "$JDEV" "$MNT_J"
MOUNTED+=("$MNT_J")
mount "$PDEV" "$MNT_P"
MOUNTED+=("$MNT_P")
cp -a "$W/h/state" "$MNT_J/state"
chown "$VRTG_USER": "$MNT_P"
chmod 0711 "$MNT_P"
# Everything so far is the base; the workload syncs again before its start
# mark.
sync

mkfifo -m 0600 "$W/mark.req" "$W/mark.rep" "$W/admin.req" "$W/admin.rep"
chown "$VRTG_USER": "$W/mark.req" "$W/mark.rep" "$W/admin.req" "$W/admin.rep"
mark_loop "${MARKDEVS[@]}" <"$W/mark.req" >"$W/mark.rep" &
HELPERS+=($!)
admin_loop <"$W/admin.req" >"$W/admin.rep" &
HELPERS+=($!)

rc=0
runuser -u "$VRTG_USER" -- env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin HOME=/ TMPDIR=/tmp \
  ${MUTATION:+VIRTRIGAUD_MUTATION=$MUTATION} \
  "$WTOOL" workload -harness "$W/h" -state "$MNT_J/state" -pool "$MNT_P" \
  -mark-request "$W/mark.req" -mark-reply "$W/mark.rep" -admin-request "$W/admin.req" -admin-reply "$W/admin.rep" \
  -out "$W/record.json" -topology "$TOPO" -image-addr "127.0.0.1:$IMAGE_PORT" 2>"$OUT/workload.err" || rc=$?
for p in "${HELPERS[@]}"; do wait "$p" || true; done
HELPERS=()
cleanup

case "$TOPO" in
  two-device)
    mv "$W/j.log" "$W/p.log" "$OUT/"
    echo "TOPOLOGY=two-device FS=$FST SIZE_J=$(stat -c %s "$W/j.data") SIZE_P=$(stat -c %s "$W/p.data")" >"$OUT/sizes.env" ;;
  single-device)
    mv "$W/d.log" "$OUT/"
    echo "TOPOLOGY=single-device FS=$FST SIZE_D=$(stat -c %s "$W/d.data")" >"$OUT/sizes.env" ;;
esac
rm -rf "$OUT/h" && cp -a "$W/h" "$OUT/h"
# The workload runs as the agent user and writes its record under $W (which
# that user owns); root moves it into OUT, which root owns.
if [ -f "$W/record.json" ]; then mv "$W/record.json" "$OUT/record.json"; fi
rm -f "$W"/*.data
echo "workload exit $rc" >"$OUT/record.status"
exit "$rc"
