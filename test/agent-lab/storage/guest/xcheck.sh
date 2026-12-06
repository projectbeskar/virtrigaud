#!/usr/bin/env bash
# xcheck.sh LOG TAG SIZE: cross-check the replay tool's images with the
# replay-log tool (xfstests src/log-writes) at every mark and every barrier
# of LOG. Prints one JSON line per point, tagged with TAG (the device).
#
#   *** RUN ONLY AS ROOT INSIDE A DISPOSABLE TEST VM. NEVER ON A SHARED HOST. ***
#   *** Refuses to run without VRTG_DISPOSABLE_GUEST=1 (see common.sh).      ***
#
# At a mark, the image of the entries before the mark is compared with
# "replay-log --end-mark <mark>". At a FLUSH, the "none" state's durable part
# (the entries before the previous FLUSH) is compared with replay-log
# replaying those entries: "--end-entry <previous FLUSH>" when the tool has
# that option, else "--limit <previous FLUSH>" (the number of entries
# replayed from the first); the argument used is recorded.
. "$(dirname "${BASH_SOURCE[0]}")/common.sh"
guard

LOG=${1:?usage: xcheck.sh LOG TAG SIZE}
TAG=${2:?usage: xcheck.sh LOG TAG SIZE}
SIZE=${3:?usage: xcheck.sh LOG TAG SIZE}
W=$WORK/xcheck-$TAG
mkdir -p "$W"
LB=
cleanup() { [ -n "$LB" ] && losetup -d "$LB" 2>/dev/null || true; rm -rf "$W"; }
trap cleanup EXIT

barrier_opt=--limit
"$REPLAY_LOG" --help 2>&1 | grep -q -- '--end-entry' && barrier_opt=--end-entry

# Process substitution keeps the loop in this shell, so that LB is seen by the
# EXIT trap; its exit status is checked after the loop.
npoints=0
while IFS= read -r p; do
  npoints=$((npoints + 1))
  kind=$(json_field kind "$p")
  entry=$(json_field entry "$p")
  upto=$(json_field upto "$p")
  mark=$(json_field mark "$p")
  rm -f "$W/ours.img" "$W/theirs.img"
  "$TOOL" image -log "$LOG" -upto "$upto" -out "$W/ours.img" -size "$SIZE"
  truncate -s "$SIZE" "$W/theirs.img"
  LB=$(losetup -f --show "$W/theirs.img")
  if [ "$kind" = mark ]; then
    args=(--end-mark "$mark")
  else
    args=("$barrier_opt" "$upto")
  fi
  rc=0
  "$REPLAY_LOG" --log "$LOG" --replay "$LB" "${args[@]}" >/dev/null 2>"$W/rl.err" || rc=$?
  losetup -d "$LB"
  LB=
  res=DIFFER
  cmp -s "$W/ours.img" "$W/theirs.img" && res=IDENTICAL
  printf '{"log":"%s","kind":"%s","entry":%s,"upto":%s,"mark":"%s","args":"%s","rc":%s,"result":"%s"}\n' \
    "$TAG" "$kind" "$entry" "$upto" "$mark" "${args[*]}" "$rc" "$res"
done < <("$TOOL" points -log "$LOG")
# The status of the process substitution (bash 4.4 and later).
if ! wait $!; then
  echo "vrtg-storage-replay points failed on $LOG" >&2
  exit 1
fi
if [ "$npoints" -lt 1 ]; then
  echo "no cross-check point on $LOG" >&2
  exit 1
fi
