#!/usr/bin/env bash
# mutation.sh FSTYPE OUT: the mutation runner over the storage durability
# guards. For each guard, the workload is recorded with that guard switched
# off (a mutation build of the replay tool, VIRTRIGAUD_MUTATION=<guard>, the
# workload only) and replayed with the normal build. The mutant is killed
# when the replay finds a FAIL or a SILENT_WRONG (exit 3), or when the
# workload ended because the agent refused or did not perform an operation
# (exit 3 at recording); any other failure is an error, never a kill.
#
#   *** RUN ONLY AS ROOT INSIDE A DISPOSABLE TEST VM. NEVER ON A SHARED HOST. ***
#   *** Refuses to run without VRTG_DISPOSABLE_GUEST=1 (see common.sh).      ***
#
# The guards default to every "*-sync-*" durability guard of the agent
# (internal/agent/internal/guard/guard.go in REPO, the source tree); set
# MUTATION_GUARDS to a space-separated list to run fewer. REPO must hold the
# source tree and a Go toolchain must be on PATH: the mutation build is made
# here. Extra replay.sh plan flags go in VRTG_PLAN_ARGS. A surviving mutant
# is listed in OUT/mutation-FSTYPE.jsonl; it needs a test, or a written
# masking reason (for example a write that the filesystem makes durable by
# itself). An unmutated baseline is recorded and replayed first and must
# pass, or the runner stops.
. "$(dirname "${BASH_SOURCE[0]}")/common.sh"
guard

FST=${1:?usage: mutation.sh FSTYPE OUT}
OUT=${2:?usage: mutation.sh FSTYPE OUT}
REPO=${REPO:?set REPO to the source tree}
mkdir -p "$OUT" "$WORK"
MUT_TOOL=$WORK/vrtg-storage-replay.mutation
(cd "$REPO" && go build -tags virtrigaud_dev,virtrigaud_mutation -o "$MUT_TOOL" ./test/agent-lab/cmd/vrtg-storage-replay)
chmod 0755 "$MUT_TOOL"

# An unmutated baseline first: the same recording and replay must pass, or
# no mutant can be judged.
base=$OUT/mutation-$FST/baseline
rm -rf "$base"
if ! bash "$GUEST_DIR/record.sh" "$FST" two-device "$base"; then
  echo "the unmutated baseline recording failed; no mutant is judged" >&2
  exit 1
fi
# shellcheck disable=SC2086
if ! bash "$GUEST_DIR/replay.sh" "$base" ${VRTG_PLAN_ARGS:-} >/dev/null; then
  echo "the unmutated baseline replay did not pass; no mutant is judged" >&2
  exit 1
fi

guards=${MUTATION_GUARDS:-$(grep -o '"\(storage\|cache\|pool\)-sync-[a-z-]*"' "$REPO/internal/agent/internal/guard/guard.go" | tr -d '"' | sort -u)}
RESULTS=$OUT/mutation-$FST.jsonl
rm -f "$RESULTS"
survived=0
errors=0
for g in $guards; do
  dir=$OUT/mutation-$FST/$g
  rm -rf "$dir"
  rec=0
  VRTG_TOOL_WORKLOAD=$MUT_TOOL VIRTRIGAUD_MUTATION=$g bash "$GUEST_DIR/record.sh" "$FST" two-device "$dir" || rec=$?
  verdict=survived
  case "$rec" in
    0)
      rep=0
      # shellcheck disable=SC2086
      bash "$GUEST_DIR/replay.sh" "$dir" ${VRTG_PLAN_ARGS:-} >/dev/null || rep=$?
      case "$rep" in
        0) verdict=survived ;;
        "$EXIT_DETECTED") verdict=killed ;; # a FAIL or SILENT_WRONG
        *) verdict=error ;;                 # not judged: never counted as killed
      esac
      ;;
    "$EXIT_DETECTED") verdict=killed-at-recording ;; # the agent refused or did not perform an operation
    *) verdict=error ;;
  esac
  case "$verdict" in
    survived) survived=$((survived + 1)) ;;
    error) errors=$((errors + 1)) ;;
  esac
  printf '{"guard":"%s","fs":"%s","verdict":"%s"}\n' "$g" "$FST" "$verdict" | tee -a "$RESULTS"
done
echo "surviving mutants: $survived, errors: $errors"
[ "$survived" = 0 ] && [ "$errors" = 0 ]
