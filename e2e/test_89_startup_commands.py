"""89: `startup:` runs on EVERY boot, under passthrough mode, and iron-proxy
enforcement is still applied afterward.

`startup:` sees a hydrated workspace: the primary repo is cloned and
synced into the guest before `startup:` runs, and a file added only on
the Mac side while the VM is stopped reaches the guest before the next
boot's `startup:`, so a `startup:` command can rely on both.

Contrast with `install:` (test_88): `install:` is first-boot-only and
gated by /var/lib/devm/provisioned. `startup:` has no such gate — it's
meant for state that needs re-establishing on every boot (e.g. mounts,
tunnels) and runs under passthrough mode (authority, not enforcement),
same as `install:` does (test_83). This test pins three things in one
project:

  1. Every boot: `startup:` appends to a counter file. Cold-start
     (`devm shell`) leaves the counter at 1; a `devm stop` + `devm
     shell` restart bumps it to 2 — unlike `install:`, which stays 1
     across a restart.
  2. Passthrough mode during `startup:`: one of the startup commands curls
     a host (example.com) deliberately NOT on `network.allow` (which
     allows api.github.com and github.com — an empty allow list means allow-all
     at the iron-proxy layer, so a real host must be listed for the
     block below to bite). It must succeed, proving `startup:` ran
     under passthrough mode, not enforcement.
  3. Enforcement intact after boot: a declared service (started in the
     composed script's `::devm:stage:services::` stage, which only
     runs AFTER `::devm:stage:enforce::` has applied the real
     allowlist — see internal/render.RenderProvisionScript) curls the
     SAME non-allow-listed host. That curl must FAIL — proving the
     enforce stage's `nft -f -` (the project's real allowlist ruleset,
     baked in by internal/provision.Provisioner from iron-proxy's
     EnforcementConfig) actually replaced the open-window ruleset
     before services came up. Cross-checked with a direct `devm shell`
     probe of the same host post-boot, mirroring test_83's post-install
     enforcement check.

Devm dependency: the guest runs ONE composed provisioning script per
boot (render.RenderProvisionScript / internal/provision.Provisioner)
instead of separate systemd units — there is no more
`devm-startup.service` or `devm-enforce.service`. The script always
runs `startup:` (unconditionally, every boot — no FirstBoot gate,
unlike `install:`) under passthrough mode, THEN applies the
enforced allowlist at the `enforce` stage, THEN starts/health-polls
declared services at the `services` stage — all in the same `tart
exec`, so the ordering is a straight-line script sequence, not
unit dependency graph. If that stage ordering regresses, this test
breaks loudly.
"""
from __future__ import annotations

import subprocess

import pytest

from helpers import stop_and_wait_stopped
from helpers.exec_retry import devm_exec_with_retry
from helpers.mutagen_e2e import mirror_path

pytestmark = pytest.mark.devm

# Absolute /home/devm paths (not $HOME) — startup.sh runs inline in the
# composed provisioning script (as the unprivileged devm user, via the
# with-devm-env wrapper), so $HOME is already /home/devm here, but an
# explicit path keeps the marker location unambiguous regardless of
# invocation context, matching test_88's SENTINEL convention.
COUNT_FILE = "/home/devm/.startup-count"
STARTUP_FETCH_FILE = "/home/devm/.startup-fetch"
SVC_FETCH_FILE = "/home/devm/.svc-fetch"

# A real public host deliberately NOT on network.allow (which allows
# api.github.com and github.com below). iron-proxy blocks non-allow-listed hosts
# only when the allow list is non-empty (empty = allow-all), matching
# test_43/test_83's pattern of allow-listing one host and curling a
# different one.
NON_ALLOWLISTED_HOST = "https://example.com"

# Touched by startup() when the primary repo's README is already in the
# guest -- the repo must be hydrated before startup: runs.
HYDRATION_MARKER_FILE = "/home/devm/.startup-saw-hydration"

# Touched by startup() when it sees MAC_ONLY_FILE, a file written only
# into the primary repo's Mac mirror while the VM is stopped (an
# untracked file in the checkout, so the repo check still passes). The
# sync must carry it into the guest before the restart's startup: runs.
MAC_ONLY_FILE = "mac-seeded-file"
MAC_ONLY_MARKER_FILE = "/home/devm/.startup-saw-mac-only-file"


@pytest.mark.slow
@pytest.mark.timeout(600)
def test_startup_runs_every_boot_open_egress_enforced_after(workspace, devm, sandbox_name):
    label = workspace.bare_repo_label()

    # The default repo stays: startup() looks for its README. github.com
    # is allowed for its clone.
    workspace.write_devmyaml(
        network={"allow": ["api.github.com", "github.com"]},
        services={
            "probe": {
                "exec": [
                    "sh", "-c",
                    f"curl -sf -m 10 {NON_ALLOWLISTED_HOST} -o {SVC_FETCH_FILE} || true; "
                    "sleep infinity",
                ],
                "restart": "always",
            },
        },
    )
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "startup() {\n"
        f"  echo run >> {COUNT_FILE}\n"
        f"  curl -sf -m 10 {NON_ALLOWLISTED_HOST} -o {STARTUP_FETCH_FILE} || true\n"
        f"  test -f /home/devm/{label}/README && touch {HYDRATION_MARKER_FILE}\n"
        f"  if test -f /home/devm/{label}/{MAC_ONLY_FILE}; then touch {MAC_ONLY_MARKER_FILE}; fi\n"
        "}\n"
    )

    def count() -> int:
        r = devm_exec_with_retry(
            devm.path, ["sh", "-c", f"wc -l < {COUNT_FILE} 2>/dev/null || echo 0"],
            cwd=str(workspace.path), timeout=30,
        )
        return int(r.stdout.decode().strip() or "0")

    def file_size(path: str) -> int:
        r = devm_exec_with_retry(
            devm.path, ["sh", "-c", f"wc -c < {path} 2>/dev/null || echo 0"],
            cwd=str(workspace.path), timeout=30,
        )
        return int(r.stdout.decode().strip() or "0")

    # ---- Cold-start. ----
    devm.approve()
    shell = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=480,
    )
    assert shell.returncode == 0, f"cold start failed: {shell.stderr.decode()!r}"

    # ---- Assertion 1 (every boot, part 1): counter is 1 after the
    # ---- first boot. ----
    assert count() == 1, "startup: should have run exactly once on first boot"

    # ---- Assertion 2: open egress during startup: — the curl to a
    # ---- non-allow-listed host succeeded because startup: ran before
    # ---- enforcement was applied. ----
    assert file_size(STARTUP_FETCH_FILE) > 0, (
        "startup:'s curl to a non-allow-listed host produced no/empty "
        f"output at {STARTUP_FETCH_FILE} — startup: should run under "
        "open egress, before enforcement locks the guest down"
    )

    # ---- Assertion 2b: startup: sees a hydrated workspace — the
    # ---- primary repo's README was in the guest when startup:'s
    # ---- `test -f` check ran. ----
    hydration_probe = devm_exec_with_retry(
        devm.path, ["test", "-f", HYDRATION_MARKER_FILE],
        cwd=str(workspace.path), timeout=30,
    )
    assert hydration_probe.returncode == 0, (
        f"startup: did not see /home/devm/{label}/README — the "
        "workspace should be hydrated before startup: runs"
    )

    # ---- Assertion 3: enforcement intact after boot — the exec:
    # ---- service (which only starts in the composed script's
    # ---- `services` stage, AFTER the `enforce` stage applied the real
    # ---- allowlist) curling the SAME non-allow-listed host must have
    # ---- FAILED (blocked), proving the enforce stage's ruleset did
    # ---- not leave the VM unenforced by the time services start. ----
    assert file_size(SVC_FETCH_FILE) == 0, (
        "the exec: service's curl to a non-allow-listed host produced "
        f"non-empty output at {SVC_FETCH_FILE} — it should have been "
        "blocked by iron-proxy egress enforcement, which runs before "
        "declared services start"
    )

    # Cross-check assertion 3 directly (mirrors test_83's post-install
    # enforcement probe): a fresh `devm shell` curl to the same host,
    # run well after boot (enforcement is unconditionally applied by
    # this point), must also fail.
    probe = subprocess.run(
        [devm.path, "shell", "--", "curl", "-sf", "-m", "10", NON_ALLOWLISTED_HOST],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert probe.returncode != 0, (
        "post-boot curl to a non-allow-listed host should be blocked by "
        "iron-proxy enforcement, but it succeeded\n"
        f"stdout: {probe.stdout.decode()}\nstderr: {probe.stderr.decode()}"
    )

    # ---- Every boot, part 2: devm stop + devm shell restart bumps the
    # ---- counter to 2 — startup: re-ran, unlike install: (test_88),
    # ---- which stays at 1 across a restart. ----
    assert devm_exec_with_retry(
        devm.path, ["test", "-e", MAC_ONLY_MARKER_FILE],
        cwd=str(workspace.path), timeout=30,
    ).returncode != 0, "the Mac-only file is not written yet; startup: cannot have seen it"

    stop_and_wait_stopped(devm, sandbox_name)
    # Mac-only content, added while the VM is stopped.
    mirror = mirror_path(workspace.vm_name, label)
    assert (mirror / ".git").is_dir(), f"no checkout in the Mac mirror at {mirror}"
    (mirror / MAC_ONLY_FILE).write_text("seeded\n")
    reshell = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=300,
    )
    assert reshell.returncode == 0, f"restart failed: {reshell.stderr.decode()!r}"

    assert count() == 2, "startup: must re-run on every boot, including a stop/restart cycle"

    # ---- The restart's startup: saw the file that existed only on the
    # ---- Mac side before the boot: the sync hydrated the guest first. ----
    seen = devm_exec_with_retry(
        devm.path, ["test", "-f", MAC_ONLY_MARKER_FILE],
        cwd=str(workspace.path), timeout=30,
    )
    assert seen.returncode == 0, (
        f"startup: did not see /home/devm/{label}/{MAC_ONLY_FILE}, written "
        "only into the Mac mirror while the VM was stopped — the workspace "
        "should be synced before startup: runs"
    )
