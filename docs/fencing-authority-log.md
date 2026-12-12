# External authority log (fencing authority, development builds only)

> **Development builds only.** Everything on this page exists only in a manager
> built with the `virtrigaud_dev` build tag and started with
> `--dev-fencing-authority` and `--dev-authority-log-s3-bucket`. A release manager
> refuses every `--dev-authority-log-*` flag at startup, and the chart renders none of
> it unless `experimental.fencing.authorityLog.enabled` is set together with
> `experimental.fencing.enabled` and `experimental.authorityCustody.enabled`.

The [fencing authority](fencing-authority.md) keeps each fencing Provider's epoch
counter in etcd. An etcd restore can take that counter back, and a manager that
trusted it would hand the same counter to a second leadership term. The **external
authority log** is the record that etcd cannot take back: a per-Provider, append-only,
hash-chained log of signed authority records, kept in an object store with object
lock, outside etcd's failure domain. A new counter is written to the log before etcd,
so a restore leaves the log ahead of etcd, and the Provider is held instead of
reusing a counter.

Until a qualified log is configured, every fencing Provider stays held with
`eal_unconfigured`. This page covers the backend, how a store qualifies, how the
manager reads and writes the log, how it behaves when the store is unavailable, how
revocations are recorded, configuration, and what is not implemented yet.

## Contents

- [Enabling it](#enabling-it)
- [What the store must provide](#what-the-store-must-provide)
- [Qualification](#qualification)
- [Records](#records)
- [Reads](#reads)
- [Writes and retention](#writes-and-retention)
- [Checkpoints](#checkpoints)
- [Incarnations and generation advances](#incarnations-and-generation-advances)
- [Generation batches](#generation-batches)
- [Jams](#jams)
- [Outages](#outages)
- [Revocations](#revocations)
- [Host-reported log positions](#host-reported-log-positions)
- [Provider status](#provider-status)
- [Credentials and store permissions](#credentials-and-store-permissions)
- [What never leaves the manager](#what-never-leaves-the-manager)
- [How it is tested](#how-it-is-tested)
- [Not implemented yet](#not-implemented-yet)

## Enabling it

Manager flags (all refused by a release build, and all refused without
`--dev-fencing-authority`):

| Flag | Default | Meaning |
|---|---|---|
| `--dev-authority-log-s3-bucket` | (none) | The bucket. Setting it configures the log. |
| `--dev-authority-log-s3-endpoint` | AWS | `https://host[:port]`; `http://` only for a development store; no path. |
| `--dev-authority-log-s3-region` | `us-east-1` | The bucket's region. |
| `--dev-authority-log-s3-path-style` | `false` | Path-style addressing (most stores other than AWS). |
| `--dev-authority-log-prefix` | `virtrigaud-authority-log` | Key prefix of the install's logs, without a leading or trailing slash. |
| `--dev-authority-log-credentials-dir` | (none) | A directory holding the files `accessKeyID` and `secretAccessKey` (a Secret volume). Empty: the workload's identity. |
| `--dev-authority-log-retention` | `17568h` (two years) | COMPLIANCE retention each record is written with; at least `8784h` (a year and a day). Reads check every record against that minimum, not against this value, so raising it (or a rolling upgrade where managers carry different values) never jams a log. |

The manager also needs the operation signer whose authority generation issuer signs
the records: the development signer key file or the custody sidecar
([authority-custody.md](authority-custody.md)).

With the chart:

```yaml
experimental:
  fencing:
    enabled: true
    developmentBuild: true
    authorityLog:
      enabled: true
      bucket: virtrigaud-authority-log
      endpoint: https://s3.example.internal:9000
      pathStyle: true
      # Optional: a Secret in the release namespace with keys accessKeyID and
      # secretAccessKey, mounted into the manager container only.
      credentialsSecret: authority-log-credentials
  authorityCustody:
    enabled: true
    developmentBuild: true
    # ... see docs/authority-custody.md
```

`authorityLog.enabled` starts the manager with `--dev-fencing-authority` and the log
flags. Rendering fails without `fencing.enabled` (the authority objects' RBAC and
admission policy) or `authorityCustody.enabled` (the signer), on a bucket name that is
not an S3 bucket name, a prefix with a leading or trailing slash, an endpoint with a
path, or a credentials Secret that is one of the custody Secrets.

At startup the manager builds the store client, runs the
[qualification](#qualification) once and logs whether the store qualified (never the
endpoint, the bucket, the prefix or the credentials). A store that does not qualify
does not stop the manager: every fencing Provider stays held, and the log qualifies
again on later evaluations, after a back-off that starts at a minute and doubles up to
an hour (each attempt writes a locked probe object, so a failing store does not collect
one per evaluation).

## What the store must provide

The store is an S3-compatible bucket. The log needs seven properties from it:

| Property | Why |
|---|---|
| Atomic create-if-absent (`PUT` with `If-None-Match: *`) | Two terms that try to write the same position: exactly one wins, the other re-reads. |
| COMPLIANCE retention per object version, set at the write | Nobody, the bucket owner included, can delete a record before its retention ends. |
| Extend-only retention | The manager extends the retention of the records it still reads; a shortening must be refused by the store. |
| Versioning | A write never overwrites; a delete leaves a delete marker the manager can see. |
| Read-after-write for new keys | A record just written is read back at once. |
| A version listing that shows delete markers | Delete markers and second versions are anomalies the manager must see. |
| A readable lifecycle configuration | An expiring rule over the log would remove records; the manager must see it. |

AWS S3 supports all of them. MinIO, Ceph RGW and on-premises appliances must be
qualified with the [testbed script](#how-it-is-tested) before they are relied on.

## Qualification

The manager qualifies the store at startup and refuses to leave held mode on a store
that fails any check. Configuration checks (read again every ten minutes):

1. object lock is enabled on the bucket;
2. the bucket's default retention, if any, is not GOVERNANCE;
3. versioning is `Enabled`;
4. no enabled lifecycle rule can expire, transition or remove anything under the
   prefix (expiration, non-current version expiration, delete-marker expiration,
   all-versions expiration, transitions; a rule filtered by tags or sizes is taken to
   match).

Behaviour checks, on one small probe object written under
`<prefix>/<install id>/qualification/` with one day of COMPLIANCE retention:

5. a conditional create of a fresh key succeeds, and a second one of the same key is
   refused;
6. the new key reads back at once (`HEAD` and `GET`), with the bytes written;
7. the version carries COMPLIANCE retention at least until the time asked for;
8. the version listing names the version exactly once, with a real version id;
9. a request to shorten the retention is refused by the store;
10. an extension succeeds and reads back.

A failure of any check holds every fencing Provider with `eal_unconfigured`; a store
that cannot be reached holds them with `eal_unreadable`. Delete-marker visibility
cannot be probed without a delete permission the manager must not have: every read
checks for delete markers instead (see [Reads](#reads)), and the testbed script probes
it with an administrator credential.

## Records

Each record is one object, at

```
<prefix>/<install id hex>/<provider uid>/inc-<20-digit incarnation>/<20-digit seq>
```

Zero padding makes key order position order. The incarnation is the authority
generation the incarnation of the log began at: the first incarnation starts with the
genesis, a later one with a restore record (see
[Incarnations and generation advances](#incarnations-and-generation-advances)).

The object's content is a `SignedBlob` (the exact bytes, never re-encoded on read)
carrying:

- `body`: the deterministic protobuf encoding of a `provider.v1.EALRecord`
  (`proto/provider/v1/authority.proto`): record version 1, the install id, the
  Provider uid, the position, the SHA-256 digest of the previous record's body (empty
  only for a genesis), the kind, the authority generation, the term nonce, the host
  and enrolment of a revocation, the counter of a reservation, the checkpoint payload,
  and `written_at` (informational; nothing is decided on it);
- `signature`: ECDSA P-256 over SHA-256 of the signature input, low-S;
- `signer_certificate`: the certificate of the authority generation's issuer;
- `body_type`: `provider.v1.EALRecord`.

The signature input frames the body exactly as a host-signed message is framed, with
the 30 bytes `virtrigaud.authority-signed.v1` and a zero byte in place of the host
domain separator, so a host signature can never be read as an authority signature or
the reverse.

**Signer.** Records are signed by the authority generation's issuer key in its
record role: the development signer signs in process; with custody, the sidecar
signs through `POST /v1/authority-records` and signs only an input that is the frame
of a well-formed record of its install and the named generation (see
[authority-custody.md](authority-custody.md)). The manager checks the sidecar's
answer before it uses it.

**Kinds this manager writes:** `genesis`, `reserve`, `checkpoint`, `revoke_host`,
`retire_provider`, and, for [fencing recovery requests](fencing-recovery-requests.md),
`request_consumed` (a request's uid, spec digest and approver list, the requester
first; a record naming fewer than two distinct people, or one person twice, does not
verify) and `recovery_policy` (the recovery request policy's objects by uid and
generation, and when it took force). The building blocks of the restore ceremony add
`generation_advance`, `issuer_certified` and the restore record (kind `ceremony`) that
opens an incarnation. The host actions of approved recovery requests add `host_action`
(one host's part of a quarantine, fence, jump approval or re-enrolment: the action, the
host and the enrolment it held, the request's uid and spec digest, and only the fields
the action uses: the store for a quarantine and a jump approval, the target counter for
a jump approval, the fence's counter floor for a fence), written after the
request's `request_consumed` and before anything is done for the host. A fence also
has one Provider-level `host_action` record, with no host and no enrolment, written
before its forced acquisition and naming its counter floor; every request ends with a
Provider-level finished record naming its outcome. A re-enrolment's per-host record
names the exact re-key request value. It reads any
other defined kind as history it cannot absorb.

**Strict parsing:** every kind-specific field only on its kind: a counter only on a
reservation, a request uid, spec digest or approver list only on a consumed request
or a restore record (a request uid and spec digest, never an approver list, on a host
action record), and each payload (checkpoint, recovery policy, generation advance,
issuer certification, restore, host action) on its own kind and required there.

**Verification on every read:** the `SignedBlob` has no unknown field and the record
body type; the signer certificate is a path-length-0 CA naming this install's
authority (its trust domain and install id) and is signed by the authority anchor;
the signature verifies; the body
decodes strictly (no unknown field) as a record of this install whose authority
generation is the signer's; the record sits at its own position, names this
Provider, and chains to the record before it. Validity periods are not checked: a
record outlives the certificate of the key that signed it.

## Reads

Every evaluation of a fencing Provider reads its log:

- one version-aware listing of every object version from the newest checkpoint on
  (the manager remembers where the newest checkpoint is; a fresh manager lists the
  Provider's prefix once);
- the versions are read and verified newest first, back to the newest checkpoint, or
  to the genesis when there is none;
- from that point on, any delete marker, any second version of a key, any gap, any
  record written with less than the minimum COMPLIANCE retention (8784h;
  `retain-until − LastModified`, measured at the write, not as the time left), any
  object that is not a record, or any record that does not verify jams the log
  (`eal_jammed`). Records before the newest checkpoint may expire; a gap there is not
  an anomaly;
- generations only rise along the log, and only at two places: a `generation_advance`
  record, which must raise the generation, and the first record of a new incarnation,
  whose generation is its incarnation and must exceed every generation before it. No
  record is of a generation below its incarnation, any other record carries the
  generation in force, and a checkpoint never summarises a newer generation than it is
  signed at. A retired generation's issuer key, which can still sign, therefore cannot
  write a record the log accepts;
- the newest checkpoint's content is verified once (and remembered) against the
  records before it, back to the previous checkpoint or the genesis, while they are
  still listed: its highest counter, highest generation, revoked enrolments and
  retirement must be what those records summarise to, and they must chain. A
  checkpoint that does not is a jam. A checkpoint whose earlier records have expired
  cannot be verified any more; the authority trusts it only as one it applied itself:
  its digest is the one the floor record keeps (`ealCheckpointDigest`, written with the
  applied position whenever the authority writes or absorbs a verified checkpoint), or,
  for a floor record written before that key existed, it lies at or before the floor
  record's applied position. Any other unverifiable checkpoint is a jam, and stays one
  after the records it misrepresents expire (a forged checkpoint cannot heal by
  waiting). A checkpoint is absorbed one position ahead only when its content was
  verified.

The minio-go client does not report the delete-marker header of a `404` answer to a
`HEAD`; the store client tells a key whose current version is a delete marker from an
absent key by listing the key's versions.

## Writes and retention

A record is appended by conditional create at the position after the head, with
COMPLIANCE retention until now plus the configured retention plus one day (so a store
clock somewhat ahead of the manager's still reads it as written with the full
period), and a `Content-MD5` checksum (object lock requires one). The record an append
returns has no store time (an S3 `PUT` answers none); the next read fills it in, and it
only schedules checkpoints. A lost conditional
create (`412`) means another writer took the position: the caller re-reads and starts
its step again.

The retention of the newest checkpoint and of every record after it is extended,
extend-only (a shorter date is never asked for, and no governance bypass is ever
used), to the configured period plus one day from now, whenever its remaining
retention falls below half the configured period. Records before the newest checkpoint are left to
expire.

## Checkpoints

A checkpoint record summarises the log up to the record before it: that record's
position and digest, the highest counter reserved in this and every older
incarnation, the highest authority generation, every revoked enrolment id (16 bytes
each, ascending), whether the Provider was retired, the uid of every consumed recovery
request (ascending), the newest recovery policy, every issuer certification (one
per generation, ascending), and, for host actions, the counter floor of every fence and
the first per-host `host_action` record of each host of every request not finished
(ascending by request, then host), every finished request with its outcome, the
generation batch open at the checkpoint, if any, and every closed generation batch (its
open and its close, ascending by generation; see
[Generation batches](#generation-batches)). A
finished request's fence floor and per-host records are dropped: what is carried is
derived from the log alone, never from a clock. The finished requests themselves are
kept for good, as consumed request uids are (one uid and one outcome per host action
request): dropping them would need an age derived from the log, which checkpoints do
not carry yet. A consumed request therefore stays
consumed, the policy in force stays known, a fence is never acquired twice, and a host
is only ever acted on as its first record says, after the records before the
checkpoint expire. The manager writes one
once 1,024 records follow the newest checkpoint (or the genesis), or once a record is
stored at least 24 hours after it (both times on the store's clock, so a skewed
manager clock moves nothing). A checkpoint is written like any record: the log first,
then the floor record's applied position, so a crash between the two is absorbed by
the next evaluation. Reads, revocation checks and the floor record's checks all use
the newest checkpoint's summary for everything before it.

## Incarnations and generation advances

These are what the restore executor writes (see
[fencing-recovery-requests.md](fencing-recovery-requests.md#carrying-out-an-authority-restore)).

**A new incarnation g** (the installation's new authority generation after a restore)
is opened by two records, both signed by generation g's issuer:

- sequence 1, a restore record (kind `ceremony`, payload `AuthorityRestore`): the
  action (`authority_restore` or `site_restore`), the new counter floor (above every
  counter the log, the floor record and the Lease recorded, and at least g · 2^40, g's
  counter region), the old head it chains to (`prev_digest` is the digest of the
  previous incarnation's last record), whether that head was verified current, the
  excluded hosts, the digest of g's issuer certificate, and the approved request (uid,
  spec digest, approver list with the requester first);
- sequence 2, a checkpoint that carries the whole log forward: the revoked
  enrolments, the retirement flag, the consumed requests, the newest recovery policy,
  the certified issuers and the highest counter and generation of every incarnation.

The restore record is the commit point: a crash after it is resumed by writing the
checkpoint. A retired Provider is never reopened. Before it writes anything, a log that
reads must already record g's issuer certification with the digest the restore names,
and the request as consumed (with the same spec digest when a record after the newest
checkpoint still shows it; a checkpoint keeps the uid only). The executor records the
certification and the recovery policy in force in the same critical section as the
restore record when the log lacks them, so nothing can write a checkpoint that hides
them in between. A restore record itself counts as the consumption of its request and
as the certification of its generation's issuer: checkpoints carry both forward. After the restore
record it reads the log again; if a record was written into the old incarnation after
the old head meanwhile, it fails before the checkpoint. The counter floor must lie inside
g's counter region (at least g · 2^40 and below the end of the region); the caller must
also raise it above every verified host-reported high-water counter and every counter in
noncurrent versions of the log's objects.

**Reads across incarnations.** The head is the last record of the newest
incarnation. Because keys sort by incarnation, a record written into an old incarnation
after a newer one opened lands before the newer incarnation's records, where a read from
the newest checkpoint does not look. So every read also reads the newest incarnation's
restore record (once) and lists the old incarnation after the old head it names, and
every full listing checks every boundary it shows: any record there jams the log
(`eal_jammed`). A revocation found there is still effective: the jam carries its
enrolment id, and the authority treats it as revoked. Once the newest incarnation's
restore record has expired (it lies before the newest checkpoint, so its retention is no
longer extended), only full listings check that boundary. A read starts at the newest checkpoint, which after a restore is the new
incarnation's sequence 2; that checkpoint is verified against the previous
incarnation's newest checkpoint and every record after it, across the boundary. Before
the checkpoint exists, a read runs back across the boundary to the previous
incarnation's newest checkpoint. A read refuses (jams on) an incarnation opened by
anything but a genesis or a restore record, a genesis listed after older records, an
incarnation that does not start at sequence 1, a restore record that does not chain to
the previous incarnation's last record (for example because a record was written into
the old incarnation after the new one opened), a new incarnation not above the
generation already reached, and a restore record whose counter floor lies below the new
generation's region.

**A `generation_advance` record** (payload: the new generation g, the cause, the uid
of the cause's request, whether every restored head was verified current, and the
digest of g's issuer certificate) moves the generation of a Provider that was not
restored. It is signed by generation g's issuer (its record generation is g; an advance
signed at another generation, or naming another certificate than its signer's, does not
verify), so only an authority already holding g's issuer can write it; the log must
already certify that certificate for g, and it is appended at the head, the log first: the Lease and
the floor record are moved to g by the caller afterwards, and only then the applied
position. A crash between them leaves the log one record ahead; that record is
absorbed (by an evaluation or by the next history append) only once the Lease and the
floor record already carry generation g. Appending the same advance again returns it;
an advance to a generation the log already reached is refused.

**An `issuer_certified` record** keeps, outside etcd, the digest of an issuer
certificate the manager verified and the request (uid and spec digest) the
certification was made for (see
[fencing-authority-issuer.md](fencing-authority-issuer.md)). It is effect-free:
written log first, then the applied position, and absorbed after a crash like a
consumed request. A generation is certified by one certificate only; a second digest
for it is refused.

## Generation batches

A ceremony that moves the installation's generation for a batch of approved requests
(today: a clock-floor reset batch, see
[fencing-recovery-requests.md](fencing-recovery-requests.md#clock-floor-reset-batches))
brackets its records with two records in every fencing Provider's log:

- **`generation_batch_open`** (payload: the batch generation g, the cause
  `clock_floor_reset`, the batch's request uids in ascending order, and the lead request,
  whose issuer certification the batch uses). It is signed at the log's current
  generation, below g, and appended log first like a consumed request.
- **`generation_batch_close`** (payload: g, the cause, and the requests the batch carried
  out, a subset of the open record's). It is signed at g, after the batch's generation
  advance; or, for a batch **abandoned** before its advance (its certification failed or
  its lead request expired), at the log's generation below g with no request and
  `abandoned` set.

While a batch is open, the one place the authority appends (the append choke point)
refuses:

- every record at or above g except the batch's own: its generation advance (the open
  record's cause, naming the batch identifier `generation-batch-<g>` as its cause
  request, never one of the batch's requests: a host journals an advance's cause as
  executed, and each request's own reset must not find it there), the clock-floor reset
  records of its requests at g, and its close;
- a second `generation_batch_open`;
- a close that does not name the open batch, a close at g before the batch's advance, an
  abandon after it, and a close naming a request that the log consumed without the
  request's reset record after the open record;
- a clock-floor reset record outside a clock-floor reset batch.

The authority also refuses a grant key at or above an open batch's generation: the
custody signer asks it before it moves its grant key to a generation, before it runs at
one at start, and before every signature. A batch's generation is never used for a
later batch (a new batch lies above every batch generation the log records). The records
of an open batch are absorbed like a consumed request; a log that holds the batch's
advance and later records is held (`eal_ahead`) until the batch is closed and the Lease
and the floor record move to g.

**A clock-floor reset record** is a `ceremony` record with a `ClockFloorReset` payload,
written in the host's Provider's log at g, after the batch's generation advance and
before its close. The record's `host_id` and `enrolment_id` name the host enrolment;
its `request_uid`, `spec_digest` and approver list name the approved request (the
requester first, at least two distinct people); its payload carries the host's
16-byte RESET challenge nonce, the host's clock floor as the host reported it with that
challenge (the precondition floor), the new (reset) floor, below the precondition
floor, the generation floor (g - 1: the record's generation is the generation floor
plus one), the authenticated time sources the reset floor was taken from (lower-case
names joined by commas), and the digest of g's issuer certificate, which must be the
record's signer's. It counts as the consumption of its request. A request whose host's
challenge was gone before its RESET grant arrived gets another record, with a new
challenge, in the same batch. The manager reads a reset record back from the log
(`ObjectLog.ResetRecord`: the stored object, verified as a reset record of the batch's
generation at its position) and the host's RESET grant is minted from those exact bytes
(see [The reset at the host](fencing-recovery-requests.md#the-reset-at-the-host)).

A checkpoint carries an open batch forward (its `open_batch`), and a checkpoint whose
open batch is not the one the records before it leave open does not verify: the batch
stays open after the records before the checkpoint expire.

## Jams

Only a checkpoint, reservation, revocation, consumed request or recovery policy record
of the manager's own generation (and install) is absorbed one position ahead of the
floor record; anything else holds the Provider (`eal_ahead`).

A jam holds the Provider (`eal_jammed`) until an authority restore. The error says
where and why, and whether a valid record version lies masked at or after the anomaly
(for example a delete marker placed over a valid record, or a first version under a
second one). That classification is version-aware: it looks at every version of every
key from the anomaly on.

**Surveys.** The restore executor reads every fencing Provider's log with a survey: every
version of every object under the Provider's prefix, noncurrent versions included, is
opened, so that the highest generation and counter, every revoked enrolment and every
consumed request any valid version names are known even when a delete marker hides a
record. A log that a plain read jams is split into the records from its newest
checkpoint up to the last valid record, which verify like a plain read, and the
**tails** after them: the keys after the last valid record, and the records a deposed
writer left in an older incarnation after the head a newer incarnation chained to. A
log whose tail keys hold no valid version, current or noncurrent, is "jammed but
consistent" (no legitimate writer went past its own lost create); with its last valid
record at the floor record's applied position, it is restored without the margin. A
masked valid record makes the restore take the margin.

**The jam exit.** The new incarnation's restore record chains to the last valid record
and names the tails as **acknowledged tails** (an incarnation, the sequence number the
range follows, its last sequence number, exactly the sequence numbers of the keys found,
and the enrolment ids of the valid revocations found in them). From then on, every read
skips exactly those keys instead of jamming on them, and the checkpoint that follows the
restore record carries their revocations. A record written into the old incarnation at
any other key, a gap between acknowledged keys included, jams again.

**One generation per log.** Every append the authority makes goes through one check: a
record must carry the generation of the log's last record; only a generation advance or
a restore record (which opens a new incarnation) carries a higher one. During a restore
ceremony the authority stays at the old generation until the Lease moves, so a
revocation that lands in a log the ceremony already moved is queued in the floor record
and written at the new generation afterwards, never at the old one. A restore of a jammed log refuses when a tail key lies at or above the new
incarnation. The same acknowledgement ends a jam on an old incarnation's tail found
after an earlier restore.

## Outages

| Situation | Behaviour |
|---|---|
| The store cannot be read at an evaluation | held `eal_unreadable`; running VMs untouched |
| The store stops qualifying (lifecycle rule added, versioning suspended, object lock removed) | held `eal_unconfigured` at the next configuration read (at most ten minutes) |
| The record signer (custody sidecar) is unavailable | appends fail; acquisitions hold `eal_unreadable` |
| An append fails mid-acquisition | the Provider holds; the floor record and the Lease are not touched |
| A revocation during an outage | applied at once and queued (see [Revocations](#revocations)) |

The default is strict: an unreadable log holds the Provider. With
`--dev-authority-log-outage-grace` (at most 15 minutes, default 0; see
[fencing-activation.md](fencing-activation.md)), an evaluation may use the head the
current term last verified while the floor record's applied position still equals it.
While the grace stands in for the log, no epoch is acquired, no queued revocation is
appended and no checkpoint is written (each of those is an append, which would fail and
hold the Provider the grace keeps); they run at the first evaluation after the log is
back, queued revocations first.

## Revocations

Revoking a host enrolment removes trust, so it is never refused, and the durable fact
is the log's `revoke_host` record, keyed by the enrolment id. The Host's
`spec.revoked` is only the request: reverting it does not un-revoke.

**Who calls it.** In a manager started with the fencing authority, the Host controller
records the revocation of a fencing Provider's host (`spec.revoked` set on a Host with a
current enrolment) through the authority, and supplies the effect: the Host's enrolment
is retired by id and its pins removed (the same as a local revocation), saved by the
effect itself. The authority applies that effect again when it absorbs a revocation
record. Revocations of other Provider types stay local.

**Write order:** the log record, then the effect (retire the enrolment by id, drop its
pins, close its connections; idempotent), then the floor record's applied position. A
crash after the record or after the effect leaves the log one record ahead, and the
next evaluation absorbs it by applying the effect again before it raises the floor
record. A manager configured without a revocation effect (no Host controller, for
example without per-host agent enrolment) does not absorb a revocation record; it holds
the Provider (`eal_ahead`).

**During an outage** (the log cannot be read or written, or is not at the floor
record's position): the effect is applied at once, and the revocation is queued in
the floor record (`pendingRevocations`, written with a server-side test). Each queued
revocation is recorded as a Warning Event on the Host (`RevocationQueued`, naming the
enrolment; a copy outside etcd), the Host controller tries again every 30 seconds, and the
Provider reports `RevocationNotLogged=True` and
`status.fencing.revocationsUnlogged` (an alarm, not a hold). When the log is back, the
queue is appended before any other record of the Provider: each queued revocation is
appended, its effect applied again, and the floor record raised and the entry dropped
in one write.

**A revocation is never dropped.** The effect that retires an enrolment also adds its
id to the Host's "retired, not yet logged" list (in the pins Secret, in the same
write), and so does a revoked Host's unpinned record retired locally. The Host
controller asks the authority to record every id on that list, 30 seconds after the
last attempt and doubling up to 10 minutes, and drops an id only when the outcome says
the log holds it, already held it, or queues it. So a revocation whose record the
authority could not write (it held no term, the Provider had no floor record yet, its
retries ran out, a floor write failed after the record, or the manager crashed between
the fail-safe effect and the queue write) is recorded once that is possible. An id
still unrecorded after a day raises a `RevocationNotRecorded` Warning Event on the Host,
repeated at most daily.

**Stated residual:** an etcd restore taken during an outage crosses no log record (the
queued revocation was never appended), so it can go undetected and lose the queued
revocation and its effect. After every etcd restore, re-check the revocations
requested since the snapshot from the API audit log and the Warning Events, and apply
them again.

The authority also answers "is this enrolment revoked?" from the log's records, the
newest checkpoint's revoked set and the queue. It fails closed: an unreadable log is an
error, and so is a log whose head is behind the floor record's applied position (a
listing that lags a write could miss a revocation). What each evaluation remembers as
revoked comes only from a read that caught up with the floor record. The certificate request controller asks it before it pins a fencing-mode record
(an unreadable log defers the pin; a revoked enrolment is refused). And every
evaluation remembers which enrolments the log revokes: the Host controller removes the
pins of a current enrolment the log revokes, whatever the Host's spec says (for example
after an etcd restore brought them back), with the Warning Event
`AgentRevokedInAuthorityLog`.

## Host-reported log positions

A host keeps the highest log position it accepted and the exact manager-signed grant
that set it. When a host reports a position beyond the log's head: if that grant
verifies as one this manager's authority signed and names that position, the log
(with etcd) was taken back, and the Provider is held
(`eal_behind_host_position`); a bare claim, or a grant that does not verify or names
another position, quarantines only that host. One compromised host cannot hold a whole
Provider.

The activation driver judges the position each activation answer (and each version 3
attestation answer) reports, against the log head the term last verified. The grant is
authenticated under the manager's operation-grant anchor at its own `issued_at` (the
evidence may be read long after the grant key expired; the signature binds the time),
and must be a version 3 ACTIVATE, ATTEST or ADMIN grant of this install for that
Provider and host naming exactly the reported position. A proved position is kept in
the manager process: every evaluation of the Provider holds it while its head is below
that position. A quarantined host gets nothing at grant version 3 under its current
enrolment (until it is enrolled again). Neither is persisted: after a manager restart
the host reports its position again at its next activation.

Two bounds keep a leaked grant key from holding Providers at will. A position in
another incarnation than the head's cannot be compared (a grant names its authority
generation, which is the incarnation only while generations never advance; the
mapping must carry the incarnation before generation advances land), and a position
more than 4096 records beyond the head (`MaxProvenPositionAhead`) is not a plausible
restore: either only quarantines the host. **Recovery** for a Provider held
`eal_behind_host_position`: check the host's reported position against the log (the
log was taken back, or the host holds a grant it should not), resolve with the restore
ceremony once it exists, or quarantine the host (revoke and re-enrol it) and restart the
manager, which forgets proofs kept in memory.

## Provider status

`status.fencing` of a fencing Provider:

| Field | Meaning |
|---|---|
| `ealConfigured` | a log is configured |
| `ealObjectLock` | the retention mode the store applied when it last qualified (`COMPLIANCE`); empty while it does not qualify |
| `revocationsUnlogged` | revocations queued during an outage |
| `heldReason` | for example `eal_unconfigured`, `eal_unreadable`, `eal_jammed`, `eal_ahead` |

Conditions: `FencingAuthorityHeld` (as before), `RevocationNotLogged` (`True` with
reason `RevocationsQueued` while revocations are queued), and, with a log configured,
`AuthorityLogStaticCredentials` (`True`, reason `StaticCredentials`, while the store
is reached with static credentials).

## Credentials and store permissions

Use the workload's identity where the store supports it: a projected web identity
token (`AWS_WEB_IDENTITY_TOKEN_FILE` and `AWS_ROLE_ARN`), exchanged with AWS STS. A
store outside AWS (MinIO, Ceph RGW, an appliance) needs static credentials in this
release. Without one the manager
refuses to build the store client: it never falls back to the node's instance role
(IMDS), which every pod on the node shares. Static credentials
(`--dev-authority-log-credentials-dir`, chart `credentialsSecret`) are a development
convenience: the Secret is mounted into the manager container only (mode `0400`), its
values are never logged, and both the startup log and every fencing Provider's
`AuthorityLogStaticCredentials` condition say static credentials are in use. Whether release builds may use static credentials is an open
question for stores that do not support workload identity.

The manager's store identity needs only:

- allow: `PutObject` (with the object-lock headers), `GetObject`, `GetObjectVersion`,
  `ListBucket`, `ListBucketVersions`, `GetObjectRetention`, `PutObjectRetention`
  (extend-only), `GetBucketObjectLockConfiguration`, `GetBucketVersioning`,
  `GetBucketLifecycleConfiguration`;
- deny: every delete, `BypassGovernanceRetention`, `PutBucketVersioning`,
  `PutBucketLifecycleConfiguration`, `PutBucketObjectLockConfiguration` and bucket
  policy changes.

On a self-hosted store, COMPLIANCE expiry follows the store's own clock: an appliance
administrator who moves that clock forward expires locks. The retention extension
narrows this; an assessed WORM appliance closes it for a regulated deployment.

## What never leaves the manager

No record carries a user name, a key, a token, request bytes or user data: records
carry ids, digests, counters and positions. Errors, logs, status and events never name
the store's endpoint, the bucket or the key prefix (the store client redacts them with
the storage redaction helpers) and never carry credentials.

## How it is tested

Without a network or containers:

- `internal/storage/s3lockfake`: an in-process S3 server with versioning, object lock
  (COMPLIANCE and GOVERNANCE), conditional create, retention reads and extensions,
  delete markers, version listings with paging, and object-lock, versioning and
  lifecycle configurations, on its own clock, with a switch that breaks each property
  the log relies on;
- the store contract, each qualification check (one broken property each), the record
  codec and verification, version-aware reads, checkpoints, retention extension, jam
  classification, redaction;
- the authority on the API server (envtest) with the log on the fake: acquisition,
  holds for each failure, checkpoints written and absorbed, revocation crash points,
  revocation during an outage and the queue drained first, revocations kept by a
  checkpoint, host positions;
- `TestFencingLogProtocolModel`: random runs of manager terms with outages, crashes at
  every acquisition and revocation step, revocations during outages and etcd restores
  of the floor record; properties: no counter handed to two terms, a monotone floor
  record, the effect before the applied position, the queue first, no jam, and, at the
  end, every revocation in the log and a Provider not held (except after a restore);
- named mutation guards for every single-check rule, killed by these tests
  (`hack/agent-mutation.sh`);
- release builds refuse the flags (a startup test in both builds).

On a real store: `hack/authority-log-testbed.sh` qualifies a disposable MinIO (or an
appliance) in a testbed virtual machine, runs the log on it, places a delete marker
and an expiring lifecycle rule with an administrator credential and checks that the
log notices both. It writes WORM objects that cannot be deleted before their retention
ends, so it refuses to run outside a virtual machine, without an explicit confirmation
variable, or against a host not on an operator-written allow-list. **It has not been
run yet**: no real object-lock store has been qualified.

## Not implemented yet

- A restore of a Provider whose log is behind its floor record (`eal_behind`) or whose
  newest checkpoint cannot be verified and was never applied: both are refused.
- A record written into an old incarnation after an acknowledged range is found only
  by full listings (a read from the newest checkpoint lists only the newest
  incarnation's boundary).
- Judging the positions in hosts' heartbeat answers (`HostAnswer.fencing`): only
  activation and version 3 attestation answers are judged.
- Rotating the authority anchor: records are verified against the configured anchor,
  so a new anchor would jam every log written under the old one. Anchor rotation is
  tracked with the ceremony work.
- Key-rotation ceremony payloads, enrolment and
  pin-change records.
- Google Cloud Storage and Azure Blob backends; a transparency-log notary.
- A decision on static credentials for release builds.
- Qualification of MinIO, Ceph RGW or any appliance on real hardware.
