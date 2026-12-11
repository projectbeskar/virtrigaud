#!/usr/bin/env bash
# agent-mutation.sh — mutation test of the per-host agent's operation store.
#
# Every safety guard of internal/agent (listed in
# internal/agent/internal/guard/guard.go) can be switched off in a test binary
# built with the virtrigaud_mutation build tag, by naming it in the
# VIRTRIGAUD_MUTATION environment variable. This script first checks that the
# tests pass with no guard off, then runs them once per guard and expects at
# least one test to fail. A guard whose removal no test notices is a
# surviving mutant: the script prints it and exits 1. Only a behavioural test
# counts: TestMutationGuardIsKnown, which refuses a guard missing from
# guard.All(), is skipped in the rounds and must pass for every guard in a
# preflight, so a guard missing from All() stops the script instead of being
# counted as killed.
#
# Each round runs the tests twice: as a release build, and as a development
# build (virtrigaud_dev), whose operation path (runners, the fake executor)
# only a development build serves. A guard is killed when either fails.
#
# Each round also runs the whole-protocol model of the host ledger
# (TestHostLedgerProtocolModel in internal/controller, a development build
# that drives the real agent store): removing the ledger gate, for one,
# fails it at once.
#
# The reference-model test runs with VIRTRIGAUD_MODEL_RUNS (default here 3000)
# so that one round stays short.
#
# The manager has guards of its own (internal/controller/mutation_guard.go,
# the checks of a retire-if-unknown); each is switched off the same way and
# must make a manager test fail. They run on ./internal/controller as a
# development build (the host ledger exists only there), filtered to the
# retirement tests that cover them.
#
# The operation-grant verifier (internal/operation/grantverify: the
# generation binding and the grant-key leaf lifetime cap the agent enforces)
# and the signing custody (internal/operation/custody, development builds
# only: the authority signer sidecar and the manager's grant-key signer) have
# guards of their own too; each must make a test of ./internal/operation/...
# fail, in a release or a development build.
#
# The fencing authority (internal/fencing/mutation_guard.go: the election
# lock's tests, floor-first, the initialised marker, the authority log head
# comparison, the region and term-local guards) has guards of its own too;
# each must make a test of ./internal/fencing fail. Those tests run against
# envtest, so KUBEBUILDER_ASSETS must be set (the script refuses to run
# without it rather than count skipped tests as surviving guards).
#
# The host answer verifier (internal/hostidentity/mutation_guard.go: the
# fencing field rules of answers from a host in fencing mode) has guards of
# its own too; each must make a test of ./internal/hostidentity/... fail, in
# a release or a development build.
#
# The clustered Provider for per-host agents
# (internal/providers/cloudhypervisor/mutation_guard.go, development builds
# only: its lease gate and its owner-filtered ListVMs fan-out) has guards of
# its own too; each must make a lease gate or owner-filtered listing test
# fail.
#
# MUTATION_GUARDS, when set, limits a run to the guards it names
# (space-separated, agent or manager); the default is every guard.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${REPO_ROOT}"

PKGS="./internal/agent/..."
TAGS="virtrigaud_mutation"
DEV_TAGS="virtrigaud_mutation,virtrigaud_dev"

# KNOWN_TEST refuses a VIRTRIGAUD_MUTATION value that names no guard. It is
# not a behavioural test: its failure says the guard is missing from
# guard.All(), not that a test noticed the guard's removal. The rounds skip it,
# and the preflight below requires it to pass for every guard, so that a guard
# missing from All() is an error rather than a mutant counted as killed.
KNOWN_TEST='^TestMutationGuardIsKnown$'

# run_tests runs the agent tests in both builds, without KNOWN_TEST, and the
# protocol model; it fails when either agent test run fails or the model
# reports a safety invariant violated (run_model).
run_tests() {
	go test -count=1 -tags "${TAGS}" -skip "${KNOWN_TEST}" ${PKGS} &&
		go test -count=1 -tags "${DEV_TAGS}" -skip "${KNOWN_TEST}" ${PKGS} &&
		run_model
}
export VIRTRIGAUD_MODEL_RUNS="${VIRTRIGAUD_MODEL_RUNS:-3000}"

# The whole-protocol model of the host ledger (the real agent store and the
# real manager ledger library, internal/controller) runs in every agent
# round too, as a development build with VIRTRIGAUD_PROTOCOL_MODEL_SEEDS
# (default here 300) seeds.
PROTOCOL_MODEL_TEST='^TestHostLedgerProtocolModel$'
export VIRTRIGAUD_PROTOCOL_MODEL_SEEDS="${VIRTRIGAUD_PROTOCOL_MODEL_SEEDS:-300}"

# run_model runs the protocol model. It fails only when the model reports
# one of its safety invariants (1 to 4) violated: any other failure (a
# harness error, a build failure, or the liveness invariant) is reported and
# does not count as noticing the guard's removal.
run_model() {
	local out
	out="$(mktemp)"
	if go test -count=1 -tags "${DEV_TAGS}" -run "${PROTOCOL_MODEL_TEST}" ./internal/controller >"${out}" 2>&1; then
		rm -f "${out}"
		return 0
	fi
	if grep -q 'invariant [1-4] violated' "${out}"; then
		rm -f "${out}"
		return 1
	fi
	echo "agent-mutation: the protocol model failed without a safety invariant violated (not counted as a kill):" >&2
	grep -m 3 -E 'fails|FAIL|panic' "${out}" >&2 || true
	rm -f "${out}"
	return 0
}

# The manager's guards and the tests that cover them.
MANAGER_PKG="./internal/controller"
MANAGER_TAGS="virtrigaud_dev,virtrigaud_mutation"
MANAGER_RUN='^(TestAgentIdentity_Retire.*|TestAgentIdentity_NoRetireBeforeCeremony|TestRetireRevokedEnrolments|TestPredatesCeremony|TestAuthorityCustodySecretAccess|TestMutationGuardsListed|TestFencingManager_.*|TestFencingProtocolModel|TestCloudHypervisorImage.*|TestHostStorage_.*|TestStorageReadyCondition)$'

# run_manager_tests runs the manager's retirement tests.
run_manager_tests() {
	go test -count=1 -tags "${MANAGER_TAGS}" -run "${MANAGER_RUN}" "${MANAGER_PKG}"
}

# The verifier's and the custody's guards and the tests that cover them.
OPERATION_PKGS="./internal/operation/..."

# run_operation_tests runs the operation tests in both builds.
run_operation_tests() {
	go test -count=1 -tags "${TAGS}" ${OPERATION_PKGS} &&
		go test -count=1 -tags "${DEV_TAGS}" ${OPERATION_PKGS}
}

# The fencing authority's guards and the tests that cover them (envtest; the
# multi-process election test is left out for time).
FENCING_PKG="./internal/fencing"
FENCING_SKIP='^(TestMutationGuardsListed|TestElection_.*)$'

# run_fencing_tests runs the fencing authority's tests.
run_fencing_tests() {
	go test -count=1 -tags "${TAGS}" -skip "${FENCING_SKIP}" "${FENCING_PKG}"
}

# The host answer verifier's guards and the tests that cover them.
HOSTIDENTITY_PKGS="./internal/hostidentity/..."
HOSTIDENTITY_SKIP='^TestMutationGuardsListed$'

# run_hostidentity_tests runs the host answer verifier's tests in both builds.
run_hostidentity_tests() {
	go test -count=1 -tags "${TAGS}" -skip "${HOSTIDENTITY_SKIP}" ${HOSTIDENTITY_PKGS} &&
		go test -count=1 -tags "${DEV_TAGS}" -skip "${HOSTIDENTITY_SKIP}" ${HOSTIDENTITY_PKGS}
}

# The Provider's guards and the tests that cover them.
PROVIDER_PKG="./internal/providers/cloudhypervisor"
PROVIDER_RUN='^(TestLeaseGate.*|TestFencingRoutes.*|TestOwnerList.*)$'

# run_provider_tests runs the Provider's lease gate and owner-filtered listing
# tests (a development build).
run_provider_tests() {
	go test -count=1 -tags "${DEV_TAGS}" -run "${PROVIDER_RUN}" "${PROVIDER_PKG}"
}

# selected reports whether guard $1 is in MUTATION_GUARDS (or that is unset).
selected() {
	[ -z "${MUTATION_GUARDS:-}" ] && return 0
	case " ${MUTATION_GUARDS} " in *" $1 "*) return 0 ;; esac
	return 1
}

# guard_names prints the guard names declared as `<ident> <type> = "<name>"`
# in the given files. A declaration of that type that does not parse (for
# example a name with characters other than a-z, 0-9 and "-") stops the run
# instead of being skipped, which would leave the guard untested.
guard_names() {
	local type="$1"
	shift
	local declared parsed
	declared="$(grep -hE "^[[:space:]]*[A-Za-z0-9_]+ ${type} = \"" "$@" | wc -l)"
	parsed="$(sed -nE "s/^[[:space:]]*[A-Za-z0-9_]+ ${type} = \"([a-z0-9-]+)\"$/\1/p" "$@")"
	if [ "$(printf '%s' "${parsed}" | grep -c .)" -ne "${declared}" ]; then
		echo "agent-mutation: a ${type} declaration in $* does not parse; guard names use a-z, 0-9 and -" >&2
		exit 1
	fi
	printf '%s\n' "${parsed}"
}

guards="$(guard_names Name internal/agent/internal/guard/guard.go)"
if [ -z "${guards}" ]; then
	echo "agent-mutation: no guards found" >&2
	exit 1
fi
manager_guards="$(guard_names mutationGuard internal/controller/mutation_guard.go)"
if [ -z "${manager_guards}" ]; then
	echo "agent-mutation: no manager guards found" >&2
	exit 1
fi

operation_guards="$(guard_names mutationGuard \
	internal/operation/grantverify/mutation_guard.go internal/operation/custody/mutation_guard_dev.go)"
if [ -z "${operation_guards}" ]; then
	echo "agent-mutation: no verifier or custody guards found" >&2
	exit 1
fi
fencing_guards="$(guard_names mutationGuard internal/fencing/mutation_guard.go internal/fencing/mutation_guard_restore.go internal/fencing/mutation_guard_hostaction.go internal/fencing/mutation_guard_batch.go)"
if [ -z "${fencing_guards}" ]; then
	echo "agent-mutation: no fencing guards found" >&2
	exit 1
fi
hostidentity_guards="$(guard_names mutationGuard internal/hostidentity/mutation_guard.go)"
if [ -z "${hostidentity_guards}" ]; then
	echo "agent-mutation: no host answer verifier guards found" >&2
	exit 1
fi
provider_guards="$(guard_names mutationGuard internal/providers/cloudhypervisor/mutation_guard.go)"
if [ -z "${provider_guards}" ]; then
	echo "agent-mutation: no Provider guards found" >&2
	exit 1
fi
if [ -z "${KUBEBUILDER_ASSETS:-}" ]; then
	echo "agent-mutation: KUBEBUILDER_ASSETS is not set; the fencing guards' tests need envtest" >&2
	exit 1
fi

echo "agent-mutation: preflight (every guard is in guard.All())"
for g in ${guards}; do
	if ! VIRTRIGAUD_MUTATION="${g}" go test -count=1 -tags "${TAGS}" -run "${KNOWN_TEST}" ./internal/agent/opstore/ >/dev/null 2>&1; then
		echo "agent-mutation: guard ${g} is missing from guard.All()" >&2
		exit 1
	fi
done

echo "agent-mutation: baseline (no guard off)"
if ! VIRTRIGAUD_MUTATION="" run_tests >/dev/null; then
	echo "agent-mutation: the tests fail with no guard off" >&2
	exit 1
fi
if ! VIRTRIGAUD_MUTATION="" go test -count=1 -tags "${DEV_TAGS}" -run "${PROTOCOL_MODEL_TEST}" ./internal/controller >/dev/null; then
	echo "agent-mutation: the protocol model fails with no guard off" >&2
	exit 1
fi
if ! VIRTRIGAUD_MUTATION="" run_manager_tests >/dev/null; then
	echo "agent-mutation: the manager tests fail with no guard off" >&2
	exit 1
fi
if ! VIRTRIGAUD_MUTATION="" run_operation_tests >/dev/null; then
	echo "agent-mutation: the verifier and custody tests fail with no guard off" >&2
	exit 1
fi
if ! VIRTRIGAUD_MUTATION="" run_fencing_tests >/dev/null; then
	echo "agent-mutation: the fencing tests fail with no guard off" >&2
	exit 1
fi

if ! VIRTRIGAUD_MUTATION="" run_hostidentity_tests >/dev/null; then
	echo "agent-mutation: the host answer verifier tests fail with no guard off" >&2
	exit 1
fi

if ! VIRTRIGAUD_MUTATION="" run_provider_tests >/dev/null; then
	echo "agent-mutation: the Provider tests fail with no guard off" >&2
	exit 1
fi

survivors=()
total=0
for g in ${manager_guards}; do
	selected "${g}" || continue
	total=$((total + 1))
	if VIRTRIGAUD_MUTATION="${g}" run_manager_tests >/dev/null 2>&1; then
		echo "SURVIVED  ${g} (manager)"
		survivors+=("${g}")
	else
		echo "killed    ${g} (manager)"
	fi
done
for g in ${operation_guards}; do
	selected "${g}" || continue
	total=$((total + 1))
	if VIRTRIGAUD_MUTATION="${g}" run_operation_tests >/dev/null 2>&1; then
		echo "SURVIVED  ${g} (verifier/custody)"
		survivors+=("${g}")
	else
		echo "killed    ${g} (verifier/custody)"
	fi
done
for g in ${fencing_guards}; do
	selected "${g}" || continue
	total=$((total + 1))
	if VIRTRIGAUD_MUTATION="${g}" run_fencing_tests >/dev/null 2>&1; then
		echo "SURVIVED  ${g} (fencing)"
		survivors+=("${g}")
	else
		echo "killed    ${g} (fencing)"
	fi
done
for g in ${provider_guards}; do
	selected "${g}" || continue
	total=$((total + 1))
	if VIRTRIGAUD_MUTATION="${g}" run_provider_tests >/dev/null 2>&1; then
		echo "SURVIVED  ${g} (Provider)"
		survivors+=("${g}")
	else
		echo "killed    ${g} (Provider)"
	fi
done
for g in ${hostidentity_guards}; do
	selected "${g}" || continue
	total=$((total + 1))
	if VIRTRIGAUD_MUTATION="${g}" run_hostidentity_tests >/dev/null 2>&1; then
		echo "SURVIVED  ${g} (host answer verifier)"
		survivors+=("${g}")
	else
		echo "killed    ${g} (host answer verifier)"
	fi
done
for g in ${guards}; do
	selected "${g}" || continue
	total=$((total + 1))
	if VIRTRIGAUD_MUTATION="${g}" run_tests >/dev/null 2>&1; then
		echo "SURVIVED  ${g}"
		survivors+=("${g}")
	else
		echo "killed    ${g}"
	fi
done

echo "agent-mutation: ${total} guards, ${#survivors[@]} surviving"
if [ "${#survivors[@]}" -gt 0 ]; then
	exit 1
fi
