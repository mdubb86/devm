"""226: `primary: true` decides which repo is the primary, over the
URL-nil rule.

validateRepos (internal/schema/schema.go) takes a lone `primary: true`
entry as the primary; only without one does it take the lone entry
that omits `url:`. Only the primary may omit `url:` (it derives it from
the Mac folder's git origin), so:

  - Both entries have a URL and neither is marked: no primary, refused.
  - `a` has a URL and `primary: true`, `b` omits `url:`. Without the
    flag `b` would be the primary and the config valid; with it, `b` is
    a secondary without a URL, and the refusal naming `repos.b` proves
    the flag was honored.
  - Both have a URL and `a` is marked: accepted.

Validation-only (test_227's style): the broken file is approved, and
`devm reconcile` refuses it when the daemon parses the approval, before
any VM is created.
"""
from __future__ import annotations
import subprocess

import pytest

pytestmark = pytest.mark.devm

_URL_A = "https://example.test/team/proj-a.git"
_URL_B = "https://example.test/team/proj-b.git"


def _reconcile(devm, workspace, repos: dict) -> subprocess.CompletedProcess:
    workspace.write_devmyaml(no_repo=True, repos=repos)
    devm.approve()
    return subprocess.run(
        [devm.path, "reconcile"], cwd=str(workspace.path),
        capture_output=True, timeout=30,
    )


@pytest.mark.timeout(90)
def test_repos_explicit_primary_flag(devm, workspace):
    r = _reconcile(devm, workspace, {"a": {"url": _URL_A}, "b": {"url": _URL_B}})
    assert r.returncode != 0, f"reconcile accepted repos with no primary: {r.stdout.decode()!r}"
    assert "repos: no primary" in r.stderr.decode(), r.stderr.decode()

    r = _reconcile(devm, workspace, {"a": {"url": _URL_A, "primary": True}, "b": {}})
    assert r.returncode != 0, (
        f"reconcile should take repos.a as the primary and refuse repos.b "
        f"without a url; got exit 0. stdout={r.stdout.decode()!r}"
    )
    assert "repos.b: url is required for secondary repos" in r.stderr.decode(), r.stderr.decode()

    r = _reconcile(devm, workspace, {"a": {"url": _URL_A, "primary": True}, "b": {"url": _URL_B}})
    # The project was never started, so it has no VM: reconcile applies
    # nothing, offers no recreate, and exits 0 (internal/skills/
    # lifecycle.md, "devm reconcile"). Validation failing would be rc=1
    # with a schema error on stderr.
    out = r.stdout.decode()
    assert r.returncode == 0, (
        "reconcile should accept an explicit primary: true among URL'd entries: "
        f"rc={r.returncode} stdout={out!r} stderr={r.stderr.decode()!r}"
    )
    assert "Sandbox stopped; config changes will apply on next `devm start`." in out, out
    assert "recreate" not in out, out
