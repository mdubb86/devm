#!/usr/bin/env bash
# run.sh — uv sync + pytest with crash-safe sweep.
#
# Preconditions:
#   - `just e2e-bootstrap` has been run (for non-install tests), OR
#   - Test invokes `devm-e2e install` inside its own body (for install
#     tests, which manage their own state).
# Preconditions are enforced by the invoking just recipe, not here.
#
#   run.sh [--term-grace SECONDS] PYTEST_ARGS...
#
# --term-grace: how long pytest gets between SIGTERM and SIGKILL when the
# run is interrupted (default 2). e2e/scripts/marker-args.sh sets it for
# every suite, sized to an interrupted test's cleanup.
set -uo pipefail

term_grace=2
if [ "${1:-}" = "--term-grace" ]; then
    case "${2:-}" in
        ''|*[!0-9]*) echo "run.sh: --term-grace needs a whole number of seconds, got '${2:-}'" >&2; exit 2 ;;
    esac
    term_grace="$2"
    shift 2
fi

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
cd "$SCRIPT_DIR/.." || exit 1

# shellcheck source=./sweep.sh
source "$SCRIPT_DIR/sweep.sh"

# Before anything that sweeps: a second run must not touch this one's
# state. A refused run exits here, before the EXIT trap that sweeps.
# Until that trap is in place, an interrupted run only gives the lock
# back; release leaves a lock another run holds alone.
trap 'exit 1' INT TERM HUP
trap e2e_run_lock_release EXIT
e2e_run_lock_acquire || exit 1

swept_before=""
E2E_REGISTRY=$(mktemp -t devm-e2e-reg.XXXX) || exit 1
export E2E_REGISTRY

on_exit() {
    local rc=$?
    if ! sweep_registry && [ "$rc" -eq 0 ]; then
        rc=1
    fi
    # Leave nothing behind regardless of how the run ended — VM strays
    # and their mutagen sessions, e2e-slot processes (iron-proxy,
    # softnet, shims), stale temp dirs. The start-of-run call below
    # covers whatever this one can't (e.g. SIGKILL on bash itself).
    if ! purge_e2e_leftovers && [ "$rc" -eq 0 ]; then
        rc=1
    fi
    if ! purge_contract_system_leftovers && [ "$rc" -eq 0 ]; then
        rc=1
    fi
    # Only once the pre-run sweep has emptied the slot is what these
    # sweeps found this run's own.
    if [ -n "$swept_before" ] && ! e2e_report_leaks && [ "$rc" -eq 0 ]; then
        rc=1
    fi
    rm -f "$E2E_REGISTRY"
    [ -n "$E2E_RUN_SCOPE" ] && rm -f "$E2E_RUN_SCOPE"
    e2e_run_lock_release
    exit $rc
}
# Until pytest starts, a signal still runs the `exit 1` trap above, and
# on_exit then sweeps, purges and gives the lock back.
trap on_exit EXIT

uv sync --quiet || exit 1

# Start from a clean slate: whatever any prior run left behind — VMs,
# iron-proxy/softnet/shim processes, temp dirs — goes now. The registry
# sweep only knows about the CURRENT run's resources; this catches
# every run that died before its own on_exit could fire.
purge_e2e_leftovers || exit 1
purge_contract_system_leftovers || exit 1
# That was a previous run's debris, cleaned and named but not this run's
# failure. The run lock keeps every other sweep and run out of the slot
# from here on, so whatever the sweeps at exit find, this run left.
# shellcheck disable=SC2034 # read by e2e_report_leaks in sourced sweep.sh
E2E_LEAKS=()
swept_before=1
# Per-project logs and folder records modified from now on are this
# run's (sweep.sh: E2E_RUN_SCOPE).
E2E_RUN_SCOPE=$(mktemp -t devm-e2e-scope.XXXX) || exit 1

# From the spawn until PYTEST_PID is set, a signal is only recorded: bash
# can run a trap between the two, and exiting there would leave pytest
# running with nothing to stop it.
pending=""
trap 'pending=1' INT TERM HUP
set -m
uv run pytest -p no:xdist "$@" &
PYTEST_PID=$!
set +m
# HUP too: a dropped ssh session sends it to a run started over ssh.
trap 'e2e_stop_pytest "$PYTEST_PID" "$term_grace"' INT TERM HUP
if [ -n "$pending" ]; then
    e2e_stop_pytest "$PYTEST_PID" "$term_grace"
    exit 1
fi
wait $PYTEST_PID; rc=$?
# pytest exits 5 when the selection is empty: a name filter or marker that
# matches nothing is a failure, never a pass.
if [ $rc -eq 5 ]; then
    echo "=== e2e: no tests matched: $* ===" >&2
fi
exit $rc
