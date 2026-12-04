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
> run unless `VRTG_DISPOSABLE_GUEST=1` is set; set it only inside a VM you
> destroy afterwards. The Go parts (parser, enumerator, image builder,
> checker) and their tests need no privilege and run on CI.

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
   position signed after its acknowledgement) and every mark text in order.
3. **Replay** (`guest/replay.sh OUT [plan flags]`). `vrtg-storage-replay
   plan` enumerates the crash states of each log and the cases; each case's
   images are written from a base image, mounted at the recording's mount
   points, and `vrtg-storage-replay check` starts the real agent on them
   through the harness and appends one result line. `xcheck.sh` compares
   the image builder with `replay-log` first.
4. **Summary** (`vrtg-storage-replay summary`).

### Marks: pausing the agent at protocol boundaries

A mark is written to **both** logs while the agent waits: the workload's own
marks (`submit:<op>` before sending, `accepted:<op>` once the agent
answered with a task, `ack:<op>` once it reported the operation
SUCCEEDED), and a mark at every commit of the agent's journal, **before the
commit writes its first page** and **after its anchor record is durable**.
The agent is paused there through the development-build journal point hook
(`daemon.Hooks.JournalPoint`, given by `harness.AgentOptions.JournalPoint`);
the hook runs with the journal locked, so no journal commit can happen
while a mark is written. The workload asks the root helper (`helper_loop` in
`guest/common.sh`) over two named pipes; the helper writes the mark with
`dmsetup message <dev> 0 mark <text>` to the pool device first, then to the
state device, and only then answers. A mark is one word:
`<number>.<kind>:<argument>`, numbered from 0.

Why those two points: the storage protocols order the two devices only
through journal commits. Every pool write a commit relies on is synced
before the commit (so it is durable at the mark before that commit), and
every pool change a commit licenses happens after the commit returned (so
after the mark after it).

### Crash states of one device

dm-log-writes logs entries in completion order. A FLUSH makes every earlier
entry durable; a FUA write is durable once completed; any other write is
volatile until the next FLUSH. For a crash point (the entries before it
completed), the enumerator produces:

- **prefix** at every entry from the start mark to the end mark (every
  completed write survived);
- at every FLUSH: **none** (none of the volatile writes since the previous
  FLUSH survived; FUA writes do), every **single drop** of a window of at
  most 16 volatile writes, or 8 **seeded random subsets** of a larger window
  (the seed derived from `-seed` is recorded in the state), and one **torn**
  state per tear unit, 4 KiB and 512 B (one volatile write keeps a leading
  part, the others survive);
- at every FUA write: the same subsets of the volatile writes before it,
  with that FUA write and the earlier ones surviving and no later one.

Everything before the start mark is the durable base. A state is
`{upto, extra, torn}`: every write before `upto`, the writes in `extra`, and
the leading `torn.bytes` of one write, applied in log order.

### Cross product of the two devices

A J state is **past mark k** when it holds a write logged after mark k. It
can be seen with a P state only if that P state holds every P write that
was **durable when mark k was logged** (and the same the other way round).
Every compatible pair is a possible crash; `plan` takes every state of each
device at least once (its partner drawn among the compatible ones), plus
`-random N` further compatible pairs, or `-exhaustive` for all of them.
Because both marks of a pair are written while the journal is locked and
the pool mark first, the rule never admits an impossible pair; concurrent
pool writes of another binding at a mark can only make it stricter.

A case's **crash mark** is the later of the two devices' last marks before
their crash points: every operation acknowledged at or before it was
acknowledged before the power loss.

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
position recorded after the last acknowledged operation, so that a store
that lost a position a manager saw is quarantined), waits up to 30 s for the
record's tasks to leave RUNNING, asks the agent about every operation
(`TaskStatus`), stops it, scrubs the journal in full, and reads the pool:

| Rule | Verdict when broken |
|---|---|
| The agent reaches `READY` on an uncorrupted state | FAIL |
| Every operation accepted before the crash is still known | FAIL |
| Every operation acknowledged before the crash is `SUCCEEDED` | FAIL |
| A `SUCCEEDED` create whose binding is missing (no delete in flight) | FAIL |
| A `SUCCEEDED` create: the disk starts with the image, the rest is zero, its size is the create's (or the grow's, if the grow succeeded or was in flight), the seed matches the one recorded | SILENT_WRONG |
| A `SUCCEEDED` delete: the binding is gone | SILENT_WRONG |
| A create definitely not performed (`FAILED_CLEAN`) leaves no binding; no binding exists before its create was sent | SILENT_WRONG |
| Every published cache entry's content matches its digest | SILENT_WRONG |
| The journal of a `READY` agent scrubs clean | SILENT_WRONG |
| A corrupted journal is quarantined (not `READY`), or found by the scrub after the run | SILENT_WRONG otherwise |
| A filesystem of the state mounts | FAIL |

The success checks apply whether or not the operation was acknowledged.
In-flight operations may end in any state (held, unknown, failed); they are
recorded as notes.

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
corruption shape, and lists the first 50 cases that did not pass.
`xcheck.jsonl` has one line per mark and barrier per device: the log tag
(`j`, `p` or `d`), the point, the replay-log arguments and `IDENTICAL` or
`DIFFER`. `plan/states-<device>.json` and `plan/plan.jsonl` reproduce every
case from the logs and the seed.

## What counts as a pass

- every run (XFS and ext4, two-device and single-device): **0 FAIL and 0
  SILENT_WRONG**, with at least 2,000 cases per filesystem per topology
  (`run-all.sh` asks for 2,000 random pairs on top of the covering ones);
- `xcheck.jsonl`: every point `IDENTICAL`;
- `mutation.sh`: every storage durability guard (`*-sync-*`) switched off
  is killed (the replay finds a FAIL or SILENT_WRONG, or the workload
  fails) on at least one filesystem, or carries a written masking reason.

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
export VRTG_DISPOSABLE_GUEST=1
bash test/agent-lab/storage/guest/run-all.sh /var/tmp/vrtg-replay-results
# one run:
bash test/agent-lab/storage/guest/record.sh xfs two-device /var/tmp/r/xfs-two
bash test/agent-lab/storage/guest/replay.sh /var/tmp/r/xfs-two -random 2000 -corrupt-every 20 -seed 1
# the mutation runner (needs the source tree and Go in the guest):
REPO=$PWD bash test/agent-lab/storage/guest/mutation.sh xfs /var/tmp/r/mutation
```

Settings: `VRTG_USER` (the unprivileged agent user, created when missing;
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
