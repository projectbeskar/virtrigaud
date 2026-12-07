#!/usr/bin/env bash
# launcher-toolchain.sh — build the pinned musl C library and its musl-gcc
# wrapper that the per-host agent's launcher (development builds only) is
# compiled with.
#
# The source tarball is downloaded from musl.libc.org and checked against the
# SHA-256 pinned below before anything is unpacked; the script verifies the
# pinned SHA-256 only, not a signature. The pin was cross-checked against the
# release's detached GPG signature (musl signing key, fingerprint
# 8364 8929 0BB6 B70F 99FF  DA05 56BC DB59 3020 450F) when it was set; a
# change of version must repeat that check. The build uses the host gcc and
# installs into bin/musl-<version>/ (bin/ is gitignored); no package is
# installed and nothing outside the repository is written.
#
#   hack/launcher-toolchain.sh          build the toolchain if it is missing
#   hack/launcher-toolchain.sh --path   print the musl-gcc path
#
# MUSL_TARBALL, when set, names an already downloaded tarball to use instead
# of downloading; it is checked against the same pin.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${REPO_ROOT}"

MUSL_VERSION="1.2.6"
MUSL_SHA256="d585fd3b613c66151fc3249e8ed44f77020cb5e6c1e635a616d3f9f82460512a"
MUSL_URL="https://musl.libc.org/releases/musl-${MUSL_VERSION}.tar.gz"
PREFIX="${REPO_ROOT}/bin/musl-${MUSL_VERSION}"
MUSL_GCC="${PREFIX}/bin/musl-gcc"

if [ "${1:-}" = "--path" ]; then
	echo "${MUSL_GCC}"
	exit 0
fi

if [ -x "${MUSL_GCC}" ] && [ -f "${PREFIX}/.vrtg-sha256" ] &&
	[ "$(cat "${PREFIX}/.vrtg-sha256")" = "${MUSL_SHA256}" ]; then
	echo "launcher-toolchain: musl ${MUSL_VERSION} already built in ${PREFIX}"
	exit 0
fi

command -v gcc >/dev/null || {
	echo "launcher-toolchain: gcc is required" >&2
	exit 1
}

mkdir -p "${REPO_ROOT}/bin"
work="$(mktemp -d "${REPO_ROOT}/bin/.musl-build.XXXXXX")"
trap 'rm -rf "${work}"' EXIT

tarball="${MUSL_TARBALL:-}"
if [ -z "${tarball}" ]; then
	tarball="${work}/musl-${MUSL_VERSION}.tar.gz"
	echo "launcher-toolchain: downloading ${MUSL_URL}"
	curl -fsSL --retry 5 --retry-delay 5 --max-time 900 -o "${tarball}" "${MUSL_URL}"
fi
got="$(sha256sum "${tarball}" | cut -d' ' -f1)"
if [ "${got}" != "${MUSL_SHA256}" ]; then
	echo "launcher-toolchain: SHA-256 mismatch for ${tarball}: got ${got}, want ${MUSL_SHA256}" >&2
	exit 1
fi

mkdir -p "${work}/src"
tar -xzf "${tarball}" -C "${work}/src" --no-same-owner --no-same-permissions
src="${work}/src/musl-${MUSL_VERSION}"
rm -rf "${PREFIX}"
(
	cd "${src}"
	CC=gcc ./configure --prefix="${PREFIX}" --disable-shared --enable-wrapper=gcc >"${work}/configure.log" 2>&1 ||
		{
			tail -20 "${work}/configure.log" >&2
			exit 1
		}
	make -j"$(nproc)" >"${work}/make.log" 2>&1 || {
		tail -30 "${work}/make.log" >&2
		exit 1
	}
	make install >"${work}/install.log" 2>&1 || {
		tail -30 "${work}/install.log" >&2
		exit 1
	}
)

# musl's wrapper specs know -static but not -static-pie: teach them to link
# a static PIE with musl's self-relocating start file (rcrt1.o) and no
# dynamic loader. The rewritten specs are checked below.
specs="${PREFIX}/lib/musl-gcc.specs"
sed -i \
	-e "s|^%{!shared: ${PREFIX}/lib/Scrt1.o}|%{static-pie: ${PREFIX}/lib/rcrt1.o} %{!static-pie:%{!shared: ${PREFIX}/lib/Scrt1.o}}|" \
	-e "s|^-dynamic-linker /lib/ld-musl-x86_64.so.1 -nostdlib|%{!static-pie:-dynamic-linker /lib/ld-musl-x86_64.so.1} %{static-pie:-static -pie --no-dynamic-linker -z text} -nostdlib|" \
	"${specs}"
grep -q 'rcrt1.o' "${specs}" && grep -q -- '--no-dynamic-linker' "${specs}" || {
	echo "launcher-toolchain: could not add static-pie support to ${specs}" >&2
	exit 1
}
echo "${MUSL_SHA256}" >"${PREFIX}/.vrtg-sha256"
echo "launcher-toolchain: built musl ${MUSL_VERSION} in ${PREFIX}"
