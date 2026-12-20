"""Pin: a session created with `symlink.mode: ignore` does not carry a
symlink from one endpoint to the other, and `sync list` reports the mode.

devm's config session (internal/host/config_sync.go) syncs the four
config files both ways with the guest. Under mutagen's default
("portable") mode a relative link that stays inside the root crosses, so
the guest could point devm.me.sh at the Mac folder's .env. devm creates
that session with symlinks ignored, and reads the mode back from
`sync list` (internal/mutagen/cli.go) to tell whether an existing
session already has it.
"""
from __future__ import annotations

import os
import shutil
import tempfile
from pathlib import Path

import pytest

from helpers import mutagen_contract as mc

pytestmark = pytest.mark.contract


def _config(symlink_mode: str | None) -> str:
    symlink = f"    symlink:\n      mode: {symlink_mode}\n" if symlink_mode else ""
    return (
        "sync:\n  defaults:\n    mode: two-way-resolved\n    scanMode: accelerated\n"
        + symlink
        + '    ignore:\n      vcs: false\n      paths:\n        - "*"\n        - "!devm.me.sh"\n'
    )


def _link_crosses(symlink_mode: str | None) -> tuple[bool, dict]:
    alpha = Path(tempfile.mkdtemp(prefix="mut-alpha-", dir="/tmp"))
    beta = Path(tempfile.mkdtemp(prefix="mut-beta-", dir="/tmp"))
    cfg = Path(tempfile.mkstemp(suffix=".yml", prefix="mut-symlink-", dir="/tmp")[1])
    cfg.write_text(_config(symlink_mode))
    try:
        (alpha / ".env").write_text("API_KEY=secret\n")
        with mc.daemon() as data_dir:
            mc.run(["sync", "create", "--configuration-file", str(cfg), "--name", "symlink",
                    str(alpha), str(beta)], data_dir=data_dir)
            os.symlink(".env", beta / "devm.me.sh")
            mc.run(["sync", "flush", "symlink"], data_dir=data_dir, timeout=30)
            row = mc.sync_list(data_dir)[0]
            return os.path.lexists(alpha / "devm.me.sh"), row
    finally:
        shutil.rmtree(alpha, ignore_errors=True)
        shutil.rmtree(beta, ignore_errors=True)
        cfg.unlink(missing_ok=True)


def test_default_mode_carries_an_in_root_relative_link():
    crossed, row = _link_crosses(None)
    assert crossed, f"the default mode no longer carries the link; row={row!r}"


def test_ignore_mode_does_not_carry_the_link_and_list_reports_it():
    crossed, row = _link_crosses("ignore")
    assert not crossed, f"symlink.mode ignore carried the link; row={row!r}"
    assert row.get("symlink", {}).get("mode") == "ignore", f"symlink object: {row.get('symlink')!r}"
