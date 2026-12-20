"""270: devm pop <sketch.html> opens the preview server URL in the
Mac browser, and the preview server actually serves the sketch's
referenced assets through three different URL path shapes:

  1. Relative, same-dir subtree (href="themes/sibling.css")
  2. Relative, one dir up      (href="../shared/parent.css")
  3. Absolute from guest root  (href="/home/devm/absolute.css")

Each stylesheet sets a distinctive computed-style property; the test
reads them with page.evaluate so any one broken path shape surfaces
as a specific assertion failure.

Also pins the daemon log line (`host: pop: opened <preview-URL>
(project <vm>)`) — the same shape test_267 asserts for
filestash — so a regression that routes HTML back to filestash fails
loud at the dispatch level, not just at render."""
from __future__ import annotations
import subprocess
from datetime import datetime, timezone

import pytest

from helpers.daemon_log import daemon_log_msgs
from helpers.playwright import open_page

pytestmark = pytest.mark.devm


@pytest.mark.timeout(300)
def test_guest_devm_pop_html_renders_via_preview(devm, workspace):
    workspace.write_devmyaml(no_repo=True)

    devm.approve()
    r = subprocess.run([devm.path, "start"], cwd=str(workspace.path),
                       capture_output=True, timeout=180)
    assert r.returncode == 0, f"cold-start failed: {r.stderr.decode()!r}"

    # Seed the sketch tree in-guest:
    #   /home/devm/sketch/index.html
    #   /home/devm/sketch/themes/sibling.css          (relative same-dir)
    #   /home/devm/shared/parent.css                   (relative up)
    #   /home/devm/absolute.css                        (absolute from fs root)
    seed = r"""
set -e
mkdir -p /home/devm/sketch/themes /home/devm/shared
cat > /home/devm/sketch/themes/sibling.css <<'CSS'
body { background-color: rgb(10, 10, 10); }
CSS
cat > /home/devm/shared/parent.css <<'CSS'
body { color: rgb(20, 20, 20); }
CSS
cat > /home/devm/absolute.css <<'CSS'
h1 { font-size: 42px; }
CSS
cat > /home/devm/sketch/index.html <<'HTML'
<!doctype html>
<html>
  <head>
<meta charset="utf-8">
<link rel="stylesheet" href="themes/sibling.css">
<link rel="stylesheet" href="../shared/parent.css">
<link rel="stylesheet" href="/home/devm/absolute.css">
  </head>
  <body>
<h1 id="headline">preview test</h1>
  </body>
</html>
HTML
"""
    r = subprocess.run(
        [devm.path, "exec", "bash", "-c", seed],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert r.returncode == 0, f"seed sketch failed: {r.stderr.decode()!r}"

    guest_file = "/home/devm/sketch/index.html"
    t0 = datetime.now(timezone.utc)

    r = subprocess.run(
        [devm.path, "exec", "devm", "pop", guest_file],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert r.returncode == 0, (
        f"devm pop failed:\n"
        f"stdout={r.stdout.decode()!r}\nstderr={r.stderr.decode()!r}"
    )

    # Layer 1: CLI stdout IS the preview URL.
    expected_url = f"https://preview.{workspace.vm_name}.e2e.test{guest_file}"
    got_url = r.stdout.decode().strip()
    assert got_url == expected_url, (
        f"devm pop stdout did not carry the expected preview URL\n"
        f"want: {expected_url}\n"
        f"got:  {got_url}"
    )

    # Layer 2: daemon's own invocation record.
    new_log = "\n".join(daemon_log_msgs(devm.path, t0))
    want_line = f"host: pop: opened {expected_url} (project {workspace.vm_name})"
    assert want_line in new_log, (
        f"daemon log missing pop invocation record.\n"
        f"want: {want_line}\n"
        f"got (new log tail):\n{new_log[-2000:]}"
    )

    # Layer 3: Playwright visits the URL and verifies all three
    # stylesheets loaded via computed styles.
    with open_page(expected_url) as page:
        page.wait_for_selector("h1#headline", timeout=15000)
        # open_page only waits for domcontentloaded; stylesheets must finish loading before reading computed styles.
        page.wait_for_load_state("load")
        styles = page.evaluate("""() => {
            const body = document.body;
            const h1 = document.querySelector('h1');
            const bcs = getComputedStyle(body);
            const hcs = getComputedStyle(h1);
            return {
                background: bcs.backgroundColor,
                color: bcs.color,
                fontSize: hcs.fontSize,
            };
        }""")
        assert styles["background"] == "rgb(10, 10, 10)", (
            f"relative same-dir CSS did not load — "
            f"background = {styles['background']!r}"
        )
        assert styles["color"] == "rgb(20, 20, 20)", (
            f"relative up-dir CSS did not load — color = {styles['color']!r}"
        )
        assert styles["fontSize"] == "42px", (
            f"absolute-from-root CSS did not load — "
            f"h1 font-size = {styles['fontSize']!r}"
        )
