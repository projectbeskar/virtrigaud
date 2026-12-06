#!/usr/bin/env bash
# run-all.sh OUT: record and replay the storage workload on XFS (reflink=1)
# and ext4, in both topologies (two-device and single-device).
#
#   *** RUN ONLY AS ROOT INSIDE A DISPOSABLE TEST VM. NEVER ON A SHARED HOST. ***
#   *** Refuses to run without VRTG_DISPOSABLE_GUEST=1 (see common.sh).      ***
#
# Plan flags for replay.sh come from VRTG_PLAN_ARGS (default: 2000 further
# random pairs, a corrupted copy of every 20th case, seed 1). Exits 0 only
# when every run passed (no FAIL, no SILENT_WRONG).
. "$(dirname "${BASH_SOURCE[0]}")/common.sh"
guard

OUT=${1:?usage: run-all.sh OUT}
PLAN_ARGS=${VRTG_PLAN_ARGS:--random 2000 -corrupt-every 20 -seed 1}
failed=0
for fs in xfs ext4; do
  for topo in two-device single-device; do
    dir=$OUT/$fs-$topo
    if ! bash "$GUEST_DIR/record.sh" "$fs" "$topo" "$dir"; then
      echo "recording failed: $fs $topo (see $dir/workload.err)" >&2
      failed=1
      continue
    fi
    # shellcheck disable=SC2086
    bash "$GUEST_DIR/replay.sh" "$dir" $PLAN_ARGS || failed=1
  done
done
exit "$failed"
