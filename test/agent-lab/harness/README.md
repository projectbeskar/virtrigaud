# Agent attestation harness

`vrtg-agent-harness` (command in `test/agent-lab/cmd/vrtg-agent-harness`,
library in this directory) lets a development build of the per-host agent
start and reach ready with **no manager and no Provider present**. It exists
for power-loss replay tests, which start the real agent (executor
`fakestorage`, its real bbolt store) from many crash images of its state
directory and storage pool and check what each start reports.

It is test tooling. Everything is compiled only with the `virtrigaud_dev`
build tag, every key it writes is a throw-away lab key, and no shipped
binary links it: `release_absent_test.go` checks, in both builds, that no
binary under `cmd/` links any package under `test/`, any package under `internal/` or `cmd/internal/`
whose name ends in `test` (a test helper; the production
`internal/agent/attest` aside) or the `testing` package, and that a release
`vrtg-agent` carries no symbol of them. Its `go` commands run with an empty
`GOFLAGS`, so an inherited build tag cannot turn the release checks into
development-build checks.

```sh
go build -tags virtrigaud_dev -o vrtg-agent-harness ./test/agent-lab/cmd/vrtg-agent-harness
```

## Why the agent needs a harness

A development agent commits nothing of its own and runs no recovery until a
manager has attested it against the manager's host ledger: it starts in the
`UNATTESTED` state, sends `READY=1` with the status "awaiting attestation",
and waits (see the start-up order in `internal/agent/daemon`). A fresh store
is enrolled from the host certificate before that wait, so the agent also
needs a host identity, a trust configuration and a signer holding the host
key.

The harness supplies all of it without weakening any agent-side check:

- **Fixture.** `init` writes a lab identity (package
  `test/agent-lab/internal/labpki`, the same layout as `agent-labpki gen`): a
  host identity issuer constrained to the lab trust domain, a host key and a
  host certificate carrying a first-epoch enrolment record, a lab Provider
  client identity, and a grant anchor with its key. It then provisions a state
  directory, runs the agent once so that it enrols the fresh store from the
  certificate, attests it, waits for `READY`, and stops it gracefully. That
  state is the pristine state crash images are derived from.
- **Harness Provider.** It dials the agent as the lab Provider over mutual
  TLS 1.3, verifies the agent's certificate against the host identity issuer,
  and verifies every signed answer (Hello, the attestation challenge, the
  authority answer) with `hostidentity.VerifyAnswer`, the manager's own check,
  against the fixture's host URI, the host key's pin, the Provider UID,
  installation and enrolment and a fresh nonce. It attests as the manager's
  host ledger does: `Challenge(ATTEST)`, then `Attest` with an attestation
  grant for the challenge nonce, signed by a grant-signing chain under the
  fixture's grant anchor (`internal/agent/attest/attesttest`). The agent
  verifies that grant, the ledger position it names and the caller's TLS
  identity exactly as it verifies a real manager's.
- **In-process runner** (`run`). The agent's real start-up code
  (`daemon.Run`) with the `fakestorage` executor, the real store and the real
  signer protocol on a Unix socket, so that tests run on CI runners without
  root. What it replaces needs a provisioned host, through the
  development-build overrides of `daemon.Options`: the host probe (a healthy
  host whose provisioning marker is the state directory's own file, so a
  missing or damaged marker is still refused), the agent's and the signer's
  user (the current user), the owner of the trust files (the current user
  instead of root) and the inventory root (an empty directory). It runs as
  an unprivileged user (the agent and the signer both refuse root). Nothing on
  the verification of the Provider, of grants or of the store is replaced.
  On a test VM, the real `vrtg-agent` binary with its real host checks can be
  used instead, with `serve` as the Provider (see below).

The tests in this directory show both directions: the real start-up reaches
`READY` against the harness, and the agent refuses a grant signed under
another anchor (`REFUSED`, it keeps awaiting), quarantines its store on a
ledger position it does not hold (ahead of its chain, another head, another
store), sends its own TLS alert to a Provider client certificate from another
issuer (`unknown certificate authority`) or with a Provider name it does not
allow (`bad certificate`) while the client trusts the real host issuer,
refuses every call from an allowed name with another Provider UID,
and refuses to start on a state directory without its provisioning marker.

## Harness directory

```
<dir>/harness.json        manifest: version, host, hostUri, pool, pristine position
<dir>/fixture/            lab identity (labpki layout: trust/, signer/, pki/, host-id, provider/)
<dir>/state/              pristine state directory (mode 0700): pki/host.crt, host-id, state.db, ...
<dir>/pool/               pristine storage pool of the fakestorage executor (mode 0711, unregistered)
```

`harness.json`:

```json
{
  "version": 1,
  "host": "host-a",
  "hostUri": "spiffe://lab.example.test/virtrigaud/host/hosts/host-a",
  "pool": "pool-a",
  "pristine": {"storeId": "<32 hex>", "seq": 7, "head": "<64 hex>"}
}
```

`pristine` is the store position the agent signed when its first run reached
`READY`. A crash image must keep its file modes: the agent reads its host
certificate with the same file checks as on a real host and refuses one that
group or others can access. (In process, the state directory's own owner and
mode are judged by the host probe stand-in, which reports them healthy; the
real binary on a test VM checks them.)

## Commands

Every command prints one JSON object per line on standard output; `-v`
writes the agent's log to standard error.

| Command | What it does |
|---|---|
| `init <dir> [-host NAME] [-v]` | Creates the harness directory (it must not exist or be empty). Final event `initialised` with the pristine position. |
| `run <dir> [-state DIR] [-pool DIR] [-listen ADDR] [-ledger L] [-no-attest] [-keep] [-timeout D] [-v]` | Starts the agent in process on `-state` (default `<dir>/state`) with the pool at `-pool` (default `<dir>/pool`), attests it when it awaits its attestation, reports the state its signed Hello answer gives when the start-up ends, then stops it gracefully (`stopped`). `-keep` keeps it running until SIGTERM or SIGINT (the events carry its address). `-no-attest` leaves it awaiting. `-timeout` bounds the start-up (default 2m). Give `-listen` a non-loopback address only on an isolated test network: the fixture holds the lab grant anchor's key, so anyone who can read it can attest the agent. |
| `serve <dir> -addr HOST:PORT [-ledger L] [-every D] [-once] [-timeout D]` | The harness Provider for an agent started elsewhere (the real binary on a test VM): asks it for a signed Hello every `-every` (default 500ms), attests it whenever it awaits an attestation (also after each restart), and reports every change. `-once` exits at the first final event. |
| `status <dir> -addr HOST:PORT` | One signed Hello: the agent's state, state reason and position. |

`-ledger` is the ledger position the attestation grant names: `own` (default:
the store's own position from the challenge answer, as the manager's ledger
of a store it has not seen yet), `pristine` (the manifest's pristine
position) or a file holding a position object like `pristine` above. The
agent quarantines its store when the position is ahead of its chain or names
another head or store. A position whose chain head the store no longer
holds (after compaction) cannot be verified without an attested checkpoint,
which the harness does not send; the agent then quarantines the store as
`ledger_unverifiable`.

### Events

```json
{"event":"awaiting","addr":"127.0.0.1:40123"}
{"event":"attested","outcome":"APPLIED","position":{...},"addr":"127.0.0.1:40123"}
{"event":"started","state":"READY","position":{...},"addr":"127.0.0.1:40123"}
{"event":"stopped","addr":"127.0.0.1:40123"}
```

| Field | Meaning |
|---|---|
| `event` | `initialised`, `awaiting`, `attested`, `started`, `refused`, `timeout`, `observed` (serve, status), `unreachable` (serve, status), `stopped` |
| `state` | Agent state of a signed answer: `READY`, `UNATTESTED`, `QUARANTINED` |
| `reason` | State reason of a signed answer (for example `rolled_back` for a quarantine), or the attestation's outcome reason, or the challenge's not-issued reason |
| `outcome` | Attestation outcome: `APPLIED`, `ALREADY_APPLIED`, `REFUSED`, `QUARANTINED`, `NOT_APPLICABLE`, or `NOT_ISSUED` |
| `position` | Store position the agent signed: `storeId`, `seq`, `head` |
| `error` | The failure, for `refused`, `timeout`, `unreachable` or a harness error |
| `addr` | The agent's address (agents the harness started) |

### Exit codes

| Code | Meaning |
|---|---|
| 0 | The agent reached `READY` (or, with `run -no-attest`, awaits its attestation) |
| 1 | Harness failure: I/O, an answer that did not verify, a timeout, an unreachable agent |
| 2 | Bad arguments, or a harness directory or position file that does not load |
| 3 | The agent reached a final state other than `READY`: `QUARANTINED`, or still `UNATTESTED` after an attestation it did not apply (`status` also exits 3 for an `UNATTESTED` agent) |
| 4 | The agent refused to start (the `refused` event names the refusal reason, for example `IdentityInvalid` or a store that needs a newer agent) |

## Replay driver contract

1. Build the pristine state once: `vrtg-agent-harness init <dir>`. The
   fixture is reused for every image; copy `<dir>` with file modes kept.
2. For each crash image of the state directory (and of the pool, if the
   image includes it): `vrtg-agent-harness run <dir> -state <image-state>
   -pool <image-pool>` and read the last `started` / `refused` event and the
   exit code. Use `-ledger pristine` or `-ledger <file>` to also check that
   the store did not lose positions the ledger saw.
3. To start the real binary instead (on a disposable test VM, with its real
   host checks), lay the host out as the shipped units do (the
   [`systemd/`](../systemd/README.md) lab area installs a working layout from
   the same lab identity): `<dir>/fixture/trust/` root-owned (directory 0755,
   files 0644), `<dir>/fixture/signer/host.key` owned by the signer's user
   (0600), the signer's socket directory owned by the signer's user with the
   agent's group, and the state image owned by the agent's user (0700, the
   files 0600). Write a storage configuration naming the pool (the harness
   writes
   `{"pools":[{"name":"pool-a","path":"<pool>"}],"defaultPool":"pool-a","vmUIDBase":200000,"vmUIDCount":1000}`),
   and start

   ```sh
   vrtg-agent signer --socket <dir-of-signer-socket>/signer.sock --key-file <host.key>
   vrtg-agent run --state-dir <image-state> --dev-trust-dir <trust> \
     --executor fakestorage --dev-storage-config <storage.json> \
     --signer-socket <signer.sock> --signer-user <signer user> \
     --signer-key-file <host.key> --listen-address 127.0.0.1:9460
   vrtg-agent-harness serve <dir> -addr 127.0.0.1:9460 -once
   ```

   `serve` exits with the same codes as `run` (4 aside: it does not see a
   refused start, only an agent that never answers, which ends at
   `-timeout` with 1). The pool is unregistered in
   the pristine state; a replay that exercises storage operations registers
   it on the VM (`vrtg-agent pool register`, as root) before it captures the
   pristine image.

The Go API (`harness.Init`, `harness.Load`, `harness.NewProvider`,
`harness.StartAgent`, `harness.RunToStart`, `Provider.Serve`) is what the
command uses; a Go replay driver can call it directly. `AgentOptions.ImageSources` gives the
in-process agent an image source allow-list (a workload that creates disks),
`AgentOptions.JournalPoint` runs a function at every crash point of its
journal, with the journal locked (the storage replay marks its device logs
there; see [`../storage/`](../storage/README.md)), and `Agent.AdminSocket`
names the pool administration socket a root process registers the pool
through.
