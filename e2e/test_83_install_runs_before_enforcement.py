"""83: devm.sh's install() runs UNDER PASSTHROUGH MODE.

install() runs with the egress authority in passthrough mode (iron-proxy
in the path but not enforcing the allowlist), after the mutagen sync has
hydrated the workspace it operates on.

Iron-proxy gates the workload (agents, services), not the developer's
provisioning. This test pins that:

  - devm.yaml has network.allow: ["api.github.com"].
  - install() reaches a host NOT on the allow list (pypi.org).
  - Cold-start MUST succeed — install() ran under passthrough mode.

Then the same curl, after cold-start, MUST FAIL — enforcement began
after install(), before the services. The guest runs one composed
provisioning script (render.RenderProvisionScript /
internal/provision.Provisioner); packages, install(), docker and
templates run in its open window, and the daemon restricts egress
(endProvisioning) before the `::devm:stage:services::` stage starts
the services. Restricting earlier breaks this test loudly.
"""

from __future__ import annotations

import subprocess

import pytest


pytestmark = pytest.mark.devm


@pytest.mark.slow
@pytest.mark.timeout(240)
def test_install_runs_before_enforcement(workspace, devm):
    # network.allow ONLY contains api.github.com. If enforcement were
    # active during install, curl to pypi.org would return 502 and the
    # install step would fail with `curl -sf` exiting non-zero.
    workspace.write_devmyaml(
        no_repo=True,
        services={"idle": {"exec": ["/bin/sleep", "infinity"], "restart": "always"}},
        network={"allow": ["api.github.com"]},
    )
    # Reach a real public host that is NOT on the allow list. `curl -sf`
    # exits non-zero on any HTTP >=400 (which iron-proxy returns as 502
    # for non-allowlisted SNI) OR on TLS failure.
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "install() {\n"
        "  curl -sf -o /dev/null --max-time 15 https://pypi.org/simple/\n"
        "}\n"
    )

    # Cold-start MUST succeed — meaning install() reached pypi.org.
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path),
        capture_output=True,
        timeout=300,
    )
    assert r.returncode == 0, (
        "cold-start should succeed with open-network install even when "
        "install target isn't on network.allow — meaning enforcement "
        "fires AFTER install, not before.\n"
        f"stdout: {r.stdout.decode()}\n"
        f"stderr: {r.stderr.decode()}"
    )

    # After cold-start, the SAME curl now runs against an enforced VM.
    # It MUST fail — pinning that enforcement kicked in post-install.
    r = subprocess.run(
        [devm.path, "shell", "--", "curl", "-sf", "-o", "/dev/null",
         "--max-time", "15", "https://pypi.org/simple/"],
        cwd=str(workspace.path),
        capture_output=True,
        timeout=30,
    )
    assert r.returncode != 0, (
        "post-cold-start curl to non-allowlisted host should be blocked "
        "by iron-proxy — but it succeeded, meaning enforcement never "
        "actually got applied.\n"
        f"stdout: {r.stdout.decode()}\n"
        f"stderr: {r.stderr.decode()}"
    )
