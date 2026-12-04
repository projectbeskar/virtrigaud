#!/usr/bin/env bash
# replay.sh OUT [plan flags...]: replay every crash state of a recording made
# by record.sh against the real agent, and summarise.
#
#   *** RUN ONLY AS ROOT INSIDE A DISPOSABLE TEST VM. NEVER ON A SHARED HOST. ***
#   *** Refuses to run unless VRTG_DISPOSABLE_GUEST=1 is set.               ***
#
# Steps: plan the cases (vrtg-storage-replay plan; extra flags such as
# "-random 2000 -corrupt-every 20 -seed 7" are passed through), build each
# device's base image once, cross-check this tool's images with replay-log
# at every mark and every barrier (xcheck.sh), then for each case: copy the
# base images, apply the case's device states, attach them, mount them at
# the recording's mount points and run "vrtg-storage-replay check" as the
# agent user, which starts the real agent through the harness and appends
# one result line. A filesystem that does not mount is recorded as a FAIL.
# VIRTRIGAUD_MUTATION is never passed to the checker.
. "$(dirname "${BASH_SOURCE[0]}")/common.sh"
guard
unset VIRTRIGAUD_MUTATION

OUT=${1:?usage: replay.sh OUT [plan flags...]}
shift
# shellcheck disable=SC1091
. "$OUT/sizes.env"
W=$WORK/replay
RESULTS=$OUT/results-$FS-$TOPOLOGY.jsonl
LOOPS=()

teardown() {
  umount "$MNT_J" "$MNT_P" 2>/dev/null || true
  for d in vrtg-rj vrtg-rp; do dmsetup remove --retry "$d" 2>/dev/null || true; done
  for l in "${LOOPS[@]}"; do losetup -d "$l" 2>/dev/null || true; done
  LOOPS=()
}
trap teardown EXIT

ensure_user
rm -rf "$W" && mkdir -p "$W" "$MNT_J" "$MNT_P"
rm -f "$RESULTS" "$OUT/xcheck.jsonl"
"$TOOL" plan -record "$OUT/record.json" -out "$OUT/plan" "$@" \
  $( [ "$TOPOLOGY" = two-device ] && echo "-j-log $OUT/j.log -p-log $OUT/p.log" || echo "-log $OUT/d.log" )

# devices: name, log, size.
if [ "$TOPOLOGY" = two-device ]; then
  DEVS=("j $OUT/j.log $SIZE_J" "p $OUT/p.log $SIZE_P")
else
  # shellcheck disable=SC1091
  . "$OUT/split.env"
  DEVS=("d $OUT/d.log $SIZE_D")
fi
for spec in "${DEVS[@]}"; do
  read -r name log size <<<"$spec"
  start=$(json_field start "$(head -c 4096 "$OUT/plan/states-$name.json")")
  "$TOOL" image -log "$log" -upto "$start" -out "$W/base-$name.img" -size "$size"
  bash "$GUEST_DIR/xcheck.sh" "$log" "$name" "$size" >>"$OUT/xcheck.jsonl"
done
if grep -q '"result":"DIFFER"' "$OUT/xcheck.jsonl"; then
  echo "the image builder differs from replay-log; see $OUT/xcheck.jsonl" >&2
fi

chown "$VRTG_USER": "$OUT"
chown -R "$VRTG_USER": "$OUT/plan"
touch "$RESULTS" && chown "$VRTG_USER": "$RESULTS"
n=$(wc -l <"$OUT/plan/plan.jsonl")
for ((i = 0; i < n; i++)); do
  line=$(sed -n "$((i + 1))p" "$OUT/plan/plan.jsonl")
  mountfail=
  for spec in "${DEVS[@]}"; do
    read -r name log size <<<"$spec"
    id=$(grep -o "\"device\":\"$name\",\"id\":[0-9]*" <<<"$line" | grep -o '[0-9]*$')
    cp --sparse=always "$W/base-$name.img" "$W/case-$name.img"
    "$TOOL" image -log "$log" -states "$OUT/plan/states-$name.json" -id "$id" -out "$W/case-$name.img" -assume-base
    LOOPS+=("$(losetup -f --show "$W/case-$name.img")")
  done
  if [ "$TOPOLOGY" = two-device ]; then
    JDEV=${LOOPS[0]} PDEV=${LOOPS[1]}
  else
    dmsetup create vrtg-rj --table "0 $JSECT linear ${LOOPS[0]} 0"
    dmsetup create vrtg-rp --table "0 $PSECT linear ${LOOPS[0]} $JSECT"
    JDEV=/dev/mapper/vrtg-rj PDEV=/dev/mapper/vrtg-rp
  fi
  mount "$JDEV" "$MNT_J" 2>"$W/mount.err" || mountfail="state device: $(head -c 200 "$W/mount.err")"
  if [ -z "$mountfail" ]; then
    mount "$PDEV" "$MNT_P" 2>"$W/mount.err" || mountfail="pool device: $(head -c 200 "$W/mount.err")"
  fi
  if [ -n "$mountfail" ]; then
    as_user "$TOOL" check -harness "$OUT/h" -record "$OUT/record.json" -plan "$OUT/plan/plan.jsonl" -case "$i" \
      -results "$RESULTS" -fs "$FS" -mount-failed "${mountfail//$'\n'/ }"
  else
    as_user "$TOOL" check -harness "$OUT/h" -record "$OUT/record.json" -plan "$OUT/plan/plan.jsonl" -case "$i" \
      -state "$MNT_J/state" -pool "$MNT_P" -results "$RESULTS" -fs "$FS" 2>>"$OUT/check.err" || true
  fi
  teardown
  rm -f "$W"/case-*.img
done

set +e
"$TOOL" summary -results "$RESULTS" >"$OUT/summary-$FS-$TOPOLOGY.json"
rc=$?
set -e
cat "$OUT/summary-$FS-$TOPOLOGY.json"
exit "$rc"
