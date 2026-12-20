"""Conformance: e2e helper modules read helpers.slot when called, never
copy a slot value when they load. A copy taken at import keeps the real
e2e slot's value after a selftest points slot at a sandbox
(selftest_stubs.point_slot_at), so the helper would act on the real slot."""
from __future__ import annotations

import ast
from pathlib import Path

import pytest

pytestmark = pytest.mark.selftest

HELPERS = Path(__file__).resolve().parents[1] / "helpers"


def _copies(source: str) -> list[str]:
    found = []
    tree = ast.parse(source)
    for node in ast.walk(tree):
        if isinstance(node, ast.ImportFrom):
            module = node.module or ""
            if module in ("slot", "helpers.slot"):
                found.append(f"line {node.lineno}: from {module} import ...")
    for node in tree.body:
        if isinstance(node, (ast.Assign, ast.AnnAssign, ast.AugAssign)):
            value = node.value
            if value is None:
                continue
            for sub in ast.walk(value):
                if (isinstance(sub, ast.Attribute) and isinstance(sub.value, ast.Name)
                        and sub.value.id == "slot"):
                    found.append(f"line {node.lineno}: module-level slot.{sub.attr}")
    return found


_MODULES = sorted(p for p in HELPERS.glob("*.py") if p.name != "slot.py")


@pytest.mark.parametrize("path", _MODULES, ids=lambda p: p.name)
def test_a_helper_reads_slot_at_call_time(path):
    copies = _copies(path.read_text())
    assert copies == [], f"{path.name} copies slot values when it loads: {copies}"


def test_the_check_finds_both_kinds_of_copy():
    assert _copies("from .slot import RUNTIME_DIR\n")
    assert _copies("from helpers.slot import RUNTIME_DIR\n")
    assert _copies("from . import slot\nX = slot.RUNTIME_DIR / 'a'\n")
    assert _copies("from . import slot\ndef f():\n    return slot.RUNTIME_DIR\n") == []
