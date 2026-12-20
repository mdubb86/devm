"""03: devm stop brings a running sandbox to 'stopped' and keeps its disk.

devm shell attaches to the cold-started sandbox. The user runs
`devm stop` from another terminal; it does not prompt. The sandbox
reaches 'stopped', the attached shell dies, and the VM is still listed
by tart (stopped, not deleted).

What this pins:
  - `devm stop` runs without a confirmation prompt, exits 0 and says
    "Stopped VM <name>. Disk preserved."
  - The user shell dies when the sandbox stops.
  - The sandbox transitions from 'running' to 'stopped', not 'absent'.

What it doesn't cover (tested elsewhere):
  - Guest files surviving stop + start -> test_52.
  - Teardown semantics (sandbox REMOVED, not just stopped) -> test_05.
"""
from __future__ import annotations

import pytest

from helpers import COLD_START_TEST_TIMEOUT, Shell

pytestmark = pytest.mark.devm


@pytest.mark.timeout(COLD_START_TEST_TIMEOUT)
def test_stop(workspace, devm, tart_sandbox):
    assert tart_sandbox.state() == "running"

    with Shell(devm, cwd=str(workspace.path)) as sh:
        sh.expect_prompt(timeout=60)

        r = devm.stop(timeout=60)
        out = r.stdout.decode() + r.stderr.decode()
        assert f"Stopped VM {tart_sandbox.name}. Disk preserved." in out, out

        # The user shell must die when the sandbox stops.
        sh.expect_eof(timeout=30)

    state = tart_sandbox.wait_state("stopped", timeout=15)
    assert state == "stopped", (
        f"sandbox {tart_sandbox.name} should be stopped with its disk kept; "
        f"tart reports {state!r}"
    )
