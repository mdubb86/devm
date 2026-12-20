#!/usr/bin/env bash
# Prints the e2e/scripts/run.sh args for an e2e suite, one per line, so the
# justfile e2e recipes and remote runs select and run the same tests.
# NAMES become one -k filter, OR-joined.
#
#   e2e/scripts/marker-args.sh SUITE [NAMES...]
#   SUITE: devm | contract | contract-system | recipe | install
set -euo pipefail

[ $# -ge 1 ] || { echo "usage: marker-args.sh SUITE [NAMES...]" >&2; exit 2; }
suite="$1"; shift

case "$suite" in
  devm)     marker="devm and not install" ;;
  contract) marker="contract and not contract_system" ;;
  contract-system) marker="contract_system" ;;
  recipe)   marker="recipe" ;;
  install)  marker="install" ;;
  *) echo "marker-args.sh: unknown suite '$suite' (want devm, contract, contract-system, recipe or install)" >&2; exit 2 ;;
esac

# An interrupted test still runs its cleanup (e2e/helpers/sigterm.py)
# before run.sh's SIGKILL; the grace is sized so that cleanup is never
# killed partway. The largest cleanup is
# test_280_reverse_hairpin_mac_and_peer_services: its peer project's
# teardown (helpers.e2e_project: devm teardown, residue check, forced
# delete), then its workspace fixture's (the same with the workspace's
# shorter devm teardown). tests/test_suite_markers.py recomputes that
# from the bounds in helpers/registry.py and helpers/project_teardown.py
# and fails when this falls short. A run that is not interrupted never
# waits: run.sh stops waiting once pytest's process group is gone.
printf '%s\n' --term-grace 570
printf '%s\n' -m "$marker"
if [ $# -gt 0 ]; then
  k="$1"; shift
  for name in "$@"; do k="$k or $name"; done
  printf '%s\n' -k "$k"
fi
