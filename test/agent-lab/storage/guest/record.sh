#!/usr/bin/env bash
# record.sh FSTYPE TOPOLOGY OUT: record the storage workload of the real agent
# through dm-log-writes.
#
#   *** RUN ONLY AS ROOT INSIDE A DISPOSABLE TEST VM. NEVER ON A SHARED HOST. ***
#   *** Refuses to run unless VRTG_DISPOSABLE_GUEST=1 is set.               ***
#
# FSTYPE is xfs or ext4 (both devices). TOPOLOGY is two-device (the state
# directory and the pool each on its own loop device and dm-log-writes
# target) or single-device (one dm-log-writes target split in two by
# dm-linear). OUT receives the logs, the harness directory, the workload
# record and sizes.env.
#
# Steps: make the loop devices and dm-log-writes targets, mkfs, mount, create
# the harness (vrtg-agent-harness init, as the agent user) and copy its
# pristine state directory onto the state device; start the root helper on
# two named pipes (it writes every mark to the dm-log-writes devices and runs
# the pool registration); run the workload as the agent user; tear down.
# VIRTRIGAUD_MUTATION, when set, is passed to the workload only (with
# VRTG_TOOL_WORKLOAD pointing at a mutation build), never to the helper.
. "$(dirname "${BASH_SOURCE[0]}")/common.sh"
guard

FST=${1:?usage: record.sh FSTYPE TOPOLOGY OUT}
TOPO=${2:?usage: record.sh FSTYPE TOPOLOGY OUT}
OUT=${3:?usage: record.sh FSTYPE TOPOLOGY OUT}
WTOOL=${VRTG_TOOL_WORKLOAD:-$TOOL}
W=$WORK/rec
LOOPS=()
HELPER=

cleanup() {
  [ -n "$HELPER" ] && kill "$HELPER" 2>/dev/null || true
  umount "$MNT_J" "$MNT_P" 2>/dev/null || true
  for d in vrtg-j vrtg-p vrtg-lwj vrtg-lwp vrtg-lwd; do dmsetup remove --retry "$d" 2>/dev/null || true; done
  for l in "${LOOPS[@]}"; do losetup -d "$l" 2>/dev/null || true; done
}
trap cleanup EXIT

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
    dmsetup create vrtg-lwj --table "0 $(blockdev --getsz "$JD") log-writes $JD $JL"
    dmsetup create vrtg-lwp --table "0 $(blockdev --getsz "$PD") log-writes $PD $PL"
    JDEV=/dev/mapper/vrtg-lwj PDEV=/dev/mapper/vrtg-lwp
    MARKDEVS=(vrtg-lwp vrtg-lwj)
    ;;
  single-device)
    jsect=$(( $(numfmt --from=iec "$J_SIZE") / 512 ))
    psect=$(( $(numfmt --from=iec "$P_SIZE") / 512 ))
    DD=$(loopdev "$W/d.data" $(( (jsect + psect) * 512 ))); LOOPS+=("$DD")
    DL=$(loopdev "$W/d.log" "$LOG_SIZE"); LOOPS+=("$DL")
    dmsetup create vrtg-lwd --table "0 $(blockdev --getsz "$DD") log-writes $DD $DL"
    dmsetup create vrtg-j --table "0 $jsect linear /dev/mapper/vrtg-lwd 0"
    dmsetup create vrtg-p --table "0 $psect linear /dev/mapper/vrtg-lwd $jsect"
    JDEV=/dev/mapper/vrtg-j PDEV=/dev/mapper/vrtg-p
    MARKDEVS=(vrtg-lwd)
    echo "JSECT=$jsect PSECT=$psect" >"$OUT/split.env"
    ;;
  *) echo "topology must be two-device or single-device" >&2; exit 2 ;;
esac

mkfs_dev "$FST" "$JDEV"
mkfs_dev "$FST" "$PDEV"
mount "$JDEV" "$MNT_J"
mount "$PDEV" "$MNT_P"
cp -a "$W/h/state" "$MNT_J/state"
chown "$VRTG_USER": "$MNT_P"
chmod 0711 "$MNT_P"
# Everything so far is the base; the workload syncs again before its start
# mark.
sync

mkfifo -m 0600 "$W/req" "$W/rep"
chown "$VRTG_USER": "$W/req" "$W/rep"
helper_loop "${MARKDEVS[@]}" <"$W/req" >"$W/rep" &
HELPER=$!

set +e
runuser -u "$VRTG_USER" -- env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin HOME=/ TMPDIR=/tmp \
  ${VIRTRIGAUD_MUTATION:+VIRTRIGAUD_MUTATION=$VIRTRIGAUD_MUTATION} \
  "$WTOOL" workload -harness "$W/h" -state "$MNT_J/state" -pool "$MNT_P" -request "$W/req" -reply "$W/rep" \
  -out "$OUT/record.json" -topology "$TOPO" 2>"$OUT/workload.err"
rc=$?
set -e
wait "$HELPER" || true
HELPER=
umount "$MNT_J" "$MNT_P"
for d in vrtg-j vrtg-p vrtg-lwj vrtg-lwp vrtg-lwd; do dmsetup remove --retry "$d" 2>/dev/null || true; done
for l in "${LOOPS[@]}"; do losetup -d "$l" 2>/dev/null || true; done
LOOPS=()

case "$TOPO" in
  two-device) mv "$W/j.log" "$W/p.log" "$OUT/"; DSIZE_J=$(stat -c %s "$W/j.data"); DSIZE_P=$(stat -c %s "$W/p.data")
    echo "TOPOLOGY=two-device FS=$FST SIZE_J=$DSIZE_J SIZE_P=$DSIZE_P" >"$OUT/sizes.env" ;;
  single-device) mv "$W/d.log" "$OUT/"; echo "TOPOLOGY=single-device FS=$FST SIZE_D=$(stat -c %s "$W/d.data")" >"$OUT/sizes.env" ;;
esac
rm -rf "$OUT/h" && cp -a "$W/h" "$OUT/h"
rm -f "$W"/*.data
echo "workload exit $rc" >"$OUT/record.status"
exit "$rc"
