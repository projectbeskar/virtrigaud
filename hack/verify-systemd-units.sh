#!/usr/bin/env bash
# verify-systemd-units.sh — lint the reference systemd units of the per-host
# agent (packaging/systemd/*.service) with `systemd-analyze verify`, then
# check properties the analyzer cannot see:
#
#  - a unit with a system call filter sets SystemCallErrorNumber=, so a
#    filtered call fails instead of killing the process (the agent's host
#    inventory probes a call the filter denies on some kernels);
#  - no binary is installed under /usr/libexec (not merged from a system
#    extension on some immutable hosts);
#  - the signer can write its key directory (a certificate renewal creates
#    the pending key there) and nothing else besides its socket directory;
#  - the multi-user.target drop-in upholds the shutdown unit and the
#    once-per-boot start unit, and never the agent itself;
#  - no unit sets SystemCallLog= (a call refused with EPERM is never logged);
#  - the agent and the signer require the setup unit (which refuses moved
#    user ids); the upheld units only want it and start after it;
#  - the boot-start unit acts once per boot ("vrtg-agent boot-start" with a
#    runtime directory kept across restarts of the unit);
#  - the shutdown, boot-start and setup units are never start-limited; the
#    agent and the signer (Restart=always) keep a start limit.
#  - the host helper units (development builds only) deny the calls their
#    capabilities make dangerous by name (open_by_handle_at first), keep
#    journald's rate limit (never 0), and the vmm and fs roles are cut off
#    from PID 1 (TemporaryFileSystem=/run:ro) while the scope role is not;
#    the helpers' socket directory is made by tmpfiles as root, group the
#    agent's, 0750.
#
# The units start a binary under /usr/lib/virtrigaud that does not exist on a
# build machine, so each unit is copied to a temporary directory with that
# path replaced by /usr/bin/true before it is verified. Any message from
# systemd-analyze fails the check. Needs systemd-analyze (any Linux runner
# with systemd); no root, nothing is installed.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
UNIT_DIR="${REPO_ROOT}/packaging/systemd"
BINARY_PATH="/usr/lib/virtrigaud/"
UPHOLDS_DROPIN="${UNIT_DIR}/multi-user.target.d/virtrigaud-agent.conf"

if ! command -v systemd-analyze >/dev/null 2>&1; then
	echo "verify-systemd-units: systemd-analyze not found" >&2
	exit 1
fi

tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT

units=()
for f in "${UNIT_DIR}"/*.service "${UNIT_DIR}"/*.socket "${UNIT_DIR}"/*.slice; do
	name="$(basename "${f}")"
	sed -E "s#${BINARY_PATH}[A-Za-z0-9_.-]+#/usr/bin/true#g" "${f}" >"${tmp}/${name}"
	units+=("${tmp}/${name}")
done

# --recursive-errors=no (systemd 250 and later) keeps the exit status to the
# units given here; older systemd-analyze lacks the option. It still loads the units they reference (targets, dbus) from
# the build machine and prints that machine's own warnings about them, so
# only messages that name one of our units count.
names_re="$(printf '%s\n' "${units[@]##*/}" | sed 's/[.]/[.]/g' | paste -sd'|' -)"
extra=()
if systemd-analyze --help 2>/dev/null | grep -q -- '--recursive-errors'; then
	extra+=(--recursive-errors=no)
fi
raw="$(systemd-analyze verify --man=no "${extra[@]}" "${units[@]}" 2>&1)" || {
	echo "${raw}" >&2
	echo "verify-systemd-units: systemd-analyze verify failed" >&2
	exit 1
}
out="$(printf '%s\n' "${raw}" | grep -E "${names_re}" || true)"
if [ -n "${out}" ]; then
	echo "${out}" >&2
	echo "verify-systemd-units: systemd-analyze reported the messages above" >&2
	exit 1
fi

fail=0
problem() {
	echo "verify-systemd-units: $*" >&2
	fail=1
}
# value FILE KEY prints the values of KEY= in FILE, one per line.
value() {
	sed -nE "s/^[[:space:]]*$2=(.*)$/\1/p" "$1"
}
for f in "${UNIT_DIR}"/*.service; do
	name="$(basename "${f}")"
	if grep -qE '^[[:space:]]*Exec[A-Za-z]*=.*/usr/libexec/' "${f}"; then
		problem "${name}: a binary under /usr/libexec (use /usr/lib/virtrigaud)"
	fi
	if [ -n "$(value "${f}" SystemCallFilter)" ]; then
		errno="$(value "${f}" SystemCallErrorNumber | tail -n 1)"
		case "${errno}" in
		"" | kill | KILL)
			problem "${name}: SystemCallFilter= without SystemCallErrorNumber=: a filtered call kills the process"
			;;
		esac
	fi
done
for f in "${UNIT_DIR}"/*.service; do
	if [ -n "$(value "${f}" SystemCallLog)" ]; then
		problem "$(basename "${f}"): SystemCallLog= set: a call the filter refuses with EPERM is never logged (seccomp applies the stronger action)"
	fi
done
for name in vrtg-agent.service vrtg-agent-signer.service; do
	if ! value "${UNIT_DIR}/${name}" Requires | tr ' ' '\n' | grep -qx vrtg-agent-setup.service; then
		problem "${name}: does not require vrtg-agent-setup.service: it would start when its users' ids moved"
	fi
done
for name in vrtg-vm-shutdown.service vrtg-agent-boot-start.service; do
	if value "${UNIT_DIR}/${name}" Requires | tr ' ' '\n' | grep -qx vrtg-agent-setup.service; then
		problem "${name}: an upheld unit requires vrtg-agent-setup.service: Upholds= would retry both without end while setup fails"
	fi
	if ! value "${UNIT_DIR}/${name}" After | tr ' ' '\n' | grep -qx vrtg-agent-setup.service; then
		problem "${name}: not ordered after vrtg-agent-setup.service"
	fi
done
if [ "$(value "${UNIT_DIR}/vrtg-agent.service" LogRateLimitIntervalSec)" != "0" ]; then
	problem "vrtg-agent.service: LogRateLimitIntervalSec=0 missing: journald could drop audit lines"
fi
signer="${UNIT_DIR}/vrtg-agent-signer.service"
rw="$(value "${signer}" ReadWritePaths | tr ' ' '\n' | sed '/^$/d' | sort | paste -sd' ' -)"
if [ "${rw}" != "/run/virtrigaud-signer /var/lib/virtrigaud-signer" ]; then
	problem "vrtg-agent-signer.service: ReadWritePaths must be exactly its key directory and socket directory (got: ${rw})"
fi
if value "${signer}" ReadOnlyPaths | grep -q virtrigaud-signer; then
	problem "vrtg-agent-signer.service: its key directory is read-only: a renewal cannot write the pending key"
fi
for name in vrtg-agent.service vrtg-agent-signer.service; do
	limit="$(value "${UNIT_DIR}/${name}" StartLimitIntervalSec)"
	if [ -z "${limit}" ] || [ "${limit}" = "0" ]; then
		problem "${name}: no explicit start limit: it restarts itself, and a crash loop would never end"
	fi
done
# The shutdown unit must never be start-limited: maintenance stops, starts
# and Upholds= re-arms count towards a limit, and a unit in start-limit-hit
# is not re-armed until the window passes, so a reboot then runs no stop
# action and stops no VM. StartLimitIntervalSec=0 turns the limit off;
# leaving it out would fall back to the manager's default limit. A start
# limit cannot bound Upholds= retries anyway, and the unit's start runs
# nothing.
if [ "$(value "${UNIT_DIR}/vrtg-vm-shutdown.service" StartLimitIntervalSec)" != "0" ] ||
	[ -n "$(value "${UNIT_DIR}/vrtg-vm-shutdown.service" StartLimitBurst)" ]; then
	problem "vrtg-vm-shutdown.service: not StartLimitIntervalSec=0 without StartLimitBurst: maintenance could leave it in start-limit-hit and a reboot would then stop no VM"
fi
# The same holds for the boot-start unit: every start counts, successful
# ones included, so a package upgrade's restarts put it in start-limit-hit
# and the host reported itself degraded although nothing failed. Its action
# acts at most once per boot.
if [ "$(value "${UNIT_DIR}/vrtg-agent-boot-start.service" StartLimitIntervalSec)" != "0" ] ||
	[ -n "$(value "${UNIT_DIR}/vrtg-agent-boot-start.service" StartLimitBurst)" ]; then
	problem "vrtg-agent-boot-start.service: not StartLimitIntervalSec=0 without StartLimitBurst: a package upgrade could leave it in start-limit-hit and the host degraded"
fi
# And for the setup unit: in start-limit-hit the agent cannot start and the
# shutdown unit skips its graceful stop (setup failed), so a reboot inside
# the window stops no VM. Nothing retries it by itself.
if [ "$(value "${UNIT_DIR}/vrtg-agent-setup.service" StartLimitIntervalSec)" != "0" ] ||
	[ -n "$(value "${UNIT_DIR}/vrtg-agent-setup.service" StartLimitBurst)" ]; then
	problem "vrtg-agent-setup.service: not StartLimitIntervalSec=0 without StartLimitBurst: a package upgrade could leave it in start-limit-hit and a reboot would then stop no VM"
fi
kicker="${UNIT_DIR}/vrtg-agent-boot-start.service"
if [ "$(value "${kicker}" ExecStart)" != "${BINARY_PATH}vrtg-agent boot-start" ] ||
	[ "$(value "${kicker}" RuntimeDirectory)" != "vrtg-agent-boot-start" ] ||
	[ "$(value "${kicker}" RuntimeDirectoryPreserve)" != "yes" ]; then
	problem "vrtg-agent-boot-start.service: not the once-per-boot guard (vrtg-agent boot-start with a preserved RuntimeDirectory): a restart could start an agent stopped for maintenance"
fi
if [ ! -f "${UPHOLDS_DROPIN}" ]; then
	problem "missing ${UPHOLDS_DROPIN#"${REPO_ROOT}/"}"
else
	upheld=" $(value "${UPHOLDS_DROPIN}" Upholds | tr '\n' ' ') "
	for want in vrtg-vm-shutdown.service vrtg-agent-boot-start.service; do
		case "${upheld}" in
		*" ${want} "*) ;;
		*) problem "multi-user.target drop-in does not uphold ${want}" ;;
		esac
	done
	case "${upheld}" in
	*" vrtg-agent.service "* | *" vrtg-agent-signer.service "*)
		problem "multi-user.target drop-in upholds the agent or the signer: a maintenance stop would be undone"
		;;
	esac
fi
for role in scope vmm fs; do
	helper="${UNIT_DIR}/vrtg-helper-${role}.service"
	if [ ! -f "${helper}" ]; then
		problem "missing vrtg-helper-${role}.service"
		continue
	fi
	if ! value "${helper}" SystemCallFilter | grep -q '^~open_by_handle_at '; then
		problem "vrtg-helper-${role}.service: no named deny list starting with open_by_handle_at"
	fi
	if [ "$(value "${helper}" SystemCallFilter | tail -n 1 | cut -c1)" != "~" ]; then
		problem "vrtg-helper-${role}.service: the deny list is not the last SystemCallFilter= (a later allow re-adds a denied call)"
	fi
	limit="$(value "${helper}" LogRateLimitIntervalSec)"
	if [ -z "${limit}" ] || [ "${limit}" = "0" ]; then
		problem "vrtg-helper-${role}.service: journald's rate limit is off: a flood could rotate the audit out"
	fi
	cutoff="$(value "${helper}" TemporaryFileSystem)"
	case "${role}" in
	scope)
		[ -z "${cutoff}" ] || problem "vrtg-helper-scope.service: cut off from /run: the scope role must reach systemd"
		# The scope role reads the boot id under /proc/sys.
		[ "$(value "${helper}" ProcSubset)" = "all" ] || problem "vrtg-helper-scope.service: ProcSubset is not all: the boot id under /proc/sys would be hidden"
		;;
	*)
		[ "${cutoff}" = "/run:ro" ] || problem "vrtg-helper-${role}.service: not cut off from PID 1 (TemporaryFileSystem=/run:ro)"
		;;
	esac
	sock="${UNIT_DIR}/vrtg-helper-${role}.socket"
	if [ "$(value "${sock}" ListenSequentialPacket)" != "/run/virtrigaud-helper/${role}.sock" ] ||
		[ "$(value "${sock}" SocketMode)" != "0660" ] || [ "$(value "${sock}" SocketGroup)" != "virtrigaud-agent" ]; then
		problem "vrtg-helper-${role}.socket: not a 0660 root:virtrigaud-agent SOCK_SEQPACKET socket in /run/virtrigaud-helper"
	fi
done
if ! grep -qE '^d[[:space:]]+/run/virtrigaud-helper[[:space:]]+0750[[:space:]]+root[[:space:]]+virtrigaud-agent[[:space:]]+-$' "${UNIT_DIR}/virtrigaud-agent.tmpfiles.conf"; then
	problem "virtrigaud-agent.tmpfiles.conf: no 'd /run/virtrigaud-helper 0750 root virtrigaud-agent -': the agent could not reach the helper sockets"
fi
if [ "${fail}" -ne 0 ]; then
	exit 1
fi
echo "OK: ${#units[@]} systemd units verified."
