"""65+66: install() runs to completion before any service, and service
`after:` ordering holds, in one boot.

  - test_65: devm.sh's install() runs its commands in order and fails
    fast (`set -eo pipefail`): its second command checks the first's
    side effect, so a start that ran them out of order, or ran on after
    a failure, fails.
  - test_66: a systemd service with `after: [dep]` starts only after
    `dep` has completed (the `after:` field renders to a systemd After=
    dependency).

A third service (`install_boundary`) checks install()'s side effect, so
install() and the services starting concurrently would fail it: every
install() command finishes before any service starts.

Setup:
  - install(): touch /tmp/from-step-1; test -f /tmp/from-step-1
  - service "step1": touch /tmp/s1-ran; restart: no
  - service "step2": test -f /tmp/s1-ran && touch /tmp/s2-saw-s1;
    restart: no; after: [step1]
  - service "install_boundary": test -f /tmp/from-step-1 && touch
    /tmp/startup-saw-install; restart: no (no `after:`: the boundary is
    the cold start's own sequencing)
"""

from __future__ import annotations

import subprocess

import pytest

from helpers.tart import TartSandbox

pytestmark = pytest.mark.devm


@pytest.mark.timeout(180)
def test_install_and_startup_ordering(workspace, devm, sandbox_name):
    workspace.write_devmyaml(
        services={
            "step1": {
                "exec": ["sh", "-c", "touch /tmp/s1-ran"],
                "restart": "no",
            },
            "step2": {
                "exec": ["sh", "-c",
                         "test -f /tmp/s1-ran && touch /tmp/s2-saw-s1"],
                "restart": "no",
                "after": ["step1"],
            },
            "install_boundary": {
                "exec": ["sh", "-c",
                         "test -f /tmp/from-step-1 && touch /tmp/startup-saw-install"],
                "restart": "no",
            },
        },
    )
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "install() {\n"
        "  touch /tmp/from-step-1\n"
        # If step 2 starts before step 1 finishes, this fails and
        # devm shell exits non-zero (loud failure per test_51).
        "  test -f /tmp/from-step-1\n"
        "}\n"
    )

    # The start is the cold start; rc=0 means install()'s commands ran in
    # order (a failing command fails the start).
    devm.approve()
    p = subprocess.run(
        [devm.path, "start"],
        capture_output=True, cwd=str(workspace.path), timeout=180,
    )
    assert p.returncode == 0, (
        f"cold-start with sequential install steps failed; ordering invariant broken.\n"
        f"stdout={p.stdout.decode()!r}\nstderr={p.stderr.decode()!r}"
    )

    sandbox = TartSandbox(name=sandbox_name)
    current = sandbox.state()
    assert current == "running", (
        f"expected VM running after cold-start; got {current!r}"
    )

    # ---- install() ordering (65). ----
    # Belt-and-suspenders: confirm the marker is still on disk in the VM.
    r = sandbox.exec_shell("test -f /tmp/from-step-1 && echo present")
    assert r.ok and "present" in r.stdout, (
        f"/tmp/from-step-1 missing post-bringup; install ordering or "
        f"completion semantics changed. stdout={r.stdout!r} stderr={r.stderr!r}"
    )

    # ---- service ordering via systemd After= (66). ----
    r = sandbox.exec_shell("test -f /tmp/s1-ran && echo present")
    assert r.ok and "present" in r.stdout, (
        f"/tmp/s1-ran missing — step1 service didn't run or write marker. "
        f"stdout={r.stdout!r} stderr={r.stderr!r}"
    )
    r = sandbox.exec_shell("test -f /tmp/s2-saw-s1 && echo present")
    assert r.ok and "present" in r.stdout, (
        f"/tmp/s2-saw-s1 absent — step2 either didn't run or ran before "
        f"step1 completed. The after: field may not be rendering to a "
        f"systemd After= dependency. stdout={r.stdout!r} stderr={r.stderr!r}"
    )

    # ---- install() -> services boundary. ----
    r = sandbox.exec_shell("test -f /tmp/startup-saw-install && echo present")
    assert r.ok and "present" in r.stdout, (
        f"/tmp/startup-saw-install absent — the install_boundary service ran "
        f"before install() finished (or didn't see its effects), meaning "
        f"services are not reliably gated on install() completing. "
        f"stdout={r.stdout!r} stderr={r.stderr!r}"
    )
