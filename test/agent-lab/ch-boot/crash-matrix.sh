#!/usr/bin/env bash
# Crash-recovery matrix and leak test of the cloudhypervisor executor
# (development builds only):
#
#   crash-matrix.sh matrix                    every cell (filters below)
#   crash-matrix.sh cell OP STEP TARGET [PHASE]
#                                             one cell
#   crash-matrix.sh leak [N]                  N create/delete cycles (default
#                                             1000), then the leftover check
#   crash-matrix.sh check                     the leftover check alone
#   crash-matrix.sh image FILE NAME           serve FILE on the loopback image
#                                             server and create VMImage NAME
#
# A cell runs one operation (OP: create, poweroff, poweron, delete) on a VM
# of its own, and kills one component (TARGET: agent, vmm, manager; also
# scope, fs, provider) when the agent logs that the executor starts STEP of
# that operation (PHASE start, the default) or returned from it (PHASE end).
# The step is read from the agent's "operation step" trace, so the kill
# lands at that step and not at a guessed time; KILL_DELAY (seconds, default
# 0) moves it into the step.
#
# The steps per operation are the executor's plans:
#   create    prepare-storage launch boot wait-running
#   poweroff  power-off
#   poweron   boot wait-running
#   delete    stop kill storage-delete forget
#
# After each kill the cell checks, and records PASS or FAIL:
#   - the killed component is running again;
#   - the VM converges to the operation's goal (Running/On, Stopped/Off, or
#     gone) within CONVERGE_TIMEOUT;
#   - at most one VMM runs for the VM, and it runs in the VM's leaf;
#   - no operation ended OutcomeUnknown (any outcome_unknown event of the
#     agent in the cell is listed with its reason and fails the cell unless
#     its reason is in ALLOW_UNKNOWN);
#   - after the cell's VM is deleted, nothing is left: no VMM or launcher
#     process, no VM leaf, no uid claim (agent and vmm helper), no binding
#     files, no VM record, no runtime directory.
#
# Leak mode creates and deletes VMs in a loop (create, Running/On, power
# off, Stopped/Off, delete, gone; LEAK_POWER_OFF=no deletes a running VM),
# runs the leftover check every LEAK_CHECK_EVERY cycles and at the end, and
# samples the agent's and the helpers' memory, descriptors and threads and
# the agent's state directory size, so growth shows as a trend. A small raw
# image keeps a cycle short (the executor copies the image per VM; the VMM
# reports Running without a bootable guest): see the image subcommand.
#
# Prerequisites: the boot run of README.md up to and including workload.sh
# (the VMClass ch-small and a VMImage exist; no other VM runs on the host).
# Results: OUT (default /root/ev-crash): summary.tsv, one directory per cell
# or leak run with the agent's journal and the checks.
#
# Filters and knobs (environment): OPS, TARGETS (default agent vmm manager),
# PHASES (default start), STEPS (only these step names), IMAGE (default
# noble-raw), CONVERGE_TIMEOUT (600), TRIGGER_TIMEOUT (900), WAIT_GUEST
# (seconds a delete cell lets the guest boot before the delete, default 60),
# STOP_ON_FAIL (yes), KILL_DELAY (0), ALLOW_UNKNOWN (reasons, space
# separated, default none).
#
# Run as root INSIDE A DISPOSABLE TEST VM only. It kills services and
# deletes VirtualMachines; it never runs against a shared host or cluster.
# Nothing secret is recorded (no user data, no keys).
set -uo pipefail

PROVIDER_NS=${PROVIDER_NS:-infra}
PROVIDER_NAME=${PROVIDER_NAME:-ch}
H=${H:-h1}
OUT=${OUT:-/root/ev-crash}
IMAGE=${IMAGE:-noble-raw}
CLASS=${CLASS:-ch-small}
IMAGE_PORT=${IMAGE_PORT:-8088}
CONVERGE_TIMEOUT=${CONVERGE_TIMEOUT:-600}
TRIGGER_TIMEOUT=${TRIGGER_TIMEOUT:-900}
WAIT_GUEST=${WAIT_GUEST:-60}
STOP_ON_FAIL=${STOP_ON_FAIL:-yes}
KILL_DELAY=${KILL_DELAY:-0}
ALLOW_UNKNOWN=${ALLOW_UNKNOWN:-}
EXCLUDE_UIDS=${EXCLUDE_UIDS:-}
OPS=${OPS:-create poweroff poweron delete}
TARGETS=${TARGETS:-agent vmm manager}
PHASES=${PHASES:-start}
STEPS=${STEPS:-}
LEAK_CHECK_EVERY=${LEAK_CHECK_EVERY:-50}
LEAK_POWER_OFF=${LEAK_POWER_OFF:-yes}
LEAK_STOP_ON_FAIL=${LEAK_STOP_ON_FAIL:-yes}
# LEAK_MAX_SECONDS, when set, starts no new cycle after that many seconds
# (a time-capped run reports the cycles it completed, not N).
LEAK_MAX_SECONDS=${LEAK_MAX_SECONDS:-}

K="kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml"
AGENT=vrtg-agent-$H
MANAGER=virtrigaud-manager
RT=/run/virtrigaud-agent/ch
STATE=/var/lib/vrtg-agent-$H/cloudhypervisor-executor
POOL=${POOL:-/srv/vrtg/pool-a}
SCOPE=/sys/fs/cgroup/vrtg.slice/vrtg-vms.scope
VMM_UIDS=/var/lib/virtrigaud-helper-vmm/vm-uids.json
WWW=/srv/lab-www
PREFIX=crash
SUMMARY=$OUT/summary.tsv
mkdir -p "$OUT"
[ -f "$SUMMARY" ] || printf 'time\tcell\ttriggered\tconverge_s\tresult\tnotes\n' > "$SUMMARY"

log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*"; }
# ts is a journalctl --since of one second ago (epoch form: no time zone).
ts() { echo "@$(($(date +%s) - 1))"; }
secs() { date +%s; }

plan() {
  case "$1" in
  create) echo "prepare-storage launch boot wait-running" ;;
  poweroff) echo "power-off" ;;
  poweron) echo "boot wait-running" ;;
  delete) echo "stop kill storage-delete forget" ;;
  *) return 1 ;;
  esac
}

kind_of() {
  case "$1" in
  create) echo OPERATION_KIND_CREATE ;;
  poweroff) echo OPERATION_KIND_POWER_OFF ;;
  poweron) echo OPERATION_KIND_POWER_ON ;;
  delete) echo OPERATION_KIND_DELETE ;;
  esac
}

unit_of() {
  case "$1" in
  agent) echo "$AGENT" ;;
  vmm) echo vrtg-helper-vmm.service ;;
  scope) echo vrtg-helper-scope.service ;;
  fs) echo vrtg-helper-fs.service ;;
  manager) echo "$MANAGER" ;;
  provider) echo "" ;;
  *) return 1 ;;
  esac
}

# ---- the VirtualMachine -----------------------------------------------------

apply_vm() { # NAME POWER
  $K apply -f - >/dev/null <<EOF
apiVersion: infra.virtrigaud.io/v1beta1
kind: VirtualMachine
metadata: {name: $1, namespace: $PROVIDER_NS, labels: {virtrigaud.io/lab: crash-matrix}}
spec:
  providerRef: {name: $PROVIDER_NAME}
  classRef: {name: $CLASS}
  imageRef: {name: $IMAGE}
  powerState: "$2"
  userData:
    cloudInit:
      inline: |
        #cloud-config
        final_message: "VRTG-CRASH cloud-init finished"
EOF
}

vm_uid() { $K -n "$PROVIDER_NS" get vm "$1" -o jsonpath='{.metadata.uid}' 2>/dev/null; }
vm_state() { $K -n "$PROVIDER_NS" get vm "$1" -o jsonpath='{.status.phase}/{.status.powerState}' 2>/dev/null; }
set_power() { $K -n "$PROVIDER_NS" patch vm "$1" --type merge -p "{\"spec\":{\"powerState\":\"$2\"}}" >/dev/null; }

wait_state() { # NAME WANT TIMEOUT
  local end=$(($(secs) + $3))
  while [ "$(secs)" -lt "$end" ]; do
    [ "$(vm_state "$1")" = "$2" ] && return 0
    sleep 2
  done
  return 1
}

wait_gone() { # NAME TIMEOUT
  local end=$(($(secs) + $2))
  while [ "$(secs)" -lt "$end" ]; do
    $K -n "$PROVIDER_NS" get vm "$1" >/dev/null 2>&1 || return 0
    sleep 2
  done
  return 1
}

goal_of() {
  case "$1" in
  create | poweron) echo Running/On ;;
  poweroff) echo Stopped/Off ;;
  delete) echo gone ;;
  esac
}

wait_goal() { # NAME OP TIMEOUT
  if [ "$2" = delete ]; then wait_gone "$1" "$3"; else wait_state "$1" "$(goal_of "$2")" "$3"; fi
}

# ---- the trigger and the kill -------------------------------------------------

# match reads the agent's JSON log lines and exits 0 at the first
# "operation step" line of the VM, operation kind, step and phase given.
MATCH='
import json, sys
vm, kind, step, phase = sys.argv[1:5]
for line in sys.stdin:
    try:
        d = json.loads(line)
    except ValueError:
        continue
    if d.get("msg") == "operation step" and d.get("vm") == vm and d.get("kind") == kind \
            and d.get("step") == step and d.get("phase") == phase:
        print(d.get("time", ""), d.get("op", ""), flush=True)
        sys.exit(0)
sys.exit(1)
'

kill_target() {
  local u
  case "$1" in
  provider)
    $K -n "$PROVIDER_NS" get pod -o name | grep "provider-$PROVIDER_NS-$PROVIDER_NAME" |
      xargs -r $K -n "$PROVIDER_NS" delete --force --grace-period=0 >/dev/null 2>&1 ;;
  *)
    u=$(unit_of "$1")
    systemctl kill -s SIGKILL --kill-whom=main "$u" ;;
  esac
}

# arm starts the trigger in the background: it follows the agent's journal
# from SINCE, and kills TARGET at the first matching step line, writing the
# time to FLAG.
arm() { # SINCE UID KIND STEP PHASE TARGET FLAG
  (
    if python3 -I -u -c "$MATCH" "$2" "$3" "$4" "$5" \
      < <(timeout "$TRIGGER_TIMEOUT" journalctl -u "$AGENT" -o cat -f --no-pager --since "$1") > "$7.match"; then
      [ "$KILL_DELAY" = 0 ] || sleep "$KILL_DELAY"
      kill_target "$6"
      date +%s > "$7"
    fi
  ) &
  ARM_PID=$!
}

disarm() {
  [ -n "${ARM_PID:-}" ] || return 0
  kill "$ARM_PID" 2>/dev/null
  wait "$ARM_PID" 2>/dev/null
  ARM_PID=
}

# up waits until TARGET runs again (a systemd unit restarts by its own
# Restart=; a socket-activated helper that is not running is up when its
# socket listens). The agent is up once it accepts operations again.
up() { # TARGET SINCE
  local u end=$(($(secs) + 180))
  case "$1" in
  provider)
    $K -n "$PROVIDER_NS" rollout status deploy/"virtrigaud-provider-$PROVIDER_NS-$PROVIDER_NAME" --timeout=180s >/dev/null 2>&1
    return ;;
  esac
  u=$(unit_of "$1")
  while [ "$(secs)" -lt "$end" ]; do
    case "$1" in
    agent)
      systemctl is-active -q "$u" &&
        journalctl -u "$u" -o cat --no-pager --since "$2" | grep -q 'the host accepts operations again' && return 0 ;;
    vmm | scope | fs)
      systemctl is-active -q "${u%.service}.socket" && ! systemctl is-failed -q "$u" && return 0 ;;
    *)
      systemctl is-active -q "$u" && return 0 ;;
    esac
    sleep 2
  done
  return 1
}

# ---- checks -------------------------------------------------------------------

# one_vmm: at most one VMM for the VM, in its leaf; none for a VM that must
# be stopped or gone.
one_vmm() { # UID WANT_RUNNING
  local pids n=0 bad=0 p
  pids=$(pgrep -x cloud-hyperviso)
  for p in $pids; do
    n=$((n + 1))
    grep -q "vrtg-vms.scope/vms/$1\$" "/proc/$p/cgroup" 2>/dev/null || { echo "VMM pid $p is not in the leaf of $1: $(cat "/proc/$p/cgroup" 2>/dev/null)"; bad=1; }
  done
  if [ "$2" = yes ] && [ "$n" -ne 1 ]; then echo "$n VMMs run, want 1"; bad=1; fi
  if [ "$2" = no ] && [ "$n" -ne 0 ]; then echo "$n VMMs run, want 0"; bad=1; fi
  return $bad
}

# unknowns lists the agent's outcome_unknown events since SINCE, one reason
# per line.
unknowns() {
  journalctl -u "$AGENT" -o cat --no-pager --since "$1" | python3 -I -c '
import json, sys
for line in sys.stdin:
    try:
        d = json.loads(line)
    except ValueError:
        continue
    if d.get("msg") == "operation event" and d.get("event") == "outcome_unknown":
        print(d.get("reason") or "-", d.get("kind", ""), d.get("vm", ""), d.get("op", ""))'
}

unexplained() { # reads unknowns lines, prints those whose reason is not allowed
  local r rest
  while read -r r rest; do
    case " $ALLOW_UNKNOWN " in *" $r "*) ;; *) echo "$r $rest" ;; esac
  done
}

empty_dir() { [ ! -d "$1" ] || [ -z "$(find "$1" -mindepth 1 -maxdepth 1 -print -quit 2>/dev/null)" ]; }
# entries DIR [d|f] [content] lists DIR's entries (directories only with
# d) that do not belong to a VM in EXCLUDE_UIDS (a VM held on the host on
# purpose, reported apart): by name, or with content by the file's text.
entries() {
  local e x skip
  [ -d "$1" ] || return 0
  for e in "$1"/*; do
    [ -e "$e" ] || continue
    [ "${2:-}" = d ] && [ ! -d "$e" ] && continue
    skip=no
    for x in $EXCLUDE_UIDS; do
      case "$e" in *"$x"*) skip=yes ;; esac
      [ "${3:-}" = content ] && grep -qs "$x" "$e" && skip=yes
    done
    [ $skip = yes ] || echo "$e"
  done
}

# no_subdir: a cgroup directory always holds its interface files; only a
# child directory (a leaf) counts.
no_subdir() { [ ! -d "$1" ] || [ -z "$(find "$1" -mindepth 1 -maxdepth 1 -type d -print -quit 2>/dev/null)" ]; }

# check_clean is the leftover check: with UID, for that VM; without, for
# every VM (nothing at all may be left).
check_clean() { # [UID]
  local u=${1:-} bad=0 f
  item() { if eval "$2"; then echo "PASS $1"; else echo "FAIL $1"; bad=1; fi; }
  item "no VMM process" '! pgrep -x cloud-hyperviso >/dev/null'
  item "no launcher process" '! pgrep -x vrtg-launcher >/dev/null'
  if [ -n "$u" ]; then
    item "no VM leaf" "[ ! -e '$SCOPE/vms/$u' ]"
    item "no runtime directory" "[ ! -e '$RT/$u' ]"
    item "no vmm helper uid claim" "! grep -q '$u' '$VMM_UIDS' 2>/dev/null"
    item "no agent uid claim or VM record" "[ -z \"\$(find '$STATE' -name '*$u*' -print -quit 2>/dev/null)\" ] && ! grep -rqs '$u' '$STATE'"
    item "no binding files" "[ ! -e '$POOL/vms/$u' ]"
  else
    item "no VM leaf" "[ -z \"\$(entries '$SCOPE/vms' d)\" ]"
    item "no populated helper leaf" "! grep -qs 'populated 1' '$SCOPE'/helpers/*/cgroup.events"
    item "no runtime directory" "[ -z \"\$(entries '$RT')\" ]"
    item "no vmm helper uid claim" "python3 -I -c 'import json,sys; d=json.load(open(sys.argv[1])); x=sys.argv[2].split(); sys.exit(1 if [k for k in d.get(\"bindings\") or {} if k not in x] else 0)' '$VMM_UIDS' '$EXCLUDE_UIDS'"
    item "no agent VM record" "[ -z \"\$(entries '$STATE/vms')\" ]"
    item "no agent uid claim" "[ -z \"\$(entries '$STATE/uids' f content)\" ]"
    item "no lab VirtualMachine" "[ -z \"\$($K -n '$PROVIDER_NS' get vm -l virtrigaud.io/lab=crash-matrix -o name 2>/dev/null)\" ]"
    item "no binding files" "[ -z \"\$(entries '$POOL/vms')\" ]"
  fi
  item "no staging files" "empty_dir '$POOL/staging'"
  f=$(find "$POOL/trash" -mindepth 1 -maxdepth 1 2>/dev/null | wc -l)
  echo "INFO trash entries: $f"
  return $bad
}

# sample prints one line of resource figures: the agent's and helpers'
# memory (kB), descriptors and threads, the state directory size (kB).
sample() {
  local name p line="$(date -u +%FT%TZ)"
  for name in "$AGENT" vrtg-helper-vmm.service vrtg-helper-scope.service vrtg-helper-fs.service; do
    p=$(systemctl show -p MainPID --value "$name" 2>/dev/null)
    if [ -n "$p" ] && [ "$p" != 0 ] && [ -d "/proc/$p" ]; then
      line="$line	$name rss=$(awk '/^VmRSS:/ {print $2}' "/proc/$p/status") fds=$(find "/proc/$p/fd" -mindepth 1 -maxdepth 1 2>/dev/null | wc -l) threads=$(awk '/^Threads:/ {print $2}' "/proc/$p/status")"
    else
      line="$line	$name down"
    fi
  done
  printf '%s\tstate_kb=%s\n' "$line" "$(du -sk "/var/lib/vrtg-agent-$H" 2>/dev/null | cut -f1)"
}

record() { # CELL TRIGGERED CONVERGE RESULT NOTES
  printf '%s\t%s\t%s\t%s\t%s\t%s\n' "$(date -u +%FT%TZ)" "$1" "$2" "$3" "$4" "$5" >> "$SUMMARY"
  log "$1: $4 (triggered: $2, converge: $3 s) $5"
}

# ---- one cell -----------------------------------------------------------------

cell() { # OP STEP TARGET [PHASE]
  local op=$1 step=$2 target=$3 phase=${4:-start}
  local name="$PREFIX-$op-$step-$target-$phase" dir uid since t0 goal notes="" result=PASS trig=no conv=-
  plan "$op" | tr ' ' '\n' | grep -qx "$step" || { echo "step $step is not in the $op plan: $(plan "$op")" >&2; return 2; }
  unit_of "$target" >/dev/null || { echo "unknown target $target" >&2; return 2; }
  name=$(echo "$name" | tr -c 'a-z0-9-\n' '-' | cut -c1-63)
  dir=$OUT/$name-$(date -u +%H%M%S)
  mkdir -p "$dir"
  log "cell $op/$step/$target/$phase: VM $name"

  # The precondition: a VM in the state the operation starts from.
  if [ "$op" != create ]; then
    apply_vm "$name" On
    wait_state "$name" Running/On "$CONVERGE_TIMEOUT" || { record "$op/$step/$target/$phase" no - FAIL "precondition: the VM did not reach Running/On ($(vm_state "$name"))"; cleanup_vm "$name"; return 1; }
    if [ "$op" = poweron ]; then
      set_power "$name" Off
      wait_state "$name" Stopped/Off "$CONVERGE_TIMEOUT" || { record "$op/$step/$target/$phase" no - FAIL "precondition: the VM did not reach Stopped/Off"; cleanup_vm "$name"; return 1; }
    fi
    [ "$op" = delete ] && sleep "$WAIT_GUEST"
  fi

  # The operation, with the trigger armed from just before it.
  since=$(ts); t0=$(secs)
  if [ "$op" = create ]; then
    apply_vm "$name" On
  fi
  uid=$(vm_uid "$name")
  arm "$since" "$uid" "$(kind_of "$op")" "$step" "$phase" "$target" "$dir/killed"
  case "$op" in
  poweroff) set_power "$name" Off ;;
  poweron) set_power "$name" On ;;
  delete) $K -n "$PROVIDER_NS" delete vm "$name" --wait=false >/dev/null ;;
  esac

  # Converge: the goal, the killed component up again.
  goal=$(goal_of "$op")
  if wait_goal "$name" "$op" "$CONVERGE_TIMEOUT"; then conv=$(($(secs) - t0)); else result=FAIL; notes="$notes; did not converge to $goal ($(vm_state "$name"))"; fi
  # A trigger that did not fire by the goal will not fire (the step ran
  # without the line, or the cell's operation never reached it).
  sleep 2
  disarm
  if [ -s "$dir/killed" ]; then
    trig="yes@$(date -u -d "@$(cat "$dir/killed")" +%FT%TZ)"
    up "$target" "@$(cat "$dir/killed")" || { result=FAIL; notes="$notes; $target did not come back"; }
    # After a kill the VM must (still) be at its goal once everything is up.
    wait_goal "$name" "$op" "$CONVERGE_TIMEOUT" || { result=FAIL; notes="$notes; left the goal after the restart ($(vm_state "$name"))"; }
  else
    notes="$notes; step line not seen: no kill (a cell to look at, not a pass)"
    result=NOKILL
  fi

  # Invariants.
  if [ "$op" != delete ]; then
    want=no; [ "$goal" = Running/On ] && want=yes
    one_vmm "$uid" "$want" > "$dir/vmm.txt" 2>&1 || { result=FAIL; notes="$notes; VMM check: $(tr '\n' ' ' < "$dir/vmm.txt")"; }
  fi
  unknowns "$since" > "$dir/unknowns.txt"
  if [ -s "$dir/unknowns.txt" ]; then
    notes="$notes; outcome_unknown: $(tr '\n' ';' < "$dir/unknowns.txt")"
    [ -n "$(unexplained < "$dir/unknowns.txt")" ] && result=FAIL
  fi

  # Delete the cell's VM (not under test) and check nothing is left.
  [ "$op" = delete ] || cleanup_vm "$name"
  if wait_gone "$name" "$CONVERGE_TIMEOUT"; then
    sleep 5
    check_clean "$uid" > "$dir/clean.txt" 2>&1 || { result=FAIL; notes="$notes; leftovers: $(grep FAIL "$dir/clean.txt" | tr '\n' ' ')"; }
  else
    result=FAIL; notes="$notes; the cell's VM was not deleted"
  fi
  journalctl -u "$AGENT" -o cat --no-pager --since "$since" > "$dir/agent.log"
  journalctl -u vrtg-helper-vmm -u vrtg-helper-scope -u vrtg-helper-fs -o cat --no-pager --since "$since" > "$dir/helpers.log"
  journalctl -u "$MANAGER" -o cat --no-pager --since "$since" > "$dir/manager.log"
  $K -n "$PROVIDER_NS" get events --field-selector "involvedObject.name=$name" > "$dir/events.txt" 2>&1
  record "$op/$step/$target/$phase" "$trig" "$conv" "$result" "${notes#; }"
  [ "$result" != FAIL ]
}

cleanup_vm() {
  $K -n "$PROVIDER_NS" delete vm "$1" --wait=false >/dev/null 2>&1
  wait_gone "$1" "$CONVERGE_TIMEOUT"
}

matrix() {
  local op step target phase rc=0
  for op in $OPS; do
    for step in $(plan "$op"); do
      [ -z "$STEPS" ] || case " $STEPS " in *" $step "*) ;; *) continue ;; esac
      for target in $TARGETS; do
        for phase in $PHASES; do
          if ! cell "$op" "$step" "$target" "$phase"; then
            rc=1
            if [ "$STOP_ON_FAIL" = yes ]; then
              log "stopping at the first failed cell (STOP_ON_FAIL=yes)"
              return 1
            fi
          fi
        done
      done
    done
  done
  log "matrix done; results in $SUMMARY"
  check_clean | tee "$OUT/final-clean.txt"
  return $rc
}

# ---- the leak test --------------------------------------------------------------

leak() { # [N]
  local n=${1:-1000} i name dir since t0 fails=0 uid start ncyc=0
  dir=$OUT/leak-$(date -u +%m%d-%H%M%S)
  mkdir -p "$dir"
  since=$(ts)
  log "leak test: $n cycles, results in $dir"
  check_clean > "$dir/clean-before.txt" 2>&1 || { log "not clean before the run: $(grep FAIL "$dir/clean-before.txt" | tr '\n' ' ')"; return 1; }
  sample > "$dir/samples.tsv"
  printf 'cycle\tcreate_s\toff_s\tdelete_s\tresult\n' > "$dir/cycles.tsv"
  start=$(secs)
  for i in $(seq 1 "$n"); do
    if [ -n "$LEAK_MAX_SECONDS" ] && [ $(($(secs) - start)) -ge "$LEAK_MAX_SECONDS" ]; then
      log "time cap of $LEAK_MAX_SECONDS s reached after $ncyc cycles"
      break
    fi
    ncyc=$i
    name=$PREFIX-leak-$i
    local r=PASS c=- o=- d=-
    t0=$(secs)
    apply_vm "$name" On
    uid=$(vm_uid "$name")
    if wait_state "$name" Running/On "$CONVERGE_TIMEOUT"; then c=$(($(secs) - t0)); else r="FAIL create ($(vm_state "$name"))"; fi
    if [ "$LEAK_POWER_OFF" = yes ] && [ "$r" = PASS ]; then
      t0=$(secs); set_power "$name" Off
      if wait_state "$name" Stopped/Off "$CONVERGE_TIMEOUT"; then o=$(($(secs) - t0)); else r="FAIL power-off ($(vm_state "$name"))"; fi
    fi
    t0=$(secs)
    $K -n "$PROVIDER_NS" delete vm "$name" --wait=false >/dev/null
    if wait_gone "$name" "$CONVERGE_TIMEOUT"; then d=$(($(secs) - t0)); else r="FAIL delete"; fi
    if [ "$r" = PASS ]; then
      sleep 1
      check_clean "$uid" > "$dir/clean-$i.txt" 2>&1 && rm -f "$dir/clean-$i.txt" || r="FAIL leftovers"
    fi
    printf '%s\t%s\t%s\t%s\t%s\n' "$i" "$c" "$o" "$d" "$r" >> "$dir/cycles.tsv"
    if [ "$r" != PASS ]; then
      fails=$((fails + 1))
      log "cycle $i: $r"
      if [ "$LEAK_STOP_ON_FAIL" = yes ]; then
        cleanup_vm "$name"
        break
      fi
      cleanup_vm "$name"
    fi
    if [ $((i % LEAK_CHECK_EVERY)) = 0 ]; then
      sample >> "$dir/samples.tsv"
      check_clean > "$dir/clean-at-$i.txt" 2>&1 || { fails=$((fails + 1)); log "cycle $i: leftovers $(grep FAIL "$dir/clean-at-$i.txt" | tr '\n' ' ')"; }
      log "cycle $i of $n: $fails failures so far"
    fi
  done
  sample >> "$dir/samples.tsv"
  check_clean > "$dir/clean-after.txt" 2>&1 || fails=$((fails + 1))
  unknowns "$since" > "$dir/unknowns.txt"
  [ -s "$dir/unknowns.txt" ] && fails=$((fails + 1))
  journalctl -u "$AGENT" -o cat --no-pager --since "$since" | grep -E '"level":"(ERROR|WARN)"' > "$dir/agent-errors.log"
  log "leak test: $ncyc of $n cycles in $(($(secs) - start)) s, $fails failures"
  record "leak/$ncyc-of-$n" - - "$([ "$fails" = 0 ] && echo PASS || echo FAIL)" "cycles in $dir/cycles.tsv; $fails failures; outcome_unknown: $(wc -l < "$dir/unknowns.txt"); samples first/last: $(head -1 "$dir/samples.tsv" | cut -f2) / $(tail -1 "$dir/samples.tsv" | cut -f2)"
  cat "$dir/clean-after.txt"
  [ "$fails" = 0 ]
}

# ---- an image for the leak test ---------------------------------------------------

image() { # FILE NAME
  local f=${1:?raw image file} name=${2:?VMImage name} base sum
  base=$(basename "$f")
  install -d -m 0755 "$WWW/images"
  [ -f "$WWW/images/$base" ] || cp --sparse=always "$f" "$WWW/images/$base"
  chmod 0644 "$WWW/images/$base"
  sum=$(sha256sum "$WWW/images/$base" | cut -d' ' -f1)
  curl -fsI "http://127.0.0.1:$IMAGE_PORT/images/$base" >/dev/null || { echo "the loopback image server does not serve $base (run workload.sh first)" >&2; return 1; }
  $K apply -f - >/dev/null <<EOF
apiVersion: infra.virtrigaud.io/v1beta1
kind: VMImage
metadata: {name: $name, namespace: $PROVIDER_NS}
spec:
  source:
    http:
      url: http://127.0.0.1:$IMAGE_PORT/images/$base
      format: raw
      checksum: "$sum"
      checksumType: sha256
EOF
  log "VMImage $PROVIDER_NS/$name: $base sha256 $sum"
}

trap disarm EXIT
case "${1:-}" in
matrix) matrix ;;
cell) shift; cell "$@" ;;
leak) shift; leak "$@" ;;
check) check_clean ;;
image) shift; image "$@" ;;
*) sed -n '2,15p' "$0"; exit 2 ;;
esac
