#!/usr/bin/env bash
# sweep.sh — crash-safe cleanup for the e2e slot.
# Sourced by run.sh and purge-leftovers.sh; also runnable standalone
# (define E2E_REGISTRY first for sweep_registry).

# e2e_stop_pytest PGID GRACE is run.sh's INT/TERM/HUP trap once pytest
# has started: SIGTERM to pytest's process group PGID, then SIGKILL once
# GRACE seconds pass or the group is gone, whichever is first. It runs
# once: a second signal (a double Ctrl-C, HUP plus TERM from a closing
# terminal) would SIGTERM the group again mid-grace and kill the
# `devm teardown` a fixture started in answer to the first.
e2e_stop_pytest() {
    local pgid="$1" grace="$2"
    [ -n "${_E2E_STOPPING:-}" ] && return
    _E2E_STOPPING=1
    echo "=== e2e: caught signal, terminating pytest ===" >&2
    # PID reuse: each signal goes to the group only right after a
    # `pgrep -g` saw it alive. A group with a live member holds its ID, so
    # no other group can take it, and reuse in the moment between needs
    # macOS's sequential PID counter to wrap (about 100,000 forks).
    pgrep -g "$pgid" >/dev/null && kill -TERM -- -"$pgid" 2>/dev/null
    # Wait on the whole process group: uv exits on SIGTERM before the
    # pytest under it has finished its cleanup. Each pass's check is also
    # the one the SIGKILL follows.
    local start=$SECONDS
    while pgrep -g "$pgid" >/dev/null; do
        if _e2e_elapsed_over "$start" "$grace"; then
            kill -KILL -- -"$pgid" 2>/dev/null
            break
        fi
        sleep 1
    done
    return 0
}

# _e2e_elapsed_over START SECONDS: has more than SECONDS passed since
# START, a reading of $SECONDS? Bounds are measured on the clock, never by
# counting loop passes: each pass forks, and under load a pass takes far
# longer than its sleep. $SECONDS has whole-second steps, so a bound of N
# holds for more than N and at most N+1 seconds.
_e2e_elapsed_over() {
    [ $((SECONDS - $1)) -gt "$2" ]
}

# shellcheck source=SCRIPTDIR/../../scripts/e2e-slot.sh
source "$(dirname "${BASH_SOURCE[0]}")/../../scripts/e2e-slot.sh"

# _e2e_slot sets, from the e2e identity itself (tools/e2e-slot, through
# scripts/e2e-slot.sh), E2E_RUNDIR, its runtime dir under $HOME, and
# E2E_SOFTNET_DIR, its softnet control socket dir. Run by each function
# that needs them, not when this file is sourced, and once per shell.
# Returns 1, saying why, if it cannot.
#
# The softnet dir is under /tmp, not $HOME, so a selftest cannot sandbox
# it through HOME: E2E_SELFTEST_SOFTNET_DIR replaces it, and is refused
# unless E2E_SELFTEST is set, which only `just e2e-selftest` sets.
_e2e_slot() {
    [ -n "${_E2E_SLOT_LOADED:-}" ] && return 0
    local repo
    repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)" || return 1
    e2e_slot_load "$repo" RUNTIME_DIR SOFTNET_SOCK_DIR || return 1
    E2E_RUNDIR=$E2E_SLOT_RUNTIME_DIR
    E2E_SOFTNET_DIR=$E2E_SLOT_SOFTNET_SOCK_DIR
    if [ -n "${E2E_SELFTEST_SOFTNET_DIR:-}" ]; then
        if [ -z "${E2E_SELFTEST:-}" ]; then
            echo "e2e sweep: refusing E2E_SELFTEST_SOFTNET_DIR outside \`just e2e-selftest\`" >&2
            return 1
        fi
        E2E_SOFTNET_DIR=$E2E_SELFTEST_SOFTNET_DIR
    fi
    _E2E_SLOT_LOADED=1
}

# _e2e_python MODULE ARG... runs an e2e helper module (e2e/helpers/*) in
# the e2e project's environment.
_e2e_python() {
    local e2e_dir
    e2e_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)" || return 1
    (cd "$e2e_dir" && uv run --quiet python -m "$@")
}

# _e2e_mutagen runs the e2e slot's mutagen CLI against the slot's own
# mutagen daemon. MUTAGEN_DISABLE_AUTOSTART: with no daemon running the
# call fails instead of starting one.
_e2e_mutagen() {
    MUTAGEN_DATA_DIRECTORY="$E2E_RUNDIR/mutagen/data" \
        MUTAGEN_SSH_PATH="$E2E_RUNDIR/mutagen-ssh-dir" \
        MUTAGEN_DISABLE_AUTOSTART=1 \
        "$E2E_RUNDIR/bin/mutagen" "$@"
}

# terminate_e2e_mutagen_sessions PROJECT... terminates every mutagen
# session of each PROJECT in the e2e slot: devm-PROJECT-<label> per repo
# or volume, and devm-PROJECT-config-sync. A session outlives its deleted VM
# for good (mutagen reloads it on every restart and keeps redialing), so
# the sweep must end it. Returns 1, naming what is left, if the list or
# any terminate fails.
terminate_e2e_mutagen_sessions() {
    [ $# -gt 0 ] || return 0
    _e2e_slot || return 1
    local out id name p rc=0
    if ! out=$(_e2e_mutagen sync list --template '{{range .}}{{.Identifier}} {{.Name}}{{"\n"}}{{end}}' 2>&1); then
        echo "e2e sweep: mutagen sync list failed, sessions of $* left in place: $out" >&2
        return 1
    fi
    while read -r id name; do
        [ -z "$id" ] && continue
        for p in "$@"; do
            if [[ "$name" == "devm-$p-"* ]]; then
                echo "  mutagen sync terminate $name" >&2
                if ! out=$(_e2e_mutagen sync terminate "$id" 2>&1); then
                    echo "e2e sweep: could not terminate mutagen session $name: $out" >&2
                    rc=1
                fi
                break
            fi
        done
    done <<<"$out"
    return $rc
}

# _e2e_tart_names prints the name of every VM tart lists. Returns 1,
# saying why, if tart list fails: a broken check never reads as "no VMs".
_e2e_tart_names() {
    local out
    if ! out=$(tart list 2>&1); then
        echo "e2e sweep: tart list failed: $out" >&2
        return 1
    fi
    awk 'NR>1 {print $2}' <<<"$out"
}

# _e2e_vm_exists NAME: does tart list a VM named NAME? Returns 0 if so,
# 1 if not, 2 if tart list failed.
_e2e_vm_exists() {
    local names
    names=$(_e2e_tart_names) || return 2
    grep -qxF -- "$1" <<<"$names"
}

# sweep_registry removes resources the CURRENT run registered but whose
# fixtures never got to clean up (pytest SIGKILL, wedged worker), and
# records as leaks the ones registry.remove found and cleaned. Returns 1
# if a check could not run, a sandbox's mutagen sessions could not be
# terminated, or a resource survived its removal.
sweep_registry() {
    [ -z "${E2E_REGISTRY:-}" ] && return 0
    [ -s "$E2E_REGISTRY" ] || return 0
    # An evidence entry names logs kept on purpose, not a resource to sweep.
    grep -qv "^evidence"$'\t' "$E2E_REGISTRY" || return 0
    echo "=== e2e: sweeping leaked resources ==="
    local rc=0
    while IFS=$'\t' read -r kind val; do
        [ -z "$kind" ] && continue
        case "$kind" in
            sandbox)
                local exists=0
                _e2e_vm_exists "$val" || exists=$?
                case "$exists" in
                    0)
                        _e2e_leak vm "$val"
                        terminate_e2e_mutagen_sessions "$val" || rc=1
                        echo "  tart delete $val"
                        tart stop "$val" >/dev/null 2>&1 || true
                        tart delete "$val" >/dev/null 2>&1 || true
                        exists=0
                        _e2e_vm_exists "$val" || exists=$?
                        if [ "$exists" != 1 ]; then
                            echo "e2e sweep: tart VM $val is still present (or unknown) after its delete" >&2
                            rc=1
                        fi
                        ;;
                    1) terminate_e2e_mutagen_sessions "$val" || rc=1 ;;
                    *) echo "e2e sweep: could not check for tart VM $val" >&2; rc=1 ;;
                esac
                ;;
            workspace)
                if [ -e "$val" ]; then
                    _e2e_leak tmp "$val"
                    echo "  rm -rf $val"
                    rm -rf "$val" >/dev/null 2>&1 || true
                    if [ -e "$val" ]; then
                        echo "e2e sweep: $val is still present after rm -rf" >&2
                        rc=1
                    fi
                fi
                ;;
            # A resource a fixture left and registry.remove cleaned up:
            # a leak of this run, whatever cleaned it.
            leak) _e2e_leak_lines <<<"$val" ;;
            # A project's logs, kept as evidence unless a passing test
            # settled them.
            evidence) ;;
            *)
                echo "  (unknown kind: $kind)"
                ;;
        esac
    done < "$E2E_REGISTRY"
    return $rc
}

# E2E_LEAKS collects, as `kind<TAB>value`, every leftover a sweep found
# since run.sh last cleared it. run.sh clears it after its pre-run sweep,
# which cleans a previous run's debris, so what the sweeps at the end of
# the run add is what this run left (see e2e_report_leaks).
E2E_LEAKS=()

# _e2e_leak KIND VALUE records one leftover a sweep found.
_e2e_leak() {
    E2E_LEAKS+=("$1"$'\t'"$2")
}

# _e2e_leak_lines records each `kind<TAB>value` line of its input.
_e2e_leak_lines() {
    local line
    while IFS= read -r line; do
        [ -n "$line" ] && E2E_LEAKS+=("$line")
    done
}

# e2e_report_leaks names every recorded leftover and returns 1 if there
# is any: leaking is a bug even when the sweep cleaned it up.
e2e_report_leaks() {
    [ "${#E2E_LEAKS[@]}" -eq 0 ] && return 0
    echo "=== e2e: run leaked ${#E2E_LEAKS[@]} leftover(s) ===" >&2
    printf '  %s\n' "${E2E_LEAKS[@]}" >&2
    return 1
}

# How long leftover processes get to exit on SIGTERM before SIGKILL.
# Only e2e/tests/test_e2e_slot_leftovers.py overrides it.
E2E_TERM_WAIT="${E2E_TERM_WAIT:-10}"

# _e2e_stop_procs PID... stops leftover processes: SIGTERM, a wait of up
# to E2E_TERM_WAIT seconds for all of them, then SIGKILL for any still
# there. A softnet removes its control socket only when it exits on its
# own, so for each one SIGKILL stops, the socket it served (read from its
# open files beforehand) is removed here, once nothing holds it. Each
# signal goes only to the process listed (pid plus start time). Returns
# 1 if a process survives SIGKILL.
_e2e_stop_procs() {
    _e2e_slot || return 1
    local pid owner owners=() start sock other rc=0
    for pid in "$@"; do
        owner=$(_e2e_lock_owner "$pid")
        [ "$owner" = "$pid " ] && continue # already gone
        _e2e_leak proc "$pid $(ps -o command= -p "$pid" 2>/dev/null)"
        # A softnet unlinks its socket path on a SIGTERM exit; if a new
        # softnet holds that path now, only SIGKILL leaves it alone.
        sock=$(_e2e_softnet_sock_of "$pid")
        other=""
        [ -n "$sock" ] && other=$(lsof -t "$sock" 2>/dev/null | grep -vx "$pid" | head -1)
        if [ -n "$other" ]; then
            echo "  pid $pid: $sock is bound again by pid $other; SIGKILL" >&2
            _e2e_kill_owner KILL "$owner"
            if ! _e2e_wait_gone "$pid" 5 "$owner"; then
                echo "e2e sweep: pid $pid survived SIGKILL" >&2
                rc=1
            fi
            continue
        fi
        owners+=("$owner")
        _e2e_kill_owner TERM "$owner"
    done
    start=$SECONDS
    for owner in ${owners[@]+"${owners[@]}"}; do
        pid="${owner%% *}"
        _e2e_wait_gone "$pid" $((E2E_TERM_WAIT - (SECONDS - start))) "$owner" && continue
        sock=$(_e2e_softnet_sock_of "$pid")
        echo "  pid $pid did not exit on SIGTERM within ${E2E_TERM_WAIT}s; SIGKILL" >&2
        _e2e_kill_owner KILL "$owner"
        if ! _e2e_wait_gone "$pid" 5 "$owner"; then
            echo "e2e sweep: pid $pid survived SIGKILL" >&2
            rc=1
            continue
        fi
        if [ -n "$sock" ] && [ -S "$sock" ] && ! lsof -t "$sock" >/dev/null 2>&1; then
            echo "  rm $sock (control socket of killed pid $pid)" >&2
            rm -f "$sock"
        fi
    done
    return $rc
}

# _e2e_softnet_sock_of PID prints the unix socket PID has bound in the
# e2e softnet dir, read from its open files; nothing if none.
_e2e_softnet_sock_of() {
    lsof -a -p "$1" -U -Fn 2>/dev/null | sed -n "s|^n\($E2E_SOFTNET_DIR/.*\)|\1|p" | head -1
}

# purge_e2e_leftovers removes everything a PRIOR run (or a run that just
# ended, cleanly or not) left in the e2e slot: e2e-* tart VMs and their
# mutagen sessions (reap_e2e_vms), every
# process whose argv references the e2e identity's runtime dir
# (iron-proxy, softnet, setsid shims, mutagen ssh — the survive-daemon-
# restart design means nothing else ever kills these once their
# project's teardown is missed), then stray mutagen daemons, orphaned
# softnet sockets, stale e2e temp dirs and e2e projects' kept files
# (purge_e2e_slot_leftovers), and expires old evidence logs
# (expire_e2e_evidence_logs). The VMs go first, so no project whose kept
# files are removed is still live.
#
# Scope guarantees:
#   - Only VMs named `e2e-*` (fixture naming, e2e/conftest.py
#     sandbox_name). User VMs and `devm-base` untouched.
#   - The process pattern is the e2e RuntimeDir path — it can never
#     match the prod slot (`.../devm/` vs `.../devm-e2e/`), the e2e
#     daemon itself (argv `$DEVM_E2E_BIN`), or the root
#     helper.
#   - Descendants of the currently-running `devm-e2e serve` daemon are
#     EXCLUDED — its `mutagen sync monitor` subprocess argv matches
#     the runtime-dir pattern but isn't a leftover, it's an in-flight
#     child. Reaping it would just make the daemon's own subscriber
#     reconnect a moment later and inflate the "leftover count".
#
# Known residue: a proxy the still-running e2e daemon tracks in live
# state gets respawned by its watchdog within ~30s of being killed
# here. That only happens for a project whose teardown noop'd against
# a live daemon — rare, bounded to one process, and cleared by the
# next bootstrap. The durable fix is daemon-side orphan GC (TODO).
purge_e2e_leftovers() {
    _e2e_slot || return 1
    # Set by the justfile, which defines where the e2e binary is installed.
    if [ -z "${DEVM_E2E_BIN:-}" ]; then
        echo "e2e sweep: DEVM_E2E_BIN is not set; run this through just" >&2
        return 1
    fi
    local e2e_rundir="$E2E_RUNDIR" rc=0

    reap_e2e_vms || rc=1

    # candidate leftover pids: anything whose argv references the e2e
    # runtime dir path.
    local candidate_pids
    candidate_pids=$(pgrep -f "$e2e_rundir/" 2>/dev/null || true)

    # exclude descendants of the currently-running devm-e2e daemon: they
    # aren't leftovers, they're its own children (mutagen sync monitor,
    # subshells it forked, etc.). This is a POSIX ps-based ancestor
    # walk so it works even when pgrep -P wouldn't help (multi-level
    # descendants).
    local daemon_pid
    daemon_pid=$(pgrep -f "$DEVM_E2E_BIN serve" 2>/dev/null | head -1 || true)

    local pids_to_kill=()
    if [ -n "$candidate_pids" ]; then
        local pid
        for pid in $candidate_pids; do
            if [ -n "$daemon_pid" ] && _is_descendant_of "$pid" "$daemon_pid"; then
                continue
            fi
            pids_to_kill+=("$pid")
        done
    fi

    if [ "${#pids_to_kill[@]}" -gt 0 ]; then
        echo "=== e2e: reaping ${#pids_to_kill[@]} leftover e2e process(es) ===" >&2
        _e2e_stop_procs "${pids_to_kill[@]}" || rc=1
    fi

    purge_e2e_slot_leftovers || rc=1
    expire_e2e_evidence_logs || rc=1
    return $rc
}

# expire_e2e_evidence_logs removes e2e project logs kept as failure
# evidence once they are 2 days old (e2e/helpers/log_expiry.py) and prints
# how many it removed. Cleanup, not a leak: nothing is recorded in
# E2E_LEAKS. Returns 1 if a log could not be removed.
expire_e2e_evidence_logs() {
    if ! _e2e_python helpers.log_expiry; then
        echo "e2e sweep: expiring evidence logs failed" >&2
        return 1
    fi
}

# E2E_RUN_SCOPE, when set, is a file run.sh created once its pre-run
# sweep was done: a log or folder record modified after it is this run's.
# Unset, those two kinds are not looked for, so a sweep never removes an
# earlier run's (an earlier failure's logs are its evidence).
E2E_RUN_SCOPE="${E2E_RUN_SCOPE:-}"

# _e2e_slot_leftovers prints, one per line as `kind<TAB>value`, what
# earlier runs and installs left in the e2e slot:
#   mutagen  "<pid> <start time>" of a `mutagen daemon run` holding the
#            slot's daemon.lock open on a file that has since been
#            deleted. Such a daemon is left running when the slot's
#            runtime dir is deleted under it: its lock is on the deleted
#            file, so another daemon starts beside it. Found by its open
#            files, since mutagen's argv names no data dir.
#   softnet  a control socket in the e2e softnet dir no process holds.
#   tmp      an e2e temp dir or file in $TMPDIR (workspaces, sshd
#            dirs, old registries), except this run's registry.
#   kept, folder, log
#            what e2e projects left: the files `devm teardown` keeps, and
#            (run-scoped) their folder records and unclaimed logs. Listed
#            by e2e/helpers/project_leftovers.py, which holds the e2e
#            project names and paths.
# Read-only. Returns 1 if a check could not run, so a broken check never
# reads as "nothing left".
_e2e_slot_leftovers() {
    _e2e_slot || return 1
    local daemon_dir="$E2E_RUNDIR/mutagen/data/daemon" lock current held out rc pid f

    # Prod's softnet sockets serve the user's live projects.
    case "$(basename "$E2E_SOFTNET_DIR")" in
        devm-e2e-softnet-*) ;;
        *) echo "e2e sweep: refusing to sweep softnet sockets outside the e2e slot: $E2E_SOFTNET_DIR" >&2; return 1 ;;
    esac

    # A stray holds daemon.lock open on an inode that is no longer the
    # file at that path; the live daemon, even one starting right now,
    # holds the current one.
    # The lock's inode is read after every daemon's: a first daemon
    # creating the lock meanwhile then holds the current inode, never
    # an older one.
    lock="$daemon_dir/daemon.lock"
    out=$(pgrep -f '^mutagen daemon run' 2>&1); rc=$?
    case $rc in
        0|1) ;;
        *) echo "e2e sweep: pgrep failed ($rc): $out" >&2; return 1 ;;
    esac
    local holding=()
    for pid in $out; do
        held=$(lsof -p "$pid" -Fin 2>/dev/null | awk -v want="n$lock" '
            /^i/ { i = substr($0, 2) }
            $0 == want { print i }')
        [ -n "$held" ] && holding+=("$pid $held")
    done
    current=$(stat -f %i "$lock" 2>/dev/null)
    for f in ${holding[@]+"${holding[@]}"}; do
        [ "${f#* }" = "$current" ] && continue
        printf 'mutagen\t%s\n' "$(_e2e_lock_owner "${f%% *}")"
    done

    if [ -d "$E2E_SOFTNET_DIR" ]; then
        for f in "$E2E_SOFTNET_DIR"/*.sock; do
            [ -S "$f" ] || continue
            lsof -t "$f" >/dev/null 2>&1 || printf 'softnet\t%s\n' "$f"
        done
    fi

    # Where the e2e suite makes its temp dirs: Python's tempfile and bash's
    # mktemp -t both use $TMPDIR.
    local tmpdir="${TMPDIR:-/tmp}"
    for f in "${tmpdir%/}"/devm-e2e-*; do
        [ -e "$f" ] || [ -L "$f" ] || continue
        [ "$f" = "${E2E_REGISTRY:-}" ] && continue
        [ "$f" = "$E2E_RUN_SCOPE" ] && continue
        # With $TMPDIR unset this is /tmp, which holds the live socket dir.
        [ "$f" = "$E2E_SOFTNET_DIR" ] && continue
        printf 'tmp\t%s\n' "$f"
    done

    if ! out=$(_e2e_python helpers.project_leftovers ${E2E_RUN_SCOPE:+--since "$E2E_RUN_SCOPE"}); then
        echo "e2e sweep: listing project leftovers failed" >&2
        return 1
    fi
    [ -n "$out" ] && printf '%s\n' "$out"
    return 0
}

# purge_e2e_slot_leftovers removes what _e2e_slot_leftovers lists, naming
# each one. Returns non-zero, listing what is left, if anything survives
# or a check could not run.
purge_e2e_slot_leftovers() {
    local found kind val
    found=$(_e2e_slot_leftovers) || return 1
    [ -z "$found" ] && return 0

    echo "=== e2e: removing e2e-slot leftovers ===" >&2
    printf '  %s\n' "$found" >&2
    _e2e_leak_lines <<<"$found"
    while IFS=$'\t' read -r kind val; do
        case "$kind" in
            # SIGKILL, never SIGTERM: a mutagen daemon that exits cleanly
            # unlinks daemon.sock by path, and the path is the live
            # daemon's socket now, which leaves the live daemon
            # unreachable. Only the process the listing named is
            # signalled (pid plus start time).
            mutagen)
                _e2e_kill_owner KILL "$val"
                _e2e_wait_gone "${val%% *}" 5 "$val" || true
                ;;
            softnet) rm -f "$val" ;;
            # A devm.yaml a test locked with chflags uchg, or a dir
            # without owner write or search permission (a read-only Go
            # module cache), cannot be removed until that is cleared. What
            # still cannot be removed fails the check below.
            tmp)
                chflags -R nouchg "$val" 2>/dev/null
                chmod -R u+rwX "$val" 2>/dev/null
                rm -rf "$val"
                ;;
            kept)
                chmod -R u+rwX "$val" 2>/dev/null
                rm -rf "$val"
                ;;
            # Under the records' flock (folder_binding.go:
            # lockFolderRecords), which the daemon holds while it reads
            # them all. -k keeps the lock file.
            folder) lockf -k -t 30 "$(dirname "$val")/.lock" rm -f "$val" ;;
            log) rm -rf "$val" ;;
        esac
    done <<<"$found"

    local left
    left=$(_e2e_slot_leftovers) || return 1
    if [ -n "$left" ]; then
        echo "e2e: e2e-slot leftovers could not be removed:" >&2
        printf '  %s\n' "$left" >&2
        return 1
    fi
}

# reap_e2e_vms deletes every e2e-* tart VM (fixture naming, e2e/conftest.py
# sandbox_name) and terminates its mutagen sessions first. Returns 1 if
# tart list fails, any session could not be terminated, or a VM is still
# listed after its delete; every VM is tried regardless.
reap_e2e_vms() {
    local orphan_vms=() names name rc=0
    names=$(_e2e_tart_names) || return 1
    while read -r name; do
        [[ "$name" == e2e-* ]] && orphan_vms+=("$name")
    done <<<"$names"
    [ "${#orphan_vms[@]}" -gt 0 ] || return 0
    echo "=== e2e: reaping ${#orphan_vms[@]} leftover e2e-* tart VM(s) ===" >&2
    for name in "${orphan_vms[@]}"; do _e2e_leak vm "$name"; done
    terminate_e2e_mutagen_sessions "${orphan_vms[@]}" || rc=1
    for name in "${orphan_vms[@]}"; do
        tart stop "$name" >/dev/null 2>&1 || true
        tart delete "$name" >/dev/null 2>&1 || true
    done
    # A delete that failed shows here, not in its dropped exit code.
    names=$(_e2e_tart_names) || return 1
    while read -r name; do
        if [[ "$name" == e2e-* ]]; then
            echo "e2e sweep: tart VM $name is still present after its delete" >&2
            rc=1
        fi
    done <<<"$names"
    return $rc
}

# _is_descendant_of returns 0 if $1's ancestor chain includes $2.
# Walks up via `ps -o ppid=`. Stops at pid 1. Bounded by
# process-tree depth so no unbounded loop risk.
_is_descendant_of() {
    local child="$1" ancestor="$2"
    local cur="$child"
    local depth=0
    while [ "$cur" != "1" ] && [ "$cur" != "0" ] && [ -n "$cur" ] && [ "$depth" -lt 32 ]; do
        if [ "$cur" = "$ancestor" ]; then
            return 0
        fi
        cur=$(ps -o ppid= -p "$cur" 2>/dev/null | tr -d ' ')
        depth=$((depth + 1))
    done
    return 1
}

# _contract_system_leftovers prints, one per line as `kind<TAB>value`, what
# the contract_system pins left on the system: things named with the
# devmcontract prefix (e2e/helpers/macos_system.py: PREFIX), the lo0
# aliases in contract-lo0-aliases, and test 02's root socket server.
# Read-only, no sudo. Returns 1 if any check could not run, so a broken
# check never reads as "nothing left". CONTRACT_SWEEP_ROOT prefixes the
# file paths; only e2e/tests/test_contract_sweep.py sets it.
_contract_system_leftovers() {
    local root="${CONTRACT_SWEEP_ROOT:-}" prefix=devmcontract f out rc ip aliases
    local kc="$root/Library/Keychains/System.keychain"
    aliases="$(dirname "${BASH_SOURCE[0]}")/contract-lo0-aliases"

    if ! out=$(launchctl print system 2>&1); then
        echo "e2e sweep: launchctl print system failed: $out" >&2
        return 1
    fi
    grep -oE "local\.$prefix\.[A-Za-z0-9._-]+" <<<"$out" | sort -u | awk '{ print "launchd\t" $0 }'

    for f in "$root"/Library/LaunchDaemons/local."$prefix".*.plist \
             "$root"/etc/resolver/"$prefix"* "$root"/tmp/"$prefix"*; do
        [ -e "$f" ] || [ -L "$f" ] || continue
        case "$f" in
            */Library/LaunchDaemons/*) printf 'plist\t%s\n' "$f" ;;
            */etc/resolver/*) printf 'resolver\t%s\n' "$f" ;;
            *) printf 'tmp\t%s\n' "$f" ;;
        esac
    done

    # Test 02's server runs as root with its socket path, under a
    # devmcontract-* temp dir, in argv.
    out=$(pgrep -f "/tmp/$prefix-[^/ ]+/s\.sock" 2>&1); rc=$?
    case $rc in
        0) awk '{ print "proc\t" $0 }' <<<"$out" ;;
        1) ;;
        *) echo "e2e sweep: pgrep failed ($rc): $out" >&2; return 1 ;;
    esac

    if ! out=$(ifconfig lo0 2>&1); then
        echo "e2e sweep: ifconfig lo0 failed: $out" >&2
        return 1
    fi
    if [ ! -r "$aliases" ]; then
        echo "e2e sweep: cannot read $aliases" >&2
        return 1
    fi
    while read -r ip; do
        case "$ip" in ''|'#'*) continue ;; esac
        if grep -qF "inet $ip " <<<"$out"; then printf 'lo0\t%s\n' "$ip"; fi
    done <"$aliases"

    out=$(security dump-trust-settings -d 2>&1); rc=$?
    if [ $rc -eq 0 ]; then
        awk -v p="$prefix" '/^Cert [0-9]+: / { sub(/^Cert [0-9]+: /, ""); if (index($0, p) == 1) print "trust\t" $0 }' <<<"$out"
    elif ! grep -qF "No Trust Settings were found" <<<"$out"; then
        echo "e2e sweep: security dump-trust-settings -d failed ($rc): $out" >&2
        return 1
    fi

    # `find-certificate -a` exits 0 with no output both when nothing
    # matches and when the keychain cannot be opened, so an empty result
    # only counts once the keychain is known to open.
    if [ ! -r "$kc" ]; then
        echo "e2e sweep: cannot read $kc" >&2
        return 1
    fi
    if ! out=$(security show-keychain-info "$kc" 2>&1); then
        echo "e2e sweep: cannot open $kc: $out" >&2
        return 1
    fi
    if ! out=$(security find-certificate -a -c "$prefix" -Z "$kc" 2>&1); then
        echo "e2e sweep: security find-certificate failed: $out" >&2
        return 1
    fi
    awk -v p="$prefix" '
        /^SHA-1 hash: / { h = $3 }
        /^ *"labl"<blob>="/ { if (index($0, "=\"" p) > 0) print "cert\t" h }' <<<"$out"
}

# _sudo_bounded SECONDS CMD... runs `sudo -n CMD` for at most SECONDS. On
# timeout it stops sudo with SIGTERM, which sudo relays to the root
# command; if sudo is still there after 10s it SIGKILLs the root
# processes under it (sudo does not relay SIGKILL), then sudo. Returns
# the command's status, or 124 on timeout. Mirrors
# e2e/helpers/macos_system.py: stop_sudo.
_sudo_bounded() {
    local limit="$1" pid kids k owner
    shift
    sudo -n "$@" &
    pid=$!
    # bash reaps the job as soon as it exits, so its PID can be reused
    # before the `wait` below: it is signalled only while it is still the
    # process started here (the run lock's "<pid> <start time>" identity).
    # Once the PID no longer has that identity, the job has exited: the
    # waits end there, and nothing is listed or signalled by the PID.
    owner=$(_e2e_lock_owner "$pid")
    if ! _e2e_wait_gone "$pid" "$limit" "$owner"; then
        echo "e2e sweep: timed out after ${limit}s: sudo $*" >&2
        _e2e_kill_owner TERM "$owner"
        if ! _e2e_wait_gone "$pid" 10 "$owner"; then
            # PID reuse: the descendants are listed only while the PID is
            # still this job, and just before their SIGKILL; reuse in that
            # moment needs macOS's sequential PID counter to wrap (about
            # 100,000 forks).
            kids=
            [ "$(_e2e_lock_owner "$pid")" = "$owner" ] && kids=$(_descendants "$pid")
            for k in $kids; do sudo -n kill -KILL "$k"; done
            _e2e_kill_owner KILL "$owner"
            if ! _e2e_wait_gone "$pid" 5 "$owner"; then
                echo "e2e sweep: sudo pid $pid survived SIGKILL: sudo $*" >&2
                return 125
            fi
        fi
        wait "$pid" 2>/dev/null
        return 124
    fi
    wait "$pid"
}

# _e2e_kill_owner SIGNAL OWNER sends SIGNAL to OWNER's pid (an
# _e2e_lock_owner string) only while that pid is still the process OWNER
# names, so a PID reused since is never signalled.
_e2e_kill_owner() {
    local sig="$1" owner="$2" pid="${2%% *}"
    [ "$(_e2e_lock_owner "$pid")" = "$owner" ] && kill -"$sig" "$pid" 2>/dev/null
    return 0
}

# _e2e_wait_gone PID SECONDS [OWNER] waits for PID to exit, for at most
# SECONDS (see _e2e_elapsed_over); returns 1 if it is still there. With
# OWNER (an _e2e_lock_owner string), a PID that no longer has OWNER's
# identity counts as exited: another process has taken it. Liveness by
# `ps`, not `kill -0`: kill -0 on setuid sudo can fail with EPERM, which
# would read as "exited". Polls in tenths of a second so quick commands
# return at once.
_e2e_wait_gone() {
    local start=$SECONDS
    while ps -p "$1" >/dev/null; do
        [ -n "${3:-}" ] && [ "$(_e2e_lock_owner "$1")" != "$3" ] && return 0
        _e2e_elapsed_over "$start" "$2" && return 1
        sleep 0.1
    done
}

# _descendants PID prints PID's descendants, deepest first.
_descendants() {
    local c
    for c in $(pgrep -P "$1"); do
        _descendants "$c"
        echo "$c"
    done
}

# purge_contract_system_leftovers removes what the contract_system pins
# left behind when a run was killed before their finally blocks ran (see
# _contract_system_leftovers). Returns non-zero, listing what is left, if
# anything survives or a check could not run; removing anything but the
# temp dirs needs a cached sudo timestamp.
purge_contract_system_leftovers() {
    local found
    found=$(_contract_system_leftovers) || return 1
    [ -z "$found" ] && return 0

    echo "=== e2e: removing contract_system leftovers ===" >&2
    printf '  %s\n' "$found" >&2
    _e2e_leak_lines <<<"$found"
    if grep -qv '^tmp' <<<"$found" && ! sudo -n true 2>/dev/null; then
        echo "e2e: contract_system leftovers need sudo to remove; run: sudo -v && e2e/scripts/purge-leftovers.sh" >&2
        return 1
    fi

    # Kill the socket server before removing its dir; unload before
    # deleting plists; untrust before deleting certificates
    # (remove-trusted-cert needs the certificate). The final check below
    # decides success; a failed step only explains it.
    local kind val pem kc="${CONTRACT_SWEEP_ROOT:-}/Library/Keychains/System.keychain"
    for kind in proc launchd plist resolver lo0 trust cert tmp; do
        while IFS=$'\t' read -r _ val; do
            case "$kind" in
                # PID reuse: $val was listed by _contract_system_leftovers
                # moments ago; reuse within seconds needs macOS's
                # sequential PID counter to wrap (about 100,000 forks).
                proc)     _sudo_bounded 30 kill -KILL "$val" ;;
                launchd)  _sudo_bounded 30 launchctl bootout "system/$val" ;;
                plist|resolver) _sudo_bounded 30 rm -f "$val" ;;
                lo0)      _sudo_bounded 30 ifconfig lo0 -alias "$val" ;;
                trust)
                    pem=$(mktemp)
                    if security find-certificate -c "$val" -p "$kc" >"$pem"; then
                        # May wait for approval at the screen.
                        _sudo_bounded 60 security remove-trusted-cert -d "$pem"
                    fi
                    rm -f "$pem"
                    ;;
                cert) _sudo_bounded 30 security delete-certificate -Z "$val" "$kc" >/dev/null ;;
                tmp) rm -rf "$val" ;;
            esac
        done < <(grep "^$kind"$'\t' <<<"$found")
    done

    local left
    left=$(_contract_system_leftovers) || return 1
    if [ -n "$left" ]; then
        echo "e2e: contract_system leftovers could not be removed:" >&2
        printf '  %s\n' "$left" >&2
        return 1
    fi
}

# The e2e run lock: one e2e run per machine at a time. Every run.sh run and
# purge-leftovers.sh takes it before sweeping, because the sweeps remove
# whatever matches their patterns — a second run would destroy the first
# run's live VMs, processes, devmcontract* files and socket server.
# The lock is a symlink, created atomically with its owner as the target:
# "<pid> <process start time>". A holder whose pid no longer has that start
# time is gone (pid reuse cannot fake it), and its lock is taken over.
# E2E_RUN_LOCK is overridden only by e2e/tests/test_contract_sweep.py.
E2E_RUN_LOCK="${E2E_RUN_LOCK:-/tmp/devm-e2e.run-lock}"

# `ps -o lstart` formats the start time in the caller's locale and time
# zone, and macOS ps has been seen ignoring TZ in some environments. So ps
# runs with TZ=UTC0 as its only variable: the owner string for a process is
# the same whoever computes it.
_e2e_lock_owner() {
    printf '%s %s' "$1" "$(env -i TZ=UTC0 /bin/ps -o lstart= -p "$1" 2>/dev/null)"
}

# Every acquire runs holding a flock on the guard file, so two runs that
# both find a dead run's lock cannot both take it over. The flock is held
# by a subshell and its short-lived commands only, never by the run's own
# children, and the kernel drops it when they exit or are killed; the guard
# file existing means nothing.
e2e_run_lock_acquire() {
    local me
    # A holder can hand its lock to a child it runs (just e2e-bootstrap
    # runs purge-leftovers.sh under the lock it holds): the child is let
    # through only while E2E_RUN_LOCK_HELD_BY names its own parent as the
    # live holder of the lock. Releasing stays the holder's.
    if [ -n "${E2E_RUN_LOCK_HELD_BY:-}" ] && [ "${E2E_RUN_LOCK_HELD_BY%% *}" = "$PPID" ] \
        && [ "$(readlink "$E2E_RUN_LOCK" 2>/dev/null)" = "$E2E_RUN_LOCK_HELD_BY" ] \
        && [ "$(_e2e_lock_owner "$PPID")" = "$E2E_RUN_LOCK_HELD_BY" ]; then
        return 0
    fi
    me=$(_e2e_lock_owner $$)
    (
        exec 9>>"$E2E_RUN_LOCK.guard"
        if ! lockf -s -t 10 9; then
            echo "e2e: could not lock $E2E_RUN_LOCK.guard within 10s; refusing to run" >&2
            exit 1
        fi
        _e2e_lock_take "$me"
    )
}

# _e2e_lock_take OWNER takes the lock for OWNER; run under the guard only.
_e2e_lock_take() {
    local me="$1" held tries=0
    until ln -s "$me" "$E2E_RUN_LOCK" 2>/dev/null; do
        held=$(readlink "$E2E_RUN_LOCK" 2>/dev/null)
        if [ -z "$held" ]; then
            # Released between ln and readlink: take it again. Treating it
            # as stale would remove whatever lock a third run made since.
            tries=$((tries + 1))
            if [ "$tries" -ge 5 ]; then
                echo "e2e: cannot take or read $E2E_RUN_LOCK; refusing to run" >&2
                return 1
            fi
            continue
        fi
        if [ "$(_e2e_lock_owner "${held%% *}")" = "$held" ]; then
            echo "e2e: another e2e run holds $E2E_RUN_LOCK (pid ${held%% *}); refusing to run" >&2
            return 1
        fi
        echo "e2e: taking over stale $E2E_RUN_LOCK (was: $held)" >&2
        rm -f "$E2E_RUN_LOCK"
        if ! ln -s "$me" "$E2E_RUN_LOCK" 2>/dev/null; then
            echo "e2e: another e2e run took $E2E_RUN_LOCK first; refusing to run" >&2
            return 1
        fi
        return 0
    done
}

e2e_run_lock_release() {
    if [ "$(readlink "$E2E_RUN_LOCK" 2>/dev/null)" = "$(_e2e_lock_owner $$)" ]; then
        rm -f "$E2E_RUN_LOCK"
    fi
}
