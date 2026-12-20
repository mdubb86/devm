"""Seed the e2e daemon's recipes cache from the source tree for a test.

The e2e daemon keeps its recipes cache in the e2e slot
(slot.RECIPES_CACHE_DIR, identity.E2E.RecipesCacheDir), apart from the
prod daemon's. A test that wants exactly the current source tree's
recipes (immune to release lag) swaps that cache around itself, backing
up any pre-existing file and restoring it after.

Backups live in the cache dir rather than pytest's tmp_path so a hard
interrupt (SIGKILL of the runner, machine reboot) still lets us restore.
An atexit handler runs the same restore path as the context manager's
finally, and a successful restore removes the backup files so a later
run doesn't clobber a fresh cache.
"""
import atexit
import os
import shutil
import subprocess
from contextlib import contextmanager
from datetime import datetime, timezone
from pathlib import Path
from typing import Iterator

from helpers import slot


REPO_ROOT = Path(__file__).resolve().parents[2]


class _CacheBackup:
    """Save/restore the e2e daemon's recipes cache around a test.

    The two files (recipes.db and recipes.lastcheck) are saved beside
    them as `<name>.testbackup.<pid>` so they survive a hard kill of the
    pytest process. `restore()` is idempotent so it is safe to call from
    both a `finally` block and an atexit handler.
    """

    def __init__(self, db_path: Path, lastcheck_path: Path) -> None:
        self.db_path = db_path
        self.lastcheck_path = lastcheck_path
        pid = os.getpid()
        self.backup_db = db_path.with_name(f"recipes.db.testbackup.{pid}")
        self.backup_lc = lastcheck_path.with_name(
            f"recipes.lastcheck.testbackup.{pid}"
        )
        self.had_db = db_path.exists()
        self.had_lc = lastcheck_path.exists()

    def save(self) -> None:
        if self.had_db:
            shutil.copy2(self.db_path, self.backup_db)
        if self.had_lc:
            shutil.copy2(self.lastcheck_path, self.backup_lc)

    def restore(self) -> None:
        # Restore db.
        if self.had_db:
            if self.backup_db.exists():
                shutil.copy2(self.backup_db, self.db_path)
                self.backup_db.unlink()
        else:
            self.db_path.unlink(missing_ok=True)
            self.backup_db.unlink(missing_ok=True)
        # Restore lastcheck.
        if self.had_lc:
            if self.backup_lc.exists():
                shutil.copy2(self.backup_lc, self.lastcheck_path)
                self.backup_lc.unlink()
        else:
            self.lastcheck_path.unlink(missing_ok=True)
            self.backup_lc.unlink(missing_ok=True)


@contextmanager
def seeded_daemon_recipes_cache() -> Iterator[Path]:
    """Build recipes.db from the source tree into the e2e daemon's cache
    dir, stamp lastcheck fresh so the daemon's lazy daily sync makes no
    GitHub round trip, yield the cache dir, then restore whatever was
    there before. The daemon opens the file each request, so a swap
    around the test suffices — no daemon restart needed."""
    cache_dir = slot.RECIPES_CACHE_DIR
    cache_dir.mkdir(parents=True, exist_ok=True)
    db_path = cache_dir / "recipes.db"
    lastcheck_path = cache_dir / "recipes.lastcheck"

    backup = _CacheBackup(db_path, lastcheck_path)
    backup.save()
    # atexit fires even on SIGTERM / unhandled exception, covering the
    # case where the finally block never runs.
    atexit.register(backup.restore)

    try:
        r = subprocess.run(
            ["go", "run", "./tools/build-recipes-db",
             "-src", "recipes",
             "-out", str(db_path),
             "-version", "recipes-vtest"],
            cwd=str(REPO_ROOT), capture_output=True, timeout=120,
        )
        assert r.returncode == 0, (
            f"build-recipes-db failed:\nstdout: {r.stdout.decode()}\n"
            f"stderr: {r.stderr.decode()}"
        )
        # RFC3339 with `Z` (UTC) matches Go's time.RFC3339 layout exactly;
        # avoids the microseconds / colon-vs-no-colon offset traps of
        # Python's default isoformat/%z.
        lastcheck_path.write_text(
            datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
        )
        yield cache_dir
    finally:
        backup.restore()
