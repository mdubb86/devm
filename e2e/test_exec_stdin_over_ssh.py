"""`devm exec` passes the caller's stdin through ssh as it is.

What this pins:
  - A piped stdin reaches the guest command byte for byte: the guest's
    sha256sum of 8 MiB of random bytes matches the Mac's.
  - A /dev/null stdin gives the guest command an immediate EOF (ssh
    -n): `devm exec cat < /dev/null` returns at once, printing nothing.

What it doesn't cover (tested elsewhere):
  - Argument quoting -> test_85, TestRemoteCommand_QuotesEveryArgument.
  - Exit code propagation -> test_50.
  - Which ssh flag each kind of stdin gets -> TestSSHFlags_FollowStdin.
"""
from __future__ import annotations

import hashlib
import os
import subprocess

import pytest

pytestmark = pytest.mark.devm


@pytest.mark.timeout(600)
def test_exec_stdin_over_ssh(tart_sandbox, workspace, devm):
    blob = os.urandom(8 * 1024 * 1024)
    p = subprocess.run(
        [devm.path, "exec", "sha256sum"],
        cwd=str(workspace.path),
        input=blob,
        capture_output=True,
        timeout=120,
    )
    assert p.returncode == 0, (
        f"devm exec sha256sum failed: rc={p.returncode}\n"
        f"stderr={p.stderr.decode()!r}"
    )
    got = p.stdout.decode().split()[0]
    assert got == hashlib.sha256(blob).hexdigest(), (
        f"the guest saw different bytes on stdin: {p.stdout.decode()!r}"
    )

    p = subprocess.run(
        [devm.path, "exec", "cat"],
        cwd=str(workspace.path),
        stdin=subprocess.DEVNULL,
        capture_output=True,
        timeout=30,
    )
    assert p.returncode == 0, (
        f"devm exec cat < /dev/null failed: rc={p.returncode}\n"
        f"stderr={p.stderr.decode()!r}"
    )
    assert p.stdout == b"", f"cat of /dev/null printed {p.stdout!r}"
