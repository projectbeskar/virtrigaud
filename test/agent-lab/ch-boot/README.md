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
- a storage pool: ext4 with project quotas (`POOL_FS=xfs` for XFS with
  reflink), mounted `nosuid,nodev` on an LVM volume (a device with a stable
  identity) over a loop file. The scope helper proves a registered pool's
  UUID through a path descriptor, which only ext4 allows: on XFS the VM
  scope can be created only before the pool is registered;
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
./components.sh h1
./register-pool.sh h1
./workload.sh /path/to/noble.raw ch-boot
./evidence.sh vmm ch-boot      # and serial, status, clean
```

`components.sh` makes the host schedulable: the manager keeps a host out of
placement until every component is declared, compatible and allow-listed.
It delivers Cloud Hypervisor, the helper and the launcher as directory
system extensions (each with a versioned extension-release file), writes
their manifests and the agent's, pins an allow-list of their file digests in
the manager's flags, and restarts the helpers, the manager and the agent.
Note that the inventory reads Cloud Hypervisor at `/usr/bin/cloud-hypervisor`
while the launcher runs the copy at its compiled runtime path: the
extension carries the same pinned binary at both.

`workload.sh` serves the image on `127.0.0.1` from a sandboxed
`python3 http.server` (nothing is downloaded), and creates the VMClass (1 vCPU,
1 GiB), the VMImage (raw, sha256) and the VirtualMachine (no network, a
cloud-init user data that writes `VRTG-CH-BOOT` marker lines to the serial
console).

## Crash recovery and leaks

`crash-matrix.sh` kills one component at a chosen executor step and checks
that the VM converges; its leak mode runs create and delete cycles. It
needs the run above up to `workload.sh` (the VMClass and a VMImage exist)
and no other VM on the host.

```sh
./crash-matrix.sh matrix                         # every cell
OPS=delete TARGETS=agent ./crash-matrix.sh matrix
./crash-matrix.sh cell create launch vmm         # one cell
./crash-matrix.sh image /root/lab/img/tiny.raw tiny-raw
IMAGE=tiny-raw ./crash-matrix.sh leak 1000
./crash-matrix.sh check                          # nothing left?
```

A cell runs one operation (`create`, `poweroff`, `poweron` or `delete`) on
a VM of its own and kills the agent, the vmm helper or the manager (also
the scope or fs helper, or the Provider's pod) when the agent logs that the
executor starts the step (`operation step`, phase `start`; `PHASES=end` for
the moment the step returned, `KILL_DELAY` to land inside it). The steps
are the executor's plans: Create `prepare-storage`, `launch`, `boot`,
`wait-running`; PowerOff `power-off`; PowerOn `boot`, `wait-running`;
Delete `stop`, `kill`, `storage-delete`, `forget`. A cell passes when the
killed component runs again, the VM reaches the operation's goal, at most
one VMM runs for it (in its leaf), no operation ended OutcomeUnknown (unless
its reason is listed in `ALLOW_UNKNOWN`), and nothing is left once the VM is
deleted. A cell whose step line never appeared is recorded `NOKILL`, not
passed.

The leak mode creates, powers off and deletes VMs in a loop, checks every
`LEAK_CHECK_EVERY` cycles (default 50) and at the end that no VMM or
launcher process, VM leaf, uid claim (agent or vmm helper), binding or
staging file, VM record or runtime directory is left, and samples the
agent's and the helpers' memory, descriptors and threads and the agent's
state directory size. The executor copies the image for every VM, so a
small raw image keeps a cycle short; the VMM reports Running without a
bootable guest.

Results go to `OUT` (default `/root/ev-crash`): `summary.tsv`, and per cell
or leak run the agent, helper and manager journals and the checks.

## Known limits (this version)

The second run reached the VMM spawn and stopped there:

- **The vmm helper cannot start a workload under its packaged unit.** The
  helper starts the launcher directly into its leaf with `clone3`
  (`CLONE_INTO_CGROUP`), and the unit allows `clone3` by name, but it also
  sets `RestrictNamespaces=yes`, under which systemd answers `ENOSYS` to
  every `clone3` (it cannot inspect `clone3`'s flags). Every SPAWN fails
  with `fork/exec ...: function not implemented`. The unit keeps the
  setting; the spawn path needs another way to start a process in its leaf.


The first run stopped before the guest booted, on three findings:

1. **The agent unit and the storage layer.** The packaged agent unit sets
   `RestrictSUIDSGID=yes`; systemd then answers `ENOSYS` to every `openat2`
   (it cannot inspect `openat2`'s mode argument), and the storage layer
   (`internal/agent/storage/fsx`) refuses to run without `openat2`. The agent
   logs `the local storage cannot be started ... openat2 is not available`
   and runs no storage operation. The unit keeps the setting; the storage
   layer is to gain a resolver with the same guarantees for that case (a
   separate change), and this run waits for it.
2. **The VM scope and a registered XFS pool.** `ENSURE_SCOPE` opens each
   pool's mount root as a path descriptor (search permission only) and proves
   its UUID through it. On ext4 that works after registration (`f_fsid`); on
   XFS the UUID needs an ioctl on a readable descriptor, which the `scope`
   role (no effective capability) cannot open on a registered pool root (the
   agent's, mode `0711`), so the scope is refused there.
3. **Scheduling on the clustered Provider.** The manager holds a new clustered
   VirtualMachine before scheduling unless its Provider reports the
   owner-filtered `ListVMs` (`Placed=False`, `ProviderLacksListOwnerFilter`);
   the clustered Cloud Hypervisor Provider does not serve `ListVMs` yet (a
   separate change adds it, with the agent's `ListVMs`), so no Create is
   sent.
