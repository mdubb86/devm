"""26+56+60+61: env: / $WORKSPACE propagation across every consumer, one boot.

Merges four near-identical env/workspace-propagation harnesses that each
cold-started their own VM to check overlapping angles of the same
mechanism: devm renders `env:` (plus the reserved WORKSPACE/DEVM_SIDE
keys) into the guest's /etc/environment, and install(), services
(systemd EnvironmentFile=), and direct exec through the with-devm-env
wrapper all reach it. One devm.yaml declares every probe up front; one
cold-start proves all of them.

WORKSPACE is the primary repo's guest path, /home/devm/<primary-label>
(internal/skills/schema.md, `env`).

Pins, in one boot:
  - $WORKSPACE expansion in a cfg.Env value at load time.
  - Devm-injected WORKSPACE + DEVM_SIDE=guest visible at the interactive
    shell prompt.
  - PATH ergonomics: with-devm-env is on PATH, and a sub-command invoked
    through it inherits devm's persistent env.
  - Bypass clean miss: a raw `tart exec NAME printenv` (no wrapper, not a
    PAM session) shows NONE of devm's vars — the channel is
    /etc/environment, read only through the wrapper or pam_env.
  - A user-declared `env:` kv (FROM_KIT_60) reaches install(), a
    service, and direct wrapper exec.
  - WORKSPACE reaches install(), a service, and direct wrapper exec.
  - Workspace *contents* (not just the env var) reach the VM: a file
    written into the primary repo's Mac-side mirror after start shows up
    under $WORKSPACE in the guest once volume sync flushes.

What this doesn't cover (tested elsewhere):
  - env reaching an already-running VM via live `devm reconcile` (no
    recreate): test_11_env_inject_and_live_change. This merged test
    declares env: up front instead of reconciling it onto a running VM
    -- reconcile-without-recreate is test_11's job, not this one's.
  - Schema-rejection error messages (env.WORKSPACE reserved, unknown
    $VAR): Go unit tests in internal/schema/env_test.go.
"""
from __future__ import annotations

import subprocess

import pytest

from helpers import COLD_START_TEST_TIMEOUT, Shell, stop_and_wait_stopped
from helpers.mutagen_e2e import flush_all
from helpers.tart import TartSandbox

pytestmark = pytest.mark.devm

EXPECTED_KIT = "kit-value-60"

# internal/guestpath/guestpath.go Wrapper. A raw tart exec has the
# guest's default PATH, not /etc/environment's, so it names the wrapper
# by path.
WRAPPER = "/opt/devm/scripts/with-devm-env"


# Cold start, plus ~60 s for ten guest probes and an interactive shell attach.
@pytest.mark.timeout(COLD_START_TEST_TIMEOUT + 60)
def test_env_and_workspace_propagation(workspace, devm, sandbox_name):
    ws = f"/home/devm/{workspace.bare_repo_label()}"

    workspace.write_devmyaml(
        env={
            "FROM_KIT_60": EXPECTED_KIT,
            "CLAUDE_CONFIG_DIR": "$WORKSPACE/.claude",
        },
        services={
            "wscheck": {
                "exec": ["sh", "-c", "printenv WORKSPACE > /tmp/startup-ws 2>&1 || true"],
                "restart": "no",
            },
            "envcheck": {
                "exec": ["sh", "-c", 'printf "%s" "$FROM_KIT_60" > /tmp/startup-mark-60'],
                "restart": "no",
            },
        },
    )
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "install() {\n"
        "  printenv WORKSPACE > /tmp/install-ws 2>&1 || true\n"
        '  printf "%s" "$FROM_KIT_60" > /tmp/install-mark-60\n'
        "}\n"
    )

    # Owns cold-start: install: commands only run on `devm start`, so the
    # test itself triggers cold-start after devm.yaml is in place.
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=300,
    )
    assert r.returncode == 0, f"cold-start failed:\n{r.stderr.decode()}"

    tart_sandbox = TartSandbox(name=sandbox_name)
    current = tart_sandbox.state()
    assert current == "running", f"expected VM running; got {current!r}"

    # ---- install() consumer. ----
    r = tart_sandbox.exec_shell("cat /tmp/install-ws")
    assert r.ok, f"install-ws missing: {r.stderr}"
    assert r.stdout.strip() == ws, (
        f"WORKSPACE in install: was {r.stdout.strip()!r}, expected {ws!r}"
    )

    r = tart_sandbox.exec_shell("cat /tmp/install-mark-60")
    assert r.ok, f"install-mark-60 missing: {r.stderr}"
    assert r.stdout == EXPECTED_KIT, (
        f"FROM_KIT_60 in install: was {r.stdout!r}, expected {EXPECTED_KIT!r}"
    )

    # ---- service (systemd unit) consumer. ----
    r = tart_sandbox.exec_shell("cat /tmp/startup-ws")
    assert r.ok, f"startup-ws missing: {r.stderr}"
    assert r.stdout.strip() == ws, (
        f"WORKSPACE in startup: was {r.stdout.strip()!r}, expected {ws!r}"
    )

    r = tart_sandbox.exec_shell("cat /tmp/startup-mark-60")
    assert r.ok, f"startup-mark-60 missing: {r.stderr}"
    assert r.stdout == EXPECTED_KIT, (
        f"FROM_KIT_60 in startup: was {r.stdout!r}, expected {EXPECTED_KIT!r}"
    )

    # ---- direct exec via with-devm-env wrapper. ----
    r = tart_sandbox.exec_shell(
        f'{WRAPPER} sh -c \'printf "%s" "$WORKSPACE"\''
    )
    assert r.ok, f"wrapper exec (WORKSPACE) failed: {r.stderr}"
    assert r.stdout == ws, f"WORKSPACE via with-devm-env was {r.stdout!r}"

    r = tart_sandbox.exec_shell(
        f'{WRAPPER} sh -c \'printf "%s" "$FROM_KIT_60"\''
    )
    assert r.ok, f"wrapper exec (FROM_KIT_60) failed: {r.stderr}"
    assert r.stdout == EXPECTED_KIT, (
        f"FROM_KIT_60 via with-devm-env was {r.stdout!r}"
    )

    # ---- workspace content visibility: Mac mirror -> guest. Written
    # after cold start because volume sync refuses a primary mirror that
    # is not yet a git checkout. ----
    sentinel = workspace.volume_path() / "MOUNT_SENTINEL_56"
    sentinel.write_text("present\n")
    flush_all(workspace.vm_name)
    r = tart_sandbox.exec_shell(f"cat {ws}/MOUNT_SENTINEL_56")
    assert r.ok, f"workspace sentinel not visible at {ws}/MOUNT_SENTINEL_56: {r.stderr}"
    assert r.stdout.strip() == "present", (
        f"sentinel content unexpected: {r.stdout!r}"
    )

    # ---- Interactive shell checks: $WORKSPACE expansion in a cfg.Env
    # value, devm-injected WORKSPACE/DEVM_SIDE, PATH ergonomics, and a
    # sub-command invoked through the wrapper inheriting devm's env. Attaches
    # to the VM already cold-started above -- no extra boot.
    with Shell(devm, cwd=str(workspace.path)) as sh:
        sh.expect_prompt(timeout=90)

        # $WORKSPACE expanded in cfg.Env value at load.
        sh.run_check(
            f'test "$CLAUDE_CONFIG_DIR" = "{ws}/.claude"',
            timeout=15,
        )

        # Devm-injected vars visible in shell (via the wrapper sourcing
        # /etc/environment).
        sh.run_check(f'test "$WORKSPACE" = "{ws}"', timeout=15)
        sh.run_check('test "$DEVM_SIDE" = "guest"', timeout=15)

        # Wrapper is on PATH inside the shell.
        sh.run_check("command -v with-devm-env >/dev/null", timeout=15)

        # Sub-command via wrapper inherits devm's env. A fresh `sh -c`
        # would normally see only what its parent exported; the wrapper
        # sources /etc/environment first, so the sub-shell sees
        # CLAUDE_CONFIG_DIR.
        sh.run_check(
            f'test "$(with-devm-env sh -c \'echo $CLAUDE_CONFIG_DIR\')" = "{ws}/.claude"',
            timeout=15,
        )

        sh.exit(timeout=30)

    # ---- Bypass clean miss: raw `tart exec NAME printenv` (no wrapper)
    # must NOT show any of devm's persistent vars. tart exec is not a PAM
    # session, so they reach a process only through /etc/environment
    # being sourced -- no leak via the VM process env.
    #
    # Run this AFTER exiting the user shell so the sandbox is still up
    # (anchor-alive) but there's no devm shell in the loop influencing
    # process env. A fresh tart exec attaches to the running VM and its
    # child sees only what the VM's own process env provides.
    result = tart_sandbox.exec("printenv", timeout=15)
    out = result.stdout

    # None of the devm-controlled vars must appear at all. Anchor each
    # match at line-start ("\n<KEY>=") so WORKSPACE doesn't false-match
    # against any WORKSPACE_DIR variant.
    haystack = "\n" + out
    for forbidden in (
        "\nCLAUDE_CONFIG_DIR=",
        "\nDEVM_SIDE=",
        "\nWORKSPACE=",
        "\nFROM_KIT_60=",
    ):
        assert forbidden not in haystack, (
            f"{forbidden.strip()!r} leaked outside the wrapper — devm env must "
            f"reach processes ONLY via /etc/environment being sourced. "
            f"Raw printenv output:\n{out}"
        )

    # Anchor-alive: explicitly stop after shell exit.
    stop_and_wait_stopped(devm, sandbox_name)
