# Per-host agent lab scripts

Test tooling for the per-host agent (`cmd/vrtg-agent`) on real systems:
scripts and small Go drivers that exercise the agent on disposable virtual
machines, where a test may format disks, cut power, kill processes, change
users and units, or install a throw-away Kubernetes cluster.

Every area except `harness/` (which also runs in process, as CI does)
needs an unprivileged QEMU test bed on a machine of your own and
disposable VMs that you destroy afterwards; the enrolment area also needs a
disposable Kubernetes cluster, which its setup script creates inside the
test VM. None of the scripts is meant for production or shared hosts, or for
a shared cluster. The agent under test is a development build
(`-tags virtrigaud_dev`). Every test VM that runs the agent needs a guest
kernel of Linux 6.8 or newer, the agent's floor: on an older kernel the agent
refuses to start and enrol (`KernelTooOld`). The scripts do not check the
kernel themselves (`soak/setup-host.sh` only prints `uname -r`); the agent's
own start-up check does. The in-process harness stands in a fake host whose
kernel is at the floor (`hostchecktest.HealthyKernel`, `6.8.0-55-generic`).

| Area | What it exercises | Driver |
|---|---|---|
| [`journal/`](journal/README.md) | The agent journal's durability on real block devices: torn writes replayed entry by entry, power cuts, I/O errors. | `cmd/journal-torture` |
| [`systemd/`](systemd/README.md) | The shipped systemd units installed as a package would install them: start at boot, the shutdown unit's guard, the system call filter, rollback, cgroup v1 and persistent-state refusals, a system extension on an immutable host, the maintenance contract. | `cmd/agent-labpki` |
| [`enrolment/`](enrolment/README.md) | Enrolment end to end against a real cert-manager, with the shipped RBAC and admission samples: online and offline enrolment, revocation, renewal, re-key and fault checks. | `cmd/enrol-lab` |
| [`soak/`](soak/README.md) | The agent killed at random points under a VM lifecycle load, with every operation's effects checked against the executor's logs and the store; store growth and sustained load. | `cmd/agent-soak` |
| [`harness/`](harness/README.md) | The attestation harness: a lab fixture with a pristine enrolled store, a stand-in for the manager's attestation, and an in-process runner of the real agent start-up, so that the agent reaches ready from a state directory or crash image with no manager or Provider. Runs without root; the tests run on CI. | `cmd/vrtg-agent-harness` |
| [`storage/`](storage/README.md) | Power-loss replay of the storage protocols (image cache publish, disk create, offline grow, fenced delete) with the real agent: two dm-log-writes devices (state directory and pool), every crash state each log allows, paired under the marks both logs share, each started through the harness and checked. The Go parts run on CI; the recording and replay run in disposable VMs. | `cmd/vrtg-storage-replay` |

Each area's README lists its prerequisites, how to run it and what PASS
means.
