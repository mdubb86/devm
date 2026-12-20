"""Pin: macOS install(1) refuses /dev/stdin as its source when stdin is a
pipe.

devm's install script writes the helper plist to a temp file and installs
that instead of piping a heredoc into install(1)
(internal/installer/service.go: buildInstallScript).
"""
from __future__ import annotations

import subprocess
from pathlib import Path

import pytest

pytestmark = pytest.mark.contract


def _install(src: str, dst: Path, stdin: str | None) -> subprocess.CompletedProcess:
    return subprocess.run(
        ["install", "-m", "644", src, str(dst)],
        input=stdin, capture_output=True, text=True, timeout=10,
    )


def test_install_rejects_piped_stdin(tmp_path: Path):
    dst = tmp_path / "piped"
    piped = _install("/dev/stdin", dst, stdin="x")
    assert piped.returncode != 0, piped
    assert "Inappropriate file type or format" in piped.stderr, piped.stderr
    assert not dst.exists()


def test_install_accepts_a_regular_file(tmp_path: Path):
    src = tmp_path / "src"
    src.write_text("x")
    dst = tmp_path / "copied"
    done = _install(str(src), dst, stdin=None)
    assert done.returncode == 0, done
    assert dst.read_text() == "x"
