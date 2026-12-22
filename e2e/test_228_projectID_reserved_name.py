"""228: project.name colliding with a devm-internal storage dir is rejected.

Project.Validate (internal/schema/schema.go) rejects a project.name
equal to one of devm's internal storage directory names
(schema.ReservedProjectIDs). A project using one of these names would
shadow devm's own storage layout under the daemon's Application
Support root.

Validation-only: `devm reconcile` refuses the name when the CLI reads
project.name, before it talks to the daemon, so no approval is needed
and no sandbox is created. The passing half (an unrelated project.name) does
go on to talk to the e2e daemon, same as any other `devm reconcile` on
a project that's never been started.

Pins:
1. Each reserved project.name fails `devm reconcile`; the error names the
   reserved word and the reason (collides with devm's internal
   storage layout).
2. An unrelated project.name passes.
"""
from __future__ import annotations

import subprocess

import pytest

pytestmark = pytest.mark.devm


# schema.ReservedProjectIDs; internal/schema/reserved_ids_e2e_test.go
# fails when the two differ.
RESERVED = ["bin", "state", "iron-proxy", "ssh", "secrets", "ca", "softnet-bin", "volumes", "recipes"]


@pytest.mark.timeout(120)
def test_projectid_reserved_name_rejected_then_resolved(devm, workspace):
    for name in RESERVED:
        workspace.write_devmyaml(no_repo=True, project={"name": name})
        r = subprocess.run(
            [devm.path, "reconcile"], cwd=str(workspace.path),
            capture_output=True, timeout=30,
        )
        assert r.returncode != 0, (
            f"reconcile should reject project.name: {name} (a reserved "
            f"devm-internal storage dir name); got exit 0. "
            f"stdout={r.stdout.decode()!r}"
        )
        err = r.stderr.decode()
        assert f'"{name}"' in err, f"error should name the offending value; got:\n{err}"
        assert "devm-internal storage dir" in err, (
            f"error should state the reserved-name reason; got:\n{err}"
        )

    # An unrelated project.name passes. Reuse the fixture's unique
    # vm_name (already guaranteed unrelated to any reserved word).
    workspace.write_devmyaml(no_repo=True)

    devm.approve()
    r = subprocess.run(
        [devm.path, "reconcile"], cwd=str(workspace.path),
        capture_output=True, timeout=30,
    )
    # The project was never started, so it has no VM: reconcile applies
    # nothing, offers no recreate, and exits 0 (internal/skills/
    # lifecycle.md, "devm reconcile"). Validation failing would be rc=1
    # with a schema error on stderr.
    out = r.stdout.decode()
    assert r.returncode == 0, (
        "reconcile should accept a project.name that isn't reserved: "
        f"rc={r.returncode} stdout={out!r} stderr={r.stderr.decode()!r}"
    )
    assert "Sandbox stopped; config changes will apply on next `devm start`." in out, out
    assert "recreate" not in out, out
