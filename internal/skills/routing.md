---
name: routing
description: devm routing — making *.test domains reach your VM's services for development. Covers how routes come from devm.yaml, direct services, the devm CAs, and the two Mac-side proxies (the daemon's built-in ProxyServer for `.test` ingress and iron-proxy for VM-outbound allowlist enforcement).
---

# devm routing reference

## Where routes come from

Every service that declares both `hostname` and `port` gets a route on the **daemon's built-in ProxyServer** (a reverse proxy the devm daemon runs on `127.42.0.N:80/443` for each project). The ProxyServer dials the project's own `127.42.0.N:port`, which softnet forwards to the guest. This is a different process from **iron-proxy** — iron-proxy is a per-project subprocess that handles VM **outbound** traffic (allowlist + secret injection); it is NOT involved in client-side ingress to `*.test` hostnames.

The routes are always those of the config applied to the sandbox (the approved `devm.yaml` the last `devm start` or `devm reconcile` applied — not the working copy). The daemon installs them itself: on a `devm start` that provisions the VM (a cold start or an adopt-in-place), before provisioning runs, so `install()`/`startup()` can already reach the project's hostnames; and on every `devm reconcile` of a running VM. Hostnames approved while the VM was stopped are installed by the next start. A hostname the daemon refuses (another project holds it, or devm reserves it) is printed as a warning; the start or reconcile still succeeds. Any other route failure (for example the LAN listener cannot bind) fails the start or reconcile. A `devm start` that finds the VM already running changes no routes. After a daemon restart, the daemon recomputes each running project's routes from its applied config.

To add or change a hostname, edit `devm.yaml` and run `devm reconcile`.

### How `*.test` reaches the daemon proxy on the Mac

`devm install` writes `/etc/resolver/test` so macOS's system resolver forwards every `*.test` DNS query to the devm daemon's DNS server. Each running project is allocated its own address from the `127.42.0.1..20` loopback pool; the daemon answers that project's `*.test` A queries with its own `127.42.0.N`, so two projects that both expose `db.test` on 5432 don't collide — each project's `db.test` resolves to a different IP. The daemon's ProxyServer binds each project's `:80`/`:443` on its own `127.42.0.N` and dispatches by `Host:` header, terminating TLS with the browser CA (see [The devm CAs](#the-devm-cas) below).

A query for an unknown hostname, or for a project that isn't currently running, gets NXDOMAIN.

---

## Direct services (`direct: true`)

A service with `direct: true` is reached **directly on the project's `127.42.0.N`**, bypassing the daemon's ProxyServer entirely. The `direct:` flag doesn't control whether the port is exposed (every service with a `hostname` + `port` is exposed on `127.42.0.N:port` via softnet); it controls whether the service is HTTP-fronted or raw-TCP end-to-end. Use it for non-HTTP protocols (Postgres, gRPC, custom TCP) that a reverse proxy can't front.

- DNS answers the service's `hostname` with the project's `127.42.0.N` (same as any other hostname on that project), so `psql -h db.test` from the Mac connects to `127.42.0.N:5432` — no ProxyServer hop, no TLS.
- The Mac opens a TCP listener on `127.42.0.N:<port>` and forwards accepted connections into the VM.
- No HTTP front for the hostname; the workload speaks raw TCP end-to-end, on the Mac and inside the VM alike.

Rules:

- `direct: true` requires a `hostname` ending in `.test`.
- Adding or removing `direct` is a **live** change: `devm reconcile` applies it on a running VM.
- Non-direct service with a `hostname` → HTTP-fronted: the daemon's ProxyServer (from the Mac) or its guest-origin listener (from inside the VM) dials the service's port directly — no in-VM proxy hop either way. Direct service → raw TCP to the same `127.42.0.N`, different port.

---

## Wildcard hostnames (`*.X.test`)

A service's `hostname` may be a single-label TLS-style wildcard:

```yaml
services:
  core:
    port: 8791
    hostname: "*.pieces.test"
```

Any one-label concrete name under the pattern reaches the service: `k3x9p2.pieces.test`, `foo.pieces.test`, etc. The daemon signs a leaf for the concrete name on demand, so TLS verifies without `-k`. This applies from the Mac browser, from inside the VM, and (with `expose_host: true`) from the LAN dispatcher.

TLS semantics: exactly one label is consumed. `pieces.test` (bare) and `a.b.pieces.test` (deeper) do NOT match.

Rules:

- Shape: exactly one leading `*.` label, no embedded or multi-label globs. `*.a.b.c.test` is fine; `*.*.X.test`, `a.*.X.test`, `foo*.X.test` are rejected at validate.
- `*.host.test` stays reserved for `mac_services`.
- Within the same project, exact hostnames beat the wildcard. Declaring both `*.pieces.test` and `admin.pieces.test` is a supported pattern — `admin.pieces.test` dispatches to its own backend, everything else under the wildcard flows to the wildcard's.
- Daemon-reserved exacts (`files.<project>.<tld>`, `_devm.<project>.<tld>`) also win via exact, so a project declaring `*.<project>.<tld>` does not break them.
- Cross-project overlap is refused when the routes are installed: a wildcard that would cover another project's exact (or vice versa) is rejected with an error naming both projects and the overlapping names.
- `devm status` tags wildcard rows `WILDCARD` and surfaces any reserved or user exact that falls under a same-project wildcard with an `(exact under *.X)` / `(reserved exact under *.X)` tag.

---

## Clearing routes

`devm teardown` removes this project's routes automatically before stopping and deleting the VM. `devm stop` removes them too, since they point at the VM's address, which the stop gives up. The next `devm start` installs the routes again. Routes are per-project — other projects aren't affected.

---

## Reaching services from the LAN (`expose_host: true`)

Uncommon; use only when a LAN device (phone, tablet, other laptop) needs to hit a dev service by hostname. devm's browser CA isn't trusted on those devices and installing it there is annoying, so the pattern is: run a LAN-side reverse proxy that already has a trusted cert (Nginx Proxy Manager, Traefik, etc.), and have it forward to devm's shared LAN dispatcher on `0.0.0.0:42000`, preserving the `Host` header. devm dispatches by Host to the right service; TLS is the reverse proxy's problem, not devm's.

```yaml
services:
  everstone:
    port: 80
    hostname: everstone.buzztrack.test
    expose_host: true    # reachable via <mac-lan-ip>:42000
```

- Requires `hostname` (dispatch is Host-header only). Non-direct services only.
- Listener is shared across projects and bound lazily — no `expose_host` opt-in anywhere means no listener. Two projects both claiming the same hostname is rejected when the routes are installed.
- `devm status` shows the listener's bound state and hostname count.

---

## Inside the VM: reaching your own services

The guest carries no `.test` configuration of its own. Its DNS queries forward to softnet, which answers every `*.test` name itself: a `direct: true` hostname gets `127.0.0.1` (raw TCP, never leaves the guest); everything else gets a hairpin address that softnet forwards to the daemon's guest-origin listener on the Mac. That listener terminates TLS with the guest CA (see [The devm CAs](#the-devm-cas)) and dials back into the guest at `127.42.0.N:<service-port>` to reach your service. No key material or signing capability exists inside the VM.

Both `http://api.test` and `https://api.test` work from inside the VM, matching the Mac. This holds under both iron-proxy authority modes — `passthrough` (the provisioning window) and `restricted`; under softnet's `LOCKED` policy it's denied along with everything else.

`*.devm.test` is a separate, always-on zone: it resolves inside the VM to softnet's NAT alias for the Mac's own loopback (`192.168.127.254`), independent of the `.test` handling above. It's used by softnet's own e2e tests.

In-guest `.test` traffic depends on the daemon and softnet being up — a query answered by softnet still needs the daemon's guest-origin listener alive on the other end of the hairpin.

Under enforced egress, outbound traffic to external destinations is restricted: only HTTPS (:443), HTTP (:80), and NTP (:123) leave the VM. Everything else (arbitrary TCP ports, other UDP) is dropped. HTTP/HTTPS goes through iron-proxy on the Mac and hits the `network.allow` check. During the provisioning window (first boot / `startup()` in devm.sh / template installs), egress is open so `apt-get install` and `curl … | bash` work.

---

## The devm CAs

devm keeps two self-signed roots. Both make HTTPS to `*.test` names verify cleanly — no cert warnings.

- **Browser CA** (`~/Library/Application Support/devm/ca/browser/root.crt`) — generated by `devm install`, which also trusts it in the macOS System Keychain. It is name-constrained to `.test` names, so it can never vouch for any other site on the Mac. The Mac-facing ProxyServer signs with it.
- **Guest CA** (`~/Library/Application Support/devm/ca/guest/root.crt`) — generated by the daemon the first time it starts, and trusted inside the VM at first boot. The guest-origin listener and iron-proxy sign with it, including iron-proxy's re-signed certs for external HTTPS sites.

The daemon holds both private keys and signs a leaf on demand for whatever SNI the client sends (90-day validity, cached, auto-renewed).

---

## See also

- `devm skills get devm` — three-process model and top-level mental model.
- `devm skills get service` — daemon install, uninstall, and log locations.
- `devm skills get schema` — `service.hostname`, `service.port`, and `network.allow` fields.
- `devm skills get secrets` — declaring secrets and passing them through iron-proxy.
