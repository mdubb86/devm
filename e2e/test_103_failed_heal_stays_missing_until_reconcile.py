"""103: a heal that cannot run leaves the iron-proxy MISSING, reported by
every read-only surface, until `devm reconcile` heals it.

docs/superpowers/specs/2026-11-23-daemon-heals-iron-proxy-design.md: the
daemon heals a dead iron-proxy itself, once, and gives up when the heal
fails to start, as the supervisor does with a spawned process. Here the
heal cannot run: the project's secret was deleted, so its iron-proxy
cannot be rebuilt.

Sequence:
  1. Cold-start a project with a secret; cross the adoption seam
     (`devm service restart`); delete the secret; kill the iron-proxy.
  2. Wait for the daemon's heal attempt to fail (its log says so).
  3. `devm status` reports `iron-proxy: MISSING` and exits
     ExitReconcileRequired (4); `devm shell -- true` proceeds with a
     drift warning; `devm status --all` shows the row MISSING +
     required, exit 4. None of them heals it, and the daemon does not
     try again.
  4. Set the secret again; the daemon still does not retry (one
     attempt, and no iron-proxy past its restart backoff); `devm
     reconcile` heals it, and status reports ok.
"""
from __future__ import annotations

import subprocess
import textwrap
import time
from datetime import datetime, timezone

import pytest

from helpers.daemon_log import daemon_log_matching
from helpers.proxy import kill_project_proxy, project_proxy_running
from helpers.wait import wait_until

pytestmark = pytest.mark.devm

_EXIT_RECONCILE_REQUIRED = 4


@pytest.mark.timeout(420)
def test_failed_heal_stays_missing_until_reconcile(devm, workspace, sandbox_name, devm_path, tmp_path):
    secret_name = f"e2e_secret_{sandbox_name.replace('-', '_')}"

    def set_secret() -> None:
        r = subprocess.run(
            [devm.path, "secret", "set", secret_name], input=b"s3kr3tv4l\n",
            capture_output=True, timeout=15, cwd=str(workspace.path),
        )
        assert r.returncode == 0, r.stderr.decode()

    set_secret()
    try:
        workspace.devm_yaml_path.write_text(textwrap.dedent(f"""\
            project:
              name: {workspace.vm_name}
            env:
              AUTH_TOKEN: !secret {secret_name}
            network:
              allow:
              - host: api.github.com
                secrets:
                - {secret_name}
        """))
        devm.approve()
        r = subprocess.run(
            [devm.path, "start"],
            cwd=str(workspace.path), capture_output=True, timeout=300,
        )
        assert r.returncode == 0, f"cold-start failed:\n{r.stderr.decode()}"
        assert project_proxy_running(workspace.slug)

        r = subprocess.run([devm_path, "service", "restart"], capture_output=True, timeout=90)
        assert r.returncode == 0, f"service restart failed:\n{r.stderr.decode()}"
        assert project_proxy_running(workspace.slug), (
            "iron-proxy should survive the daemon restart (adopted)"
        )

        devm.secret_delete(secret_name)
        t0 = datetime.now(timezone.utc)
        kill_project_proxy(workspace.slug)
        failed = f"iron-proxy heal: adopted iron-proxy for {workspace.slug} exited; running it again failed"

        def heal_failed() -> bool:
            return bool(daemon_log_matching(devm.path, t0, failed))

        wait_until(heal_failed, "the daemon's heal attempt failed", timeout=30, interval=0.25)
        assert [r["level"] for r in daemon_log_matching(devm.path, t0, failed)] == ["ERROR"]
        assert not project_proxy_running(workspace.slug)

        # ---- `devm status`: reports, doesn't heal. ----
        status = subprocess.run(
            [devm.path, "status"],
            cwd=str(workspace.path), capture_output=True, timeout=20,
        )
        stdout = status.stdout.decode()
        assert "iron-proxy: MISSING" in stdout, (
            f"expected 'iron-proxy: MISSING' in status output; got stdout={stdout!r} "
            f"stderr={status.stderr.decode()!r}"
        )
        assert status.returncode == _EXIT_RECONCILE_REQUIRED, (
            f"expected exit code {_EXIT_RECONCILE_REQUIRED} (ExitReconcileRequired); "
            f"got {status.returncode}; stdout={stdout!r}"
        )
        assert not project_proxy_running(workspace.slug), (
            "iron-proxy is running after `devm status` — status must only "
            "report drift, never heal it"
        )

        # ---- `devm shell -- true`: warns and proceeds, doesn't heal. ----
        r = subprocess.run(
            [devm.path, "shell", "--", "true"],
            cwd=str(workspace.path), capture_output=True, timeout=60,
        )
        stderr = r.stderr.decode()
        assert r.returncode == 0, (
            f"`devm shell -- true` should proceed (exit 0) despite iron-proxy "
            f"drift; got exit {r.returncode}\nstdout={r.stdout.decode()!r}\nstderr={stderr!r}"
        )
        assert "iron-proxy" in stderr and "reconcile" in stderr, (
            f"expected a drift warning mentioning iron-proxy + reconcile on "
            f"stderr; got stderr={stderr!r}"
        )
        assert not project_proxy_running(workspace.slug), (
            "iron-proxy is running after `devm shell`; commands must only "
            "warn on drift, never heal it"
        )

        # ---- `devm status --all`: reports in the cross-project table,
        # ---- doesn't heal. Run from a directory with no devm.yaml at all —
        # ---- --all ignores cwd.
        status_all = subprocess.run(
            [devm.path, "status", "--all"],
            cwd=str(tmp_path), capture_output=True, timeout=20,
        )
        stdout_all = status_all.stdout.decode()
        assert workspace.slug in stdout_all, (
            f"expected project {workspace.slug!r} in the --all table; got {stdout_all!r}"
        )
        assert "MISSING" in stdout_all, (
            f"expected MISSING in the --all table; got stdout={stdout_all!r}"
        )
        # The project's row specifically: PROJECT / VM / IRON-PROXY / RECONCILE
        # columns — assert the row itself carries both markers, not just
        # that they appear somewhere in the table.
        row = next((line for line in stdout_all.splitlines() if line.startswith(workspace.slug)), None)
        assert row is not None, f"no row found for {workspace.slug!r} in:\n{stdout_all}"
        assert "MISSING" in row and "required" in row, (
            f"expected the project's row to show MISSING + required; got row={row!r}"
        )
        assert status_all.returncode == _EXIT_RECONCILE_REQUIRED, (
            f"expected exit code {_EXIT_RECONCILE_REQUIRED} (ExitReconcileRequired); "
            f"got {status_all.returncode}; stdout={stdout_all!r}"
        )
        assert not project_proxy_running(workspace.slug), (
            "iron-proxy is running after `devm status --all`; it must only "
            "report drift, never heal it"
        )

        # The daemon gave up: with the secret back, a retry would succeed,
        # so the iron-proxy staying down past the supervisor's restart
        # backoff (1 s, then 2 s, ...) shows none comes; the one failure
        # line shows there was one attempt.
        set_secret()
        time.sleep(5)
        assert not project_proxy_running(workspace.slug), "the daemon retried a failed heal"
        failures = daemon_log_matching(devm.path, t0, failed)
        assert len(failures) == 1, "the daemon tried the heal more than once"

        # ---- `devm reconcile` heals it. ----
        reconcile = subprocess.run(
            [devm.path, "reconcile"],
            cwd=str(workspace.path), capture_output=True, timeout=120,
        )
        assert reconcile.returncode == 0, (
            f"devm reconcile failed:\nstdout={reconcile.stdout.decode()!r}\n"
            f"stderr={reconcile.stderr.decode()!r}"
        )
        assert project_proxy_running(workspace.slug), "reconcile did not heal the iron-proxy"
        status = subprocess.run([devm.path, "status"], cwd=str(workspace.path),
                                capture_output=True, timeout=30)
        assert "iron-proxy: ok" in status.stdout.decode(), status.stdout.decode()
    finally:
        devm.secret_delete(secret_name)
