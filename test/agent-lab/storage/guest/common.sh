#!/usr/bin/env bash
# Shared helpers of the storage power-loss replay guest scripts.
#
#   *** RUN ONLY AS ROOT INSIDE A DISPOSABLE TEST VM. NEVER ON A SHARED HOST. ***
#
# The scripts create loop devices and device-mapper targets, make and mount
# filesystems and write to raw block devices. Every script refuses to run
# unless all of these hold: VRTG_DISPOSABLE_GUEST=1 is set, it runs as root,
# systemd-detect-virt reports a virtual machine, and the marker file
# /etc/vrtg-disposable-guest exists. The disposable VM image must ship that
# marker; never create it on a host that is not a throw-away VM.
set -euo pipefail

# DISPOSABLE_MARKER is the file the disposable VM image ships.
DISPOSABLE_MARKER=/etc/vrtg-disposable-guest

# guard refuses to run outside a disposable test VM: without
# VRTG_DISPOSABLE_GUEST=1, as another user than root, outside a virtual
# machine, or without the image's marker file.
guard() {
  if [ "${VRTG_DISPOSABLE_GUEST:-}" != 1 ]; then
    echo "refusing to run: these scripts create loop and device-mapper devices and filesystems." >&2
    echo "Run them only as root inside a disposable test VM, with VRTG_DISPOSABLE_GUEST=1." >&2
    exit 2
  fi
  if [ "$(id -u)" != 0 ]; then
    echo "run as root inside the disposable test VM" >&2
    exit 2
  fi
  if ! systemd-detect-virt --vm -q; then
    echo "refusing to run: systemd-detect-virt does not report a virtual machine" >&2
    exit 2
  fi
  if [ ! -f "$DISPOSABLE_MARKER" ]; then
    echo "refusing to run: $DISPOSABLE_MARKER is missing (the disposable VM image ships it)" >&2
    exit 2
  fi
}

GUEST_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# Tools (development builds, see the README).
TOOL=${VRTG_TOOL:-/opt/vrtg/vrtg-storage-replay}
HARNESS=${VRTG_HARNESS:-/opt/vrtg/vrtg-agent-harness}
REPLAY_LOG=${REPLAY_LOG:-/opt/lw/replay-log}
# The unprivileged user the agent runs as (the agent refuses root).
VRTG_USER=${VRTG_USER:-vrtg-replay}
# Scratch space: tmpfs keeps image builds fast.
WORK=${VRTG_WORK:-/dev/shm/vrtg-replay}
# Device sizes. The pool needs more than the cache's 1 GiB free-space
# headroom; the logs hold every write of the recording.
J_SIZE=${VRTG_J_SIZE:-512M}
P_SIZE=${VRTG_P_SIZE:-3G}
LOG_SIZE=${VRTG_LOG_SIZE:-4G}
# Mount points: the same paths at recording and replay, so that the pool's
# configured path and the state directory never change.
MNT_J=${VRTG_MNT_J:-/mnt/vrtg-j}
MNT_P=${VRTG_MNT_P:-/mnt/vrtg-p}

# mkfs_dev FSTYPE DEV: a filesystem without discards or lazy init, so that
# the whole format is in the log and no background writer runs. XFS with
# reflink (the supported pool layout), ext4 (the degraded copy path).
mkfs_dev() {
  case "$1" in
    xfs) mkfs.xfs -q -f -K -m reflink=1,crc=1 "$2" ;;
    ext4) mkfs.ext4 -q -F -E nodiscard,lazy_itable_init=0,lazy_journal_init=0 "$2" ;;
    *) echo "unsupported filesystem $1 (xfs or ext4)" >&2; return 1 ;;
  esac
}

# loopdev FILE SIZE: a loop device over a new sparse file.
loopdev() {
  rm -f "$1"
  truncate -s "$2" "$1"
  losetup -f --show "$1"
}

# ensure_user creates the unprivileged agent user when it does not exist.
ensure_user() {
  id -u "$VRTG_USER" >/dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin "$VRTG_USER"
}

# as_user CMD...: run CMD as the agent user, with a clean environment.
as_user() {
  runuser -u "$VRTG_USER" -- env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin HOME=/ TMPDIR=/tmp "$@"
}

# json_field NAME LINE: the scalar value of a top-level JSON field.
json_field() {
  sed -n "s/.*\"$1\": *\"\{0,1\}\([^\",}]*\)\"\{0,1\}.*/\1/p" <<<"$2" | head -1
}

# mark_loop DEVS...: the root helper's mark loop. It reads one request per
# line on stdin and answers on stdout: "MARK <text>" writes the mark to every
# device of DEVS in order (the pool device first), then answers "OK".
mark_loop() {
  local line verb rest ok d
  while IFS= read -r line; do
    verb=${line%% *}
    rest=${line#* }
    if [ "$verb" != MARK ]; then
      echo "ERR unknown request"
      continue
    fi
    ok=1
    for d in "$@"; do dmsetup message "$d" 0 mark "$rest" || ok=0; done
    if [ "$ok" = 1 ]; then echo OK; else echo "ERR dmsetup message failed"; fi
  done
}

# admin_loop: the root helper's admin loop, on pipes of its own so that the
# mark loop keeps answering while a registration (which commits to the
# agent's journal, and so marks) runs. "REGISTER <socket> <name> <path>
# <uid>" registers the pool through the agent's admin socket.
admin_loop() {
  local line verb rest out sock name path uid
  while IFS= read -r line; do
    verb=${line%% *}
    rest=${line#* }
    if [ "$verb" != REGISTER ]; then
      echo "ERR unknown request"
      continue
    fi
    read -r sock name path uid <<<"$rest"
    if out=$("$TOOL" register -socket "$sock" -name "$name" -path "$path" -agent-uid "$uid" 2>&1); then
      echo OK
    else
      echo "ERR ${out//$'\n'/ }"
    fi
  done
}

# Exit codes of vrtg-storage-replay (summary and workload).
EXIT_DETECTED=3
EXIT_NOT_JUDGED=4
