---
name: tool/ai/camoucat
category: ai
display_name: Camoucat
description: Camoucat (formerly Camoufox) — anti-detect Firefox with runtime fingerprint spoofing, driven from Python; snapshot-backed to survive teardown.
keywords: camoucat camoufox firefox playwright scraping anti-detect fingerprint xvfb
since: recipes-vNEXT
---

# Camoucat

[Camoucat](https://github.com/daijro/camoucat) (formerly Camoufox) is a
Firefox fork with runtime fingerprint spoofing (screen, hardware, fonts,
WebGL, timezone, locale, …) driven from Python. A workload that launches
it (`camoucat.sync_api.Camoucat`, `AsyncCamoucat`) needs:

1. an X server (it runs headed by default via `Xvfb`),
2. Firefox's runtime library set (chromium's deps aren't a superset),
3. a session bus (Firefox misbehaves without `dbus-launch`),
4. the ~1.2 GB browser bundle `python -m camoucat fetch` downloads, kept
   across teardown by a path-mode snapshot, and
5. devm's CA bridged into the bundle's Firefox trust.

## devm.yaml additions

```yaml
# devm.yaml
packages:
  # Camoucat-specific — not covered by Playwright's Firefox deps list
  # (see note below), not pulled by chromium's Depends chain.
  - xvfb                # camoucat's virtual display shells out to `Xvfb`
  - dbus-x11            # dbus-launch — Firefox misbehaves with no session bus
  - libdbus-glib-1-2    # the bundled Firefox links it
  - libxt6t64           # libXt (trixie t64 name of libxt6)
  - p11-kit-modules     # loaded by /etc/firefox/policies/policies.json's
                        # SecurityDevices entry to bridge system CA trust
                        # into NSS — without it, iron-proxy MITM'd HTTPS
                        # inside Firefox fails with SEC_ERROR_UNKNOWN_ISSUER
  - python3-venv        # install() puts camoucat in a venv

  # Plus every entry from Playwright's Firefox deps list — they maintain
  # the authoritative Firefox runtime lib set:
  #   https://github.com/microsoft/playwright/blob/main/packages/playwright-core/src/server/registry/nativeDeps.ts
  # Use the `ubuntu24_04_x64 → firefox` block (devm's base image is
  # Debian trixie, same t64 package names as Ubuntu 24.04). Two
  # adjustments for trixie: skip `libavcodec60` (Firefox dlopens it
  # lazily — add `libavcodec61` only if the workload plays HTML5
  # video), and if this project also installs `chromium` or ships
  # Playwright itself, most of the list is already present —
  # `dpkg -l <name>` before adding a duplicate.

network:
  allow:
    # A fetch at runtime (install() fetches under open egress): the
    # release lookup, the release-page redirect, and the asset CDN keyed
    # by the repo's asset id 834082440.
    - api.github.com/repos/daijro/camoucat/releases
    - api.github.com/repos/daijro/camoucat/releases/*
    - github.com/daijro/camoucat/releases/download/*
    - release-assets.githubusercontent.com/github-production-release-asset/834082440/*

snapshots:
  # Where `camoucat fetch` extracts the browser bundle (XDG_CACHE_HOME
  # unset — the path is stable). Captured at teardown and restored at
  # install so the download runs once per project, not once per VM.
  camoucat:
    path: /home/devm/.cache/camoucat
    on_teardown: true
```
```bash
# devm.sh

# Restore first — on a recreate the snapshot repopulates the bundle, so
# the fetch below finds it and skips the download. On first boot there
# is no archive yet; restore exits 0 and the fetch downloads it.
install() {
  devm snapshot restore camoucat
  python3 -m venv /home/devm/.venvs/camoucat
  /home/devm/.venvs/camoucat/bin/pip install --quiet 'camoucat[geoip]'
  /home/devm/.venvs/camoucat/bin/python -m camoucat fetch
}

# Bridge devm's guest CA into the bundle's Firefox trust. devm drops
# /etc/firefox/policies/policies.json with a SecurityDevices entry
# pointing at p11-kit-trust.so; stock Firefox reads that path directly.
# The bundle's binary lives at
# ~/.cache/camoucat/browsers/official/<version>/camoucat-bin and reads
# its install-dir distribution/policies.json — a symlink there routes it
# to the canonical file. The glob covers the version segment.
startup() {
  for d in /home/devm/.cache/camoucat/browsers/official/*/; do
    mkdir -p "$d/distribution"
    ln -sfn /etc/firefox/policies/policies.json "$d/distribution/policies.json"
  done
}
```

## Notes

- **Camoufox is now Camoucat.** The `camoufox` package still imports, as
  a shim that warns; install `camoucat` and import `camoucat`. The
  bundle moved with the rename, from `~/.cache/camoufox` to
  `~/.cache/camoucat`, so a trust symlink or snapshot still pointing at
  the old path silently misses it (`SEC_ERROR_UNKNOWN_ISSUER` on the
  first HTTPS fetch).
- **`libxt6` doesn't exist on Debian trixie.** The t64 time_t
  transition renamed it to `libxt6t64` (same class of renames as
  `libasound2t64`, `libcups2t64`, `libncurses6t64`, etc.). A recipe
  that lists `libxt6` will silently fail on trixie — apt reports the
  package as `un` (unknown / not installed) even though a reconcile
  prints `+ package libxt6`. Use the t64 name.
- **Recipe assumes `chromium` is also installed.** The bundled Firefox
  links `libgtk-3-0t64`, `libasound2t64`, `libx11-xcb1`, `libpci3`, and
  half a dozen others — chromium's Depends chain pulls every one of
  them. Without chromium, list Playwright's Firefox deps (above)
  explicitly.
- **The allow entries are load-bearing separately.** The fetch looks
  the release up on `api.github.com`, the download URL on `github.com`
  only redirects, and the `.tar.zst` comes from
  `release-assets.githubusercontent.com` under
  `/github-production-release-asset/834082440/...`. The asset id
  identifies the repo (unchanged by the rename), not the version. Drop
  all four if nothing fetches at runtime.
- **Fingerprint payloads have version drift, not just path drift.**
  A `browser_fingerprint` JSON captured against an older build
  (e.g. anything shipping the `fontconfig/mac` addon subdir) needs
  the addon subdir rewritten to `fontconfig/macos` for the current
  build. Path-rewrite scripts that only substitute homedir prefixes
  will silently produce fingerprints that half-work.
- **HTTPS through iron-proxy just works** once the `startup()` symlink
  is in place — every iron-proxy MITM cert is signed by devm's root CA,
  which `p11-kit-trust.so` bridges from the system store into NSS, so
  per-profile `certutil` dances aren't needed.

## Verifying

```
devm start                                          # runs the install/startup steps
devm shell
$ command -v Xvfb dbus-launch                       # both present
$ ls ~/.cache/camoucat/browsers/official/*/camoucat-bin
                                                    # bundle present
$ readlink ~/.cache/camoucat/browsers/official/*/distribution/policies.json
                                                    # → /etc/firefox/policies/policies.json
$ ~/.venvs/camoucat/bin/python -c "from camoucat.sync_api import Camoucat; \
    Camoucat(headless=True).__enter__().pages"     # smoke-launches Firefox
```

## After `devm teardown`

The snapshot archive lives Mac-side at
`~/Library/Application Support/devm/<project>/snapshots/camoucat/`.
The next recreate's `install()` runs `devm snapshot restore camoucat`,
which repopulates `~/.cache/camoucat` before the fetch, which then finds
the bundle and skips the download.
