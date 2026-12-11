#!/usr/bin/env bash
# cloud-hypervisor-static.sh — install, check and describe the static Cloud
# Hypervisor release binary and the firmware that the per-host agent's
# cloud-hypervisor launcher profile runs (development builds only).
#
#   hack/cloud-hypervisor-static.sh install <dir>
#                                     take cloud-hypervisor-static and
#                                     CLOUDHV.fd from <dir> (already
#                                     downloaded: this script fetches
#                                     nothing), refuse either unless its
#                                     SHA-256 is the release pin below,
#                                     install bin/cloud-hypervisor/<version>/
#                                     cloud-hypervisor mode 0711 and
#                                     bin/cloud-hypervisor/firmware/<tag>/
#                                     CLOUDHV.fd mode 0644, each with its
#                                     host-components manifest, then check
#   hack/cloud-hypervisor-static.sh check
#                                     the artefact checks: the binary is a
#                                     static PIE, mode 0711, the firmware a
#                                     regular file, mode 0644, each with its
#                                     manifest's SHA-256, which must be the
#                                     pin
#   hack/cloud-hypervisor-static.sh path | manifest | firmware-path | firmware-manifest
#
# The pins are the Cloud Hypervisor v54.0 release's static x86_64 binary
#   https://github.com/cloud-hypervisor/cloud-hypervisor/releases/download/v54.0/cloud-hypervisor-static
# and the CloudHv EDK II firmware build ch-13b4963ec4 (CLOUDHV.fd), as the
# profile names them (internal/agent/launcher/profile/cloudhypervisor.go,
# where artefactcheck reads them): when both are installed, hack/launcher.sh
# compiles their digests into the cloud-hypervisor profile; otherwise the
# profile carries no digest and refuses every file.
#
# Nothing is installed on the host and nothing outside the repository is
# written: the artefacts live under bin/ (gitignored). Release builds never
# install or ship them.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${REPO_ROOT}"

CH_VERSION="54.0"
FIRMWARE_TAG="ch-13b4963ec4"
OUT="${REPO_ROOT}/bin/cloud-hypervisor"
ARTEFACT="${OUT}/${CH_VERSION}/cloud-hypervisor"
MANIFEST="${OUT}/${CH_VERSION}/cloud-hypervisor.json"
FIRMWARE="${OUT}/firmware/${FIRMWARE_TAG}/CLOUDHV.fd"
FIRMWARE_MANIFEST="${OUT}/firmware/${FIRMWARE_TAG}/CLOUDHV.fd.json"
DEV_TAG=virtrigaud_dev
CHECK=(go run -tags "${DEV_TAG}" ./internal/agent/launcher/artefact/artefactcheck)

die() {
	echo "cloud-hypervisor: $*" >&2
	exit 1
}

cmd_check() {
	[ -e "${ARTEFACT}" ] && [ -e "${FIRMWARE}" ] || die "not installed (hack/cloud-hypervisor-static.sh install <dir>)"
	"${CHECK[@]}" -component cloud-hypervisor -file "${ARTEFACT}" -manifest "${MANIFEST}"
	"${CHECK[@]}" -component cloud-hypervisor-firmware -file "${FIRMWARE}" -manifest "${FIRMWARE_MANIFEST}"
	echo "cloud-hypervisor: ${ARTEFACT} and ${FIRMWARE} pass their checks"
}

cmd_install() {
	local src="${1:-}"
	[ -n "${src}" ] || die "usage: $0 install <dir with cloud-hypervisor-static and CLOUDHV.fd>"
	[ -f "${src}/cloud-hypervisor-static" ] && [ -f "${src}/CLOUDHV.fd" ] || die "${src} lacks cloud-hypervisor-static or CLOUDHV.fd"
	mkdir -p "$(dirname "${ARTEFACT}")" "$(dirname "${FIRMWARE}")"
	install -m 0711 "${src}/cloud-hypervisor-static" "${ARTEFACT}"
	install -m 0644 "${src}/CLOUDHV.fd" "${FIRMWARE}"
	# The manifests are written only for the pinned files: artefactcheck
	# refuses any other.
	"${CHECK[@]}" -component cloud-hypervisor -file "${ARTEFACT}" -write-manifest "${MANIFEST}"
	"${CHECK[@]}" -component cloud-hypervisor-firmware -file "${FIRMWARE}" -write-manifest "${FIRMWARE_MANIFEST}"
	cmd_check
}

case "${1:-}" in
install) cmd_install "${2:-}" ;;
check) cmd_check ;;
path) echo "${ARTEFACT}" ;;
manifest) echo "${MANIFEST}" ;;
firmware-path) echo "${FIRMWARE}" ;;
firmware-manifest) echo "${FIRMWARE_MANIFEST}" ;;
*)
	echo "usage: $0 install <dir>|check|path|manifest|firmware-path|firmware-manifest" >&2
	exit 2
	;;
esac
