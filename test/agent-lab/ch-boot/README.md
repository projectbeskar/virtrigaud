# First Cloud Hypervisor VM through VirtRigaud (development builds only)

Scripts that take one disposable test VM from nothing to a real Cloud
Hypervisor guest booted through the manager, the clustered Cloud Hypervisor
Provider and one per-host agent running the `cloudhypervisor` executor on the
host helpers. They are test tooling only: they run as root **inside a
disposable test VM with nested KVM**, never on a shared host or against an
existing cluster.

## What gets installed in the VM

Everything the enrolment runs install (`../enrolment/README.md`: k3s,
cert-manager, the test PKI, the development manager, the clustered CH
Provider), with the manager given host ledger keys so that it attests the
agent (`HOST_LEDGER_KEYS=yes`), and on top of that (`host-runtime.sh`):

- the static Cloud Hypervisor v54.0 binary and its firmware, root-owned, at
  the paths the launcher profile compiles in
  (`/usr/lib/virtrigaud/runtimes/cloud-hypervisor/...`), each checked against
  the release pin;
- `vrtg-launcher` (built with `hack/cloud-hypervisor-static.sh install` done
  first, so the cloud-hypervisor profile carries both digests) and
  `vrtg-helper` (built after it, so it pins the launcher);
- a storage pool: XFS with reflink and project quotas, mounted `nosuid,nodev`
  on an LVM volume (a device with a stable identity) over a loop file;
- `/etc/virtrigaud/helper.json` with VM leaves enabled (`vmLeaves`,
  `kvmGID`) and the VM uid range, and `/etc/virtrigaud/storage.json` with the
  pool, a loopback-only image source and the `cloudHypervisor` section (the
  profile's firmware path, runtime directory `/run/virtrigaud-agent/ch`);
- the packaged helper units, with a drop-in that makes the pool writable in
  the `fs` and `vmm` helpers' namespaces (the VMM inherits the `vmm`
  helper's);
- one agent instance (`../enrolment/host-provision.sh`) whose unit runs
  `--executor cloudhypervisor --dev-host-helper storage`, with
  `RuntimeDirectory=virtrigaud-agent`, `RuntimeDirectoryMode=0700` and
  `RuntimeDirectoryPreserve=yes` (a VMM's API socket and serial file outlive
  an agent restart).

## Build (on the build machine, unprivileged)

```sh
hack/cloud-hypervisor-static.sh install <dir with cloud-hypervisor-static and CLOUDHV.fd>
hack/launcher.sh build
hack/helper-nocgo.sh build
V=$(git describe --tags --match 'v[0-9]*' --always)
for c in manager provider-cloudhypervisor vrtg vrtg-agent; do
  CGO_ENABLED=0 go build -trimpath -tags virtrigaud_dev \
    -ldflags "-X github.com/projectbeskar/virtrigaud/internal/version.Version=$V" -o bin/$c ./cmd/$c
done
CGO_ENABLED=0 go build -trimpath -tags virtrigaud_dev -o bin/enrol-lab ./test/agent-lab/cmd/enrol-lab
```

The manager must carry a semantic version: a manager whose version is `dev`
refuses a Host whose persisted ledger state names a minimum manager version.

Copy `bin/*` to `$LAB/bin`, `cloud-hypervisor-static` and `CLOUDHV.fd` to
`$LAB/dl`, the repository's `config/`, `packaging/` and `test/agent-lab/` to
`$LAB/repo/`, and a raw guest image (for example the Ubuntu 24.04 cloud image
converted to raw) into the VM (`LAB` defaults to `/root/lab`).

## Running

As root in the VM:

```sh
cd "$LAB/repo/test/agent-lab/enrolment"
./setup-cluster.sh && ./pki.sh && HOST_LEDGER_KEYS=yes ./install-virtrigaud.sh
cd ../ch-boot
./host-runtime.sh h1 9461
../enrolment/enrol-online.sh h1 9461
./register-pool.sh h1
./workload.sh /path/to/noble.raw ch-boot
```

`workload.sh` serves the image on `127.0.0.1` from a sandboxed
`python3 http.server` (nothing is downloaded), and creates the VMClass (1 vCPU,
1 GiB), the VMImage (raw, sha256) and the VirtualMachine (no network, a
cloud-init user data that writes `VRTG-CH-BOOT` marker lines to the serial
console).

## Known blockers (this version)

The run stops before the guest boots, on three findings:

1. **The agent unit and the storage layer.** The packaged agent unit sets
   `RestrictSUIDSGID=yes`; systemd then answers `ENOSYS` to every `openat2`
   (it cannot inspect `openat2`'s mode argument), and the storage layer
   (`internal/agent/storage/fsx`) refuses to run without `openat2`. The agent
   logs `the local storage cannot be started ... openat2 is not available`
   and runs no storage operation. Turning the setting off would weaken the
   unit's hardening, so the scripts keep it; a decision is needed.
2. **The VM scope and a registered pool.** `ENSURE_SCOPE` proves each pool's
   identity by opening the pool's mount root, but the `scope` role holds no
   effective capability and a registered pool root is the agent's, mode
   `0711`, so the open fails (`UNSUPPORTED_HOST`, `mount`). The scope can be
   created before the pool is registered (while its root is root's), but not
   re-created afterwards.
3. **Scheduling on the clustered Provider.** The manager holds a new clustered
   VirtualMachine before scheduling unless its Provider reports the
   owner-filtered `ListVMs` (`Placed=False`, `ProviderLacksListOwnerFilter`);
   the clustered Cloud Hypervisor Provider does not serve `ListVMs`, so no
   Create is sent.
