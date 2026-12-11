#!/usr/bin/env bash
# Records what the boot run is checked against, one file per check, in
# OUT (default /root/ev2):
#   evidence.sh vmm|serial|status|clean VM_NAME
#   vmm     the Cloud Hypervisor process: uid, groups, capabilities, no new
#           privileges, seccomp, its leaf, its command line, its limits;
#   serial  the guest's serial output (the cloud-init marker lines and the
#           kernel's first lines) from the agent's runtime directory;
#   status  the VirtualMachine's status and the agent's Describe-relevant
#           state (VM record, uid claim, leaf, runtime directory);
#   clean   what must be gone after a delete: VMM processes, the leaf, the
#           binding files, the VM record, the uid claim, the API directory.
# Run as root INSIDE A DISPOSABLE TEST VM only. Nothing secret is recorded
# (the user data is not read; the serial output is the guest console).
set -uo pipefail

what=${1:?vmm|serial|status|clean}; VM=${2:-ch-boot}
OUT=${OUT:-/root/ev2}
PROVIDER_NS=${PROVIDER_NS:-infra}
H=${H:-h1}
K="kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml"
RT=/run/virtrigaud-agent/ch
STATE=/var/lib/vrtg-agent-$H/cloudhypervisor-executor
POOL=/srv/vrtg/pool-a
SCOPE=/sys/fs/cgroup/vrtg.slice/vrtg-vms.scope
mkdir -p "$OUT"
uid=$($K -n "$PROVIDER_NS" get vm "$VM" -o jsonpath='{.metadata.uid}' 2>/dev/null)
stamp() { date -u +%FT%TZ; }

case "$what" in
vmm)
  f=$OUT/vmm-$(date -u +%H%M%S).txt
  {
    echo "== $(stamp) VM $VM uid $uid"
    for pid in $(pgrep -x cloud-hyperviso); do
      echo "-- pid $pid"
      tr '\0' ' ' < "/proc/$pid/cmdline"; echo
      grep -E '^(Name|Uid|Gid|Groups|CapInh|CapPrm|CapEff|CapBnd|CapAmb|NoNewPrivs|Seccomp|Seccomp_filters|Threads):' "/proc/$pid/status"
      echo "cgroup: $(cat "/proc/$pid/cgroup")"
      grep -E 'Max (processes|open files|address space|core file size|locked memory|file size)' "/proc/$pid/limits"
      echo "fds:"; ls -l "/proc/$pid/fd" | awk 'NR>1 {print $9, $10, $11}'
      echo "exe: $(readlink "/proc/$pid/exe") sha256 $(sha256sum "/proc/$pid/exe" | cut -d' ' -f1)"
    done
    echo "-- leaf $SCOPE/vms/$uid"
    for x in cgroup.procs cgroup.events memory.max pids.max; do echo "$x: $(tr '\n' ' ' < "$SCOPE/vms/$uid/$x")"; done
  } > "$f" 2>&1
  cat "$f" ;;
serial)
  f=$OUT/serial-$(date -u +%H%M%S).txt
  { echo "== $(stamp) VM $VM uid $uid"; ls -l "$RT/$uid/"; cat "$RT/$uid/serial.log"; } > "$f" 2>&1
  grep -a -E 'VRTG-CH-BOOT|Linux version|Kernel command line|login:' "$f" | head -20 ;;
status)
  f=$OUT/status-$(date -u +%H%M%S).txt
  {
    echo "== $(stamp)"
    $K -n "$PROVIDER_NS" get vm "$VM" -o jsonpath='{.status.phase} powerState={.status.powerState}{"\n"}{range .status.conditions[*]}{.type}={.status}/{.reason}: {.message}{"\n"}{end}'
    echo "-- VM record and uid claim"; ls -l "$STATE/vms" "$STATE/uids"
    echo "-- runtime directory"; ls -l "$RT/$uid" "$RT/$uid/api" 2>&1
    echo "-- leaf"; cat "$SCOPE/vms/$uid/cgroup.procs" 2>&1
    echo "-- VMM"; pgrep -a -x cloud-hyperviso
  } > "$f" 2>&1
  cat "$f" ;;
clean)
  vmuid=${3:?the deleted VM uid}
  f=$OUT/clean-$(date -u +%H%M%S).txt
  {
    echo "== $(stamp) after the delete of VM uid $vmuid"
    echo "-- VMM processes:"; pgrep -a -x cloud-hyperviso || echo none
    echo "-- leaf:"; ls -d "$SCOPE/vms/$vmuid" 2>&1
    echo "-- helper uid record:"; cat /var/lib/virtrigaud-helper-vmm/vm-uids.json 2>&1; echo
    echo "-- binding files:"; ls -la "$POOL/vms/" 2>&1; find "$POOL/vms" -mindepth 1 2>&1
    echo "-- VM record and uid claims:"; ls -la "$STATE/vms" "$STATE/uids"
    echo "-- runtime and API directory:"; ls -la "$RT" 2>&1
  } > "$f" 2>&1
  cat "$f" ;;
esac
