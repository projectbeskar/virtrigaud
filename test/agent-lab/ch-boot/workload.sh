#!/usr/bin/env bash
# Serves the guest image on loopback and creates the VMClass, the VMImage and
# the VirtualMachine of the boot check:
#   workload.sh IMAGE_FILE [VM_NAME]
# IMAGE_FILE is a raw disk image already in the test VM (for example the
# Ubuntu 24.04 cloud image converted to raw); nothing is downloaded. It is
# served by a sandboxed python3 http.server bound to 127.0.0.1 (the agent's
# image source allow-list names exactly that address). The VirtualMachine has
# 1 vCPU, 1 GiB of memory, no network, and a cloud-init user data that writes
# a marker line to the serial console, then a tick line every second.
# Run as root INSIDE A DISPOSABLE TEST VM only.
set -euo pipefail

IMG=${1:?raw image file}; VM=${2:-ch-boot}
PROVIDER_NS=${PROVIDER_NS:-infra}
PROVIDER_NAME=${PROVIDER_NAME:-ch}
IMAGE_PORT=${IMAGE_PORT:-8088}
WWW=/srv/lab-www
K="kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml"
log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*"; }

install -d -m 0755 "$WWW" "$WWW/images"
name=$(basename "$IMG")
if [ ! -f "$WWW/images/$name" ]; then
  ln "$IMG" "$WWW/images/$name" 2>/dev/null || cp --sparse=always "$IMG" "$WWW/images/$name"
fi
chmod 0644 "$WWW/images/$name"
sum=$(sha256sum "$WWW/images/$name" | cut -d' ' -f1)
cat > /etc/systemd/system/vrtg-lab-images.service <<EOF
[Unit]
Description=Lab image server (loopback only)
[Service]
ExecStart=/usr/bin/python3 -I -m http.server --bind 127.0.0.1 --directory $WWW $IMAGE_PORT
DynamicUser=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
NoNewPrivileges=yes
EOF
systemctl daemon-reload
systemctl restart vrtg-lab-images
for _ in $(seq 1 20); do curl -fsI "http://127.0.0.1:$IMAGE_PORT/images/$name" >/dev/null && break; sleep 0.5; done
log "image $name sha256 $sum served at http://127.0.0.1:$IMAGE_PORT/images/$name"

$K apply -f - <<EOF
apiVersion: infra.virtrigaud.io/v1beta1
kind: VMClass
metadata: {name: ch-small, namespace: $PROVIDER_NS}
spec:
  cpu: 1
  memory: 1Gi
---
apiVersion: infra.virtrigaud.io/v1beta1
kind: VMImage
metadata: {name: noble-raw, namespace: $PROVIDER_NS}
spec:
  source:
    http:
      url: http://127.0.0.1:$IMAGE_PORT/images/$name
      format: raw
      checksum: "$sum"
      checksumType: sha256
---
apiVersion: infra.virtrigaud.io/v1beta1
kind: VirtualMachine
metadata: {name: $VM, namespace: $PROVIDER_NS}
spec:
  providerRef: {name: $PROVIDER_NAME}
  classRef: {name: ch-small}
  imageRef: {name: noble-raw}
  powerState: "On"
  userData:
    cloudInit:
      inline: |
        #cloud-config
        write_files:
          - path: /usr/local/sbin/vrtg-serial-tick
            permissions: "0755"
            content: |
              #!/bin/sh
              # A line on the serial console every second: the run's agent
              # restart happens while the guest writes.
              i=0
              while :; do i=\$((i+1)); echo "VRTG-CH-BOOT tick \$i" > /dev/ttyS0; sleep 1; done
        bootcmd:
          - [sh, -c, 'echo "VRTG-CH-BOOT bootcmd boot_id=\$(cat /proc/sys/kernel/random/boot_id)" > /dev/ttyS0']
        runcmd:
          - [sh, -c, 'echo "VRTG-CH-BOOT marker vm=$VM boot_id=\$(cat /proc/sys/kernel/random/boot_id)" > /dev/ttyS0']
          - [sh, -c, 'nohup /usr/local/sbin/vrtg-serial-tick >/dev/null 2>&1 &']
        final_message: "VRTG-CH-BOOT cloud-init finished after \$UPTIME seconds"
EOF
log "VirtualMachine $PROVIDER_NS/$VM created"
