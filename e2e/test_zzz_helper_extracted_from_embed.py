"""Pin the fresh-tarball install case: devm ships as a single binary,
`devm install` must extract the embedded devm-helper next to itself.

Regression pin for the v0.9.1 bug where `devm upgrade` on a
non-brew install ($HOME/.local/bin/devm) emitted:
    note: devm-helper binary not found at $HOME/.local/bin/devm-helper;
          skipping network-isolation helper install
Because the release tarball only shipped devm, not devm-helper. The
fix embeds devm-helper into devm and extracts it at install time.

Named `test_zzz_…` so it sorts last: its finally-block uninstalls
devm-e2e, which trips `_daemon_matches_devm_bin`'s session-abort for any
test that needs the daemon and runs after it. Like
test_zz_install_uninstall_lifecycle.py it is an `installs_daemon` test:
it installs the daemon itself and skips that check.
"""
from __future__ import annotations

import hashlib
import platform
import subprocess
from pathlib import Path

import pytest

from helpers.slot import DEVM_E2E_HELPER_BIN

pytestmark = [pytest.mark.devm, pytest.mark.installs_daemon]


HELPER_SIDECAR = DEVM_E2E_HELPER_BIN.with_name(DEVM_E2E_HELPER_BIN.name + ".sha256")
# The sidecar records the sha256 of the gzipped embed blob at
# internal/helper/embed/devm-helper.gz — not the extracted binary.
# The blob is reproducible (built with gzip -n), so the worktree's
# copy, rebuilt by `just e2e-install`, is byte-identical to the one
# in the installed devm-e2e as long as the source has not changed
# since `just e2e-bootstrap`. That lets us compute the expected value
# directly rather than settling for a weaker "looks like hex" check.
_EMBED_BLOB = Path(__file__).parent.parent / "internal" / "helper" / "embed" / "devm-helper.gz"


@pytest.mark.slow
@pytest.mark.timeout(900)  # base image build can take up to 10 min
def test_helper_extracted_from_embed(devm_path, sudo_capable):
    if platform.system() != "Darwin":
        pytest.skip("install/uninstall lifecycle runs on macOS only")

    # Pre-clean: uninstall, then delete the helper binary + sidecar so
    # the install can't short-circuit on a stale on-disk copy.
    subprocess.run([devm_path, "uninstall"], capture_output=True, timeout=30)
    subprocess.run(
        ["sudo", "rm", "-f", str(DEVM_E2E_HELPER_BIN), str(HELPER_SIDECAR)],
        capture_output=True, timeout=10,
    )
    assert not DEVM_E2E_HELPER_BIN.exists(), (
        f"pre-condition failed: {DEVM_E2E_HELPER_BIN} still present after rm"
    )

    try:
        # --- INSTALL ---
        # Only devm-e2e is on disk (from `just e2e-bootstrap` OR the
        # session's earlier state). devm-e2e must extract the embedded
        # helper as part of install.
        r = subprocess.run(
            [devm_path, "install"],
            capture_output=True, timeout=780, check=False,
        )
        assert r.returncode == 0, (
            f"install failed:\nstdout={r.stdout.decode()!r}\n"
            f"stderr={r.stderr.decode()!r}"
        )

        # --- ASSERTIONS ---
        assert DEVM_E2E_HELPER_BIN.exists(), (
            f"install did not extract devm-helper to {DEVM_E2E_HELPER_BIN}"
        )
        assert HELPER_SIDECAR.exists(), (
            f"install did not write sha256 sidecar at {HELPER_SIDECAR}"
        )
        mode = DEVM_E2E_HELPER_BIN.stat().st_mode & 0o777
        assert mode == 0o755, (
            f"devm-helper mode is {oct(mode)}, expected 0o755"
        )

        expected_sha = hashlib.sha256(_EMBED_BLOB.read_bytes()).hexdigest()
        sidecar_content = HELPER_SIDECAR.read_text().strip()
        assert sidecar_content == expected_sha, (
            f"sidecar content {sidecar_content!r} != expected {expected_sha!r} "
            f"(computed from {_EMBED_BLOB}); if the source changed since "
            f"the last `just e2e-bootstrap`, re-run it"
        )

        # The on-disk helper must be a valid Mach-O executable — a
        # cheap validity check that catches "we wrote garbage."
        r_file = subprocess.run(
            ["file", str(DEVM_E2E_HELPER_BIN)],
            capture_output=True, text=True, timeout=5,
        )
        assert "Mach-O" in r_file.stdout, (
            f"devm-helper is not a Mach-O binary: {r_file.stdout!r}"
        )
    finally:
        # Clean up so the next install-marker test has the runtime dir
        # torn down. Same finally-block pattern as
        # test_zz_install_uninstall_lifecycle.py.
        subprocess.run(
            [devm_path, "uninstall"],
            capture_output=True, timeout=30,
        )
