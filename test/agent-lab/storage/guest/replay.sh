#!/usr/bin/env bash
# replay.sh OUT [plan flags...]: replay every crash state of a recording made
# by record.sh against the real agent, and summarise.
#
#   *** RUN ONLY AS ROOT INSIDE A DISPOSABLE TEST VM. NEVER ON A SHARED HOST. ***
#   *** Refuses to run without VRTG_DISPOSABLE_GUEST=1 (see common.sh).      ***
#
# Steps: plan the cases (vrtg-storage-replay plan; extra flags such as
# "-random 2000 -corrupt-every 20 -seed 1" are passed through), build each
# device's base image once, cross-check this tool's images with replay-log
# at every mark and every barrier (xcheck.sh), then for each case: copy the
# base images, apply the case's device states, attach them, mount them at
# the recording's mount points and run "vrtg-storage-replay check" as the
# agent user, which starts the real agent through the harness and appends
# one result line. A filesystem that does not mount is recorded as a FAIL.
# VIRTRIGAUD_MUTATION is never passed to the checker.
#
# Exit status: 0 when every judged case passed and the cross-check found the
# images identical; 3 (EXIT_DETECTED) when a FAIL or SILENT_WRONG was found;
# 4 (EXIT_NOT_JUDGED) for ERROR cases, no judged case, a cross-check
# difference, or a missing result; anything else is a script failure.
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
CREATED=()
MOUNTED=()

teardown() {
  local m d l
  for m in "${MOUNTED[@]}"; do umount "$m" 2>/dev/null || true; done
  for ((d = ${#CREATED[@]} - 1; d >= 0; d--)); do dmsetup remove --retry "${CREATED[d]}" 2>/dev/null || true; done
  for l in "${LOOPS[@]}"; do losetup -d "$l" 2>/dev/null || true; done
  MOUNTED=() CREATED=() LOOPS=()
}
trap teardown EXIT

ensure_user
rm -rf "$W" "$OUT/plan" && mkdir -p "$W" "$MNT_J" "$MNT_P"
rm -f "$RESULTS" "$OUT/xcheck.jsonl"
if [ "$TOPOLOGY" = two-device ]; then
  "$TOOL" plan -record "$OUT/record.json" -out "$OUT/plan" -j-log "$OUT/j.log" -p-log "$OUT/p.log" "$@"
  DEVS=("j $OUT/j.log $SIZE_J" "p $OUT/p.log $SIZE_P")
else
  "$TOOL" plan -record "$OUT/record.json" -out "$OUT/plan" -log "$OUT/d.log" "$@"
  # shellcheck disable=SC1091
  . "$OUT/split.env"
  DEVS=("d $OUT/d.log $SIZE_D")
fi
# The plan stays root-owned and read-only; the agent user only reads it
# (and the record and harness it owns) and appends to the results file.
chmod 0755 "$OUT" "$OUT/plan"
chmod 0444 "$OUT"/plan/*
chmod 0644 "$OUT/record.json"

for spec in "${DEVS[@]}"; do
  read -r name log size <<<"$spec"
  start=$(json_field start "$(head -c 4096 "$OUT/plan/states-$name.json")")
  "$TOOL" image -log "$log" -upto "$start" -out "$W/base-$name.img" -size "$size"
  xcheck_ok=1
  bash "$GUEST_DIR/xcheck.sh" "$log" "$name" "$size" >>"$OUT/xcheck.jsonl" || xcheck_failed=1
done
[ "${xcheck_failed:-0}" = 1 ] && xcheck_ok=0
if [ "$xcheck_ok" = 1 ] && { grep -q '"result":"DIFFER"' "$OUT/xcheck.jsonl" || grep -q '"rc":[1-9]' "$OUT/xcheck.jsonl"; }; then
  xcheck_ok=0
fi
[ "$xcheck_ok" = 1 ] || echo "the cross-check failed or found a difference; see $OUT/xcheck.jsonl" >&2

touch "$RESULTS" && chown "$VRTG_USER": "$RESULTS" && chmod 0600 "$RESULTS"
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
    CREATED+=(vrtg-rj)
    dmsetup create vrtg-rp --table "0 $PSECT linear ${LOOPS[0]} $JSECT"
    CREATED+=(vrtg-rp)
    JDEV=/dev/mapper/vrtg-rj PDEV=/dev/mapper/vrtg-rp
  fi
  if mount "$JDEV" "$MNT_J" 2>"$W/mount.err"; then
    MOUNTED+=("$MNT_J")
  else
    mountfail="state device: $(head -c 200 "$W/mount.err")"
  fi
  if [ -z "$mountfail" ]; then
    if mount "$PDEV" "$MNT_P" 2>"$W/mount.err"; then
      MOUNTED+=("$MNT_P")
    else
      mountfail="pool device: $(head -c 200 "$W/mount.err")"
    fi
  fi
  if [ -n "$mountfail" ]; then
    as_user "$TOOL" check -harness "$OUT/h" -record "$OUT/record.json" -plan "$OUT/plan/plan.jsonl" -case "$i" \
      -results "$RESULTS" -fs "$FS" -mount-failed "${mountfail//$'\n'/ }"
  else
    as_user "$TOOL" check -harness "$OUT/h" -record "$OUT/record.json" -plan "$OUT/plan/plan.jsonl" -case "$i" \
      -state "$MNT_J/state" -pool "$MNT_P" -results "$RESULTS" -fs "$FS" 2>>"$OUT/check.err"
  fi
  teardown
  rm -f "$W"/case-*.img
done

got=$(wc -l <"$RESULTS")
# With corrupted cases planned, every corruption shape must have been applied
# at least VRTG_MIN_APPLIED times (default 1).
min_applied=0
case " $* " in *" -corrupt-every "* | *" -corrupt-every="* | *" --corrupt-every "* | *" --corrupt-every="*) min_applied=${VRTG_MIN_APPLIED:-1} ;; esac
rc=0
"$TOOL" summary -results "$RESULTS" -min-applied "$min_applied" >"$OUT/summary-$FS-$TOPOLOGY.json" || rc=$?
cat "$OUT/summary-$FS-$TOPOLOGY.json"
if [ "$rc" = 0 ] && { [ "$got" != "$n" ] || [ "$xcheck_ok" != 1 ]; }; then
  echo "$got results for $n cases, cross-check ok: $xcheck_ok" >&2
  rc=$EXIT_NOT_JUDGED
fi
exit "$rc"
