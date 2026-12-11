#!/usr/bin/env bash
# Declares the host's components the way the manager's host readiness
# requires (docs/per-host-agent-development.md#component-manifests and
# docs/host-inventory-manager.md), and gives the manager an allow-list of
# exactly what is installed:
#   components.sh HOST
# - Cloud Hypervisor (the pinned static binary and ch-remote), the host
#   helper and the launcher are delivered as directory system extensions
#   under /var/lib/extensions, each with an extension-release file that
#   carries its version, and merged (systemd-sysext merge);
# - a manifest per component in /etc/virtrigaud/host-components.d/;
# - an allow-list of their versions and file digests, pinned by its SHA-256
#   in the manager's flags; the manager and the agent are restarted.
# Run as root INSIDE A DISPOSABLE TEST VM only, after host-runtime.sh and the
# enrolment.
set -euo pipefail

H=${1:?host}
LAB=${LAB:-/root/lab}
PROVIDER_NS=${PROVIDER_NS:-infra}
K="kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml"
EXT=/var/lib/extensions
MAN=/etc/virtrigaud/host-components.d
CH_VERSION=54.0
DEV_VERSION=${DEV_VERSION:-0.4.2}
log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*"; }
digest() { echo "sha256:$(sha256sum "$1" | cut -d' ' -f1)"; }

# 1. Directory extensions. A merged extension makes /usr read-only: unmerge
#    first, so that a re-run can change them.
systemd-sysext unmerge >/dev/null 2>&1 || true
mkext() { # name version file:dest...
  local name=$1 version=$2 d=$EXT/$1; shift 2
  rm -rf "$d"
  install -d -m 0755 "$d/usr/lib/extension-release.d"
  printf 'ID=_any\nSYSEXT_VERSION_ID=%s\n' "$version" > "$d/usr/lib/extension-release.d/extension-release.$name"
  for fd in "$@"; do
    install -D -m 0755 -o root -g root "${fd%%:*}" "$d/${fd#*:}"
  done
}
install -d -m 0755 "$EXT"
mkext cloud-hypervisor "$CH_VERSION" "$LAB/dl/cloud-hypervisor-static:usr/bin/cloud-hypervisor" "$LAB/dl/ch-remote-static:usr/bin/ch-remote"
mkext virtrigaud-helper "$DEV_VERSION" "/usr/lib/virtrigaud/vrtg-helper:usr/lib/virtrigaud/vrtg-helper"
mkext virtrigaud-launcher "$DEV_VERSION" "/usr/lib/virtrigaud/vrtg-launcher:usr/lib/virtrigaud/vrtg-launcher"
systemd-sysext merge
systemd-sysext status --no-pager || true
# The helpers verified their own binary and the launcher at start; the merge
# put other files (the same content, other inodes) at those paths, and a
# helper refuses to spawn once its binary changed on disk. Stop them: their
# sockets start them again, on the merged files, at the next request.
systemctl stop vrtg-helper-scope.service vrtg-helper-vmm.service vrtg-helper-fs.service

# 2. Manifests.
install -d -m 0755 "$MAN"
# The agent's version as it reports it (its own build version).
AGENT_VERSION=$($K -n "$PROVIDER_NS" get host "$H" -o jsonpath='{.status.agentInventory.components[?(@.name=="virtrigaud-agent")].observedVersion}')
[ -n "$AGENT_VERSION" ]
CH=$(digest /usr/bin/cloud-hypervisor); CHR=$(digest /usr/bin/ch-remote)
HLP=$(digest /usr/lib/virtrigaud/vrtg-helper); LCH=$(digest /usr/lib/virtrigaud/vrtg-launcher)
AGT=$(digest /usr/lib/virtrigaud/vrtg-agent)
cat > "$MAN/cloud-hypervisor.json" <<EOF
{"schemaVersion": 1, "component": "cloud-hypervisor", "version": "$CH_VERSION", "source": "sysext", "artifact": {"name": "cloud-hypervisor"}, "files": {"cloud-hypervisor": "$CH", "ch-remote": "$CHR"}}
EOF
cat > "$MAN/virtrigaud-helper.json" <<EOF
{"schemaVersion": 1, "component": "virtrigaud-helper", "version": "$DEV_VERSION", "source": "sysext", "artifact": {"name": "virtrigaud-helper"}, "files": {"vrtg-helper": "$HLP"}}
EOF
cat > "$MAN/virtrigaud-launcher.json" <<EOF
{"schemaVersion": 1, "component": "virtrigaud-launcher", "version": "$DEV_VERSION", "source": "sysext", "artifact": {"name": "virtrigaud-launcher"}, "files": {"vrtg-launcher": "$LCH"}}
EOF
cat > "$MAN/virtrigaud-agent.json" <<EOF
{"schemaVersion": 1, "component": "virtrigaud-agent", "version": "$AGENT_VERSION", "source": "package", "files": {"vrtg-agent": "$AGT"}}
EOF
chmod 0644 "$MAN"/*.json

# 3. The allow-list, pinned in the manager's flags.
AL=$LAB/run/component-allow-list.json
cat > "$AL" <<EOF
{
  "version": 1,
  "required": ["cloud-hypervisor", "virtrigaud-agent"],
  "components": [
    {"name": "cloud-hypervisor", "version": "$CH_VERSION", "alternatives": [{"artifactDigest": "none", "files": [{"name": "cloud-hypervisor", "digest": "$CH"}, {"name": "ch-remote", "digest": "$CHR"}]}]},
    {"name": "virtrigaud-helper", "version": "$DEV_VERSION", "alternatives": [{"artifactDigest": "none", "files": [{"name": "vrtg-helper", "digest": "$HLP"}]}]},
    {"name": "virtrigaud-launcher", "version": "$DEV_VERSION", "alternatives": [{"artifactDigest": "none", "files": [{"name": "vrtg-launcher", "digest": "$LCH"}]}]},
    {"name": "virtrigaud-agent", "version": "$AGENT_VERSION", "alternatives": [{"artifactDigest": "none", "files": [{"name": "vrtg-agent", "digest": "$AGT"}]}]}
  ]
}
EOF
chmod 0644 "$AL"
PIN=$(sha256sum "$AL" | cut -d' ' -f1)
U=/etc/systemd/system/virtrigaud-manager.service
sed -i -e 's| --component-allow-list-file=[^ ]*||; s| --component-allow-list-sha256=[^ ]*||' "$U"
sed -i -e "s|^\(ExecStart=.*--leader-elect=false\)|\1 --component-allow-list-file=$AL --component-allow-list-sha256=$PIN|" "$U"
grep -q -- "--component-allow-list-sha256=$PIN" "$U"
systemctl daemon-reload
systemctl restart virtrigaud-manager
# The agent's namespace was made before the merge: restart it to see /usr.
systemctl restart "vrtg-agent-$H"
log "components declared; allow-list sha256 $PIN"
for _ in $(seq 1 60); do
  r=$($K -n "$PROVIDER_NS" get host "$H" -o jsonpath='{.status.conditions[?(@.type=="ComponentsReady")].status}')
  [ "$r" = True ] && break; sleep 5
done
log "ComponentsReady=$r: $($K -n "$PROVIDER_NS" get host "$H" -o jsonpath='{.status.conditions[?(@.type=="ComponentsReady")].message}')"
[ "$r" = True ]
