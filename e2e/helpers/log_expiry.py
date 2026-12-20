"""Expire e2e project log stores kept as failure evidence.

A failing or interrupted test's project log store stays as its evidence
(helpers/project_teardown.py); it is kept for 2 days after its last
write, then removed. e2e/scripts/sweep.sh (expire_e2e_evidence_logs)
runs this before and after every e2e run. It is cleanup, not leak
reporting: it prints how many stores it removed, and only a failure to
remove one is an error.
"""
from __future__ import annotations

import shutil
import stat
import time
from pathlib import Path

from . import slot

MAX_AGE_SECONDS = 2 * 24 * 60 * 60


def last_write_ns(store: Path) -> int:
    """When anything in the store directory last changed: a segment
    appended to changes its own mtime, not the directory's. An entry
    removed after the listing, as the store's writer sweeping an old
    segment does, is skipped."""
    newest = store.lstat().st_mtime_ns
    for p in store.iterdir():
        try:
            newest = max(newest, p.lstat().st_mtime_ns)
        except FileNotFoundError:
            continue
    return newest


def project_stores() -> list[tuple[str, Path]]:
    """Every e2e project's log store under slot.LOG_STORE_ROOT, with its
    project: a real directory named as slot.project_log_store names one.
    A symlink so named is not the daemon's store."""
    if not slot.LOG_STORE_ROOT.is_dir():
        return []
    found = []
    for path in sorted(slot.LOG_STORE_ROOT.iterdir()):
        project_id = slot.log_store_project(path.name)
        if project_id is not None and stat.S_ISDIR(path.lstat().st_mode):
            found.append((project_id, path))
    return found


def expire_evidence_logs(now: float) -> int:
    """Remove every e2e project log store last written more than
    MAX_AGE_SECONDS before `now`. Returns how many it removed."""
    removed = 0
    for _, store in project_stores():
        if now - last_write_ns(store) / 1e9 <= MAX_AGE_SECONDS:
            continue
        shutil.rmtree(store)
        removed += 1
    return removed


def main() -> None:
    removed = expire_evidence_logs(time.time())
    print(f"e2e sweep: removed {removed} evidence log stores older than 2 days")


if __name__ == "__main__":
    main()
