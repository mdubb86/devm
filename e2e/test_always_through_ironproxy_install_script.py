"""Pin: iron-proxy is in the path for every guest HTTPS request from
begin-provisioning onward. An `install:` script that hits an external
HTTPS host appears in iron-proxy's audit log. This test is the strongest
possible proof of the invariant: audit-log presence.
"""
from __future__ import annotations

import json
import subprocess
from datetime import datetime, timezone

import pytest

from helpers.daemon_log import proxy_records

pytestmark = pytest.mark.devm


@pytest.mark.timeout(300)
def test_install_script_hits_iron_proxy(devm, workspace):
    t0 = datetime.now(timezone.utc)
    workspace.write_devmyaml(
        no_repo=True,
        network={"allow": ["astral.sh", "deb.debian.org", "security.debian.org"]},
    )
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "install() {\n"
        "  curl -fsSL https://astral.sh/uv/install.sh -o /tmp/u.sh\n"
        "}\n"
    )
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=240,
    )
    assert r.returncode == 0, f"devm start failed:\n{r.stderr.decode()}"

    proxy_entries = proxy_records(devm.path, workspace.vm_name, t0)
    hit_astral = False
    for entry in proxy_entries:
        audit = entry.get("audit") or {}
        if audit.get("host") == "astral.sh":
            hit_astral = True
            break
    assert hit_astral, (
        "install: hit to astral.sh was not audited by iron-proxy — "
        "the always-through invariant is not in effect.\n"
        "Log tail:\n" + "\n".join(json.dumps(e) for e in proxy_entries[-30:])
    )
