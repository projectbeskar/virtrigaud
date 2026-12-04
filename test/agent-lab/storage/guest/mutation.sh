#!/usr/bin/env bash
# mutation.sh FSTYPE OUT: the mutation runner over the storage durability
# guards. For each guard, the workload is recorded with that guard switched
# off (a mutation build of the replay tool, VIRTRIGAUD_MUTATION=<guard>, the
# workload only) and replayed with the normal build; the mutant is killed
# when the replay finds a FAIL or a SILENT_WRONG.
#
#   *** RUN ONLY AS ROOT INSIDE A DISPOSABLE TEST VM. NEVER ON A SHARED HOST. ***
#   *** Refuses to run unless VRTG_DISPOSABLE_GUEST=1 is set.               ***
#
# The guards default to every "*-sync-*" durability guard of the agent
# (internal/agent/internal/guard/guard.go in REPO, the source tree); set
# MUTATION_GUARDS to a space-separated list to run fewer. REPO must hold the
# source tree and a Go toolchain must be on PATH: the mutation build is made
# here. Extra replay.sh plan flags go in VRTG_PLAN_ARGS. A surviving mutant
# is listed in OUT/mutation-FSTYPE.jsonl; it needs a test, or a written
# masking reason (for example a write that the filesystem makes durable by
# itself).
. "$(dirname "${BASH_SOURCE[0]}")/common.sh"
guard

FST=${1:?usage: mutation.sh FSTYPE OUT}
OUT=${2:?usage: mutation.sh FSTYPE OUT}
REPO=${REPO:?set REPO to the source tree}
mkdir -p "$OUT" "$WORK"
MUT_TOOL=$WORK/vrtg-storage-replay.mutation
(cd "$REPO" && go build -tags virtrigaud_dev,virtrigaud_mutation -o "$MUT_TOOL" ./test/agent-lab/cmd/vrtg-storage-replay)
chmod 0755 "$MUT_TOOL"

guards=${MUTATION_GUARDS:-$(grep -o '"\(storage\|cache\|pool\)-sync-[a-z-]*"' "$REPO/internal/agent/internal/guard/guard.go" | tr -d '"' | sort -u)}
RESULTS=$OUT/mutation-$FST.jsonl
rm -f "$RESULTS"
survived=0
for g in $guards; do
  dir=$OUT/mutation-$FST/$g
  rm -rf "$dir"
  rec=0
  VRTG_TOOL_WORKLOAD=$MUT_TOOL VIRTRIGAUD_MUTATION=$g bash "$GUEST_DIR/record.sh" "$FST" two-device "$dir" || rec=$?
  verdict=survived
  if [ "$rec" != 0 ]; then
    # The workload itself failed with the guard off: the agent noticed.
    verdict=killed-at-recording
  else
    rep=0
    # shellcheck disable=SC2086
    bash "$GUEST_DIR/replay.sh" "$dir" ${VRTG_PLAN_ARGS:-} >/dev/null || rep=$?
    [ "$rep" != 0 ] && verdict=killed
  fi
  [ "$verdict" = survived ] && survived=$((survived + 1))
  printf '{"guard":"%s","fs":"%s","verdict":"%s"}\n' "$g" "$FST" "$verdict" | tee -a "$RESULTS"
done
echo "surviving mutants: $survived"
[ "$survived" = 0 ]
