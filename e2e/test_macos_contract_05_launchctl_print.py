"""Pin: `launchctl print system/<label>` runs without privileges and names
the service's binary on a `program = ` line.

devm reads the running daemon's binary path that way
(internal/orchestrator/daemon_probe.go:118-121). com.apple.notifyd is a
system service present on every macOS install.
"""
from __future__ import annotations

import subprocess

import pytest

pytestmark = pytest.mark.contract


def test_launchctl_print_has_program_line():
    out = subprocess.run(
        ["launchctl", "print", "system/com.apple.notifyd"],
        capture_output=True, text=True, timeout=10, check=True,
        stdin=subprocess.DEVNULL,
    ).stdout
    # Parsed the way daemonBinaryPathFromLaunchctl does: the first line
    # that starts with `program = ` once trimmed.
    program = next(
        (line.strip().removeprefix("program = ")
         for line in out.splitlines() if line.strip().startswith("program = ")),
        None,
    )
    assert program == "/usr/sbin/notifyd", out
