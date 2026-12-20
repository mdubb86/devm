"""Offline tests for registry.remove's leftover iron-proxy check: it finds
the project's iron-proxy by its exact project name (the sandbox name), in
the e2e slot only. `pgrep`/`pkill` are stubs over a list of fake argvs and
match with Python's re, as macOS pgrep's extended regex would."""
from __future__ import annotations

import json
import os
from pathlib import Path

import pytest

from helpers import registry, slot
from helpers.selftest_stubs import warm_stub_dir

pytestmark = pytest.mark.selftest

E2E = str(slot.RUNTIME_DIR)
PROD = str(slot.RUNTIME_DIR.parent / "devm")

_PGREP = r'''#!/usr/bin/env python3
import json, os, re, sys
procs = json.load(open(os.path.join(os.environ["STUB_STATE"], "procs.json")))
pat = re.compile(sys.argv[2])
hits = [p["pid"] for p in procs if pat.search(p["args"])]
print("\n".join(str(h) for h in hits))
sys.exit(0 if hits else 1)
'''

_PKILL = r'''#!/usr/bin/env python3
import json, os, re, sys
f = os.path.join(os.environ["STUB_STATE"], "procs.json")
procs = json.load(open(f))
pat = re.compile(sys.argv[2])
if os.path.exists(os.path.join(os.environ["STUB_STATE"], "pkill-ignored")):
    sys.exit(0)
json.dump([p for p in procs if not pat.search(p["args"])], open(f, "w"))
'''

_TART = "#!/bin/sh\n[ \"$1\" = list ] && echo '[]'\nexit 0\n"


def _proxy(pid: int, root: str, project: str) -> dict:
    return {"pid": pid, "args": f"{root}/bin/iron-proxy -config {root}/iron-proxy/{project}.yaml"}


@pytest.fixture(scope="module")
def stubs(tmp_path_factory) -> Path:
    return warm_stub_dir(tmp_path_factory.mktemp("stubs"),
                         {"pgrep": _PGREP, "pkill": _PKILL, "tart": _TART})


@pytest.fixture
def procs(tmp_path, monkeypatch, stubs):
    monkeypatch.setenv("PATH", f"{stubs}:{os.environ['PATH']}")
    monkeypatch.setenv("STUB_STATE", str(tmp_path))
    monkeypatch.delenv("E2E_REGISTRY", raising=False)
    f = tmp_path / "procs.json"

    def set_and_read(initial: list[dict] | None = None) -> list[int]:
        if initial is not None:
            f.write_text(json.dumps(initial))
            return []
        return [p["pid"] for p in json.loads(f.read_text())]
    return set_and_read


@pytest.mark.parametrize("name", [
    "e2e-cold-start-ab12",            # sandbox_name fixture
    "e2e-reverse-hairpin-ab12-peer",  # test_280's peer project
    "e2e-ssh-deny-3f9a",              # helpers.e2e_project
])
def test_leftover_iron_proxy_is_stopped(procs, name):
    procs([_proxy(101, E2E, name)])
    registry.remove("sandbox", name)
    assert procs() == []


def test_only_the_exact_project_is_stopped(procs):
    procs([
        _proxy(101, E2E, "e2e-hairpin-ab12"),
        _proxy(102, E2E, "e2e-hairpin-ab12-peer"),
        _proxy(103, E2E, "e2e-hairpin-ab1"),
        _proxy(104, PROD, "e2e-hairpin-ab12"),
    ])
    registry.remove("sandbox", "e2e-hairpin-ab12")
    assert procs() == [102, 103, 104]


def test_a_leftover_iron_proxy_is_recorded_as_a_leak(procs, tmp_path, monkeypatch):
    reg = tmp_path / "registry"
    reg.write_text("sandbox\te2e-left-ab12\n")
    monkeypatch.setenv("E2E_REGISTRY", str(reg))
    procs([_proxy(101, E2E, "e2e-left-ab12")])
    registry.remove("sandbox", "e2e-left-ab12")
    assert reg.read_text().splitlines() == ["leak\tproc\tiron-proxy for e2e-left-ab12"]


def test_an_iron_proxy_that_survives_sigterm_fails(procs, tmp_path):
    (tmp_path / "pkill-ignored").touch()
    procs([_proxy(101, E2E, "e2e-stuck-ab12")])
    with pytest.raises(registry.RegistryCheckError, match="to exit after SIGTERM"):
        registry.remove("sandbox", "e2e-stuck-ab12")
