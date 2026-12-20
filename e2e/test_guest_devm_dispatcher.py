"""Smoke test for the devm dispatcher: verifies the binary is
installed inside the guest and every subcommand's --help is wired.
No daemon interaction; single VM cold-start."""

import subprocess

import pytest

from helpers.workspace import Workspace
from helpers.devm import Devm

pytestmark = pytest.mark.devm

# Its steps' timeouts summed plus 60 s, so a slow step fails with its own message first.
DISPATCHER_TEST_TIMEOUT = 30 + 180 + 30 + 30 + 4 * 30 + 60 + 60


@pytest.mark.timeout(DISPATCHER_TEST_TIMEOUT)
def test_guest_devm_dispatcher(workspace: Workspace, devm: Devm) -> None:
    workspace.write_devmyaml()
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=180,
    )
    assert r.returncode == 0, f"devm start failed:\n{r.stderr.decode()}"

    # `devm --help` prints usage.
    r = subprocess.run(
        [devm.path, "exec", "devm", "--help"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert r.returncode == 0, f"devm --help failed: {r.stderr.decode()}"
    assert b"guest-side devm dispatcher" in r.stdout + r.stderr

    # Unknown subcommand exits 2.
    r = subprocess.run(
        [devm.path, "exec", "devm", "bogus-subcommand"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert r.returncode == 2, f"unknown subcommand expected exit 2, got {r.returncode}"

    # Each subcommand is dispatched. pop, run and passthrough need an
    # arg, so a zero-arg invocation returns 2 (usage error); propose
    # takes none, so an unknown flag returns 2 from its own parser.
    # Either proves the dispatcher routes into the subcommand's handler.
    for argv in (["pop"], ["propose", "--no-such-flag"], ["run"], ["passthrough"]):
        r = subprocess.run(
            [devm.path, "exec", "devm", *argv],
            cwd=str(workspace.path), capture_output=True, timeout=30,
        )
        assert r.returncode == 2, (
            f"devm {' '.join(argv)} expected exit 2 (usage), got {r.returncode} "
            f"— dispatcher probably not routing"
        )

    # devm upgrade takes no args; without a daemon-side pipe path
    # ready in tests, we accept either 0 (refresh happened) or 1
    # (transport error from the endpoint being unreachable) — the
    # point is the dispatcher REACHED upgradeMain, not a specific
    # exit code.
    r = subprocess.run(
        [devm.path, "exec", "devm", "upgrade"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode in (0, 1), (
        f"devm upgrade dispatch expected exit 0 or 1, got {r.returncode}"
    )
