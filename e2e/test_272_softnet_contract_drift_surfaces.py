"""272: softnet contract-drift surfaces in `devm status` and daemon log.

Walks the real failure mode we built the drift feature for: a daemon
upgrade left a running VM's softnet subprocess on the previous build.
Steps:

  1. Build the drift variant in-process: append one comment to
     internal/softnet/contract.go (different bytes → different
     softnet.ContractSHA), `go build` as bin/devm-e2e-drift, restore
     contract.go. The whole mutate/build/restore lives in this test
     because it is the only caller.
  2. Install the drift variant over /usr/local/bin/devm-e2e; restart
     the LaunchDaemon so it loads the drift binary.
  3. `devm start` a scratch VM — softnet is spawned by the drift
     daemon and so reports the drift SHA.
  4. Reinstall the CURRENT bin/devm-e2e; restart the LaunchDaemon.
     The daemon now runs the current ContractSHA; the still-running
     softnet subprocess keeps its mmap of the drift binary (macOS
     unlink-on-install → new inode for the file, old inode lives on
     in the running process).
  5. Assert `devm status` prints the drift block (project name + the
     restart hint `devm stop && devm start`).
  6. Assert the daemon log carries the one-line `softnet-drift:`
     notice emitted during daemon-startup VM rediscovery.

Marked `install` (auto-applied by conftest via the `service restart`
hint): this test mutates /usr/local/bin/devm-e2e twice and restarts the
LaunchDaemon between, same class of global-state churn as test_204 /
test_205.
"""
from __future__ import annotations
import os
import subprocess
import time
from datetime import datetime, timezone
from pathlib import Path

import pytest

from helpers.daemon_log import daemon_log_msgs
from helpers.slot import DEVM_E2E_BIN

pytestmark = pytest.mark.install

REPO_ROOT = Path(__file__).resolve().parent.parent
CONTRACT_GO = REPO_ROOT / "internal" / "softnet" / "contract.go"
BUILT_BIN = REPO_ROOT / "bin" / "devm-e2e"
DRIFT_VARIANT_BIN = REPO_ROOT / "bin" / "devm-e2e-drift"

# One comment appended to contract.go — enough to shift the sha256.
# Lives inline here because this test is the ONLY caller that builds
# a drift variant; a shared recipe would imply reuse that doesn't exist.
DRIFT_MARKER = b"\n// e2e-drift-variant: forces a distinct ContractSHA for test_272.\n"


def _build_drift_variant() -> None:
    """Append DRIFT_MARKER to contract.go, build bin/devm-e2e-drift,
    restore contract.go. The restore runs in a finally so a failed
    build never leaves the source tree mutated. Embed artifacts are
    assumed present (just e2e-install's `_build "e2e"` prereq runs
    first and populates them).
    """
    original = CONTRACT_GO.read_bytes()
    try:
        CONTRACT_GO.write_bytes(original + DRIFT_MARKER)
        commit = subprocess.check_output(
            ["git", "-C", str(REPO_ROOT), "rev-parse", "--short=12", "HEAD"],
            text=True,
        ).strip()
        # Random per-build fingerprint, same pattern as justfile's
        # DEV_LDFLAGS. Not re-used anywhere; just needs to be non-empty.
        fingerprint = os.urandom(4).hex()
        ldflags = (
            f"-X main.Commit={commit}-drift "
            f"-X main.Fingerprint={fingerprint} "
            "-X github.com/mdubb86/devm/internal/identity.Profile=e2e"
        )
        subprocess.run(
            ["go", "build", "-ldflags", ldflags, "-o", str(DRIFT_VARIANT_BIN), "./cmd/devm"],
            cwd=str(REPO_ROOT), check=True, timeout=180,
            env={**os.environ, "CGO_ENABLED": "0"},
        )
        subprocess.run(
            ["codesign", "--sign", "-", "--force", "--options=runtime",
             "--identifier", "com.mdubb86.devm", str(DRIFT_VARIANT_BIN)],
            check=True, timeout=30,
        )
    finally:
        CONTRACT_GO.write_bytes(original)


@pytest.mark.timeout(300)
def test_softnet_drift_surfaces_in_status(devm, workspace):
    assert BUILT_BIN.exists(), (
        "bin/devm-e2e missing — run `just e2e-install test_272_softnet_contract_drift_surfaces` "
        "rather than invoking pytest directly; e2e-install's prereq builds it."
    )

    # 1. Build the drift variant (inline — only this test needs it).
    _build_drift_variant()
    assert DRIFT_VARIANT_BIN.exists(), f"drift variant missing at {DRIFT_VARIANT_BIN}"

    try:
        # 2. Install drift variant + restart daemon → softnet will spawn
        #    with the drift ContractSHA on the next `devm start`.
        r = subprocess.run(
            ["sudo", "install", "-m", "755", str(DRIFT_VARIANT_BIN), str(DEVM_E2E_BIN)],
            capture_output=True, timeout=30,
        )
        assert r.returncode == 0, f"install drift variant failed:\n{r.stderr.decode()!r}"

        r = subprocess.run(
            [devm.path, "service", "restart"],
            capture_output=True, timeout=90,
        )
        assert r.returncode == 0, (
            f"service restart (drift) failed:\n{r.stderr.decode()!r}"
        )

        # 3. Start the VM. Softnet carries the drift ContractSHA.
        workspace.write_devmyaml(no_repo=True)
        devm.approve()
        r = subprocess.run(
            [devm.path, "start"],
            cwd=str(workspace.path), capture_output=True, timeout=240,
        )
        assert r.returncode == 0, f"devm start failed:\n{r.stderr.decode()!r}"

        # 4. Reinstall CURRENT bin/devm-e2e over the drift variant +
        #    restart daemon. Softnet keeps its drift-binary mmap; the
        #    daemon now has the current ContractSHA.
        r = subprocess.run(
            ["sudo", "install", "-m", "755", str(BUILT_BIN), str(DEVM_E2E_BIN)],
            capture_output=True, timeout=30,
        )
        assert r.returncode == 0, f"reinstall current failed:\n{r.stderr.decode()!r}"

        t0 = datetime.now(timezone.utc)
        r = subprocess.run(
            [devm.path, "service", "restart"],
            capture_output=True, timeout=90,
        )
        assert r.returncode == 0, (
            f"service restart (current) failed:\n{r.stderr.decode()!r}"
        )
        # Daemon runs discoverSoftnet per project on startup; give the
        # per-project goroutine a beat to probe + log drift.
        time.sleep(3)

        # 5. `devm status` prints the drift block.
        r = subprocess.run(
            [devm.path, "status"],
            cwd=str(workspace.path), capture_output=True, timeout=30,
        )
        out = r.stdout.decode()
        assert r.returncode == 0, (
            f"devm status failed:\nstdout={out!r}\nstderr={r.stderr.decode()!r}"
        )
        assert f"softnet({workspace.vm_name})" in out, (
            f"devm status missing drift block for project {workspace.vm_name}:\n{out}"
        )
        assert "devm stop && devm start" in out, (
            f"devm status drift block missing restart hint:\n{out}"
        )

        # 6. Daemon startup drift notice landed in the daemon log.
        new_log = "\n".join(daemon_log_msgs(devm.path, t0))
        assert "softnet-drift" in new_log, (
            "daemon log missing softnet-drift notice after restart.\n"
            f"got (tail):\n{new_log[-2000:]}"
        )
        assert workspace.vm_name in new_log, (
            "daemon log drift line doesn't name the drifted project.\n"
            f"got (tail):\n{new_log[-2000:]}"
        )

    finally:
        # Tear down under the drifted daemon first, then restore the
        # current devm-e2e so later tests see a non-drifted environment.
        # Every step runs; a failure is raised once the restore has been
        # attempted.
        failures = []
        for argv, cwd, timeout in (
            ([devm.path, "teardown", "--yes"], str(workspace.path), 90),
            (["sudo", "install", "-m", "755", str(BUILT_BIN), str(DEVM_E2E_BIN)], None, 30),
            ([devm.path, "service", "restart"], None, 90),
        ):
            try:
                r = subprocess.run(
                    argv, cwd=cwd, capture_output=True, text=True, timeout=timeout,
                )
            except subprocess.TimeoutExpired:
                failures.append(f"{' '.join(argv)} timed out after {timeout}s")
                continue
            if r.returncode != 0:
                failures.append(
                    f"{' '.join(argv)} exited {r.returncode}:\n"
                    f"stdout:\n{r.stdout}\nstderr:\n{r.stderr}"
                )
        DRIFT_VARIANT_BIN.unlink(missing_ok=True)
        if failures:
            pytest.fail("cleanup failed:\n\n" + "\n\n".join(failures))
