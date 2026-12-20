"""09: devm reconcile prompt-flow: what does and does not need a recreate.

Run SEQUENTIALLY on one cold-started VM:

  - devm.sh / devm.me.sh edits: an approved edit to `install()`'s body
    is a live script change (internal/skills/lifecycle.md, "devm.sh and
    devm.me.sh edits"): reconcile copies the approved files to
    /opt/devm without prompting, without a recreate and without
    re-running install(); an approved deletion of devm.me.sh removes it
    from /opt/devm.
  - non-tty: a recreate-bucket devm.yaml change (`disk:`) with stdin
    not a tty -> reconcile reports next_action=needs_approval in its
    JSON, refuses with "stdin is not a terminal", exits 1, and leaves
    the sandbox running unchanged.
  - yes: --yes skips the prompt -> devm tears the sandbox down and
    relaunches it (cold start) in the same call.

What this pins:
  - script path: exit 0, next_action=applied with exactly the script
    change, /opt/devm holds the approved bytes, install()'s probe file
    is absent, user shell alive.
  - non-tty path: exit 1, next_action=needs_approval, user shell alive.
  - --yes path: the old sandbox is torn down (attached shell dies),
    then reconcile relaunches it -- same anchor-alive contract as
    `devm start` (cold start, no shell attached, VM stays running).

What it doesn't cover (tested elsewhere):
  - The approve gate refusing an unapproved devm.sh edit ->
    test_devm_sh_approve_gate.
  - When an edited install() actually re-runs -> test_14.
"""
from __future__ import annotations

import json
import re
import subprocess
from pathlib import Path

import pytest

from helpers import Shell

pytestmark = pytest.mark.devm


_SCHEMA_GO = Path(__file__).resolve().parents[1] / "internal" / "schema" / "schema.go"


def _default_disk_gb() -> int:
    """devm's default VM disk size, read from its one definition
    (schema.DefaultDiskSizeGB)."""
    m = re.search(r"^const DefaultDiskSizeGB = (\d+)$", _SCHEMA_GO.read_text(), re.MULTILINE)
    assert m, f"DefaultDiskSizeGB not found in {_SCHEMA_GO}"
    return int(m.group(1))


def _reconcile_json_non_tty(devm, workspace) -> tuple[subprocess.CompletedProcess, dict]:
    p = subprocess.run(
        [devm.path, "reconcile", "--json"],
        cwd=str(workspace.path),
        stdin=subprocess.DEVNULL,
        capture_output=True, timeout=60, check=False,
    )
    try:
        body = json.loads(p.stdout.decode())
    except json.JSONDecodeError as e:
        raise AssertionError(
            f"reconcile --json printed no JSON (rc={p.returncode}): {e}\n"
            f"stdout: {p.stdout.decode()!r}\nstderr: {p.stderr.decode()!r}"
        ) from e
    return p, body


_DEVM_SH_A = (
    "#!/usr/bin/env bash\n"
    "set -eo pipefail\n"
    "install() {\n"
    "  touch /var/tmp/reconcile-probe-a\n"
    "}\n"
)
_DEVM_SH_B = _DEVM_SH_A.replace("reconcile-probe-a", "reconcile-probe-b")
_DEVM_ME_SH = "me_only() {\n  true\n}\n"


def _guest_file(sandbox, path: str) -> str | None:
    """The guest file's text, or None when it does not exist."""
    r = sandbox.exec_shell(f"if sudo test -e {path}; then echo present; sudo cat {path}; else echo absent; fi")
    head, _, rest = r.stdout.partition("\n")
    assert head in ("present", "absent"), f"probe {path} failed: {r.stdout!r} {r.stderr!r}"
    return rest if head == "present" else None


def _assert_applied(devm, workspace, want: list[dict]) -> None:
    """A non-tty reconcile applies exactly `want`, live, with no prompt."""
    p, body = _reconcile_json_non_tty(devm, workspace)
    assert p.returncode == 0, (
        f"a script change is live and needs no prompt; got {p.returncode}\n"
        f"stdout: {p.stdout.decode()!r}\nstderr: {p.stderr.decode()!r}"
    )
    assert body.get("next_action") == "applied", f"expected next_action=applied; got {body}"
    got = [{"kind": c["kind"], "key": c.get("key")} for c in body.get("applied") or []]
    assert got == want, f"applied changes: got {got}, want {want}"
    assert not body.get("restart_required") and not body.get("recreate_required"), body


@pytest.mark.timeout(480)
def test_reconcile_prompt_flow(workspace, devm, tart_sandbox):
    # tart_sandbox fixture already cold-started the VM with minimal config.
    # Open a shell that warm-attaches to the running VM.

    # ---- devm.sh / devm.me.sh edits: live, install() not re-run. ----
    # ---- non-tty recreate change: refused, sandbox left running. ----
    with Shell(devm, cwd=str(workspace.path)) as sh:
        sh.expect_prompt(timeout=90)

        # Ship a first devm.sh and devm.me.sh, so the edit below changes
        # only a function body.
        workspace.write_devm_sh(_DEVM_SH_A)
        workspace.write_devm_me_sh(_DEVM_ME_SH)
        devm.approve()
        _assert_applied(devm, workspace, [
            {"kind": "script_add", "key": "devm.sh"},
            {"kind": "script_add", "key": "devm.me.sh"},
        ])
        assert _guest_file(tart_sandbox, "/opt/devm/devm.sh") == _DEVM_SH_A
        assert _guest_file(tart_sandbox, "/opt/devm/devm.me.sh") == _DEVM_ME_SH

        # A body-only install() edit, and devm.me.sh deleted.
        workspace.write_devm_sh(_DEVM_SH_B)
        workspace.devm_me_sh_path.unlink()
        devm.approve()
        _assert_applied(devm, workspace, [
            {"kind": "script_change", "key": "devm.sh"},
            {"kind": "script_remove", "key": "devm.me.sh"},
        ])
        assert _guest_file(tart_sandbox, "/opt/devm/devm.sh") == _DEVM_SH_B, (
            "the approved install() body edit must reach the guest"
        )
        assert _guest_file(tart_sandbox, "/opt/devm/devm.me.sh") is None, (
            "an approved deletion of devm.me.sh must remove it from the guest"
        )
        assert _guest_file(tart_sandbox, "/var/tmp/reconcile-probe-a") is None
        assert _guest_file(tart_sandbox, "/var/tmp/reconcile-probe-b") is None, (
            "applying a script change must not run install()"
        )
        sh.run_check("echo still-here", expect_zero=True, timeout=15)

        # The applied change is recorded: a second reconcile has nothing to do.
        p, body = _reconcile_json_non_tty(devm, workspace)
        assert p.returncode == 0 and body.get("next_action") == "nothing_to_do", (
            f"the script change must be recorded once applied; got rc={p.returncode} {body}"
        )

        # `disk:` is a recreate-bucket field (internal/skills/schema.md).
        # Resize is grow-only, so grow past the default.
        workspace.patch_devmyaml(disk=f"{_default_disk_gb() + 8}G")
        devm.approve()

        p, body = _reconcile_json_non_tty(devm, workspace)
        assert p.returncode == 1, (
            f"expected exit 1 (non-TTY recreate refused); got {p.returncode}\n"
            f"stdout: {p.stdout.decode()!r}\nstderr: {p.stderr.decode()!r}"
        )
        assert body.get("next_action") == "needs_approval", (
            f"expected next_action=needs_approval for a disk change; got {body}"
        )
        assert "stdin is not a terminal" in p.stderr.decode(), (
            f"expected the non-tty refusal on stderr; got {p.stderr.decode()!r}"
        )

        # The user shell must still be alive -- reconcile didn't recreate.
        sh.run_check("echo still-here", expect_zero=True, timeout=15)

        sh.exit(timeout=30)

        # Deliberately no `devm.stop()` here: the sandbox stays running
        # so the `--yes` recreate below reuses this boot.

    # ---- --yes: bypasses the prompt, tears down and relaunches. ----
    # The pending disk change from above is still on disk -- reuse it
    # as the recreate-required change for this half.
    with Shell(devm, cwd=str(workspace.path)) as sh:
        sh.expect_prompt(timeout=90)

        # reconcile --yes performs the recreate: tear down the old VM,
        # then relaunch (cold start) in the same call -- this blocks
        # until the new VM is up.
        devm.reconcile(yes=True, timeout=300)

        # User's shell dies because the sandbox is removed under it.
        sh.expect_eof(timeout=30)

        assert tart_sandbox.state() == "running", (
            f"sandbox {tart_sandbox.name} should be running again "
            f"after reconcile --yes relaunched it post-recreate"
        )
