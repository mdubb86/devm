"""devm's log records since a moment, read through `devm logs`: the
daemon's own, and a project's iron-proxy audit entries."""
from __future__ import annotations

import json
import subprocess
from datetime import datetime, timezone


def records_since(json_lines: str, t0: datetime) -> list[dict]:
    """The records in `devm logs --json` output whose time is at or
    after t0."""
    if t0.tzinfo is None:
        raise ValueError(f"t0 must carry a timezone: {t0!r}")
    records = []
    for line in json_lines.splitlines():
        record = json.loads(line)
        # Go writes up to nine fractional digits. fromisoformat truncates
        # them to six, the precision t0 has, so a record written after t0
        # never parses to before it.
        if datetime.fromisoformat(record["time"]) >= t0:
            records.append(record)
    return records


def _logs_since(devm_path: str, t0: datetime, filters: list[str]) -> list[dict]:
    """`devm logs --json` records matching filters, written at or after
    t0 (aware)."""
    minutes = int((datetime.now(timezone.utc) - t0).total_seconds() // 60) + 1
    argv = [devm_path, "logs", "--json", *filters, "--since", f"{minutes}m"]
    r = subprocess.run(argv, capture_output=True, text=True, timeout=30, check=False)
    if r.returncode != 0:
        raise RuntimeError(
            f"{' '.join(argv)} exited {r.returncode}:\nstdout: {r.stdout}\nstderr: {r.stderr}"
        )
    return records_since(r.stdout, t0)


def daemon_log_since(devm_path: str, t0: datetime, *, project: str | None = None) -> list[dict]:
    """The daemon's log records written at or after t0 (aware); only
    those about project when it is given."""
    filters = ["--source", "daemon"]
    if project is not None:
        filters += ["--project", project]
    return _logs_since(devm_path, t0, filters)


def daemon_log_matching(
    devm_path: str, t0: datetime, fragment: str, *, project: str | None = None
) -> list[dict]:
    """The records of daemon_log_since(devm_path, t0, project=project)
    whose message contains fragment."""
    return [r for r in daemon_log_since(devm_path, t0, project=project) if fragment in r["msg"]]


def daemon_log_msgs(devm_path: str, t0: datetime, *, project: str | None = None) -> list[str]:
    """The messages of daemon_log_since(devm_path, t0, project=project)."""
    return [record["msg"] for record in daemon_log_since(devm_path, t0, project=project)]


def proxy_records(devm_path: str, project: str, t0: datetime) -> list[dict]:
    """The entries project's iron-proxy wrote at or after t0 (aware):
    each record's message that is a JSON object, decoded. Its other
    lines are skipped."""
    entries = []
    for record in _logs_since(devm_path, t0, ["--source", "iron-proxy", "--project", project]):
        try:
            entry = json.loads(record["msg"])
        except json.JSONDecodeError:
            continue
        if isinstance(entry, dict):
            entries.append(entry)
    return entries
