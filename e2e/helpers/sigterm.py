"""pytest plugin: a SIGTERM ends the run the way Ctrl-C does.

run.sh stops pytest with SIGTERM (then SIGKILL after --term-grace).
Python's default SIGTERM exits without running `finally` blocks or
fixture teardowns, so an interrupted test would skip the workspace
fixture's `devm teardown` and leave its VM, iron-proxy and mutagen
sessions behind. As KeyboardInterrupt, pytest stops the run and tears
down every active fixture at session finish.
"""
from __future__ import annotations

import signal


def _interrupt(signum, frame):
    # Once only: run.sh signals the whole process group and uv also
    # forwards SIGTERM to pytest, so a second one arrives while the
    # teardowns run and must not cut them short. A no-op handler, not
    # SIG_IGN: an ignored signal stays ignored in the commands the
    # teardowns start.
    signal.signal(signal.SIGTERM, lambda *_: None)
    raise KeyboardInterrupt(f"signal {signum}")


def pytest_sessionstart(session):
    signal.signal(signal.SIGTERM, _interrupt)
