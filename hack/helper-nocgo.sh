#!/usr/bin/env bash
# helper-nocgo.sh — build or test the per-host agent's privileged host helper
# (development builds only) without cgo, as it must run: a build with cgo
# cannot clear the helper's effective capability set on every thread, and
# vrtg-helper refuses to serve.
#
#   hack/helper-nocgo.sh build   bin/vrtg-helper, a static binary, with the
#                                SHA-256 of the launcher (VRTG_LAUNCHER,
#                                default bin/vrtg-launcher) embedded when it
#                                exists; without it the vmm role refuses
#                                every SPAWN (make build-launcher first)
#   hack/helper-nocgo.sh test    the helper's capability tests without cgo,
#                                including the real all-threads capset
#                                (run as a non-root user)
#
# This script names the development build tag so that the Makefile and the
# CI workflows never do (the release builds must never compile it in).
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${REPO_ROOT}"

TAG=virtrigaud_dev
export CGO_ENABLED=0

case "${1:-}" in
build)
	LAUNCHER="${VRTG_LAUNCHER:-bin/vrtg-launcher}"
	PIN=""
	if [ -f "${LAUNCHER}" ]; then
		PIN="$(sha256sum "${LAUNCHER}" | cut -d' ' -f1)"
		echo "helper: pinning the launcher ${LAUNCHER} (sha256 ${PIN})"
	else
		echo "helper: ${LAUNCHER} is missing; the vmm role will refuse every SPAWN (run make build-launcher first)" >&2
	fi
	go build -tags "${TAG}" -ldflags "${LDFLAGS:-} -X main.launcherSHA256=${PIN}" -o bin/vrtg-helper ./cmd/vrtg-helper
	;;
test)
	go test -count=1 -tags "${TAG}" ./internal/agent/hostsup/server/ ./cmd/vrtg-helper/
	;;
*)
	echo "usage: $0 build|test" >&2
	exit 2
	;;
esac
