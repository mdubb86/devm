#!/usr/bin/env bash
# purge-leftovers.sh — standalone entry point for the e2e-slot leftover
# sweep. run.sh runs the same sweep automatically before and after every
# test run, and `just e2e-bootstrap` runs it, handing it the run lock it
# holds through the install (E2E_RUN_LOCK_HELD_BY), so the slot starts
# empty. Also fine to run by hand.
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
# shellcheck source=./sweep.sh
source "$SCRIPT_DIR/sweep.sh"

e2e_run_lock_acquire || exit 1
trap e2e_run_lock_release EXIT

purge_e2e_leftovers || exit 1
purge_contract_system_leftovers || exit 1
echo "e2e slot swept"
