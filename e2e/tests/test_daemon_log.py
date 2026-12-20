"""Offline tests for reading devm's log records (e2e/helpers/daemon_log.py)."""
from __future__ import annotations

import json
from datetime import datetime, timedelta, timezone
from pathlib import Path

import pytest

from helpers import daemon_log

pytestmark = pytest.mark.selftest

T0 = datetime(2026, 12, 15, 18, 22, 37, 123456, tzinfo=timezone(timedelta(hours=-6)))


def _line(time: str, msg: str, source: str = "daemon") -> str:
    return json.dumps({"time": time, "level": "INFO", "msg": msg, "source": source})


def test_a_nine_digit_fraction_parses():
    out = _line("2026-12-15T18:22:37.123456789-06:00", "at t0") + "\n"
    assert [r["msg"] for r in daemon_log.records_since(out, T0)] == ["at t0"]


def test_a_record_before_t0_is_dropped():
    out = "\n".join([
        _line("2026-12-15T18:22:37.123455999-06:00", "before"),
        _line("2026-12-15T18:22:38-06:00", "after, no fraction"),
        _line("2026-12-16T00:22:37.5Z", "after, utc"),
    ]) + "\n"
    assert [r["msg"] for r in daemon_log.records_since(out, T0)] == [
        "after, no fraction", "after, utc",
    ]


def test_a_naive_t0_is_refused():
    with pytest.raises(ValueError):
        daemon_log.records_since("", T0.replace(tzinfo=None))


def _stub_devm(tmp_path: Path, stdout: str, rc: int = 0) -> str:
    out = tmp_path / "stdout"
    out.write_text(stdout)
    stub = tmp_path / "devm"
    stub.write_text(f'#!/bin/sh\necho "$@" > "{tmp_path}/argv"\ncat "{out}"\nexit {rc}\n')
    stub.chmod(0o755)
    return str(stub)


def test_msgs_reads_devm_logs_since_t0(tmp_path):
    t0 = datetime.now(timezone.utc) - timedelta(minutes=2, seconds=5)
    before = (t0 - timedelta(seconds=1)).isoformat()
    after = (t0 + timedelta(seconds=1)).isoformat()
    devm = _stub_devm(tmp_path, _line(before, "old") + "\n" + _line(after, "new") + "\n")
    assert daemon_log.daemon_log_msgs(devm, t0) == ["new"]
    assert (tmp_path / "argv").read_text().split() == [
        "logs", "--json", "--source", "daemon", "--since", "3m",
    ]


def test_a_project_filters_devm_logs_by_it(tmp_path):
    t0 = datetime.now(timezone.utc) - timedelta(seconds=5)
    after = (t0 + timedelta(seconds=1)).isoformat()
    record = json.loads(_line(after, "host: pop: opened x"))
    record["project"] = "e2e-x-1a2b"
    devm = _stub_devm(tmp_path, json.dumps(record) + "\n")
    assert daemon_log.daemon_log_matching(devm, t0, "pop: opened", project="e2e-x-1a2b") == [record]
    assert (tmp_path / "argv").read_text().split() == [
        "logs", "--json", "--source", "daemon", "--project", "e2e-x-1a2b", "--since", "1m",
    ]


def test_proxy_records_decodes_each_json_message(tmp_path):
    t0 = datetime.now(timezone.utc) - timedelta(seconds=5)
    before = (t0 - timedelta(seconds=1)).isoformat()
    after = (t0 + timedelta(seconds=1)).isoformat()
    audit = {"audit": {"host": "api.github.com"}, "request_transforms": []}
    devm = _stub_devm(tmp_path, "\n".join([
        _line(before, json.dumps({"audit": {"host": "old.example"}}), "iron-proxy"),
        _line(after, "iron-proxy listening on :443", "iron-proxy"),
        _line(after, json.dumps(audit), "iron-proxy"),
        _line(after, "42", "iron-proxy"),
    ]) + "\n")
    assert daemon_log.proxy_records(devm, "e2e-x-1a2b", t0) == [audit]
    assert (tmp_path / "argv").read_text().split() == [
        "logs", "--json", "--source", "iron-proxy", "--project", "e2e-x-1a2b", "--since", "1m",
    ]


def test_a_failing_devm_logs_raises(tmp_path):
    devm = _stub_devm(tmp_path, "no logs yet in /x: devm has not written any\n", rc=1)
    with pytest.raises(RuntimeError, match="no logs yet"):
        daemon_log.daemon_log_msgs(devm, datetime.now(timezone.utc))
    with pytest.raises(RuntimeError, match="no logs yet"):
        daemon_log.proxy_records(devm, "e2e-x-1a2b", datetime.now(timezone.utc))
