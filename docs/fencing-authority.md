# Fencing authority (manager side, development builds only)

> **Development builds only.** Everything on this page exists only in a manager
> built with the `virtrigaud_dev` build tag and started with
> `--dev-fencing-authority`. A release manager refuses the flag at startup, and the
> chart renders nothing of it unless `experimental.fencing.enabled` and
> `experimental.fencing.developmentBuild` are both set.

Host-scoped fencing lets a per-host agent refuse an operation sent by a manager that
has lost its leadership. The fence is an **epoch**: a counter, per fencing Provider,
that increases with every leadership term, and that the agents compare with what
they have already seen. This page describes the manager's side as it stands: where
the epochs live, how a new leader acquires one, when a Provider is **held** (no
epoch, nothing may be signed for it), the admission policy and RBAC that protect
the state, and what uninstalling does to it.

What this release does **not** do yet: the external authority log has an object-store
backend ([fencing-authority-log.md](fencing-authority-log.md)), but until a qualified
log is configured every fencing Provider is held (see [Held Providers](#held-providers)); the manager
signs nothing with the epoch, and no agent checks it; there is no restore ceremony
to bring a held Provider back after an etcd restore.

## Contents

- [Enabling it](#enabling-it)
- [Where the epochs live](#where-the-epochs-live)
- [The election lock](#the-election-lock)
- [The authority objects](#the-authority-objects)
- [Acquiring an epoch](#acquiring-an-epoch)
- [Held Providers](#held-providers)
- [Provider status](#provider-status)
- [The admission policy](#the-admission-policy)
- [RBAC](#rbac)
- [Uninstalling and reinstalling](#uninstalling-and-reinstalling)
- [How it is tested](#how-it-is-tested)
- [Limits](#limits)

## Enabling it

Manager flags:

| Flag | Meaning |
|------|---------|
| `--dev-fencing-authority` | Enable the fencing authority. Needs `--leader-elect` (mandatory even with one replica: the election Lease carries the epochs) and the development operation signer (`--dev-operation-signer-key-file`: the install id and the authority generation come from it). |
| `--dev-authority-hold` | Hold every fencing Provider: no epoch is acquired. For use after an etcd restore, until the state has been checked. Needs `--dev-fencing-authority`. |
| `--dev-fencing-namespace` | Namespace of the election Lease and the authority objects, for a manager running outside a pod. Inside a pod the namespace is always the pod's own, and a value naming another namespace is refused at startup. Needs `--dev-fencing-authority`. |

The manager stops at startup when any of these rules is broken, and a release build
stops whenever `--dev-fencing-authority` is set.

Chart values (`charts/virtrigaud/values.yaml`):

```yaml
experimental:
  fencing:
    enabled: true
    developmentBuild: true   # an explicit statement that the manager image is a development build
```

They render the RBAC and the admission policy below. The chart does not add
`--dev-fencing-authority` or the signer flag to the manager: pass them to the
development manager yourself. The chart always passes `--leader-elect`. Rendering
fails below Kubernetes 1.30 (the admission policy needs
`admissionregistration.k8s.io/v1`).

**Which Providers are fencing Providers.** Those of the development-only
`cloudhypervisor` type, the type whose operations already need operation identity.
Every other Provider is unaffected: no epoch, no status field, no condition.

## Where the epochs live

| Object | Kind and name (manager namespace) | Holds |
|--------|-----------------------------------|-------|
| Election Lease | Lease `8da97394.virtrigaud.io` | the holder (client-go's election record), the term nonce, the authority generation, and one epoch per fencing Provider |
| Floor record | ConfigMap `virtrigaud-authority-floor-<provider uid>` | the highest counter ever issued for the Provider, the generation, and the authority log position whose effect it reflects |
| Initialised marker | ConfigMap `virtrigaud-authority-init-<provider uid>` | the Provider uid, the install id, the generation it was created at, and the digest of the Provider's genesis record in the authority log |
| Retirement tombstone | ConfigMap `virtrigaud-authority-retired-<provider uid>` | the Provider uid, the install id, and the authority log position of the retirement |

The Lease annotations:

| Annotation | Value |
|------------|-------|
| `fencing.virtrigaud.io/term-nonce` | 128 random bits (32 hexadecimal characters), rewritten whenever the holder changes, and when the holder writes without knowing its term's nonce |
| `fencing.virtrigaud.io/generation` | the install's authority generation (decimal) |
| `fencing.virtrigaud.io/epoch.<provider uid>` | the Provider's epoch counter committed in the current term (decimal); `0` from the Provider's initialisation until its first commit |

None of these values is secret. Each epoch annotation is about 80 bytes; the Lease's
size limit puts the ceiling at roughly 3,000 fencing Providers per install.

**The external authority log.** Beside etcd, each fencing Provider has an
append-only log kept outside etcd's failure domain (an object store with object
lock). A new counter is written to the log before the floor record is raised, so an
etcd restore that takes the floor record back leaves the log ahead of it, and the
Provider is held instead of issuing a counter twice. Its object-store backend, how a
store qualifies and how the manager reads and writes it are described in
[fencing-authority-log.md](fencing-authority-log.md); without a qualified log every
fencing Provider is held.

## The election lock

A fencing manager elects through its own client-go resource lock, passed to
controller-runtime as `LeaderElectionResourceLockInterface`, on the same Lease a
manager without fencing uses (so the two exclude each other during an upgrade).

- **Reads** go straight to the API server (no informer cache).
- **Create** writes the election record, a fresh term nonce and the generation. It
  never writes an epoch.
- **Update** (renew, acquire, release) is a JSON Patch, never a whole-object update.
  It first tests, on the server, the holder, the term nonce, the lease transitions
  and the renew time it read (or, for any of them a Lease does not carry yet, its
  resourceVersion), then writes only the `spec` fields. When the holder changes
  (an acquisition, or the empty holder client-go writes on release) it also rewrites
  the term nonce. It never writes an epoch or the generation.
- **A lost response.** If a write that made this process the holder applied on
  the server but its response was lost, the process does not know the nonce of
  its term. Its next write then rotates the nonce and starts a new term (the
  lock keeps the nonce only when renewing the term it recorded), instead of
  renewing a term it cannot name.
- **Release on cancel** is on: a manager that stops writes the empty holder, which
  rotates the nonce and lets the next manager lead at once instead of waiting for
  the lease to expire. On losing leadership the manager exits without a graceful
  shutdown.
- **Timing** is controller-runtime's default (lease 15 s, renew deadline 10 s, retry
  2 s), stated explicitly so that the lock counts the same lease duration.
- **Term-local guard.** The manager writes no authority object once its term may
  have ended: less than the lease duration minus 2 seconds must have passed, on the
  boot clock (`CLOCK_BOOTTIME`, which keeps counting while the machine is
  suspended), since its last successful renew started. This narrows the window in
  which a deposed manager writes; it is not the fence. The agents are.

Because every write tests the values it depends on, a stale cached copy, for
example after an etcd restore that repeats resourceVersions, cannot lower an epoch
or bring back an old nonce.

## The authority objects

Write rules, kept by the manager and enforced by the [admission
policy](#the-admission-policy):

- Every write is a JSON Patch that tests every field it depends on.
- The floor record is only ever raised: its issued counter, generation and applied
  log position never go down.
- The initialised marker and the tombstone are created exclusively (an existing one
  is never taken over) and never changed.
- None of them is ever deleted by the manager, also when a Provider is retired:
  retirement writes the log record, then creates the tombstone, then raises the
  floor record's applied position. A retired Provider is held for good. A few
  hundred bytes per retired Provider stay in the namespace.

## Acquiring an epoch

At the start of a term, and for a Provider created during the term, the leader
acquires one epoch per fencing Provider. Every step reads the Lease, the floor
record, the marker and the tombstone straight from the API server.

1. Read everything, and the Provider's authority log. A Provider without a marker
   goes through [initialisation](#initialisation) first.
2. The Lease must name this term (holder and nonce), and the Lease, the floor record
   and the manager must agree on the generation. The Lease must carry the
   Provider's epoch annotation: it is written as `0` (with holder and nonce tests)
   once the floor record exists, before any reservation, so a missing annotation
   tells a lost Lease (some counter was reserved: held `authority_state_missing`)
   from one not yet written (none was: write it). The floor record's issued
   counter must also cover every counter the log reserved up to its applied
   position (otherwise held `authority_state_mismatch`).
3. Compare the log's newest record with the floor record's applied position. Equal:
   go on. Exactly one record ahead and re-appliable (written by this install: a
   reservation at the current generation, or a retirement): apply it to the floor record (and, for a
   retirement, create the tombstone), then start again. Anything else: held.
4. The next counter is one above the larger of the Lease epoch and the floor
   record. A counter that would reach the next generation's region (generation g
   issues counters below (g + 1) × 2^40) is refused: held `region_exhausted`.
5. Write the reservation to the log, at the position after its newest record (a
   create-if-absent; losing it starts again).
6. Raise the floor record to the counter. If its test fails, re-read the Lease:
   still this term, start again (the reservation is absorbed in step 3); otherwise
   the counter is abandoned and the next leader absorbs it.
7. Commit the counter on the Lease, testing the holder, the nonce, the generation
   and the epoch read (the `0` placeholder on the first commit). A failed test while
   the Lease still names this term is retried; otherwise the counter is abandoned.
   Because the annotation already exists, an interruption anywhere between step 5
   and here (a crash, a failed test, an API error, the term ending) leaves the
   Provider acquirable by the same or the next term, never held.
8. The term's epoch for the Provider is that counter with a fresh 16-byte holder.

Later evaluations in the same term reuse the epoch while the Lease still carries
it, but every evaluation still reads the objects and the log afresh.

### Initialisation

A Provider without an initialised marker:

- **Empty log:** write the genesis record, create the marker (exclusively), create
  the floor record one above the Lease's epoch, write the `0` placeholder on the
  Lease, then acquire. The first epoch is 2.
- **Only this install's genesis in the log** (a crash after the genesis): create the
  marker and continue. Likewise a marker with only the genesis behind it and no
  floor record (a crash after the marker) resumes.
- **Anything else** (reservations, a retirement, another install's records): held
  `eal_ahead_uninitialised`, never re-initialised. This is what an etcd restore to
  before the Provider's genesis, or a reinstall that lost the namespace, looks like.
  Only a restore ceremony (not implemented yet) brings the Provider back.

## Held Providers

A held Provider has no epoch for the term, and nothing may be signed for it. Held
is computed from the objects, the log and the configuration on every evaluation;
it is never stored (a stored flag would be restored with etcd). Reasons:

| Reason | Meaning |
|--------|---------|
| `operator_hold` | the manager runs with `--dev-authority-hold` |
| `not_leader` | this manager holds no current term (or its term may have ended by the term-local guard, or it was deposed during acquisition) |
| `authority_policy_missing` | the admission policy or its binding is missing or not as expected |
| `authority_unreadable` | an authority object could not be read, or acquisition did not settle in eight attempts |
| `authority_state_missing` | the marker exists but the floor record is gone; or a counter was reserved but the Lease carries no epoch annotation for the Provider (the Lease was deleted and re-created); or the Lease carries epochs but no generation |
| `authority_state_mismatch` | the marker names another install or Provider; a floor record exists without a marker; the generations disagree; the floor record's issued counter is below a counter the log reserved up to its applied position; a malformed counter |
| `retired` | the Provider has a retirement tombstone |
| `eal_unconfigured` | no external authority log is configured, or its store does not qualify ([fencing-authority-log.md](fencing-authority-log.md#qualification)) |
| `eal_unreadable` | the log cannot be read or written |
| `eal_jammed` | the log holds something no legitimate writer leaves (a delete marker, a second version, a gap, a record that does not verify or chain, a record written with too short a retention) |
| `eal_ahead` | the log is ahead of the floor record by more than one re-appliable record (for example after an etcd restore) |
| `eal_behind` | the log is behind the floor record |
| `eal_ahead_uninitialised` | no marker, but the log has history other than this install's genesis |
| `region_exhausted` | the next counter would reach the next generation's region |

A held Provider is evaluated again within a minute; one that is not held, every ten
minutes and on every reconcile.

## Provider status

`Provider.status.fencing` (optional, additive, in `v1beta1`) is the manager's last
report for a fencing Provider. The manager never reads it back to decide anything,
and it holds no secret.

| Field | Meaning |
|-------|---------|
| `heldReason` | why the Provider is held (a reason from the table above); empty when it is not |
| `epoch` | the epoch counter committed for the Provider in the current term; 0 while held |
| `authorityGeneration` | the install's authority generation |
| `ealConfigured` | whether an external authority log is configured |
| `ealObjectLock`, `revocationsUnlogged` | the store's retention mode and the queued revocations ([fencing-authority-log.md](fencing-authority-log.md#provider-status)) |
| `custodyMode`, `issuerRecord` | not populated in this release |

The condition `FencingAuthorityHeld` carries the same: `True` with the reason in
CamelCase (for example `EALUnconfigured`, `EALAheadUninitialised`, `NotLeader`) and
the detail as its message while held, `False` with reason `EpochCommitted` otherwise.

```console
$ kubectl get provider ch -o jsonpath='{.status.fencing}{"\n"}'
{"authorityGeneration":1,"ealConfigured":false,"heldReason":"eal_unconfigured"}
```

## The admission policy

`ValidatingAdmissionPolicy` `virtrigaud-authority-objects` and its binding of the
same name (`failurePolicy: Fail`, binding `Deny`, no narrowing). It matches by name,
never by label: the election Lease, and ConfigMaps whose names start with
`virtrigaud-authority-floor-`, `virtrigaud-authority-init-`,
`virtrigaud-authority-retired-` or `virtrigaud-authority-issuer-g` (the issuer
certificates, see [fencing-authority-issuer.md](fencing-authority-issuer.md)), in the
manager namespace only. It applies to every
identity, administrators included:

| Operation | Rule |
|-----------|------|
| CREATE | only the manager's ServiceAccount (no one can squat a marker or plant a floor record before the manager); an issuer certificate ConfigMap only by a member of the ceremony group (`--dev-fencing-ceremony-group`, chart value `experimental.fencing.ceremonyGroup`, default `virtrigaud-ceremony`) whose user name is not a system identity, never by the manager, and only with the `fencing.virtrigaud.io/request-uid` and `fencing.virtrigaud.io/spec-digest` annotations |
| UPDATE | only the manager's ServiceAccount; and for everyone, a floor record's issued counter, generation and applied position, and every epoch and the generation on the Lease, may only rise; a marker, tombstone or issuer certificate never changes |
| DELETE | nobody, unless the namespace is being deleted (`Terminating`), so that deleting the namespace is not wedged |

The manager checks the installed policy and binding on every evaluation and holds
every fencing Provider (`authority_policy_missing`) while they are missing or differ
from what it expects for its own identity, which it learns from a
`SelfSubjectReview`, and for its ceremony group. Anyone who can change admission policies (cluster
administrators) can still remove it; the manager then holds, but cannot stop the
removal.

Check it:

```console
$ kubectl get validatingadmissionpolicy,validatingadmissionpolicybinding virtrigaud-authority-objects
$ kubectl -n virtrigaud-system delete configmap virtrigaud-authority-floor-<uid>
The configmaps "virtrigaud-authority-floor-<uid>" is invalid: : ValidatingAdmissionPolicy 'virtrigaud-authority-objects' with binding 'virtrigaud-authority-objects' denied request: fencing authority objects are never deleted while their namespace is live
```

## RBAC

With `experimental.fencing.enabled`, the chart grants the manager, in the release
namespace:

| Resource | Verbs | Limited to |
|----------|-------|------------|
| `leases` | `create` | (create cannot be limited by name) |
| `leases` | `get`, `update`, `patch` | the election Lease, by name |
| `configmaps` | `get`, `create`, `patch` | the release namespace (the names carry Provider uids) |
| `events` | `create`, `patch` | the release namespace (leader-election events) |

and, cluster-wide, `get` on `validatingadmissionpolicies` and
`validatingadmissionpolicybindings` named `virtrigaud-authority-objects`. It then does
not render the cluster-wide Lease rule (`create`, `get`, `list`, `update` on every
Lease) of the manager's role. There is no `delete` on Leases or ConfigMaps, no
`list` and no `watch`: the authority objects are only read one by one, uncached.

The same value also renders the fencing recovery request CRDs, their admission policy
and the manager's grants to evaluate them: see
[Fencing recovery requests](fencing-recovery-requests.md#rbac).

With default values the chart's RBAC is unchanged. The kustomize leader-election
Role (`config/rbac/leader_election_role.yaml`) no longer grants `delete` on Leases or
ConfigMaps, in every build: client-go's Lease lock never deletes, and nothing else
of the manager uses that Role's ConfigMap grant, so release leader election is not
affected.

## Uninstalling and reinstalling

- **`helm uninstall`** leaves the Lease and the authority ConfigMaps in place: the
  chart does not own them. The admission policy and its binding are removed with
  the release, so from then on **the leftover objects are unprotected**: anyone
  with write access to ConfigMaps or Leases in the namespace can change or delete
  them. Delete them afterwards if you mean to start over, or keep the namespace
  locked down until you reinstall.
- **Deleting the manager namespace** deletes everything in it: the policy allows
  deletes once the namespace is `Terminating`.
- **The external authority log is never touched** by either: it is write-once
  storage.
- **Reinstalling with the same install id while the log has history** (the
  namespace, and with it the markers, were lost): every fencing Provider is held
  `eal_ahead_uninitialised` and is never silently re-initialised. A restore ceremony
  brings them back (not implemented yet).
- **Reinstalling with a new install id** (a new signer): the log is kept per
  Provider uid, so a surviving Provider's log still holds the old install's
  history, and the Provider is held `eal_ahead_uninitialised` like any other
  reinstall (a restore ceremony brings it back). Hosts enrolled under the old
  install refuse the new one and must be re-enrolled.
- **A Provider deleted and re-created** has a new uid, hence new authority objects
  and a fresh log.

### The Lease-deletion window

While the admission policy is in place nobody can delete the Lease. Without it
(after `helm uninstall`, or if an administrator removes the policy), deleting the
Lease opens a window: the next candidate creates a new Lease with a new nonce and
leads, and a manager that still believes it leads keeps doing so until its next
renew fails (at most the renew deadline, and its term-local guard stops its
authority writes sooner). No counter is issued twice in that window: the floor
records and the log still bound every new counter. But every fencing Provider that
ever reserved a counter is then held `authority_state_missing`, because the new
Lease has lost its epoch annotations, and stays held until a restore ceremony.

## How it is tested

- `internal/fencing` (envtest): the lock (renews never name an epoch, stale writers
  refused, release rotates the nonce, a Lease left by a manager without fencing is
  taken over, the term-local guard); acquisition (first acquisition, increasing
  counters across terms, floor record first, a failed floor raise when still the
  leader and when deposed, a deposed commit, absorbing exactly one reservation, a
  restore behind the log, a restore to before genesis, crashes after the genesis and
  after the marker, a squatted marker, the region guard, a lost Lease epoch,
  retirement and its absorption, every hold reason); the admission policy against
  the API server, as a tenant, an administrator and the manager, including the
  manager's own lock and acquisition and a namespace deletion; the policy check; the
  chart render compared with the policy the manager checks for; a controller-runtime
  manager electing through the lock and releasing on cancel.
- `TestElection_MultiProcess` (development builds): three or four manager processes
  elect with client-go's leader elector against envtest; each round kills the
  leader, pauses it past its lease and resumes it, stops a leader after the
  reservation, after the floor record and after the commit and kills it there, and
  stops one gracefully. Every committed counter must be unique, increasing and
  reserved by the committing term, every use of an epoch is reported and the
  epochs of different terms must never be in use at the same time, the Lease
  epochs must never go down, no renew may name an epoch, and with the policy
  installed the Lease cannot be deleted.
  `VIRTRIGAUD_FENCING_ELECTION_ROUNDS` sets the number of rounds (default 2).
- A fresh Provider interrupted at every step of its first acquisition (after the
  genesis, before and after the marker, after the reservation, after the floor
  record, after the first commit), resumed by the same term and by the next one;
  a failed first floor raise while still the leader; the term ending before the
  first commit; a floor record below the log; a record of another install or
  generation one position ahead; a lost response to the taking write.
- Mutation guards (`internal/fencing/mutation_guard.go`), run by
  `hack/agent-mutation.sh` (needs `KUBEBUILDER_ASSETS`): each of the fifteen must
  make a test fail when switched off.

## Limits

- Without a qualified external authority log every fencing Provider is held
  `eal_unconfigured`; the object-store backend is described in
  [fencing-authority-log.md](fencing-authority-log.md).
- The epoch is what the manager's grants to hosts in fencing mode carry, and what the
  agents activate: see [Fencing activation](fencing-activation.md). Without a
  qualified log, no host is activated outside tests.
- No restore ceremony: a Provider held by `eal_ahead`, `eal_behind`,
  `eal_ahead_uninitialised`, `authority_state_missing` or `authority_state_mismatch`
  stays held. Recovery requests can be filed and approved
  ([Fencing recovery requests](fencing-recovery-requests.md)), but nothing carries
  them out yet.
- Retirement exists as an operation of the authority but nothing calls it yet:
  deleting a fencing Provider does not retire it.
- The ceiling of about 3,000 fencing Providers per install (the Lease size limit).
