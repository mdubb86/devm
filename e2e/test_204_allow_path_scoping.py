"""204: Path-scoped network.allow entries gate egress by request path.

Run against the bootstrapped devm-e2e install via `just e2e`.

An allow entry may carry a path pattern after the hostname
("host/path" or "host/path/*"). The daemon's egress policy, which
iron-proxy asks about every request, then allows the host only on
matching paths.

  1. Cold-start with network.allow = [api.github.com/octocat].
  2. Guest curl to the allowed path returns 200.
  3. Guest curl to a different path on the SAME host is refused by the
     egress policy (devm's X-Devm-Blocked reject, not a network error).
"""
from __future__ import annotations

import subprocess

import pytest

pytestmark = pytest.mark.devm


def _guest_curl_status(devm, workspace, url: str) -> subprocess.CompletedProcess:
    return subprocess.run(
        [devm.path, "shell", "--", "curl", "-sf", "-o", "/dev/null",
         "-w", "%{http_code}", "--max-time", "15", url],
        cwd=str(workspace.path),
        capture_output=True,
        timeout=30,
    )


@pytest.mark.slow
@pytest.mark.timeout(420)
def test_allow_path_scoping(devm, workspace):
    # no_repo=True so the fixture doesn't auto-inject the default
    # Hello-World repo — that would need github.com in the allow list,
    # unrelated to what this test pins.
    workspace.write_devmyaml(
        no_repo=True,
        network={"allow": ["api.github.com/octocat"]},
    )
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "install() {\n"
        "  true\n"
        "}\n"
    )

    devm.approve()
    r = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path),
        capture_output=True,
        timeout=300,
    )
    assert r.returncode == 0, f"cold-start failed:\n{r.stderr.decode()}"

    # Allowed path reaches upstream.
    r = _guest_curl_status(devm, workspace, "https://api.github.com/octocat")
    assert r.returncode == 0 and r.stdout.strip() == b"200", (
        f"allowed path returned rc={r.returncode} status={r.stdout!r} "
        f"(stderr: {r.stderr.decode()})"
    )

    # Different path on the same host is refused by the egress policy:
    # its reject carries X-Devm-Blocked, which a network error would not.
    r = subprocess.run(
        [devm.path, "shell", "--", "curl", "-s", "-o", "/dev/null", "-D", "-",
         "--max-time", "15", "https://api.github.com/meta"],
        cwd=str(workspace.path),
        capture_output=True,
        timeout=30,
    )
    headers = r.stdout.decode().lower()
    assert "x-devm-blocked: egress-policy" in headers, (
        "disallowed path on an allow-listed host was not refused by the "
        f"egress policy: rc={r.returncode} headers={r.stdout.decode()!r} "
        f"stderr={r.stderr.decode()!r}"
    )
