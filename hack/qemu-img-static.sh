#!/usr/bin/env bash
# qemu-img-static.sh — build, check and describe the statically linked
# qemu-img that the per-host agent's qemu-img launcher profiles run
# (development builds only).
#
#   hack/qemu-img-static.sh build     download the pinned sources (each checked
#                                     against its SHA-256 below before it is
#                                     unpacked), build the build tools (ninja,
#                                     meson) with the host compilers, then zlib,
#                                     PCRE2, libffi, GLib and qemu-img with the
#                                     pinned musl toolchain, fully static (a
#                                     static PIE); install
#                                     bin/qemu-img/<version>/qemu-img
#                                     mode 0711 with its host-components
#                                     manifest
#   hack/qemu-img-static.sh check     build, then run the artefact check: the
#                                     binary is a static PIE (ET_DYN, no
#                                     interpreter, no NEEDED entry), mode 0711, and its
#                                     SHA-256 is the manifest's; the check must
#                                     also refuse a dynamic ELF, so a broken
#                                     check cannot pass
#   hack/qemu-img-static.sh path      print the artefact's path
#   hack/qemu-img-static.sh manifest  print the artefact's manifest path
#
# Static only: a relocatable bundle (qemu-img with its shared libraries and
# loader) is never built, because the launcher's digest pin then would not
# cover the code that runs.
#
# Nothing is installed on the host and nothing outside the repository is
# written: the tools, the libraries and the artefact live under bin/
# (gitignored). QEMU_IMG_DL, when set, names a directory of already
# downloaded tarballs; each is checked against the same pins.
#
# Reproducibility and caching (a local concern; CI builds from scratch):
# each stage is skipped when its stamp is current. A stamp is the digest of
# the pins, the toolchain path, the stage's own code and the previous
# stage's stamp; it does not re-hash the stage's outputs, so a hand-edited
# file under bin/qemu-img-build survives until a stamp changes (remove that
# directory to rebuild from scratch). The source tarballs are pinned; the
# host tools are not: g++ and python3 build ninja and meson and run the
# builds, and the host's ar, make, pkg-config, flex and bison take part, so
# two hosts with different tool versions can produce different binaries.
#
# Release builds never build or ship this artefact: no release workflow,
# Dockerfile or goreleaser config calls this script, and
# internal/devgate/launcher_release_test.go fails if one does.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${REPO_ROOT}"

# The pins: name|version|url|sha256. QEMU's tarball was checked against its
# detached signature (QEMU release key, fingerprint CEAC C9E1 5534 EBAB B82D
# 3FA0 3353 C9CE F108 B584) and GLib's against the release's published
# SHA-256 when the pins were set; a change of version must repeat those
# checks.
QEMU_VERSION="10.1.0"
PINS=(
	"ninja|1.12.1|https://github.com/ninja-build/ninja/archive/refs/tags/v1.12.1.tar.gz|821bdff48a3f683bc4bb3b6f0b5fe7b2d647cf65d52aeb63328c91a6c6df285a"
	"meson|1.5.2|https://github.com/mesonbuild/meson/releases/download/1.5.2/meson-1.5.2.tar.gz|f955e09ab0d71ef180ae85df65991d58ed8430323de7d77a37e11c9ea630910b"
	"linux-headers|4.19.88-2|https://github.com/sabotage-linux/kernel-headers/releases/download/v4.19.88-2/linux-headers-4.19.88-2.tar.xz|dc7abf734487553644258a3822cfd429d74656749e309f2b25f09f4282e05588"
	"zlib|1.3.1|https://zlib.net/fossils/zlib-1.3.1.tar.gz|9a93b2b7dfdac77ceba5a558a580e74667dd6fede4585b91eefb60f03b72df23"
	"pcre2|10.44|https://github.com/PCRE2Project/pcre2/releases/download/pcre2-10.44/pcre2-10.44.tar.bz2|d34f02e113cf7193a1ebf2770d3ac527088d485d4e047ed10e5d217c6ef5de96"
	"libffi|3.4.6|https://github.com/libffi/libffi/releases/download/v3.4.6/libffi-3.4.6.tar.gz|b0dea9df23c863a7a50e825440f3ebffabd65df1497108e5d437747843895a4e"
	"glib|2.82.5|https://download.gnome.org/sources/glib/2.82/glib-2.82.5.tar.xz|05c2031f9bdf6b5aba7a06ca84f0b4aced28b19bf1b50c6ab25cc675277cbc3f"
	"qemu|${QEMU_VERSION}|https://download.qemu.org/qemu-${QEMU_VERSION}.tar.xz|e0517349b50ca73ebec2fa85b06050d5c463ca65c738833bd8fc1f15f180be51"
)

WORK="${REPO_ROOT}/bin/qemu-img-build"
OUT="${REPO_ROOT}/bin/qemu-img/${QEMU_VERSION}"
ARTEFACT="${OUT}/qemu-img"
MANIFEST="${OUT}/qemu-img.json"
CC_MUSL="$("${REPO_ROOT}/hack/launcher-toolchain.sh" --path)"
DEV_TAG=virtrigaud_dev

log() { echo "qemu-img: $*"; }
die() {
	echo "qemu-img: $*" >&2
	exit 1
}

# pin <name> <field>: a field of a pin (1 version, 2 url, 3 sha256).
pin() {
	local p n
	for p in "${PINS[@]}"; do
		IFS='|' read -r n _ <<<"${p}"
		if [ "${n}" = "$1" ]; then
			echo "${p}" | cut -d'|' -f$(($2 + 1))
			return
		fi
	done
	die "no pin for $1"
}

# fetch <name>: the verified tarball's path.
fetch() {
	local name="$1" url sum f got
	url="$(pin "${name}" 2)"
	sum="$(pin "${name}" 3)"
	mkdir -p "${WORK}/dl"
	f="${WORK}/dl/${name}-$(pin "${name}" 1)-$(basename "${url}")"
	if [ ! -s "${f}" ]; then
		if [ -n "${QEMU_IMG_DL:-}" ] && [ -s "${QEMU_IMG_DL}/$(basename "${url}")" ]; then
			cp "${QEMU_IMG_DL}/$(basename "${url}")" "${f}.part"
		else
			log "downloading ${url}" >&2
			curl -fsSL --retry 5 --retry-delay 5 --max-time 1800 -o "${f}.part" "${url}"
		fi
		mv "${f}.part" "${f}"
	fi
	got="$(sha256sum "${f}" | cut -d' ' -f1)"
	if [ "${got}" != "${sum}" ]; then
		rm -f "${f}"
		die "SHA-256 mismatch for ${name}: got ${got}, want ${sum}"
	fi
	echo "${f}"
}

# unpack <name>: a fresh source tree of name, printed.
unpack() {
	local name="$1" tarball dir
	tarball="$(fetch "${name}")"
	dir="${WORK}/src/${name}"
	rm -rf "${dir}"
	mkdir -p "${dir}"
	tar -xf "${tarball}" -C "${dir}" --strip-components=1 --no-same-owner --no-same-permissions
	echo "${dir}"
}

# stage <name> <function>: run a build stage unless its stamp is current. A
# stamp is the digest of the pins, the toolchain, the stage's own code and
# the previous stage's stamp, so a change reruns that stage and every later
# one.
PREV_STAMP=""
stage() {
	local name="$1" fn="$2" want
	want="$(printf '%s\n' "${PINS[@]}" "${CC_MUSL}" "${PREV_STAMP}" "$(declare -f "${fn}" musl_cflags meson_native meson_env)" |
		sha256sum | cut -d' ' -f1)"
	PREV_STAMP="${want}"
	if [ -f "${WORK}/stamp/${name}" ] && [ "$(cat "${WORK}/stamp/${name}")" = "${want}" ]; then
		return
	fi
	log "building ${name}"
	mkdir -p "${WORK}/log" "${WORK}/stamp"
	rm -f "${WORK}/stamp/${name}"
	# The stage runs in a subshell outside any condition, so errexit holds
	# inside it: a failing command fails the stage (in an "if" it would be
	# ignored and the stage would carry on).
	local rc=0
	set +e
	(
		set -e
		"${fn}"
	) >"${WORK}/log/${name}.log" 2>&1
	rc=$?
	set -e
	if [ "${rc}" -ne 0 ]; then
		tail -40 "${WORK}/log/${name}.log" >&2
		die "${name} failed (log: ${WORK}/log/${name}.log)"
	fi
	echo "${want}" >"${WORK}/stamp/${name}"
}

TOOLS="${WORK}/tools"
PREFIX="${WORK}/prefix"
HDRS="${WORK}/headers"

# The flags every static library and the program are built with. The source
# prefix maps keep build paths out of the binary.
musl_cflags() {
	# musl has no fortified headers, so no _FORTIFY_SOURCE: it would add
	# nothing.
	echo "-O2 -fstack-protector-strong -fno-ident -g0 -ffile-prefix-map=${WORK}=/build -isystem ${HDRS}/include -I${PREFIX}/include"
}

build_ninja() {
	local src
	src="$(unpack ninja)"
	(cd "${src}" && python3 ./configure.py --bootstrap)
	mkdir -p "${TOOLS}/bin"
	install -m 0755 "${src}/ninja" "${TOOLS}/bin/ninja"
}

build_meson() {
	local src
	src="$(unpack meson)"
	rm -rf "${TOOLS}/meson"
	mv "${src}" "${TOOLS}/meson"
	mkdir -p "${TOOLS}/bin"
	printf '#!/bin/sh\nexec python3 %s/meson.py "$@"\n' "${TOOLS}/meson" >"${TOOLS}/bin/meson"
	chmod 0755 "${TOOLS}/bin/meson"
}

build_headers() {
	local src
	src="$(unpack linux-headers)"
	rm -rf "${HDRS}"
	make -C "${src}" ARCH=x86_64 prefix="${HDRS}" install
}

build_zlib() {
	local src
	src="$(unpack zlib)"
	(cd "${src}" && CC="${CC_MUSL}" CFLAGS="$(musl_cflags)" LDFLAGS="-static" ./configure --static --prefix="${PREFIX}" &&
		make -j"$(nproc)" && make install)
}

build_pcre2() {
	local src
	src="$(unpack pcre2)"
	(cd "${src}" && CC="${CC_MUSL}" CFLAGS="$(musl_cflags)" LDFLAGS="-static" ./configure --prefix="${PREFIX}" \
		--disable-shared --enable-static --disable-jit --disable-pcre2grep-jit --disable-pcre2-16 \
		--disable-pcre2-32 --disable-pcre2grep-libz --disable-pcre2grep-libbz2 --disable-pcre2test-libedit \
		--disable-pcre2test-libreadline &&
		make -j"$(nproc)" && make install)
}

build_libffi() {
	local src
	src="$(unpack libffi)"
	(cd "${src}" && CC="${CC_MUSL}" CFLAGS="$(musl_cflags)" LDFLAGS="-static" ./configure --prefix="${PREFIX}" \
		--disable-shared --enable-static --disable-docs --disable-multi-os-directory &&
		make -j"$(nproc)" && make install)
}

# meson_native writes the meson native file of the musl builds.
meson_native() {
	local f="${WORK}/musl-native.ini" flags="" w
	for w in $(musl_cflags); do flags="${flags}'${w}', "; done
	cat >"${f}" <<EOF
[binaries]
c = '${CC_MUSL}'
ar = 'ar'
strip = 'strip'
pkg-config = 'pkg-config'

[built-in options]
c_args = [${flags%, }]
c_link_args = ['-static', '-L${PREFIX}/lib']
default_library = 'static'
prefer_static = true
EOF
	echo "${f}"
}

# The environment of the meson builds: our tools first, pkg-config limited to
# the static prefix, no C++ compiler (nothing here needs one, and the host's
# would link against the host C library).
meson_env() {
	export PATH="${TOOLS}/bin:${PATH}"
	export PKG_CONFIG_LIBDIR="${PREFIX}/lib/pkgconfig:${PREFIX}/lib64/pkgconfig:${PREFIX}/share/pkgconfig"
	export PKG_CONFIG_PATH=""
	export CXX=false
}

build_glib() {
	local src native
	src="$(unpack glib)"
	native="$(meson_native)"
	meson_env
	meson setup "${src}/_build" "${src}" --native-file "${native}" --prefix="${PREFIX}" --libdir=lib \
		--buildtype=release -Dtests=false -Dintrospection=disabled -Dnls=disabled -Dselinux=disabled \
		-Dxattr=false -Dlibmount=disabled -Dman-pages=disabled -Ddocumentation=false -Dsysprof=disabled \
		-Dglib_debug=disabled -Dbsymbolic_functions=false -Dlibelf=disabled --wrap-mode=nodownload
	ninja -C "${src}/_build"
	ninja -C "${src}/_build" install
}

build_qemu() {
	local src
	src="$(unpack qemu)"
	meson_env
	mkdir -p "${src}/build"
	(cd "${src}/build" && ../configure --prefix=/usr --static --cc="${CC_MUSL}" --cxx=false --host-cc=gcc \
		--python=python3 --disable-download --without-default-features --disable-system --disable-user \
		--enable-tools --disable-docs --disable-guest-agent --disable-plugins --disable-werror \
		--enable-pie --disable-debug-info --extra-cflags="$(musl_cflags)" \
		--extra-ldflags="-static-pie -L${PREFIX}/lib -Wl,--build-id=none -Wl,-s")
	ninja -C "${src}/build" qemu-img
	mkdir -p "${WORK}/out"
	cp "${src}/build/qemu-img" "${WORK}/out/qemu-img"
}

# artefact_check <file> <manifest>: the Go artefact check (static ELF, mode
# 0711, digest equals the manifest's).
artefact_check() {
	go run -tags "${DEV_TAG}" ./internal/agent/launcher/artefact/artefactcheck -file "$1" -manifest "$2"
}

cmd_build() {
	[ -x "${CC_MUSL}" ] || die "${CC_MUSL} is missing; run hack/launcher-toolchain.sh (make launcher-toolchain)"
	command -v python3 >/dev/null || die "python3 is required"
	command -v g++ >/dev/null || die "g++ is required (to bootstrap ninja)"
	stage ninja build_ninja
	stage meson build_meson
	stage headers build_headers
	stage zlib build_zlib
	stage pcre2 build_pcre2
	stage libffi build_libffi
	stage glib build_glib
	stage qemu build_qemu
	rm -rf "${OUT}"
	mkdir -p "${OUT}"
	install -m 0711 "${WORK}/out/qemu-img" "${ARTEFACT}"
	go run -tags "${DEV_TAG}" ./internal/agent/launcher/artefact/artefactcheck -file "${ARTEFACT}" \
		-write-manifest "${MANIFEST}" -version "${QEMU_VERSION}"
	log "built ${ARTEFACT} ($(stat -c %s "${ARTEFACT}") bytes) and ${MANIFEST}"
}

cmd_check() {
	cmd_build
	artefact_check "${ARTEFACT}" "${MANIFEST}"
	# The check must refuse a dynamic ELF: build one and copy the manifest's
	# shape with its digest, so only the ELF type differs.
	local tmp
	tmp="$(mktemp -d "${REPO_ROOT}/bin/.qemu-img-check.XXXXXX")"
	trap 'rm -rf "${tmp}"' RETURN
	gcc -O2 -o "${tmp}/dynamic" -x c - <<<'int main(void){return 0;}'
	chmod 0711 "${tmp}/dynamic"
	go run -tags "${DEV_TAG}" ./internal/agent/launcher/artefact/artefactcheck -file "${tmp}/dynamic" \
		-write-manifest "${tmp}/dynamic.json" -version "${QEMU_VERSION}" -no-static-check
	if artefact_check "${tmp}/dynamic" "${tmp}/dynamic.json" 2>/dev/null; then
		die "the artefact check accepts a dynamic ELF"
	fi
	log "the artefact check refuses a dynamic ELF"
	# And a static ELF that is not a PIE.
	"${CC_MUSL}" -O2 -static -no-pie -o "${tmp}/nopie" -x c - <<<'int main(void){return 0;}'
	chmod 0711 "${tmp}/nopie"
	go run -tags "${DEV_TAG}" ./internal/agent/launcher/artefact/artefactcheck -file "${tmp}/nopie" \
		-write-manifest "${tmp}/nopie.json" -version "${QEMU_VERSION}" -no-static-check
	if artefact_check "${tmp}/nopie" "${tmp}/nopie.json" 2>/dev/null; then
		die "the artefact check accepts a static ELF that is not a PIE"
	fi
	log "the artefact check refuses a static ELF that is not a PIE"
	# A real run on a scratch image, as this user: create, convert, compare.
	"${ARTEFACT}" create -q -f qcow2 "${tmp}/a.qcow2" 4M
	"${ARTEFACT}" convert -O raw "${tmp}/a.qcow2" "${tmp}/a.raw"
	[ "$(stat -c %s "${tmp}/a.raw")" = "4194304" ] || die "qemu-img convert produced a wrong size"
	log "qemu-img ${QEMU_VERSION}: static, mode 0711, sha256 $(sha256sum "${ARTEFACT}" | cut -d' ' -f1), converts"
}

case "${1:-}" in
build) cmd_build ;;
check) cmd_check ;;
path) echo "${ARTEFACT}" ;;
manifest) echo "${MANIFEST}" ;;
*)
	echo "usage: $0 build|check|path|manifest" >&2
	exit 2
	;;
esac
