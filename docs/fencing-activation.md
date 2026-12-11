# Fencing activation (manager side, development builds only)

> **Development builds only.** Everything here exists only in binaries built with
> `-tags virtrigaud_dev` and runs only in a manager started with
> `--dev-fencing-authority` ([Fencing authority](fencing-authority.md)). A release
> build mints no grant version 3, verifies no fencing field in an answer, draws no
> fencing-mode enrolment record and routes no `Activate` or `TimeSync`.

This page describes how the manager drives hosts enrolled in fencing mode: how their
enrolment records get a fencing floor, how they are attested and activated under the
manager term's epoch, what happens to the operations they hold from an earlier term,
and how operation grants are signed for them. The agent's half is in
[Per-host agent (development)](per-host-agent-development.md); the epochs themselves,
their acquisition and held mode are in [Fencing authority](fencing-authority.md).

**A fencing Provider is held** (`eal_unconfigured`) until the manager is configured with
an external authority log whose store qualifies ([fencing-authority-log.md](fencing-authority-log.md)),
and nothing below runs before that. Held mode
is the safe default: a held Provider has no term epoch, so nothing is signed for its
hosts; reads and heartbeats continue.

## Contents

- [Two epochs, kept apart](#two-epochs-kept-apart)
- [Fencing-mode enrolment records](#fencing-mode-enrolment-records)
- [Attestation with the authority half](#attestation-with-the-authority-half)
- [Activation and inherited operations](#activation-and-inherited-operations)
- [Operation grants](#operation-grants)
- [Clock floor corroboration](#clock-floor-corroboration)
- [Answers of a host in fencing mode](#answers-of-a-host-in-fencing-mode)
- [The Provider's lease gate](#the-providers-lease-gate)
- [Flags and Helm values](#flags-and-helm-values)
- [How it is tested](#how-it-is-tested)
- [Not implemented yet](#not-implemented-yet)

## Two epochs, kept apart

A grant carries two epochs, and in fencing mode they are different quantities that are
never compared with each other:

| Field | Identity mode | Fencing mode |
|---|---|---|
| `epoch` (8) | the higher of the identity epoch and the enrolment's start epoch | the manager term's fencing epoch E for the Provider, re-minted at every send |
| `mint_epoch` (17) | the same counter | the enrolment's start epoch, with the enrolment id as holder; fixed for the life of the attempt |

The agent refuses a first delivery whose mint epoch is below its enrolment's start
epoch, so an attempt minted for an earlier enrolment of the host never runs under a
later one, also when the re-key happened in the same term. It runs an operation only
under the epoch it has activated, which is E.

The manager's host trust follows the same split. A stored attempt is still the current
enrolment's when its enrolment id and mint epoch are the current enrolment's, whatever
grant epoch it was first sent under: a re-send or an adoption under a newer term is the
same attempt. While the manager holds no epoch for the Provider (held, deposed, or no
fencing authority), the grant epoch is zero and nothing can be minted.

## Fencing-mode enrolment records

When the fencing authority runs, an enrolment record drawn for a Host of a fencing
Provider (the `cloudhypervisor` type) is in fencing mode: it carries the record kind
`mode` with the value `fencing` and a `fencefloor` record whose value is the epoch
counter committed for the Provider on the election Lease in the manager's current term,
read uncached when the record is drawn (the authority acquires one first if the term
has none yet). The agent starts the enrolment's activated epoch at
`(fencing floor, all-zero holder)`, which the current term's epoch already exceeds, so
a new host or a re-key needs no new acquisition and moves no other host's epoch.

- While the Provider is held, no fencing-mode record can be drawn: the Host gets an
  `AgentFenceFloorUnavailable` Warning event and is retried within a minute (fail
  closed).
- A pending identity-mode record of a fencing Provider is retired and redrawn in
  fencing mode, and the reverse.
- **Re-check at approval.** The floor is copied when the record is drawn, but the
  certificate request is approved later. Before it approves a request for a
  fencing-mode record, the manager reads the higher of the Provider's floor record and
  the Lease epoch, uncached. If a newer term reserved or committed an epoch since the
  draw, the record is retired, the request is denied `FenceFloorStale` and a new record
  is drawn (the agent builds a new request from `status.agent.requestURIs`). If the
  counters cannot be read, nothing is approved. A reservation above the committed epoch
  that no term committed (a term deposed between its reservation and its commit) keeps
  denying approvals until the next term acquires an epoch for the Provider: this fails
  closed.
- **No downgrade.** A manager started without the fencing authority draws no
  identity-mode record for a host enrolled in fencing mode: the re-key is refused with an
  `AgentRekeyDowngradeRefused` Warning event. There is no override in this release;
  start the manager with the fencing authority to re-key such a host.

Start epochs keep their per-host meaning and bound.

## Attestation with the authority half

A host in fencing mode is attested at grant version 3. After the host's signed challenge
answer arrives (asked with a fencing version, so it carries the host's signed fencing
state), the manager evaluates the Provider afresh and signs an attestation that carries,
besides the version 2 fields:

- `epoch`: the term's epoch E;
- `issued_floor` (35): the floor record's issued counter, as read;
- `eal_seq` (26): the sequence number of the external authority log head the
  evaluation verified;
- `ledger_hw_acked` (36): the activated epoch the host ledger acknowledges **for the
  grant's enrolment**.

The agent activates E in the same commit. The manager records the activated epoch the
verified answer reports in the host ledger (a member of the ledger document, covered by
its tag), raised within an enrolment and never lowered.

**The acknowledgement is per enrolment.** `ledger_hw_acked` acknowledges the grant's
`enrolment_id` only. On a re-enrolment the manager does not carry the previous
enrolment's acknowledgement over: a new enrolment starts acknowledged at its fencing
floor with the all-zero holder, which is exactly the epoch the agent starts it at. An
acknowledgement carried over (for example `(floor, h)` from an activation in the same
term) would be above the new enrolment's epoch, and the agent would quarantine its
store (`hw_regressed`).

A held Provider gets no attestation (nothing is signed).

## Activation and inherited operations

A host attested in the ledger's session whose activated epoch is not the term's (a new
term, or a restarted manager) is sent an `ACTIVATE` grant: the term's epoch, the log
position and the host's current attestation session. The answer, verified, carries the
activated epoch, which the manager acknowledges in the host ledger as above, and one page
of the operations the host holds that the new epoch has not adopted (the inherited
operations).

The manager pages through the inherited list (re-sending the activation, which is
idempotent, with the cursor of the last entry). The **activation run** at an epoch is
complete only once a page says nothing more follows:

- an empty page that says more follows (the host has nothing to list right now, or its
  scan bound was reached) is not the end: the same cursor is asked again at the next
  drive;
- a failed page, or the bound of 64 pages per drive, leaves the run incomplete with its
  cursor; the next drive resumes from it;
- until the run is complete, nothing is sent to the host at grant version 3, and the
  driver keeps activating. A drive that leaves the run incomplete paces the host's next
  drive (2 seconds, doubling up to 5 minutes), is logged at most every 5 minutes with how
  long the run has been incomplete (from the first failed drive at the epoch; a run
  completed at an earlier epoch does not count after a term change), and counts in
  `virtrigaud_fencing_activation_incomplete_hosts` and
  `virtrigaud_fencing_activation_incomplete_oldest_seconds`. A run that stays incomplete
  (the host's inherited list keeps reporting more to come without listing it, for
  example a scan bound reached before any candidate, or an unreadable list) fails closed
  and shows there.
- Activation pages and adoption checks draw from a token bucket of their own (20 per
  second, burst 40), apart from attestations.

The markers are read uncached, once per drive; when they cannot be read, the page is not
classified and the run is retried. The manager decides on each operation:

- **Adopt**: an attempt marker on the operation's VM that is not closed names its op_id
  with the same kind, attempt and binding. The VM controller re-sends the attempt, same
  op_id and mint epoch, under the term's epoch; the agent adopts it and it resumes at
  its next step boundary (a step already started resumes forward; nothing re-runs). A
  re-send at grant version 3 that was answered is not sent again; the next drive checks
  it with a signed listing of the inherited operations (an activation at the same epoch,
  paged to its end): an operation no longer listed was adopted and its request is cleared,
  one still listed is sent again, and an incomplete listing changes nothing. The check
  reuses the term's epoch without evaluating it and runs only when it is the epoch the
  host activated; it never changes the host's activated epoch. A re-send the host or the
  Provider refuses waits before the next (2 seconds, doubling up to 5 minutes); after 5
  refusals (`adoptionMaxRefusals`) the request becomes an orphan hold of its VM.
- **Hold**: no matching open attempt marker names it (a deleted marker, an etcd
  regression, a deposed term's send the new term never recorded, or a marker of another
  attempt). Nothing new is sent for that VM: its operations are held with the
  `OrphanOperation` reason. The hold is scoped to the VM; the host and the Provider keep
  running.
- **Cancel** is not implemented: an operation that would need it is held.

Each complete run rebuilds the orphan set and the adoption requests. They are kept in
the manager's memory, scoped to the host's enrolment (a new enrolment starts afresh),
and dropped when the Host is deleted. Until a resolution workflow exists, an orphan hold
is lifted by resolving the operation at the host and restarting the manager (every new
term activates every host again and rebuilds the set).

**The host's log position.** An activation (or version 3 attestation) answer carries the
highest external authority log position the host accepted and the manager-signed grant
that set it. A position beyond the head the term verified holds the Provider when that
grant authenticates as this manager's (the log was taken back), and only quarantines
the host otherwise (no grant at version 3 under its enrolment); see
[fencing-authority-log.md](fencing-authority-log.md#host-reported-log-positions).

## Operation grants

An operation grant to a host in fencing mode is signed at grant version 3 only when:

- the host is attested in the host ledger's adopted session (as at grant version 2);
- it has activated the term's epoch (from a verified activation or attestation answer
  in this process).

It names the ledger's adopted attestation session (`attestation_id`, 34), so an
operation is never accepted into a session the manager did not adopt, and its `epoch`
is the term's epoch, re-minted at every send. Which version a host gets is decided from
the manager's own record of the host's enrolment mode; the agent advertising grant
version 3 is an extra condition. Ledger marks and retire-if-unknown grants are signed at
grant version 3 under the term's epoch too (a retirement only once the activation run is
complete). Otherwise nothing is sent (the VM's operation waits with
`OperationHostAnswerUnavailable`).

## Clock floor corroboration

A host in fencing mode keeps its clock floor under the corroborated rules (the agent's
side is in [Per-host agent (development)](per-host-agent-development.md#clock-floor-of-a-host-in-fencing-mode)):
the floor rises only with the host's own raw clock, derated, and with catch-ups that a
manager-signed grant corroborates. The manager provides those corroborations:

- **At attestation.** A version 3 attestation is a corroboration: its `issued_at` is the
  manager's clock, checked against the challenge the host issued. The host refuses an
  attestation that would leave its floor unset (`CLOCK_UNCORROBORATED`): a first
  attestation whose `issued_at` disagrees with the host's wall clock by more than five
  minutes, and likewise the first attestation after the host was re-enrolled in place
  from identity mode (its carried-over floor has never been corroborated). The driver logs the refusal and challenges again later; fix the clock that is
  wrong (the host's, or the manager's).
- **Hourly, by time synchronisation.** For each host that has activated the term's epoch
  and read every inherited page, the attestation driver asks for a challenge of purpose
  `TIME` (with the fencing state), then sends a `GRANT_KIND_TIME_SYNC` grant at grant
  version 3 under the term's epoch, naming the challenge, issued at the manager's clock,
  and verifies the signed answer. An applied one defers the next by an hour; after one
  that does not apply the host waits 1, 2, 4, 8, then at most 15 minutes (an applied one
  resets the wait). Time synchronisations draw on a token bucket of their own (10 a
  second, burst 20), so a manager whose clock every host refuses does not starve
  activations. The host refuses a grant at another epoch
  (`STALE_EPOCH`, `EPOCH_NOT_ACTIVATED`), below its minimum generation, or for a
  challenge that is not an outstanding `TIME` challenge; it answers
  `CLOCK_UNCORROBORATED`, and raises an alarm, when the challenge was held more than
  five minutes or the clocks disagree. Nothing is sent while the Provider is held.
- **`ClockCorroborationOverdue`.** A host whose floor has had no applied corroboration
  for three hours, or whose fencing state reports the `clock_corroboration_overdue`
  alarm, is in this condition: it is logged once per episode and counted by the gauge
  `virtrigaud_fencing_clock_corroboration_overdue_hosts`, recomputed at most every 30
  seconds from the driver's steps, also while the Provider is held. Grants still verify on such a
  host; its protection against a rolled-back clock is only as good as its lagging floor.
  Alert on the gauge.

The host reports its clock alarms in every fencing state it signs (`clock_alarms`, a
closed set of lower-case words in ascending order): `clock_challenge_stale`,
`clock_corroboration_overdue`, `clock_disagreement`, `clock_floor_lag`,
`clock_rate_divergence`, `clock_source_unavailable`.

## Answers of a host in fencing mode

The manager verifies an answer against the enrolment mode it holds for the host:

- held in identity mode (and every answer a release build verifies): an answer signed
  with a fencing-mode certificate, or carrying any fencing field, is "no answer";
- held in fencing mode: the answer must be signed with a fencing-mode certificate; a host
  answer reports the fencing mode; a host or challenge answer echoes exactly the
  requested fencing version, with its signed fencing state exactly when the version is
  at least 1; an authority answer carries activation fields only for an activation or a
  version 3 attestation, echoes the request's inherited cursor, carries at most 1,024
  well-formed inherited operations and a log position only with its grant. The
  upper-case outcome reasons (`STALE_EPOCH`, `STALE_ISSUED`, `EPOCH_NOT_ACTIVATED`,
  `JUMP_TOO_LARGE`, `EAL_BEHIND`, `HW_REGRESSED`, `CLOCK_UNCORROBORATED`,
  `REQUEST_CONSUMED`, `REQUEST_JOURNAL_FULL`) are accepted
  only from such a host, and so are `TIME` challenge answers and time synchronisation
  answers (which carry no activation field). A fencing state's clock alarms must be
  words of the closed set in strictly ascending order; a fencing state that reports
  clock probation or an applied ceremony, and a challenge answer of purpose `RESET`,
  are refused (neither is implemented).

## The Provider's lease gate

The clustered Provider for per-host agents can follow the manager's election Lease and
stop grants below the epoch the Lease commits for it, so that a deposed term's late
grants stop at the Provider instead of reaching hosts that have not yet activated the
newer term. It is a filter, not a check: the agent verifies every grant and is the
fence.

- The manager starts a fencing Provider that follows its inventory Secret through the API
  with `--fencing-lease-namespace=<manager namespace>` (and `--provider-uid`) when it runs
  the fencing authority.
- The Provider arms itself from a quorum read of the Lease (its own epoch annotation),
  then follows it by watch. While armed it answers a grant whose epoch counter is below
  the armed one itself (`FailedPrecondition`, reason `STALE_EPOCH`) and relays nothing;
  it reads the epoch from the grant body without verifying anything.
- Only grants at grant version 3 carry the fencing epoch: a grant of any other version
  (a host in identity mode) is always relayed.
- It is unarmed, and relays every grant, while the Lease names no epoch for it or it has
  not read the Lease for 30 seconds (including when it may not read it).
- It logs every arm and unarm transition and, at most once a minute, a failed read or
  watch (a `Forbidden` is reported as the missing grant), and records the gauge
  `virtrigaud_provider_lease_gate_armed{provider_type, reason}`: 1 for the current state,
  with `reason` one of `armed`, `no_epoch`, `lease_missing`, `forbidden`, `unread`.
- The Provider routes `Activate` and `TimeSync` to the addressed host's agent byte for
  byte.

RBAC, rendered by the chart only with
`experimental.agentProviderInventoryWatch.fencingLease=true`, for each Provider listed in
`experimental.agentProviderInventoryWatch.providers`:

- a Role `virtrigaud-provider-<namespace>-<name>-fencing-lease` in the manager namespace
  with `get` and `watch` on `leases`, `resourceNames: ["8da97394.virtrigaud.io"]` (no
  list, no write, no other Lease);
- a RoleBinding of the same name in the manager namespace whose subject is the
  Provider's ServiceAccount in the Provider's namespace.

The chart renders the Role and RoleBinding in the release namespace
(`.Release.Namespace`): the manager must run in that namespace (its election Lease lives
there), or the Provider's reads are refused and its gate stays unarmed. The Lease shows
every fencing Provider's counter and the term nonce; neither is secret.
The kustomize configuration renders no per-Provider grant (it has no list of
Providers); use the chart.

## Flags and Helm values

| Setting | Default | Meaning |
|---|---|---|
| `--dev-authority-log-outage-grace` (manager) | `0` | How long attestation and activation may use the external authority log head the term last verified while the log cannot be read, as long as the floor record's applied position still equals it. `0` is strict (an unreadable log holds the Provider); at most `15m`. No epoch is ever acquired without the log. Needs `--dev-fencing-authority`. |
| `--fencing-lease-namespace` (Provider) | empty | Follow the manager's election Lease in that namespace and stop grants below the epoch it commits for this Provider. Needs `--provider-uid`. Rendered by the manager. |
| `experimental.agentProviderInventoryWatch.fencingLease` (chart) | `false` | Grant each listed Provider `get` and `watch` on the election Lease. |

Mutation guards (switched off one at a time by `hack/agent-mutation.sh`):

- manager: `mint-epoch-is-start-epoch`, `grant-epoch-is-term-epoch`,
  `intent-check-mint-epoch`, `hw-acked-reset-on-reenrolment`,
  `fence-floor-recheck-at-approval`, `inherited-orphan-hold`, `operation-grant-session`,
  `activation-run-complete`, `fencing-state-enrolment-scope`,
  `inherited-marker-list-fail-closed`, `inherited-marker-identity`,
  `adoption-until-verified`, `ack-never-lowered`, `ack-current-enrolment`,
  `rekey-no-mode-downgrade`, `fencing-no-epoch-hold`, `fencing-authority-grants-v3`,
  `activation-pacing-at-term`, `adoption-check-at-activated`, `adoption-refusal-bound`,
  `time-sync-term-epoch`, `time-sync-applied-only`, `clock-overdue-host-alarm`,
  `time-sync-own-bucket`, `time-sync-backoff`;
- fencing authority: `fencing-log-grace-bound`, `fencing-log-grace-applied`,
  `fencing-floor-draw-committed`, `fencing-no-acquire-in-grace`;
- host answer verifier: `answer-fencing-mode`, `answer-fencing-echo`,
  `answer-cursor-echo`, `answer-fencing-reasons-scope`, `answer-fencing-state-presence`,
  `answer-clock-alarms-closed`, `answer-reset-purpose-refused`;
- grant verifier: `verify-time-sync-fields`, `verify-reset-challenge-refused`;
- Provider: `lease-gate-fencing-grants-only`.

## How it is tested

- Unit tests of the minter (every version 3 grant verifies; a release build mints
  none), the answer verifier (fencing answers accepted from a fencing-mode host only,
  echoes), the split host trust, the per-enrolment acknowledgement, the approval
  re-check, the inherited classification, the version 3 send rules, the lease gate and
  the Provider's routing.
- The fencing authority's tests against envtest: term epochs, the outage grace, the
  floor draw.
- `TestFencingProtocolModel` (`internal/controller`, development builds): seeded
  schedules of manager terms on the real election lock and fencing authority, mid-term
  enrolments and re-keys with the real floor draw and re-check, attestations,
  activations, operations from the real host trust, re-sends, delayed grants of deposed
  terms and re-stamped attempts of a replaced enrolment, across two Providers, on real
  fencing-mode agent stores. It checks after every step that epochs are unique, that an
  operation runs only at the epoch it was accepted or adopted at, that an attempt minted
  under one enrolment never runs under another, that no activation below the counter
  committed at approval is applied and that no attestation quarantines a store; and at
  the end that the current term brings every host to a running operation. Run size:
  `VIRTRIGAUD_FENCING_MODEL_SEEDS` (default 500); one seed:
  `VIRTRIGAUD_FENCING_MODEL_SEED`.
- What the model does not drive: the attestation driver's glue (`HostAnswers.activate`,
  the paged activation answers, `classifyInherited`, adoption and holds, `sendVersion`,
  `prepareFencingSend`). The model calls the trust, acknowledgement and floor functions
  and the agent store directly. That glue is covered by focused driver tests with answers
  signed by the agent's answer code: two pages, an empty page that says more follows, a
  failed second page, the page bound, the run-completeness gate on every version 3 send,
  adoption confirmed by the host's signed listing (still listed, then adopted), one marker
  read per drive and its failure, marker identity, the pacing of an incomplete run, and
  the reset on a new enrolment; and for the clock floor, the time synchronisation's
  challenge, term epoch and pacing, the retry after a refusal, nothing sent while held,
  and the overdue condition from the manager's record and from the host's alarm.

## Not implemented yet

- **Recovery actions other than the authority restore**: an approved `authority_restore`
  is carried out, and every host is then attested at the new generation with its
  Provider's ceremony record (see
  [Attestation at the new generation](fencing-recovery-requests.md#attestation-at-the-new-generation)).
  The host actions and the site restore are not implemented. An activation beyond the
  agent's jump bound outside a ceremony still needs a re-enrolment.
- Cancelling an inherited operation (held instead).
- Operation receipts from a host in fencing mode: the manager verifies and records
  receipts of sends at grant version 2 only, so for a host in fencing mode no receipt is
  recorded on the attempt marker, the host ledger is not raised from receipts (it is still
  raised from the host's signed answers at each heartbeat), `expect_known` is never set
  (grant version 3 has no such field), and the retire-if-unknown rules that depend on a
  recorded receipt treat the attempt as having none.
- Asking `GetHostInfo` for the host's fencing state (only the challenge asks for it).
- The clock-floor reset ceremony with its probation, time proofs and pinned time
  sources. (Administrative grants, a quarantine and a jump approval, are sent for
  approved [host actions](fencing-recovery-requests.md#host-actions).) A host whose floor is ahead of its wall clock refuses
  every grant until the wall clock catches up or the host is enrolled again.
- An initial clock floor carried in the enrolment record: a new enrolment's floor is
  set by its first corroborated attestation, which is not budget-bounded, so a host and
  a manager whose clocks are wrong together at that moment set it wrong.
- A per-Provider lease grant in the kustomize configuration.
