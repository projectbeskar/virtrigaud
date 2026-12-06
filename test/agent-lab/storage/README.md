# Storage power-loss replay

Tooling that checks that the per-host agent's storage protocols survive a
power loss at any point: the image cache publish, the disk create, the
offline grow and the fenced delete, over several bindings at once. The
storage protocols are run by the **real agent** (a development build,
`-tags virtrigaud_dev`, executor `fakestorage`, its real bbolt store),
recorded through dm-log-writes, and every crash state the logs allow is
started again with the real agent through the
[attestation harness](../harness/README.md) and checked.

> **The guest scripts run only as root inside a disposable test VM, never
> on a shared host.** They create loop devices and device-mapper targets,
> make and mount filesystems and write raw block devices. Each refuses to
> run unless `VRTG_DISPOSABLE_GUEST=1` is set, it runs as root,
> `systemd-detect-virt --vm` reports a virtual machine, and the marker file
> `/etc/vrtg-disposable-guest` exists. The disposable VM image must ship
> that marker; never create it anywhere else. The Go parts (parser,
> enumerator, image builder, checker) and their tests need no privilege and
> run on CI.

## Pieces

| Piece | Where | What it does |
|---|---|---|
| Log parser, crash-state enumerator, cross product, image builder | [`lwlog/`](lwlog) (pure Go) | Reads dm-log-writes logs; enumerates the crash states of each device; pairs the states of the two devices under the marks; writes the image of a state. |
| Journal corruption | [`jcorrupt/`](jcorrupt) (pure Go) | Damages a copy of the agent's journal store in three shapes. |
| Record, classification, results | [`check/`](check) (pure Go) | The workload record, the observation of one crash state, its verdict, the result lines and the summary. |
| Workload driver and observer | [`replay/`](replay) (`virtrigaud_dev`, Linux) | Runs the workload through the real agent and marks the logs; starts the agent on one crash state and observes it. |
| Command | [`../cmd/vrtg-storage-replay`](../cmd/vrtg-storage-replay) (`virtrigaud_dev`, Linux) | `workload`, `register`, `plan`, `image`, `points`, `check`, `summary`. |
| Guest scripts | [`guest/`](guest) | `record.sh`, `replay.sh`, `xcheck.sh`, `mutation.sh`, `run-all.sh`, `common.sh`. |

## How a run works

1. **Recording** (`guest/record.sh FSTYPE TOPOLOGY OUT`). Two loop devices,
   each behind its own dm-log-writes target: **J** holds the agent's state
   directory, **P** the storage pool (`two-device`); or one dm-log-writes
   target split in two by dm-linear (`single-device`, the second topology).
   Both get the same filesystem: XFS with `reflink=1` (the supported pool
   layout) or ext4 (the degraded copy path). The harness creates a lab
   identity and a pristine enrolled state (`vrtg-agent-harness init`), which
   is copied onto J. Everything up to here is the **base**.
2. **Workload** (`vrtg-storage-replay workload`, as an unprivileged user:
   the agent refuses root). It syncs and writes the `start` mark, starts the
   agent in process (harness) on J and P with an image server on the
   loopback, attests it, has the root helper register the pool, then runs
   three phases of two concurrent operations, sent as a manager sends them
   (signed grants under the fixture's grant anchor):
   1. create `vm1` and create `vm2` (one image download, one shared cache
      publish, two disk creates);
   2. grow `vm1` offline (a Reconfigure to 1 GiB) and delete `vm2`;
   3. create `vm3` (a cache hit) and delete `vm1`.

   It ends with the `end` mark and writes the **record** (`record.json`):
   the image's seed and digest, every operation (name, kind, VM, binding,
   op id, task reference, sizes, the seed image's digest and the store
   position signed after its acknowledgement, which a `ledger:<op>` mark
   follows) and every mark text in order.
3. **Replay** (`guest/replay.sh OUT [plan flags]`). `vrtg-storage-replay
   plan` enumerates the crash states of each log and the cases; each case's
   images are written from a base image, mounted at the recording's mount
   points, and `vrtg-storage-replay check` starts the real agent on them
   through the harness and appends one result line. `xcheck.sh` compares
   the image builder with `replay-log` first.
4. **Summary** (`vrtg-storage-replay summary`).

### Marks: pausing the agent at protocol boundaries

A mark is written to **both** logs while the caller waits: the workload's
own marks (`submit:<op>` before sending, `accepted:<op>` once the agent
answered with a task, `ack:<op>` once it reported the operation SUCCEEDED,
`ledger:<op>` once the store position signed after it was read), and a mark
at every commit of the agent's journal, **before the commit writes its first
page** and **after its anchor record is durable**. The agent is paused there
through the development-build journal point hook (`daemon.Hooks.JournalPoint`,
given by `harness.AgentOptions.JournalPoint`); the hook runs with the
journal locked, so no journal commit can happen while a mark is written.
Other goroutines of the agent (the executor's storage work for another
binding) keep running.

The root helper has two loops, each on its own pair of named pipes
(`mark_loop` and `admin_loop` in `guest/common.sh`): the mark loop writes
each mark with `dmsetup message <dev> 0 mark <text>` to the pool device
first, then to the state device, and only then answers; the admin loop runs
the pool registration. They are separate because a registration commits to
the journal, whose commit marks must be written while the registration
waits. Every helper call honours its context. A mark is one word:
`<number>.<kind>:<argument>`, numbered from 0.

Why the two commit points: the storage protocols order the two devices only
through journal commits. Every pool write a commit relies on is synced
before the commit (so it is durable at the mark before that commit), and
every pool change a commit licenses happens after the commit returned (so
after the mark after it).

### Crash states of one device

A FLUSH makes every write logged before it durable; a FUA write is durable
once completed; any other write is volatile until the next FLUSH. The
enumerator produces:

- **prefix** at every entry from the start mark to the end mark (every
  logged write survived);
- at every FLUSH, for the window since the previous FLUSH: **none** (no
  volatile write survived; the FUA writes do), every **single drop** of a
  window of at most 16 volatile writes, or 8 **seeded random subsets** of a
  larger window (the seed derived from `-seed` is recorded in the state),
  one **torn** state per tear unit, 4 KiB and 512 B (one volatile write
  keeps a leading part, the others survive); and, for a crash before the
  window's FUA writes all completed, each **leading part** of its FUA writes
  (in completion order) combined with the same volatile subsets
  (`fua-none`, `fua-drop`, `fua-random`).

Everything before the start mark is the durable base. A state is
`{upto, extra, torn}`: every write before `upto`, the writes in `extra`, and
the leading `torn.bytes` of one write, applied in log order.

### Log position is not time

The kernel (`drivers/md/dm-log-writes.c`) logs a mark and a FUA write when
they are issued or complete, but keeps every other completed write on its
list of unflushed blocks and logs that list in one batch just before the
next FLUSH entry (`normal_end_io`, and the splice of `unflushed_blocks` in
`log_writes_map`). A volatile write logged after a mark may have completed
before it. So the model never reads time from a volatile write's log
position.

Its one timing heuristic is the **in-flight allowance** A
(`plan -in-flight-marks`, default 1): the number of marks that may be
logged while one I/O (a write or a FLUSH) is in flight, between its
submission and its completion.

- a volatile write counts as surely following only the marks logged A marks
  before the previous FLUSH entry (that FLUSH entry is logged when it
  completed, the FLUSH itself may have been in flight across A marks, and
  the write completed after it was submitted);
- a FUA write counts as surely following the marks logged A marks before it;
- a crash before a FLUSH completed may keep, besides its own batch, the
  writes of the next batch (they may have completed while it was in flight):
  the FLUSH's volatile subsets cover both batches, and an `in-flight` state
  keeps all of them;
- a state's **crash mark** is the last mark logged before the last entry it
  holds that is logged on completion (a FLUSH before its `upto`, or a FUA
  write it keeps); the start mark always precedes the crash.

A state is **past mark k** when it holds a write that surely followed mark k.

### Cross product of the two devices

A J state and a P state can be seen together only if:

- when one is past mark k, the other holds every write that was **durable
  on its device when mark k was logged** (whatever was durable there at the
  mark happened before anything that surely followed the mark on the other
  device); and
- both hold every write durable at the pair's crash mark (the later of the
  two crash marks: the power loss followed it on both devices).

Every compatible pair is a possible crash; `plan` takes every state of each
device at least once (its partner drawn among the compatible ones), plus
`-random N` further compatible pairs, or `-exhaustive` for all of them. The
in-flight allowance is the rule's one assumption about timing; a larger A
admits more pairs.

Every operation acknowledged at or before a case's crash mark was
acknowledged before the power loss, and the attestation uses the position of
the last `ledger:<op>` mark at or before it.

### Journal corruption

`-corrupt-every N` adds a copy of every Nth case whose journal store is
damaged before the agent starts, in turn:

- `zero-suffix`: the last sector of a leaf page's used bytes and the rest
  of the page are zeroed (a torn page write);
- `bit-flip`: one bit in the middle of a record that another record follows
  in the same page (inline buckets included);
- `stale-page`: a leaf page is replaced by the same page of the harness's
  pristine store (a lost write).

Only pages in use under the store's newest meta page are damaged.

## What is checked

For each case the checker starts the agent (attesting it at the ledger
position of the last `ledger:<op>` mark before the crash, so that a store
that lost a position a manager saw is quarantined), waits up to 30 s for the
record's tasks to leave RUNNING, asks the agent about every operation
(`TaskStatus`), stops it, reads whether the store holds the pool's
registration, scrubs the journal in full, and reads the pool.

Each TaskStatus call has its own timeout (2 s): the agent's readiness gate
opens a few seconds after the attestation, and a call it has not answered
yet is asked again. An operation never answered within the settle time is
an ERROR.

A Create or Reconfigure keeps no request across a restart: one in flight at
the crash waits for its request to be delivered again. The checker does what
the manager would, for an operation **sent but not acknowledged** before
the crash mark: it delivers the same attempt again (the record keeps the
request, the op id, the digest salt and the epoch holder; the grant is
minted afresh under the fixture's grant anchor, since the first one has
expired; `expect_known` is set when the operation was accepted before the
crash, so that an agent that lost its record refuses it instead of running
it as a first delivery) and waits up to another 30 s for a terminal outcome.
An operation still RUNNING then is a FAIL; nothing is held. The image source
the workload served (a fixed loopback port, recorded in the record) is served
again at the same address, with the same allow-list, so that a create that
crashed before its cache publish can fetch its image.

**Two sets of answers.** The durability checks (accepted operations still
known, acknowledged operations SUCCEEDED) judge the answers **before** any
redelivery: an acknowledged operation is never delivered again, so a store
that reverted it to Accepted shows RUNNING and FAILs, however recovery would
end it. The content checks judge the pool **after** the redelivery of the
not-acknowledged operations, which is recovery doing its job.

Verdicts: **PASS**, **FAIL**, **SILENT_WRONG**, **ERROR** (the case could
not be observed: a harness or infrastructure failure, a corruption that
could not be applied, a scrub that could not run) and **NOT_APPLICABLE**
(the corruption damaged nothing a full scrub detects).

| Rule | Verdict when broken |
|---|---|
| The agent reaches `READY` on an uncorrupted state, and its journal then scrubs clean | FAIL (not ready); SILENT_WRONG (scrub fails); ERROR (no scrub) |
| Every operation accepted before the crash is still known, and the agent answers for it | FAIL |
| Every operation acknowledged before the crash is `SUCCEEDED` | FAIL |
| No operation still `RUNNING` after the settle time (a Create or Reconfigure: after its redelivery too) | FAIL |
| A registration acknowledged before the crash is still in the store | FAIL |
| A `SUCCEEDED` create: the binding exists (unless its delete is `RUNNING`, `UNKNOWN` or `FAILED_DIRTY`) | FAIL, or SILENT_WRONG when the delete is `FAILED_CLEAN`, `RETIRED` or `CANCELLED` |
| A `SUCCEEDED` create: the disk starts with the image, the rest is zero, the seed matches the one recorded | SILENT_WRONG |
| The disk's size is the create's, or the grow's only when the grow is `SUCCEEDED`, `RUNNING`, `UNKNOWN` or `FAILED_DIRTY` | SILENT_WRONG (FAIL when the agent does not know the grow) |
| A `SUCCEEDED` delete: the binding is gone | SILENT_WRONG |
| No binding of a create that is `FAILED_CLEAN`, `RETIRED`, `CANCELLED` or not yet sent | SILENT_WRONG |
| No binding of a create the agent does not know | FAIL |
| Every published cache entry's content matches its digest | SILENT_WRONG |
| A filesystem of the state mounts | FAIL |
| **Corrupted journal**: the agent refuses or quarantines the store at start-up (its own start-up state is QUARANTINED) for a journal-corruption reason (`journal_corrupt`, `rolled_back`, `inconsistent_store`, `anchor_missing`, `anchor_corrupt`, `journal_missing`), in its signed answer, its refusal or, when it can sign no answer, its own start-up report | SILENT_WRONG when it reaches `READY` (in an answer, or in its start-up report without one, or at start-up with a quarantine only later; even if a later scrub would catch the damage); FAIL for any other reason (a ledger reason, a timeout); ERROR when nothing could be observed |

The quarantine reason is judged on the agent's **raw** reason, from its own
start-up log line: a signed answer to a request that is not ledger-aware
(the harness's Hello) reports a ledger quarantine as `rolled_back`. Raw
`rolled_back` is the journal's own reason for a store behind its anchor log
(a stale page puts back an older store); any raw `ledger_*` reason is a
FAIL, and an answered `rolled_back` with no raw reason is an ERROR. A
refusal text counts only when it holds an allow-listed reason as a whole
word and no ledger reason. The success checks apply whether or not the operation was
acknowledged. Operations in flight at the crash may end unknown or failed;
they are recorded as notes.

## Result format

`results-<fs>-<topology>.jsonl`, one JSON object per case:

```json
{"case":12,"topology":"two-device","fs":"xfs",
 "states":[{"device":"j","id":40,"kind":"drop","at":311},{"device":"p","id":7,"kind":"prefix","at":96}],
 "pair":"cover-a","crashMark":57,"corruption":"",
 "verdict":"PASS","failures":[],"notes":["vm1: grow g1 in flight: UNKNOWN"],
 "observation":{"event":"started","state":"READY","postScrub":"passed",
   "tasks":{"c1":{"outcome":"SUCCEEDED"}},"bindings":{"vm1":{"present":true,"diskSize":1073741824,"diskImageOk":true,"diskTailZero":true,"seedSha256":"..."}},
   "cache":[{"name":"<digest>.raw","digest":"<digest>","contentSha256":"<digest>"}]}}
```

`summary-<fs>-<topology>.json` counts the verdicts, by state kinds and by
corruption shape, the corruptions applied per shape (`applied`: neither
NOT_APPLICABLE nor ERROR), and lists the first 50 cases that did not pass.
`xcheck.jsonl` has one line per mark and barrier per device: the log tag
(`j`, `p` or `d`), the point, the replay-log arguments and `IDENTICAL` or
`DIFFER`. `plan/states-<device>.json` and `plan/plan.jsonl` reproduce every
case from the logs and the seed.

## What counts as a pass

- every run (XFS and ext4, two-device and single-device): **0 FAIL,
  0 SILENT_WRONG and 0 ERROR**, every planned case with a result line, with
  at least 2,000 judged cases (PASS) per filesystem per topology
  (`run-all.sh` asks for 2,000 random pairs on top of the covering ones);
  NOT_APPLICABLE cases are counted apart; with corrupted cases planned, each
  corruption shape applied at least `VRTG_MIN_APPLIED` times (default 1);
- `xcheck.jsonl`: every point `IDENTICAL`, every replay-log run exiting 0;
- `mutation.sh`: every storage durability guard (`*-sync-*`) switched off
  is killed on at least one filesystem (the replay finds a FAIL or
  SILENT_WRONG, or the workload ends because the agent refused or did not
  perform an operation), or carries a written masking reason; a run that
  could not judge a guard is an error, never a kill; and the unmutated
  baseline, recorded and replayed first, passes.

`vrtg-storage-replay summary` and `replay.sh` exit 0 for a pass, 3 when a
FAIL or SILENT_WRONG was found, and 4 for ERROR cases, no judged case, a
corruption shape applied too rarely (`summary -min-applied`), a missing
result or a cross-check failure; `record.sh` (the workload) exits 3 when the
agent refused an operation (an answer in its own error domain) or did not
perform one, and 4 for an infrastructure failure (transport, internal,
unknown or authentication errors, the helper). Each mark and the
registration are bounded to 30 s, so a hung helper cannot hold the agent's
journal lock.

## Running it in a test VM

Prerequisites in the guest: a kernel with `dm-log-writes`
(`CONFIG_DM_LOG_WRITES`), `xfsprogs`, `e2fsprogs`,
`util-linux` (`losetup`, `runuser`), `lvm2`/`dmsetup`, the `replay-log`
tool from xfstests (`src/log-writes`, default `/opt/lw/replay-log`), and the
development builds of the tools:

```sh
go build -tags virtrigaud_dev -o vrtg-storage-replay ./test/agent-lab/cmd/vrtg-storage-replay
go build -tags virtrigaud_dev -o vrtg-agent-harness ./test/agent-lab/cmd/vrtg-agent-harness
```

copied to `/opt/vrtg/` (or named by `VRTG_TOOL` and `VRTG_HARNESS`). Then,
as root in the disposable VM:

```sh
# the VM image ships /etc/vrtg-disposable-guest
export VRTG_DISPOSABLE_GUEST=1
bash test/agent-lab/storage/guest/run-all.sh /var/tmp/vrtg-replay-results
# one run:
bash test/agent-lab/storage/guest/record.sh xfs two-device /var/tmp/r/xfs-two
bash test/agent-lab/storage/guest/replay.sh /var/tmp/r/xfs-two -random 2000 -corrupt-every 20 -seed 1
# the mutation runner (needs the source tree and Go in the guest):
REPO=$PWD bash test/agent-lab/storage/guest/mutation.sh xfs /var/tmp/r/mutation
```

Settings: `VRTG_IMAGE_PORT` (the image server's loopback port, default
47380: recorded, and served again by every check, so it must be free during
the replay too), `VRTG_USER` (the unprivileged agent user, created when missing;
default `vrtg-replay`), `VRTG_WORK` (scratch space, default
`/dev/shm/vrtg-replay`), `VRTG_J_SIZE`, `VRTG_P_SIZE` (at least 1 GiB more
than the image: the cache keeps 1 GiB of headroom), `VRTG_LOG_SIZE`,
`VRTG_MNT_J`, `VRTG_MNT_P`, `VRTG_PLAN_ARGS`, `MUTATION_GUARDS`.

## Limits

- The agent runs in process (the harness runner), with the harness's host
  stand-ins; the pool and the store are real files on the real filesystems
  of the test VM.
- The cross product is covering plus random by default; `-exhaustive` is
  practical only for short recordings.
- A pool registration counts as acknowledged when the admin command
  returned; it has no task reference to ask about afterwards.
