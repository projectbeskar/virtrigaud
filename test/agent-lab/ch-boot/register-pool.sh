#!/usr/bin/env bash
# Registers the storage pool that host-runtime.sh prepared with the running,
# enrolled agent, and waits until the Host reports its storage ready:
#   register-pool.sh HOST
# Run as root INSIDE A DISPOSABLE TEST VM only.
set -euo pipefail

H=${1:?host}
POOL=${POOL:-pool-a}
PROVIDER_NS=${PROVIDER_NS:-infra}
K="kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml"
log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*"; }

/usr/lib/virtrigaud/vrtg-agent pool register --name "$POOL" --path "/srv/vrtg/$POOL"
/usr/lib/virtrigaud/vrtg-agent pool status
for _ in $(seq 1 120); do
  r=$($K -n "$PROVIDER_NS" get host "$H" -o jsonpath='{.status.conditions[?(@.type=="StorageReady")].status}')
  [ "$r" = True ] && break; sleep 2
done
log "StorageReady=$r ($($K -n "$PROVIDER_NS" get host "$H" -o jsonpath='{.status.conditions[?(@.type=="StorageReady")].reason}'))"
[ "$r" = True ]
