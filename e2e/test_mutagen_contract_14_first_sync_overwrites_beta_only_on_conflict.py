"""Pin: a brand-new two-way-resolved session over two populated trees
copies one-sided paths to the other side, deletes nothing, and resolves
every path present on both sides that differs in alpha's favor.

This is the whole premise of devm's in-sync guard
(internal/syncguard): devm creates sessions with the Mac mirror as
alpha, so the only data a fresh session can destroy is the guest
(beta) copy of a path that differs in content, type, executability, or
symlink target. The guard rejects exactly those paths and lets
everything else through. If mutagen ever starts deleting one-sided
paths on a first sync, or stops letting alpha win, the guard's
definition of "safe" is wrong and this test fails.
"""
from __future__ import annotations

import os
import shutil
import tempfile
from pathlib import Path

import pytest

from helpers import mutagen_contract as mc

pytestmark = pytest.mark.contract


CONFIG = """\
sync:
  defaults:
    mode: two-way-resolved
    scanMode: accelerated
    ignore:
      vcs: false
"""


def _seed(alpha: Path, beta: Path) -> None:
    (alpha / "same.txt").write_text("same\n")
    (beta / "same.txt").write_text("same\n")

    (alpha / "alpha_only.txt").write_text("from alpha\n")
    (beta / "beta_only").mkdir()
    (beta / "beta_only" / "nested.txt").write_text("from beta\n")

    (alpha / "content.txt").write_text("ALPHA\n")
    (beta / "content.txt").write_text("BETA!\n")

    (alpha / "type_clash").write_text("alpha file\n")
    (beta / "type_clash").mkdir()
    (beta / "type_clash" / "inner.txt").write_text("beta dir content\n")

    (alpha / "exec.sh").write_text("echo\n")
    (beta / "exec.sh").write_text("echo\n")
    (beta / "exec.sh").chmod(0o755)

    os.symlink("target-alpha", alpha / "link")
    os.symlink("target-beta", beta / "link")


def test_first_sync_copies_one_sided_and_alpha_wins_conflicts():
    alpha = Path(tempfile.mkdtemp(prefix="mut-alpha-", dir="/tmp"))
    beta = Path(tempfile.mkdtemp(prefix="mut-beta-", dir="/tmp"))
    cfg = Path(tempfile.mkstemp(suffix=".yml", prefix="mut-first-", dir="/tmp")[1])
    cfg.write_text(CONFIG)
    _seed(alpha, beta)
    try:
        with mc.daemon() as data_dir:
            mc.run(
                [
                    "sync", "create",
                    "--configuration-file", str(cfg),
                    "--name", "first-sync",
                    str(alpha), str(beta),
                ],
                data_dir=data_dir,
            )
            session_id = mc.sync_list(data_dir)[0]["identifier"]
            r = mc.run(["sync", "flush", session_id], data_dir=data_dir, timeout=30.0)
            assert r.returncode == 0, f"flush failed: {r.stderr!r}"

            for side in (alpha, beta):
                # One-sided paths are copied, never deleted.
                assert (side / "alpha_only.txt").read_text() == "from alpha\n", side
                assert (side / "beta_only" / "nested.txt").read_text() == "from beta\n", side
                assert (side / "same.txt").read_text() == "same\n", side

                # Every conflict resolves to alpha's version.
                assert (side / "content.txt").read_text() == "ALPHA\n", side
                assert (side / "type_clash").is_file(), side
                assert (side / "type_clash").read_text() == "alpha file\n", side
                assert not os.access(side / "exec.sh", os.X_OK), side
                assert os.readlink(side / "link") == "target-alpha", side
    finally:
        shutil.rmtree(alpha, ignore_errors=True)
        shutil.rmtree(beta, ignore_errors=True)
        cfg.unlink(missing_ok=True)
