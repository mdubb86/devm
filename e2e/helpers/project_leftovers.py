"""List what e2e projects left in the e2e slot, for the end-of-run sweep
(e2e/scripts/sweep.sh: _e2e_slot_leftovers), which reports and removes
it. Prints one `kind<TAB>path` line per leftover:

  kept    a file `devm teardown` keeps for an e2e project
          (project_teardown.kept_paths). The teardown helper removes these
          after a clean teardown, so one still here belongs to a project
          torn down without it.
  folder  with --since: a folder record of an e2e project modified after
          the --since file. The same helper removes it.
  log     with --since: an e2e project's log store last written after
          the --since file, with no `evidence` registry entry. Every
          project is registered as evidence when created; only a passing
          test's settle removes its store and the entry.

The --since kinds are run-scoped so a sweep never touches an earlier
run's records or an earlier failure's evidence.
"""
from __future__ import annotations

import argparse
import json
from pathlib import Path

from . import registry, slot
from .log_expiry import last_write_ns, project_stores
from .project_teardown import kept_paths

def _ids_in(d: Path) -> set[str]:
    """Every e2e project id that names, or prefixes with a '.', an entry
    of d."""
    if not d.is_dir():
        return set()
    ids = set()
    for entry in d.iterdir():
        project_id = entry.name.split(".", 1)[0]
        # The test-hook dir has a project's shape but is not one.
        if slot.PROJECT_ID.fullmatch(project_id) and entry != slot.TEST_HOOKS_DIR:
            ids.add(project_id)
    return ids


def kept_leftovers() -> list[Path]:
    ids = _ids_in(slot.RUNTIME_DIR) | _ids_in(slot.SECRETS_DIR) | _ids_in(slot.JUMP_KEY_DIR)
    return sorted(
        p for project_id in ids for p in kept_paths(project_id)
        if p.exists() or p.is_symlink()
    )


def _newer(path: Path, since: Path) -> bool:
    return path.lstat().st_mtime_ns > since.stat().st_mtime_ns


def folder_leftovers(since: Path) -> list[Path]:
    d = slot.FOLDER_RECORDS_DIR
    if not d.is_dir():
        return []
    found = []
    for rec in sorted(d.glob("*.json")):
        if not _newer(rec, since):
            continue
        project_id = json.loads(rec.read_text())["project"]
        if slot.PROJECT_ID.fullmatch(project_id):
            found.append(rec)
    return found


def log_leftovers(since: Path) -> list[Path]:
    evidence = set(registry.values("evidence"))
    since_ns = since.stat().st_mtime_ns
    return [
        store for project_id, store in project_stores()
        if project_id not in evidence and last_write_ns(store) > since_ns
    ]


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--since", type=Path)
    args = parser.parse_args()
    lines = [f"kept\t{p}" for p in kept_leftovers()]
    if args.since is not None:
        if not args.since.is_file():
            raise SystemExit(f"run scope file {args.since} is missing")
        lines += [f"folder\t{p}" for p in folder_leftovers(args.since)]
        lines += [f"log\t{p}" for p in log_leftovers(args.since)]
    for line in lines:
        print(line)


if __name__ == "__main__":
    main()
