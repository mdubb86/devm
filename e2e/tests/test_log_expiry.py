"""Offline tests for expiring e2e evidence log stores
(e2e/helpers/log_expiry.py, run by e2e/scripts/sweep.sh:
expire_e2e_evidence_logs)."""
from __future__ import annotations

import os
import subprocess
import time
from pathlib import Path

import pytest

from helpers import log_expiry, slot
from helpers.selftest_stubs import sandbox_home_env

pytestmark = pytest.mark.selftest

SWEEP = Path(__file__).resolve().parents[1] / "scripts" / "sweep.sh"
DAY = 24 * 60 * 60
NOW = time.time()


def _age(path: Path, age: float) -> Path:
    os.utime(path, (NOW - age, NOW - age), follow_symlinks=False)
    return path


def _store(root: Path, name: str, age: float, segment_age: float | None = None) -> Path:
    """A store dir under root with one segment; the segment is `age` old
    unless segment_age says otherwise, the dir itself always `age`."""
    d = root / name
    d.mkdir(parents=True, exist_ok=True)
    seg = d / "00000001.jsonl"
    seg.write_text("{}\n")
    _age(seg, age if segment_age is None else segment_age)
    return _age(d, age)


@pytest.fixture
def stores(tmp_path: Path, monkeypatch) -> Path:
    d = tmp_path / "Library" / "Logs" / "devm-e2e" / "store"
    d.mkdir(parents=True)
    monkeypatch.setattr(slot, "LOG_STORE_ROOT", d)
    monkeypatch.setattr(slot, "_PROXY_LOG_STORE", str(d / "{project}-proxy"))
    return d


def test_old_project_stores_go_and_everything_else_stays(stores, tmp_path):
    d = stores
    old = [
        _store(d, "e2e-a-1a2b-proxy", 3 * DAY),
        _store(d, "e2e-a-1a2b-peer-proxy", 2 * DAY + 60),
        _store(d, "e2e-b-3c4d-proxy", 30 * DAY),
    ]
    # A file named like a store is not one.
    stray = d / "e2e-d-0000-proxy"
    stray.touch()
    stays = [
        _age(stray, 30 * DAY),
        # Young, among them this run's evidence.
        _store(d, "e2e-b-3c4d-peer-proxy", DAY),
        _store(d, "e2e-c-5e6f-proxy", 2 * DAY - 60),
        # An old dir whose segment was written to recently: appending
        # changes the segment's mtime, not the dir's.
        _store(d, "e2e-f-0000-proxy", 30 * DAY, segment_age=DAY),
        # Old, but not an e2e project's store.
        _store(d, "daemon", 30 * DAY),
        _store(d, "mutagen", 30 * DAY),
        _store(d, "myproj-proxy", 30 * DAY),
        _store(d, "e2e-a-1a2b", 30 * DAY),
    ]
    # An old store outside the root, and a link to it named like a store.
    outside = _store(tmp_path, "elsewhere", 30 * DAY)
    link = d / "e2e-e-0000-proxy"
    link.symlink_to(outside)
    _age(link, 30 * DAY)
    assert log_expiry.expire_evidence_logs(NOW) == 3
    for p in old:
        assert not p.exists(), p
    for p in stays:
        assert p.exists(), p
    assert link.is_symlink() and outside.exists()


def test_an_entry_removed_after_the_listing_is_skipped(stores, monkeypatch):
    store = _store(stores, "e2e-a-1a2b-proxy", 3 * DAY)
    gone = store / "00000000.jsonl"
    listed = Path.iterdir

    def iterdir_with_gone(self):
        yield from listed(self)
        if self == store:
            yield gone

    monkeypatch.setattr(Path, "iterdir", iterdir_with_gone)
    assert log_expiry.expire_evidence_logs(NOW) == 1
    assert not store.exists()


def test_a_store_that_cannot_be_removed_fails(stores):
    _store(stores, "e2e-a-1a2b-proxy", 3 * DAY)
    stores.chmod(0o500)
    try:
        with pytest.raises(PermissionError):
            log_expiry.expire_evidence_logs(NOW)
    finally:
        stores.chmod(0o700)


@pytest.mark.timeout(300)
def test_the_sweep_prints_its_count_and_fails_on_an_error(tmp_path):
    d = tmp_path / "Library" / "Logs" / "devm-e2e" / "store"
    d.mkdir(parents=True)
    old = _store(d, "e2e-a-1a2b-proxy", 3 * DAY)
    young = _store(d, "e2e-a-1a2b-peer-proxy", 0)
    env = sandbox_home_env(tmp_path)
    script = f'source "{SWEEP}"; expire_e2e_evidence_logs'
    r = subprocess.run(["bash", "-c", script], env=env, capture_output=True,
                       text=True, timeout=240)
    assert r.returncode == 0, r.stderr
    assert "e2e sweep: removed 1 evidence log stores older than 2 days" in r.stdout
    assert not old.exists() and young.exists()

    _store(d, "e2e-b-3c4d-proxy", 3 * DAY)
    d.chmod(0o500)
    try:
        r = subprocess.run(["bash", "-c", script], env=env, capture_output=True,
                           text=True, timeout=240)
    finally:
        d.chmod(0o700)
    assert r.returncode == 1
    assert "expiring evidence logs failed" in r.stderr
