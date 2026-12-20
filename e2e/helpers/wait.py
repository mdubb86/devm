"""Waiting for an event in the e2e tests and helpers, bounded by the clock.

A bound is a deadline on time.monotonic(), never a count of polls: each
poll can run a process, and under load a poll takes far longer than its
sleep, so a counted bound lasts much longer than it states.
"""
from __future__ import annotations

import subprocess
import time
from collections.abc import Callable

# Long enough that only a stuck process reaches it, even under load.
HANG_GUARD = 60.0


def wait_until(cond: Callable[[], object], what: str, *, proc: subprocess.Popen | None = None,
               timeout: float = HANG_GUARD, interval: float = 0.05) -> None:
    """Poll cond every interval seconds until it holds. Fails, naming
    what was awaited, once timeout seconds pass or proc exits with cond
    still false. A cond that asks the daemon over a long wait takes a
    longer interval, so the polling does not load the host it waits on."""
    deadline = time.monotonic() + timeout
    while not cond():
        if proc is not None and proc.poll() is not None:
            if cond():
                return
            raise AssertionError(f"{what} (process exited rc={proc.returncode})")
        if time.monotonic() >= deadline:
            raise AssertionError(f"{what} (not within {timeout:g}s)")
        time.sleep(interval)
