"""91: docker as first-class devm feature.

Consolidated end-to-end proof of `docker: true`:
  - Docker Engine installs and `docker info` works without sudo
    (recipe-side ExecStartPost chmod is now devm-owned).
  - Container HTTPS to an allow-listed host succeeds WITHOUT -k —
    proves devm-runc-shim bind-mounted the guest CA bundle and the
    container's TLS client trusted iron-proxy's MITM cert.
  - Container HTTPS to a NON-allow-listed host gets 403 from
    iron-proxy (not 000 / timeout).
  - Host process on the guest reaches a container's published port
    on 127.0.0.1:<non-80/443>. Guest egress enforcement itself is
    covered by test_softnet_20 (softnet is the egress boundary now,
    not the guest's nftables ruleset).
  - `devm` buildx builder registered post-install — proves the docker
    install script's buildkit deploy + builder-create steps ran. Full
    transparent-build coverage lives in test_147_docker_build_transparent.
  - Container inherits CA/proxy env from /etc/environment via
    devm-runc-shim's OCI process.env mutation — proves language
    runtimes (Python certifi, Node, uv) inside containers trust
    iron-proxy's MITM CA without per-image config. User `-e KEY=VAL`
    on the command still wins over the shim's injection.

Single test — cold-start is ~5 min; splitting triples cost for no
coverage gain.
"""
from __future__ import annotations

import subprocess
import time

import pytest

from helpers.exec_retry import devm_exec_with_retry

pytestmark = pytest.mark.devm


@pytest.mark.slow
@pytest.mark.timeout(900)
def test_docker_first_class_end_to_end(workspace, devm):
    workspace.write_devmyaml(
        no_repo=True,
        docker={"enabled": True},
        network={
            "allow": [
                # Test target — httpbin is a stable HTTP-test service.
                # -A "Mozilla/5.0" sidesteps its 503-on-default-curl-UA.
                "httpbin.org",
                # Debian mirrors — needed for the apt-get update assertion
                # below. Under `docker: true` `download.docker.com` is
                # auto-allowlisted (the pin of Assertion 1.5); Debian
                # mirrors are not, so they're declared explicitly here.
                "deb.debian.org",
                "security.debian.org",
            ],
        },
    )

    devm.approve()
    start = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path),
        capture_output=True,
        timeout=600,  # Docker install is slow.
    )
    assert start.returncode == 0, (
        f"devm start failed:\nstderr={start.stderr.decode()!r}"
    )

    # ---- Assertion 1: docker installed, socket usable without sudo. ----
    version = devm_exec_with_retry(
        devm.path, ["docker", "--version"],
        cwd=str(workspace.path), timeout=30,
    )
    assert version.returncode == 0, (
        f"docker --version failed: rc={version.returncode}\n"
        f"stderr={version.stderr.decode()!r}"
    )
    assert "Docker version" in version.stdout.decode(), (
        f"expected 'Docker version' in output; got "
        f"{version.stdout.decode()!r}"
    )
    info = devm_exec_with_retry(
        devm.path, ["docker", "info"],
        cwd=str(workspace.path), timeout=30,
    )
    assert info.returncode == 0, (
        f"docker info failed — socket permission likely broken:\n"
        f"stderr={info.stderr.decode()!r}"
    )

    # ---- Assertion 1.5: guest `apt-get update` succeeds. `docker: true`'s
    # ---- install script (get.docker.com) writes /etc/apt/sources.list.d/
    # ---- docker.list pointing at download.docker.com. That host must be
    # ---- in the effective allowlist or every apt-get update after install
    # ---- 403s on that one repo and apt fails ALL updates. Pins the
    # ---- auto-allow of the docker apt-source host under docker: true.
    apt_update = subprocess.run(
        [devm.path, "shell", "--", "sudo", "apt-get", "update"],
        cwd=str(workspace.path), capture_output=True, timeout=120,
    )
    assert apt_update.returncode == 0, (
        f"apt-get update failed under docker: true — download.docker.com "
        f"likely not allowlisted:\nrc={apt_update.returncode}\n"
        f"stdout={apt_update.stdout.decode()!r}\n"
        f"stderr={apt_update.stderr.decode()!r}"
    )

    # ---- Assertion 2: container HTTPS to an allow-listed host succeeds
    # ---- WITHOUT -k. This is the key positive assertion the shim
    # ---- unlocks — container's TLS client MUST trust the mounted
    # ---- guest CA bundle.
    #
    # `-e CURL_CA_BUNDLE=/etc/ssl/certs/ca-certificates.crt` points
    # curl at the guest's merged trust bundle — bind-mounted into
    # every container by devm-runc-shim, and the store devm's caenv
    # env-var injection targets by default. Overrides curlimages/curl's
    # image-baked ENV CURL_CA_BUNDLE=/cacert.pem, which pins curl to
    # a bundled cert store that does NOT include devm's guest CA. Clearing
    # the var to empty (as an older revision of this test tried) makes
    # curl fall through to its compile-time default, which on this
    # image is also not the merged bundle → cert verify fails.
    allowed = devm_exec_with_retry(
        devm.path,
        ["docker", "run", "--rm",
         "-e", "CURL_CA_BUNDLE=/etc/ssl/certs/ca-certificates.crt",
         "curlimages/curl:latest",
         "-s", "-o", "/dev/null", "-w", "%{http_code}",
         "-A", "Mozilla/5.0",
         "--max-time", "15", "https://httpbin.org/status/200"],
        cwd=str(workspace.path), timeout=180,
    )
    assert allowed.returncode == 0, (
        f"allow-listed container HTTPS failed: rc={allowed.returncode}\n"
        f"stdout={allowed.stdout.decode()!r}\n"
        f"stderr={allowed.stderr.decode()!r}\n"
        f"rc=60 with 000 typically means container's TLS client did "
        f"not trust the mounted CA bundle."
    )
    got_code = allowed.stdout.decode().strip().splitlines()[-1]
    assert got_code == "200", (
        f"expected 200 from httpbin.org via container (real cert-"
        f"verified TLS to iron-proxy MITM); got {got_code!r}"
    )

    # ---- Assertion 3: container HTTPS to a BLOCKED host returns 403,
    # ---- not 000/timeout. 403 = packet reached iron-proxy's app
    # ---- layer; 000 = escaped through Docker's forward hook.
    blocked = devm_exec_with_retry(
        devm.path,
        ["docker", "run", "--rm",
         "-e", "CURL_CA_BUNDLE=/etc/ssl/certs/ca-certificates.crt",
         "curlimages/curl:latest",
         "-s", "-o", "/dev/null", "-w", "%{http_code}",
         "-A", "Mozilla/5.0",
         "--max-time", "15", "https://google.com/"],
        cwd=str(workspace.path), timeout=180,
    )
    assert blocked.returncode == 0, (
        f"curl itself failed at network layer, not HTTP layer — "
        f"inconclusive. stderr={blocked.stderr.decode()!r}"
    )
    got_code = blocked.stdout.decode().strip().splitlines()[-1]
    assert got_code == "403", (
        f"non-allow-listed google.com from container should return 403 "
        f"(iron-proxy reject); got {got_code!r}. Getting 000 means "
        f"container egress bypassed iron-proxy entirely."
    )

    # ---- Assertion 4: host → container reachability on published port. ----
    #
    # Both sides use non-80/443. devm_nat's OUTPUT chain DNATs container
    # port 80/443 to iron-proxy AFTER Docker's own DNAT, so a container
    # listening on 80 would get hijacked even if the host side isn't 80.
    # hashicorp/http-echo takes -listen=:8080 so we sidestep that.
    run = devm_exec_with_retry(
        devm.path,
        ["docker", "run", "-d", "--rm", "--name", "e2e-web",
         "-p", "127.0.0.1:12345:8080",
         "hashicorp/http-echo", "-listen=:8080", "-text=hello"],
        cwd=str(workspace.path), timeout=180,
    )
    assert run.returncode == 0, (
        f"docker run http-echo failed: rc={run.returncode}\n"
        f"stderr={run.stderr.decode()!r}"
    )

    try:
        # http-echo binds a moment after `docker run -d` returns. Poll up to ~15s.
        deadline = time.time() + 15
        got_code = ""
        while time.time() < deadline:
            hit = devm_exec_with_retry(
                devm.path,
                ["curl", "-s", "-o", "/dev/null", "-w", "%{http_code}",
                 "--max-time", "5", "http://127.0.0.1:12345/"],
                cwd=str(workspace.path), timeout=30,
            )
            if hit.returncode != 0:
                print(
                    f"poll: curl rc={hit.returncode} "
                    f"stderr={hit.stderr.decode()!r} — retrying"
                )
                time.sleep(1)
                continue
            got_code = hit.stdout.decode().strip().splitlines()[-1] if hit.stdout else ""
            if got_code == "200":
                break
            time.sleep(1)
        assert got_code == "200", (
            f"guest→127.0.0.1:12345→container:8080 should return 200 "
            f"(http-echo response); got {got_code!r}. 000 means the "
            f"guest's local routing/DNAT to the container's published "
            f"port is broken."
        )
    finally:
        subprocess.run(
            [devm.path, "exec", "docker", "rm", "-f", "e2e-web"],
            cwd=str(workspace.path), capture_output=True, timeout=30,
        )

    # ---- Assertion 6: devm-docker-shim injects CA env vars from
    # ---- /etc/environment into containers via `docker run -e KEY=VAL ...`
    # ---- Runs `env` in a bare alpine container and greps for the
    # ---- injected vars — no image-specific setup needed.
    env_out = devm_exec_with_retry(
        devm.path,
        ["docker", "run", "--rm", "alpine:latest", "env"],
        cwd=str(workspace.path), timeout=60,
    )
    assert env_out.returncode == 0, (
        f"docker run alpine env failed: rc={env_out.returncode}\n"
        f"stderr={env_out.stderr.decode()!r}"
    )
    env_text = env_out.stdout.decode()
    # NODE_EXTRA_CA_CERTS and UV_SYSTEM_CERTS are both present in
    # /etc/environment as of v0.9.5/6, so both must show up injected.
    # NO_PROXY=* is also always present.
    assert "NODE_EXTRA_CA_CERTS=/etc/ssl/certs/ca-certificates.crt" in env_text, (
        f"container env missing NODE_EXTRA_CA_CERTS — runc-shim did not "
        f"inject or /etc/environment lost it. env output:\n{env_text}"
    )
    assert "UV_SYSTEM_CERTS=1" in env_text, (
        f"container env missing UV_SYSTEM_CERTS. env output:\n{env_text}"
    )
    assert "NO_PROXY=*" in env_text, (
        f"container env missing NO_PROXY. env output:\n{env_text}"
    )

    # ---- Assertion 6b: user's -e KEY=VAL wins over the shim's injection.
    override_out = devm_exec_with_retry(
        devm.path,
        ["docker", "run", "--rm",
         "-e", "NODE_EXTRA_CA_CERTS=/user-supplied/path",
         "alpine:latest", "env"],
        cwd=str(workspace.path), timeout=60,
    )
    assert override_out.returncode == 0
    override_text = override_out.stdout.decode()
    assert "NODE_EXTRA_CA_CERTS=/user-supplied/path" in override_text, (
        f"user -e override for NODE_EXTRA_CA_CERTS didn't win. env output:\n"
        f"{override_text}"
    )
    # Make sure the shim's own value isn't ALSO there (would be a duplicate).
    assert "NODE_EXTRA_CA_CERTS=/etc/ssl/certs/ca-certificates.crt" not in override_text, (
        f"runc-shim injected its own NODE_EXTRA_CA_CERTS despite user override. "
        f"env output:\n{override_text}"
    )

    # ---- Assertion 5: devm-docker-shim rewrites `docker build` to
    # ---- route through the devm-managed buildx builder. The full
    # ---- transparent-build path (RUN steps hitting HTTPS through
    # ---- iron-proxy's MITM without a user-side CA install) is
    # ---- covered by test_147_docker_build_transparent; here we
    # ---- just prove the builder was registered by devm install.
    inspect = devm_exec_with_retry(
        devm.path, ["docker", "buildx", "inspect", "devm"],
        cwd=str(workspace.path), timeout=30,
    )
    assert inspect.returncode == 0, (
        f"docker buildx inspect devm failed — install script did not "
        f"register the builder:\nstderr={inspect.stderr.decode()!r}"
    )
