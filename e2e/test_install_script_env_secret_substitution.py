"""Pin: devm.sh's install() hitting an external HTTPS host with a
`!secret <name>` env var wired to it sees the substituted value on the
wire.

Uses a `curl -H "Authorization: Bearer __DEVM_SECRET_gh_stub__"` shape
(placeholder-in-header, not a credential helper) to exercise the same
substitution the guest can drive from install(). The placeholder is
embedded directly in the install() body rather than expanded via
`$GH_TOKEN` — the substitution is triggered by iron-proxy seeing the
`__DEVM_SECRET_gh_stub__` token in the header, regardless of how it got
there; `env.GH_TOKEN: !secret gh_stub` still has to be present so
resolveSecretBindings picks up `gh_stub` as a name to resolve and wires
it into iron-proxy's `secrets` transform for api.github.com (see
internal/host/resolve_secrets.go).

Similar shape to test_iron_contract_04, but driven from install() in a
real cold-start with devm's iron-proxy config (grpc transform + secrets
transform), not iron-proxy spawned standalone. Asserts on iron-proxy's
audit log's `swapped` annotation — the load-bearing evidence, since a
literal Bearer garbage-token will 401 against GitHub either way (return
code is not asserted, matching test_182 / test_private_repo_cold_clone).

`network.allow` uses the {host, secrets} scoped-allow-entry form
(schema.AllowEntry) so the secret is only ever injectable for
api.github.com.
"""
from __future__ import annotations

import json
import subprocess
import textwrap
from datetime import datetime, timezone

import pytest

from helpers.daemon_log import proxy_records

pytestmark = pytest.mark.devm

SECRET_NAME = "gh_stub"


@pytest.mark.timeout(300)
def test_install_script_env_secret_substitution(devm, workspace):
    t0 = datetime.now(timezone.utc)
    subprocess.run(
        [devm.path, "secret", "set", SECRET_NAME],
        input=b"stub-value-not-a-real-github-credential\n",
        cwd=str(workspace.path),
        capture_output=True,
        timeout=15,
        check=True,
    )

    # yaml.safe_dump can't emit the `!secret` custom tag devm.yaml needs
    # for env: — write the config directly (same pattern as
    # test_101_daemon_heals_dead_iron_proxy / test_132 / test_74).
    workspace.devm_yaml_path.write_text(textwrap.dedent(f"""\
        project:
          name: {workspace.vm_name}
        env:
          GH_TOKEN: !secret {SECRET_NAME}
        network:
          allow:
          - host: api.github.com
            secrets:
            - {SECRET_NAME}
    """))
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "install() {\n"
        f"  curl -fsSL -H 'Authorization: Bearer __DEVM_SECRET_{SECRET_NAME}__' "
        "https://api.github.com/rate_limit -o /tmp/rl.out\n"
        "}\n"
    )

    devm.approve()
    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=240,
    )
    # devm start may fail: `curl -f` non-zero-exits on GitHub's 401
    # for the (substituted-but-fake) bearer token, and devm.sh runs
    # under `set -e`, aborting provisioning. That
    # failure is expected and orthogonal to what this test pins —
    # assert on the audit log, not the exit code (same rationale as
    # test_182 / test_private_repo_cold_clone_substitutes_secret).

    proxy_entries = proxy_records(devm.path, workspace.vm_name, t0)
    swapped = []
    for entry in proxy_entries:
        audit = entry.get("audit") or {}
        if audit.get("host") != "api.github.com":
            continue
        for tf in entry.get("request_transforms", []):
            if tf.get("name") != "secrets":
                continue
            for swap in (tf.get("annotations") or {}).get("swapped", []):
                swapped.append(swap)

    match = next(
        (s for s in swapped if s.get("secret") == "DEVM_SECRET_GH_STUB"),
        None,
    )
    assert match is not None, (
        "install()'s Authorization header placeholder was not "
        "substituted by iron-proxy's secrets transform — the "
        "always-through invariant does not cover install().\n"
        f"start rc={r.returncode}, stderr={r.stderr.decode()!r}\n"
        f"swapped annotations seen: {swapped!r}\n"
        "Log tail:\n" + "\n".join(json.dumps(e) for e in proxy_entries[-30:])
    )
