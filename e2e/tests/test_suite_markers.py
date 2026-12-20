"""Every e2e test belongs to a suite a recipe runs. A test without one of
these markers is selected by no `just e2e*` recipe and so never runs."""
from __future__ import annotations

import subprocess
import sys
from pathlib import Path

import pytest

pytestmark = pytest.mark.selftest

# The markers the just recipes select on (e2e/scripts/marker-args.sh and
# e2e-selftest).
SUITE_MARKERS = ("devm", "contract", "contract_system", "recipe", "install", "selftest")


def test_every_test_has_a_suite_marker():
    e2e = Path(__file__).resolve().parents[1]
    r = subprocess.run(
        [sys.executable, "-m", "pytest", "--collect-only", "-q", "-o", "addopts=", "-p", "no:xdist",
         "-m", " and ".join(f"not {m}" for m in SUITE_MARKERS)],
        cwd=e2e, capture_output=True, text=True, timeout=120,
    )
    # pytest exits 5 when the marker filter leaves nothing to collect.
    unmarked = [line for line in r.stdout.splitlines() if "::" in line]
    assert r.returncode == 5 and not unmarked, (r.returncode, unmarked, r.stderr[-2000:])


def _collect(marker: str) -> list[str]:
    e2e = Path(__file__).resolve().parents[1]
    r = subprocess.run(
        [sys.executable, "-m", "pytest", "--collect-only", "-q", "-o", "addopts=", "-p", "no:xdist",
         "-m", marker],
        cwd=e2e, capture_output=True, text=True, timeout=120,
    )
    assert r.returncode == 0, (r.returncode, r.stdout[-2000:], r.stderr[-2000:])
    return [line for line in r.stdout.splitlines() if "::" in line]


def test_installs_daemon_tests_run_last_in_the_install_suite():
    """An `installs_daemon` test ends with the e2e daemon uninstalled, so a
    test needing the daemon collected after it aborts the session."""
    install = _collect("install")
    own = _collect("installs_daemon")
    assert own and set(own) <= set(install), (own, install)
    assert install[-len(own):] == own, install


# run.sh's grace for an interrupted test's cleanup covers the largest
# cleanup a test runs, computed from the bounds the cleanup code uses.
def test_the_term_grace_covers_the_largest_cleanup():
    from helpers import local_sshd, project_teardown as pt, registry

    script = Path(__file__).resolve().parents[1] / "scripts" / "marker-args.sh"
    args = subprocess.run(["bash", str(script), "devm"], capture_output=True, text=True,
                          check=True, timeout=10).stdout.splitlines()
    grace = int(args[args.index("--term-grace") + 1])

    def project(teardown_timeout: float) -> float:
        return teardown_timeout + pt.RESIDUE_CHECK_BOUND + registry.FORCED_DELETE_BOUND
    # test_280: its peer project (helpers.e2e_project, with its local
    # sshd), then its workspace fixture's project.
    largest = (project(pt.E2E_PROJECT_TEARDOWN_TIMEOUT) + local_sshd.STOP_BOUND
               + project(pt.WORKSPACE_TEARDOWN_TIMEOUT))
    assert grace >= largest, f"--term-grace {grace} < the largest cleanup, {largest}s"
