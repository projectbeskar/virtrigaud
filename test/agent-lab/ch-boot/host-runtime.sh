#!/usr/bin/env bash
# Prepares one disposable test VM to run real Cloud Hypervisor VMs through a
# per-host agent (development builds only):
#   host-runtime.sh HOST PORT
# It installs, root-owned at their compiled paths, the static Cloud
# Hypervisor v54.0 binary and its firmware (both checked against the release
# pins), the launcher and the host helper; creates a storage pool (an ext4
# file system with project quotas, by default, on an LVM volume, so the
# device has a stable identity); writes helper.json with VM leaves enabled and the
# storage configuration with the cloudHypervisor section; installs the
# packaged helper units with a drop-in naming the pool; and provisions one
# agent instance (../enrolment/host-provision.sh) whose unit runs the
# cloudhypervisor executor with the host helpers in storage mode.
#
# The agent is not enrolled and the pool is not registered here: enrol with
# ../enrolment/enrol-online.sh HOST PORT, then run register-pool.sh.
#
# Run as root INSIDE A DISPOSABLE TEST VM only: it creates users, loop and
# LVM devices, file systems, mounts and systemd units.
set -euo pipefail

H=${1:?host}; P=${2:?port}
LAB=${LAB:-/root/lab}
HERE=$(cd "$(dirname "$0")" && pwd)
PKG=${PKG:-$LAB/repo/packaging/systemd}
POOL=${POOL:-pool-a}
POOL_MNT=/srv/vrtg/$POOL
POOL_SIZE=${POOL_SIZE:-24G}
# POOL_FS: ext4 (default) or xfs. The scope helper proves a registered
# pool's UUID through a path descriptor, which only ext4 allows (XFS's UUID
# needs an ioctl on a readable descriptor): with xfs the VM scope can be
# created only before the pool is registered.
POOL_FS=${POOL_FS:-ext4}
# POOL_QUOTA=yes formats and mounts the pool with project quotas. An ext4
# pool needs the kernel's quota modules for that (quota_v2, quota_tree),
# which some cloud kernels leave out; the standard profile does not require
# quotas, so the default is no.
POOL_QUOTA=${POOL_QUOTA:-no}
POOL_IMG=/var/lib/vrtg-lab/$POOL.img
VG=vrtglab
VMUID_BASE=${VMUID_BASE:-1000000}
VMUID_COUNT=${VMUID_COUNT:-1024}
IMAGE_PORT=${IMAGE_PORT:-8088}

# The pins of the profile (internal/agent/launcher/profile/cloudhypervisor.go
# and hack/cloud-hypervisor-static.sh).
CH_SHA256=4f4f98a3d661a40f3e5272627cc895a1b2e525f2f6bedf5f895f9cd21ba5c65b
FW_SHA256=f46ebc32e6b32fb58b83e10e9bf89df5ea7f103b4f8fc3999b6557b513d62b4e
RT=/usr/lib/virtrigaud/runtimes/cloud-hypervisor
CH_BIN=$RT/54.0/cloud-hypervisor
CH_FW=$RT/firmware/ch-13b4963ec4/CLOUDHV.fd

log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*"; }

# Host prerequisites: KVM, Landlock, cgroup v2.
[ -c /dev/kvm ] || { echo "no /dev/kvm (nested KVM is required)" >&2; exit 1; }
grep -qw landlock /sys/kernel/security/lsm || { echo "Landlock is not enabled" >&2; exit 1; }
[ "$(stat -fc %T /sys/fs/cgroup)" = cgroup2fs ] || { echo "cgroup v2 is required" >&2; exit 1; }

# 1. The agent instance (packaged users, trust configuration, units).
bash "$HERE/../enrolment/host-provision.sh" "$H" "$P"
AGENT_UID=$(id -u virtrigaud-agent)
SIGNER_UID=$(id -u virtrigaud-signer)

# 2. Cloud Hypervisor and its firmware, root-owned, at the compiled paths
#    (the path itself, never a symbolic link), checked against the pins.
echo "$CH_SHA256  $LAB/dl/cloud-hypervisor-static" | sha256sum -c -
echo "$FW_SHA256  $LAB/dl/CLOUDHV.fd" | sha256sum -c -
install -d -m 0755 -o root -g root /usr/lib/virtrigaud "$RT" "$RT/54.0" "$RT/firmware" "$(dirname "$CH_FW")"
install -m 0711 -o root -g root "$LAB/dl/cloud-hypervisor-static" "$CH_BIN"
install -m 0644 -o root -g root "$LAB/dl/CLOUDHV.fd" "$CH_FW"
install -m 0755 -o root -g root "$LAB/bin/vrtg-helper" /usr/lib/virtrigaud/vrtg-helper
install -m 0755 -o root -g root "$LAB/bin/vrtg-launcher" /usr/lib/virtrigaud/vrtg-launcher
log "runtime installed: $(sha256sum "$CH_BIN" "$CH_FW" /usr/lib/virtrigaud/vrtg-launcher | awk '{print $1}' | tr '\n' ' ')"

# 3. The pool: ext4 with project quotas (or XFS with reflink) on an LVM
#    volume over a loop file, so its device has a dm UUID; mounted nosuid,
#    nodev by a mount unit.
if ! lvs "$VG/$POOL" >/dev/null 2>&1; then
  install -d -m 0700 /var/lib/vrtg-lab
  truncate -s "$POOL_SIZE" "$POOL_IMG"
  loop=$(losetup -f --show "$POOL_IMG")
  pvcreate -q "$loop"
  vgcreate -q "$VG" "$loop"
  lvcreate -q -y -l 100%FREE -n "$POOL" "$VG"
  case "$POOL_FS" in
    ext4) if [ "$POOL_QUOTA" = yes ]; then mkfs.ext4 -q -O quota,project "/dev/$VG/$POOL"; else mkfs.ext4 -q "/dev/$VG/$POOL"; fi ;;
    xfs) mkfs.xfs -q -m reflink=1 "/dev/$VG/$POOL" ;;
    *) echo "POOL_FS must be ext4 or xfs" >&2; exit 1 ;;
  esac
fi
unit=$(systemd-escape -p --suffix=mount "$POOL_MNT")
opts=nosuid,nodev
if [ "$POOL_QUOTA" = yes ] || [ "$POOL_FS" = xfs ]; then opts=prjquota,$opts; fi
install -d -m 0755 /srv/vrtg "$POOL_MNT"
cat > "/etc/systemd/system/$unit" <<EOF
[Unit]
Description=VirtRigaud lab storage pool $POOL
[Mount]
What=/dev/$VG/$POOL
Where=$POOL_MNT
Type=$POOL_FS
Options=$opts
EOF
systemctl daemon-reload
systemctl start "$unit"
chown "$AGENT_UID:$AGENT_UID" "$POOL_MNT"
chmod 0711 "$POOL_MNT"
POOL_FSUUID=$(blkid -s UUID -o value "/dev/$VG/$POOL")
STATE_FSUUID=$(findmnt -no UUID /)
KVM_GID=$(stat -c %g /dev/kvm)
log "pool $POOL at $POOL_MNT (fs $POOL_FSUUID), state fs $STATE_FSUUID, kvm gid $KVM_GID"

# 4. helper.json: VM leaves on (vmLeaves and kvmGID), the VM uid range the
#    agent claims from, the pool.
install -d -m 0755 -o root -g root /etc/virtrigaud
cat > /etc/virtrigaud/helper.json <<EOF
{
  "protocolVersion": 1,
  "agent": {"uid": $AGENT_UID, "units": {"default": ["vrtg-agent-$H.service"], "shutdownKill": []}, "selinuxLabel": ""},
  "helperLabels": {"scope": "", "vmm": "", "fs": ""},
  "signerUID": $SIGNER_UID,
  "anchorUID": 566,
  "slotUIDs": {"base": 3000000, "count": 16},
  "vmUIDs": {"base": $VMUID_BASE, "count": $VMUID_COUNT},
  "pools": [{"name": "$POOL", "mount": "$POOL_MNT", "fsUUID": "$POOL_FSUUID", "poolUUID": ""}],
  "projectIDs": {"base": 100000, "count": 65536, "maxBytesPerBinding": 1099511627776},
  "selinux": {"user": "system_u", "role": "object_r", "sensitivity": "s0", "types": {"vmImage": "", "vmDir": ""}, "categories": {"min": 0, "max": 1023}},
  "leaves": {"maxHelperLeaves": 20, "memoryMaxBytes": 2684354560, "pidsMax": 64},
  "slots": 16,
  "vmScope": {"stateMount": "/", "stateFSUUID": "$STATE_FSUUID"},
  "vmLeaves": {"maxVMLeaves": 2, "memoryMaxBytes": 2147483648, "pidsMax": 512, "hostMemoryBytes": 4294967296},
  "kvmGID": $KVM_GID
}
EOF
chmod 0644 /etc/virtrigaud/helper.json

# 5. The storage configuration: the pool, the local image source (loopback
#    only, named with allowedCIDRs), the VM uid range and the cloudHypervisor
#    section (the profile's firmware path; the runtime directory under the
#    agent unit's RuntimeDirectory, mode 0700).
cat > /etc/virtrigaud/storage.json <<EOF
{
  "pools": [{"name": "$POOL", "path": "$POOL_MNT"}],
  "defaultPool": "$POOL",
  "imageSources": [{"id": "lab", "scheme": "http", "host": "127.0.0.1", "port": $IMAGE_PORT, "pathPrefix": "/images/", "allowedCIDRs": ["127.0.0.1/32"]}],
  "vmUIDBase": $VMUID_BASE,
  "vmUIDCount": $VMUID_COUNT,
  "cloudHypervisor": {"firmware": "$CH_FW", "runtimeDir": "/run/virtrigaud-agent/ch", "maxVCPUs": 4, "maxMemoryMiB": 4096}
}
EOF
chmod 0644 /etc/virtrigaud/storage.json

# 6. The helper units, as packaged, with a drop-in that makes the pool
#    writable in the fs and vmm helpers' namespaces (the VMM inherits the
#    vmm helper's) and orders them after its mount.
for f in vrtg.slice vrtg-helper-scope.socket vrtg-helper-scope.service vrtg-helper-vmm.socket vrtg-helper-vmm.service \
         vrtg-helper-fs.socket vrtg-helper-fs.service; do
  install -m 0644 "$PKG/$f" "/etc/systemd/system/$f"
done
for r in fs vmm; do
  install -d -m 0755 "/etc/systemd/system/vrtg-helper-$r.service.d"
  cat > "/etc/systemd/system/vrtg-helper-$r.service.d/pools.conf" <<EOF
[Unit]
After=$unit
PartOf=$unit
[Service]
ReadWritePaths=$POOL_MNT
EOF
done

# 7. The agent: the cloudhypervisor executor with the host helpers in
#    storage mode; its runtime directory (VM API sockets, serial output) is
#    private (0700) and kept across restarts, so a running VMM's socket and
#    serial file outlive an agent restart.
install -d -m 0755 "/etc/systemd/system/vrtg-agent-$H.service.d"
AG=/var/lib/vrtg-agent-$H
cat > "/etc/systemd/system/vrtg-agent-$H.service.d/cloudhypervisor.conf" <<EOF
[Unit]
After=$unit
[Service]
ExecStart=
ExecStart=/usr/lib/virtrigaud/vrtg-agent run --state-dir $AG --listen-address :$P --signer-socket /run/vrtg-signer-$H/signer.sock --signer-key-file /var/lib/vrtg-signer-$H/host.key --executor cloudhypervisor --dev-storage-config /etc/virtrigaud/storage.json --dev-host-helper storage
RuntimeDirectory=virtrigaud-agent
RuntimeDirectoryMode=0700
RuntimeDirectoryPreserve=yes
ReadWritePaths=$POOL_MNT
EOF
systemctl daemon-reload
systemctl enable --now vrtg-helper-scope.socket vrtg-helper-vmm.socket vrtg-helper-fs.socket
log "host runtime ready for $H on :$P (enrol it next)"
