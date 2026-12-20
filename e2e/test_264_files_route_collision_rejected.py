"""264: shelfmates-style devm.yaml that declares hostname: files.<project>.<tld>
must fail loud on the first cold-start — that's Review Focus #1 in the
bundled-filestash-and-pop-rework spec.

The daemon's start refuses it (host.RejectReservedHostname) before
any VM work begins and reports it as the start's failure, so it reaches
`devm start`'s exit code. The route.Routes.Apply collision check
alone would not: it runs in a best-effort background route install
whose error never reaches the CLI.
"""
from __future__ import annotations
import subprocess
import pytest

pytestmark = pytest.mark.devm


@pytest.mark.timeout(60)
def test_files_route_collision_rejected(devm, workspace):
    workspace.write_devmyaml(
        no_repo=True,
        services={
            "fileserver": {"port": 9999, "hostname": f"files.{workspace.vm_name}.e2e.test"},
        },
    )
    devm.approve()
    r = subprocess.run([devm.path, "start"], cwd=str(workspace.path),
                        capture_output=True, timeout=60)
    assert r.returncode != 0, (
        f"expected cold-start to fail on the reserved-hostname collision; "
        f"got success (stdout={r.stdout!r} stderr={r.stderr!r})"
    )
    err = r.stderr.decode()
    assert f"files.{workspace.vm_name}.e2e.test" in err, (
        f"error must name the reserved hostname; got {err!r}"
    )
    assert "reserved" in err, f"error must say 'reserved'; got {err!r}"
