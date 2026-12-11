#!/usr/bin/env bash
# launcher.sh — build, check and test the per-host agent's launcher
# (cmd/vrtg-launcher, development builds only) and its selftest program.
#
#   hack/launcher.sh build       bin/vrtg-launcher and bin/vrtg-launcher-selftest,
#                                static PIEs built with the pinned musl-gcc
#   hack/launcher.sh check       build, then: both are static (no interpreter,
#                                no NEEDED), the shipped launcher carries neither
#                                the test build nor a mutation, and a second
#                                build from a copy of the sources at another
#                                path is byte-identical (reproducible)
#   hack/launcher.sh test        the unprivileged test build, its C unit test
#                                and the real-kernel Go tests (no root: NNP,
#                                seccomp and Landlock as a normal user)
#   hack/launcher.sh mutation    one test build per launcher check with that
#                                check switched off; every one must make a test
#                                fail ("N guards, 0 surviving")
#
# When the static Cloud Hypervisor and its firmware are installed
# (hack/cloud-hypervisor-static.sh install) and pass their checks, both
# builds compile their SHA-256s into the cloud-hypervisor profile; otherwise
# that profile carries no digest and refuses every file. No test runs them.
#
# When the static qemu-img is built (hack/qemu-img-static.sh build) and passes
# its artefact check, both builds compile its SHA-256 into the qemu-img
# profiles and the test build installs it next to the selftest program, so the
# real-kernel tests also run qemu-img under its profiles; otherwise the
# qemu-img profiles carry no digest and refuse every file.
#
# The toolchain comes from hack/launcher-toolchain.sh. Release builds never
# build or ship the launcher: no release workflow or goreleaser config calls
# this script, and this script, not the Makefile, names the development build
# tag for the Go tests.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${REPO_ROOT}"

TAG=virtrigaud_dev
SRC="cmd/vrtg-launcher"
CC="$("${REPO_ROOT}/hack/launcher-toolchain.sh" --path)"
TEST_PKG="./internal/agent/launcher/ktest/"
QEMU_IMG="$("${REPO_ROOT}/hack/qemu-img-static.sh" path)"
QEMU_IMG_MANIFEST="$("${REPO_ROOT}/hack/qemu-img-static.sh" manifest)"
QEMU_IMG_DEFS=()
QEMU_IMG_SHA256=""
QEMU_IMG_CHECKED=0
CH="$("${REPO_ROOT}/hack/cloud-hypervisor-static.sh" path)"
CH_MANIFEST="$("${REPO_ROOT}/hack/cloud-hypervisor-static.sh" manifest)"
CH_FIRMWARE="$("${REPO_ROOT}/hack/cloud-hypervisor-static.sh" firmware-path)"
CH_FIRMWARE_MANIFEST="$("${REPO_ROOT}/hack/cloud-hypervisor-static.sh" firmware-manifest)"
CH_DEFS=()
CH_CHECKED=0

# The shipped flags. Nothing comes from the environment, so the shipped
# build cannot be turned into the test build or a mutation build; the source
# also refuses VRTG_LAUNCHER_TEST_BUILD and VRTG_MUTATION together with
# VRTG_LAUNCHER_SHIPPED.
CFLAGS=(-std=gnu11 -O2 -Wall -Wextra -Werror -Wno-unused-function
	-fstack-protector-strong -U_FORTIFY_SOURCE -D_FORTIFY_SOURCE=3 -fPIE -static-pie
	-Wl,-z,relro,-z,now -Wl,--build-id=none -Wl,-s
	-fno-ident -g0 -fno-asynchronous-unwind-tables)

need_cc() {
	if [ ! -x "${CC}" ]; then
		echo "launcher: ${CC} is missing; run hack/launcher-toolchain.sh (make launcher-toolchain)" >&2
		exit 1
	fi
}

# hex_c prints a file's SHA-256 as C byte initialisers.
hex_c() {
	sha256sum "$1" | cut -d' ' -f1 | sed -E 's/(..)/0x\1,/g; s/,$//'
}

# qemu_img_defs sets QEMU_IMG_DEFS to the -D flag of the static qemu-img's
# digest when the artefact is built and passes its check (static PIE, mode
# 0711, the manifest's digest); an artefact that fails the check fails the
# build. The digest compiled in is the one the check printed (the manifest's,
# which the check found equal to the file's), not a second hash of the file,
# so the launcher pins exactly what was checked. Without the artefact
# QEMU_IMG_DEFS stays empty.
qemu_img_defs() {
	[ "${QEMU_IMG_CHECKED}" -eq 1 ] && return
	QEMU_IMG_CHECKED=1
	if [ ! -e "${QEMU_IMG}" ]; then
		echo "launcher: no static qemu-img (${QEMU_IMG}); the qemu-img profiles refuse every file" >&2
		return
	fi
	QEMU_IMG_SHA256="$(go run ./internal/agent/launcher/artefact/artefactcheck -file "${QEMU_IMG}" \
		-manifest "${QEMU_IMG_MANIFEST}" -print-digest)"
	if ! [[ "${QEMU_IMG_SHA256}" =~ ^[0-9a-f]{64}$ ]]; then
		echo "launcher: the qemu-img check printed no digest" >&2
		exit 1
	fi
	QEMU_IMG_DEFS=("-DVRTG_QEMU_IMG_SHA256=$(echo "${QEMU_IMG_SHA256}" | sed -E 's/(..)/0x\1,/g; s/,$//')")
}

# ch_digest <component> <file> <manifest> prints the checked digest as C
# byte initialisers (the artefact check also requires the release pin).
ch_digest() {
	local d
	d="$(go run -tags "${TAG}" ./internal/agent/launcher/artefact/artefactcheck -component "$1" -file "$2" -manifest "$3" -print-digest)"
	if ! [[ "${d}" =~ ^[0-9a-f]{64}$ ]]; then
		echo "launcher: the $1 check printed no digest" >&2
		exit 1
	fi
	echo "${d}" | sed -E 's/(..)/0x\1,/g; s/,$//'
}

# ch_defs sets CH_DEFS to the -D flags of the Cloud Hypervisor binary's and
# firmware's digests when both are installed and pass their checks; an
# artefact that fails its check fails the build. Without them CH_DEFS stays
# empty.
ch_defs() {
	[ "${CH_CHECKED}" -eq 1 ] && return
	CH_CHECKED=1
	if [ ! -e "${CH}" ] || [ ! -e "${CH_FIRMWARE}" ]; then
		echo "launcher: no static cloud-hypervisor or firmware; the cloud-hypervisor profile refuses every file" >&2
		return
	fi
	CH_DEFS=("-DVRTG_CLOUD_HYPERVISOR_SHA256=$(ch_digest cloud-hypervisor "${CH}" "${CH_MANIFEST}")"
		"-DVRTG_CH_FIRMWARE_SHA256=$(ch_digest cloud-hypervisor-firmware "${CH_FIRMWARE}" "${CH_FIRMWARE_MANIFEST}")")
}

# compile <srcdir> <out> <sources...> [-- extra flags]
compile() {
	local src="$1" out="$2"
	shift 2
	local files=() extra=()
	while [ $# -gt 0 ] && [ "$1" != "--" ]; do
		files+=("${src}/$1")
		shift
	done
	[ $# -gt 0 ] && shift
	extra=("$@")
	"${CC}" "${CFLAGS[@]}" "-ffile-prefix-map=${src}=vrtg-launcher" "${extra[@]}" -o "${out}" "${files[@]}"
}

# build_shipped <srcdir> <outdir>: the selftest program, then the launcher
# with the selftest's digest compiled in.
build_shipped() {
	local src="$1" out="$2"
	mkdir -p "${out}"
	qemu_img_defs
	ch_defs
	compile "${src}" "${out}/vrtg-launcher-selftest" selftest.c
	compile "${src}" "${out}/vrtg-launcher" launcher.c sha256.c -- \
		-DVRTG_LAUNCHER_SHIPPED "-DVRTG_SELFTEST_SHA256=$(hex_c "${out}/vrtg-launcher-selftest")" "${QEMU_IMG_DEFS[@]}" "${CH_DEFS[@]}"
}

# build_test <outdir> [extra -D flags]: the unprivileged test build (and its
# selftest, harness and unit test) into outdir; workloads live in outdir/w.
build_test() {
	local out="$1"
	shift
	mkdir -p "${out}/w"
	compile "${SRC}" "${out}/vrtg-launcher-selftest" selftest.c
	install -m 0711 "${out}/vrtg-launcher-selftest" "${out}/w/vrtg-launcher-selftest"
	qemu_img_defs
	if [ "${#QEMU_IMG_DEFS[@]}" -gt 0 ]; then
		install -m 0711 "${QEMU_IMG}" "${out}/w/qemu-img"
		# The copy must be the checked file.
		if [ "$(sha256sum "${out}/w/qemu-img" | cut -d' ' -f1)" != "${QEMU_IMG_SHA256}" ]; then
			echo "launcher: the test copy of qemu-img is not the checked file" >&2
			exit 1
		fi
	fi
	ch_defs
	local defs=(-DVRTG_LAUNCHER_TEST_BUILD "-DVRTG_TEST_WORKLOAD_DIR=\"${out}/w\""
		"-DVRTG_SELFTEST_SHA256=$(hex_c "${out}/vrtg-launcher-selftest")" "${QEMU_IMG_DEFS[@]}" "${CH_DEFS[@]}" "$@")
	compile "${SRC}" "${out}/vrtg-launcher" launcher.c sha256.c -- "${defs[@]}"
	compile "${SRC}" "${out}/unittest" test/unittest.c sha256.c -- "${defs[@]}"
	compile "${SRC}" "${out}/harness" test/harness.c
}

# is_static fails unless $1 is an ELF without an interpreter or NEEDED entry.
is_static() {
	local f="$1"
	if ! readelf -hW "${f}" >/dev/null 2>&1; then
		echo "launcher: ${f} is not an ELF file" >&2
		return 1
	fi
	if readelf -lW "${f}" | grep -q 'INTERP' || readelf -dW "${f}" 2>/dev/null | grep -q '(NEEDED)'; then
		echo "launcher: ${f} is dynamically linked" >&2
		return 1
	fi
}

cmd_build() {
	need_cc
	build_shipped "${REPO_ROOT}/${SRC}" "${REPO_ROOT}/bin"
	echo "launcher: built bin/vrtg-launcher and bin/vrtg-launcher-selftest"
}

cmd_check() {
	cmd_build
	local f
	for f in bin/vrtg-launcher bin/vrtg-launcher-selftest; do
		is_static "${f}"
	done
	if grep -a -q -e 'VRTG-LAUNCHER-UNPRIVILEGED-TEST-BUILD' -e 'VRTG-LAUNCHER-MUTATION' bin/vrtg-launcher; then
		echo "launcher: the shipped launcher carries the test build or a mutation" >&2
		exit 1
	fi
	local work
	work="$(mktemp -d "${REPO_ROOT}/bin/.launcher-repro.XXXXXX")"
	trap 'rm -rf "${work}"' RETURN
	# The check must be able to see a test build: build one and look.
	build_test "${work}/t" >/dev/null
	if ! grep -a -q 'VRTG-LAUNCHER-UNPRIVILEGED-TEST-BUILD' "${work}/t/vrtg-launcher"; then
		echo "launcher: the test-build marker is not visible in a test build; the shipped check proves nothing" >&2
		exit 1
	fi
	# The shipped build refuses every mutation macro, one at a time, and
	# the test-build macro.
	local macro macros
	macros="$(grep -ohE 'VRTG_MUT_[A-Z0-9_]+' "${SRC}"/*.c "${SRC}"/*.h "${SRC}"/test/*.c | sort -u)"
	if [ -z "${macros}" ]; then
		echo "launcher: no mutation macro found" >&2
		exit 1
	fi
	# Control: the same compile with no such macro succeeds, so a refusal
	# below is the macro's.
	if ! compile "${REPO_ROOT}/${SRC}" "${work}/control" launcher.c sha256.c -- \
		-DVRTG_LAUNCHER_SHIPPED "-DVRTG_TEST_WORKLOAD_DIR=\"/x\"" \
		"-DVRTG_SELFTEST_SHA256=$(hex_c bin/vrtg-launcher-selftest)"; then
		echo "launcher: the control compile of the shipped build fails" >&2
		exit 1
	fi
	for macro in ${macros} VRTG_LAUNCHER_TEST_BUILD VRTG_MUTATION; do
		if compile "${REPO_ROOT}/${SRC}" "${work}/refused" launcher.c sha256.c -- \
			-DVRTG_LAUNCHER_SHIPPED "-D${macro}" "-DVRTG_TEST_WORKLOAD_DIR=\"/x\"" \
			"-DVRTG_SELFTEST_SHA256=$(hex_c bin/vrtg-launcher-selftest)" 2>/dev/null; then
			echo "launcher: a shipped build compiles with ${macro}" >&2
			exit 1
		fi
	done
	echo "launcher: the shipped build refuses $(echo "${macros}" | wc -w) mutation macros and the test build"
	# A dynamic ELF must fail the static check.
	gcc -O2 -o "${work}/dynamic" -x c - <<<'int main(void){return 0;}'
	if is_static "${work}/dynamic" 2>/dev/null; then
		echo "launcher: the static check accepts a dynamic ELF" >&2
		exit 1
	fi
	# Reproducibility: rebuild from a copy of the sources at another path.
	mkdir -p "${work}/src"
	cp -a "${SRC}/." "${work}/src/"
	build_shipped "${work}/src" "${work}/out"
	for f in vrtg-launcher vrtg-launcher-selftest; do
		local a b
		a="$(sha256sum "bin/${f}" | cut -d' ' -f1)"
		b="$(sha256sum "${work}/out/${f}" | cut -d' ' -f1)"
		if [ "${a}" != "${b}" ]; then
			echo "launcher: ${f} is not reproducible (${a} != ${b})" >&2
			exit 1
		fi
		echo "launcher: ${f} reproducible, sha256 ${a}, $(stat -c %s "bin/${f}") bytes, static"
	done
}

# run_c_and_go_tests <testdir> [go test args...]
run_c_and_go_tests() {
	local dir="$1"
	shift
	"${dir}/unittest" &&
		VRTG_LAUNCHER_TEST_DIR="${dir}" VRTG_LAUNCHER_TEST_REQUIRED=1 \
			go test -count=1 -tags "${TAG}" "$@" "${TEST_PKG}"
}

cmd_test() {
	need_cc
	local dir="${REPO_ROOT}/bin/launcher-test/base"
	rm -rf "${dir}"
	build_test "${dir}"
	run_c_and_go_tests "${dir}" -v
	# The storage runner and the image cache's qcow2 conversion end to end: a
	# stand-in helper spawns this test build, which runs the static qemu-img
	# (skips without it).
	VRTG_LAUNCHER_TEST_DIR="${dir}" go test -count=1 -tags "${TAG}" -v -run '^(TestRunQemuImgEndToEnd|TestQcow2CacheEndToEnd)$' \
		./internal/agent/storage/helper/ ./internal/agent/storage/cache/
}

# The mutations: name, the macros it defines, and the tests that must notice
# it (empty: every test). Steps 4, 5 and 13 and the write-only-on-the-report-fd
# rule must be noticed by the selftest program's self-observation alone, so
# their rounds run only the TestSelftest* tests. step5-observed also switches
# off step 16 (which otherwise refuses first) to show that the selftest
# program sees the leaked descriptors itself.
MUTATIONS=(
	"gate-late|VRTG_MUT_GATE_LATE|^TestGateIsTheFirstAction"
	"step0-fds|VRTG_MUT_STEP0_FDS|"
	"step0-creds|VRTG_MUT_STEP0_CREDS|"
	"step2-range|VRTG_MUT_STEP2_RANGE|"
	"step0-socket|VRTG_MUT_STEP0_SOCKET|"
	"step2-sgid|VRTG_MUT_STEP2_SGID|"
	"step3-digest|VRTG_MUT_STEP3_DIGEST|"
	"step3-asset|VRTG_MUT_STEP3_ASSET|"
	"step4-signals|VRTG_MUT_STEP4_SIGNALS|^TestSelftest"
	"step4-setsid|VRTG_MUT_STEP4_SETSID|^TestSelftest"
	"step5-cloexec|VRTG_MUT_STEP5_CLOEXEC|"
	"step5-observed|VRTG_MUT_STEP5_CLOEXEC VRTG_MUT_STEP16_OUTGOING|^TestSelftest"
	"step13-landlock|VRTG_MUT_STEP13_LANDLOCK|^TestSelftest"
	"step16-outgoing|VRTG_MUT_STEP16_OUTGOING|"
	"step17-report|VRTG_MUT_STEP17_REPORT|"
	"write-only-r|VRTG_MUT_WRITE_ONLY_R|^TestSelftest"
)

cmd_mutation() {
	need_cc
	local root="${REPO_ROOT}/bin/launcher-test"
	rm -rf "${root}"
	echo "launcher-mutation: baseline (no check off)"
	build_test "${root}/base"
	if ! run_c_and_go_tests "${root}/base" >"${root}/base.log" 2>&1; then
		cat "${root}/base.log" >&2
		echo "launcher-mutation: the tests fail with no check off" >&2
		exit 1
	fi
	local total=0 surviving=() m name macros run defs
	for m in "${MUTATIONS[@]}"; do
		IFS='|' read -r name macros run <<<"${m}"
		if [ "${name}" = "step13-landlock" ] && ! grep -qw landlock /sys/kernel/security/lsm 2>/dev/null; then
			# Without Landlock there is nothing to switch off (the launcher
			# reports ABI 0); not counted, and said so.
			echo "launcher-mutation: ${name}: not applicable (this kernel has no Landlock)"
			continue
		fi
		total=$((total + 1))
		defs=(-DVRTG_MUTATION)
		for d in ${macros}; do defs+=("-D${d}"); done
		build_test "${root}/${name}" "${defs[@]}"
		local passed=0
		if [ -n "${run}" ]; then
			# Only the selftest program's self-observation counts.
			VRTG_LAUNCHER_TEST_DIR="${root}/${name}" VRTG_LAUNCHER_TEST_REQUIRED=1 \
				go test -count=1 -tags "${TAG}" -run "${run}" "${TEST_PKG}" >"${root}/${name}.log" 2>&1 && passed=1
		else
			run_c_and_go_tests "${root}/${name}" >"${root}/${name}.log" 2>&1 && passed=1
		fi
		if [ "${passed}" -eq 1 ]; then
			echo "launcher-mutation: ${name}: SURVIVED"
			surviving+=("${name}")
		else
			echo "launcher-mutation: ${name}: killed"
		fi
	done
	echo "launcher-mutation: ${total} guards, ${#surviving[@]} surviving"
	if [ "${#surviving[@]}" -ne 0 ]; then
		echo "launcher-mutation: surviving: ${surviving[*]}" >&2
		exit 1
	fi
}

case "${1:-}" in
build) cmd_build ;;
check) cmd_check ;;
test) cmd_test ;;
mutation) cmd_mutation ;;
*)
	echo "usage: $0 build|check|test|mutation" >&2
	exit 2
	;;
esac
