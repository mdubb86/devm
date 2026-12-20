"""203: Camoucat recipe end-to-end (packages install + bundle fetch +
Firefox CA trust via p11-kit bridge + snapshot across teardown).

Proves recipes/ai/camoucat.md works on a real Tart VM. The project runs
the recipe's own devm.yaml block and devm.sh, read from the recipe file,
plus what the recipe tells a project without chromium to add
(Playwright's Firefox deps) and the probe's own host. It pins:

  A. Runtime libraries present. `dbus-launch` on PATH; libdbus-glib-1-2
     and libxt6t64 both `ii` (installed).

  B. Firefox trust bridge in place. startup() symlinks the bundle's
     distribution/policies.json to the canonical
     /etc/firefox/policies/policies.json (dropped by devm's install.sh).

  C. Real Firefox trust works. Launch camoucat headless, navigate to
     https://example.com/ (iron-proxy MITMs it with a devm-CA-signed
     cert), assert the page title is "Example Domain" — NOT a cert-error
     interstitial. A broken p11-kit bridge, wrong package set, missing
     symlink, or the bundle ignoring policies.json all surface here.

  D. The snapshot keeps the bundle. After a teardown and a fresh start,
     install()'s restore brings the bundle back and its fetch does not
     download it again: the bundle's binary is the same file, same
     modification time.

Live-network test: needs pypi, the GitHub release hosts (the ~1.2 GB
bundle), and example.com (the trust probe). All egress goes through
iron-proxy. Run via `just e2e-recipe`.
"""
from __future__ import annotations

import re
import subprocess
from pathlib import Path

import pytest
import yaml

pytestmark = pytest.mark.recipe

RECIPE = Path(__file__).resolve().parent.parent / "recipes" / "ai" / "camoucat.md"
BUNDLE_BIN = "/home/devm/.cache/camoucat/browsers/official/*/camoucat-bin"

# Playwright's `ubuntu24_04_x64 → firefox` list, as the recipe tells a
# project without chromium to add. libavcodec* omitted, as the recipe
# says: Firefox dlopens it lazily for HTML5 video.
PLAYWRIGHT_FIREFOX_DEPS = [
    "libasound2t64", "libatk1.0-0t64", "libcairo-gobject2", "libcairo2",
    "libdbus-1-3", "libfontconfig1", "libfreetype6", "libgdk-pixbuf-2.0-0",
    "libglib2.0-0t64", "libgtk-3-0t64", "libpango-1.0-0", "libpangocairo-1.0-0",
    "libx11-6", "libx11-xcb1", "libxcb-shm0", "libxcb1", "libxcomposite1",
    "libxcursor1", "libxdamage1", "libxext6", "libxfixes3", "libxi6",
    "libxrandr2", "libxrender1",
]


def _recipe_block(lang: str, first_line: str) -> str:
    """The recipe's fenced `lang` block whose first line is first_line."""
    for body in re.findall(rf"```{lang}\n(.*?)```", RECIPE.read_text(), re.S):
        if body.startswith(first_line + "\n"):
            return body
    raise AssertionError(f"{RECIPE} has no ```{lang} block starting {first_line!r}")


def _shell(devm, workspace, cmd: str, timeout: float) -> subprocess.CompletedProcess:
    return subprocess.run([devm.path, "shell", "--", "bash", "-c", cmd],
                          cwd=str(workspace.path), capture_output=True, timeout=timeout)


def _start(devm, workspace) -> None:
    # Budget covers apt install + venv + pip + the ~1.2 GB fetch.
    r = subprocess.run([devm.path, "start"], cwd=str(workspace.path),
                       capture_output=True, timeout=1500)
    assert r.returncode == 0, (
        f"start failed:\nstdout:\n{r.stdout.decode(errors='replace')}\n"
        f"stderr:\n{r.stderr.decode(errors='replace')}"
    )


def _bundle_stamp(devm, workspace) -> str:
    r = _shell(devm, workspace, f"stat -c '%n %Y' {BUNDLE_BIN}", timeout=30)
    assert r.returncode == 0, f"bundle binary missing:\n{r.stderr.decode()}"
    return r.stdout.decode().strip()


@pytest.mark.timeout(3600)
def test_camoucat_recipe(devm, workspace, sandbox_name):
    config = yaml.safe_load(_recipe_block("yaml", "# devm.yaml"))
    config["project"] = {"name": workspace.vm_name}
    config["packages"] += PLAYWRIGHT_FIREFOX_DEPS
    config["network"]["allow"].append("example.com")
    workspace.devm_yaml_path.write_text(yaml.safe_dump(config, sort_keys=False))
    workspace.write_devm_sh(_recipe_block("bash", "# devm.sh"))

    devm.approve()
    _start(devm, workspace)

    # A. Runtime libraries.
    r = _shell(devm, workspace,
               "command -v Xvfb dbus-launch && "
               "dpkg -l libdbus-glib-1-2 libxt6t64 | awk '$1==\"ii\"{print $2}' | sort",
               timeout=30)
    assert r.returncode == 0, f"runtime-libs check failed:\n{r.stderr.decode()}"
    for pkg in ("libdbus-glib-1-2", "libxt6t64"):
        assert pkg in r.stdout.decode(), f"expected {pkg} installed; got:\n{r.stdout.decode()}"

    # B. Trust-bridge symlink resolves to the devm-managed policies.json.
    r = _shell(devm, workspace,
               "readlink /home/devm/.cache/camoucat/browsers/official/*/distribution/policies.json",
               timeout=15)
    assert r.returncode == 0, f"readlink failed:\n{r.stderr.decode()}"
    assert r.stdout.decode().strip() == "/etc/firefox/policies/policies.json", (
        f"trust-bridge symlink target unexpected: {r.stdout.decode()!r}"
    )

    # C. THE trust assertion.
    probe = (
        "from camoucat.sync_api import Camoucat\n"
        "with Camoucat(headless=True) as browser:\n"
        "    page = browser.new_page()\n"
        "    page.goto('https://example.com/', timeout=30_000)\n"
        "    print('TITLE=' + page.title())\n"
    )
    r = _shell(devm, workspace, f"/home/devm/.venvs/camoucat/bin/python -c \"{probe}\"",
               timeout=180)
    combined = r.stdout.decode(errors="replace") + r.stderr.decode(errors="replace")
    assert "TITLE=Example Domain" in combined, (
        f"Camoucat failed to load https://example.com through iron-proxy MITM; "
        f"exit={r.returncode}\n{combined}"
    )

    # D. The snapshot keeps the bundle across teardown.
    before = _bundle_stamp(devm, workspace)
    devm.teardown(yes=True, timeout=900)
    _start(devm, workspace)
    assert _bundle_stamp(devm, workspace) == before, (
        "the bundle after teardown and start is not the one the snapshot kept: "
        "the fetch downloaded it again"
    )

    # The teardown snapshot of a 1 GB bundle takes minutes, longer than
    # the workspace fixture gives teardown; this one has nothing left to
    # prove.
    devm.teardown(yes=True, skip_snapshot=True, timeout=120)
