---
name: errors
description: Debugging devm — failure shapes from the daemon, the provisioner, and the VM. Use when devm start fails to bring a VM up, devm shell can't attach, or something inside the VM isn't reachable.
---

# Debugging devm

Failures fall into three layers. Identifying the layer narrows the search to the right log.

## Three layers of failure

| Layer | When it fails | Symptom |
|---|---|---|
| **Daemon** | Before the VM starts | `devm start` (or `devm shell`) prints `query vm status: ...` or another pre-VM error |
| **Provisioner** | VM started; provisioning (cold start or warm restart) failed | Output contains `::devm:stage:<name>::` markers followed by `provision: provision stage "<name>": ...` |
| **Workload** | Provision succeeded; code in the VM can't reach something | Connection refused, DNS failure, or HTTPS cert error inside the VM |

---

## Daemon failures

Every command that acts on a project asks the daemon, over a local socket, which project the folder belongs to before doing anything else. If the daemon is not running:

```
the devm daemon is not running (nothing answers on <path>); start it with `devm service start`
```

Check daemon state:

```
devm service status
```

Prints `running`, `stopped`, or `not installed`. If stopped:

```
devm service start
```

If the daemon fails to stay up, read `~/Library/Logs/com.devm.service.err.log` first: a crash, a panic or a failure at startup lands there. Then check its log:

```
devm logs --since 30m
```

Other pre-VM errors from `devm start`:

| Error prefix | Cause | Fix |
|---|---|---|
| `render devm dir: ...` | `devm.yaml` failed to render (bad template variable or YAML parse error) | Fix the YAML and retry |
| `resolve secrets: missing secrets: [<name>] ...` | A `!secret` reference has no matching file in the on-disk secret store | Run `devm secret set <name>` for each listed name; see `devm skills get secrets` |
| `start vm: ...` | Daemon rejected the `StartVM` call | Check the daemon log: `devm logs --since 30m` |
| `vm did not become ready: timeout waiting for vm <name> to become exec-ready` | VM did not accept exec connections within 60 seconds | Run `tart list` to check VM state; daemon log may have more detail |
| `error: approve required` (exit 2, with the daemon's multi-line message) | `devm.yaml` (or `devm.me.yaml`) diverged from the last-approved snapshot | Run `devm approve` |

---

## Volume and repo failures

Before the VM boots, devm creates or grows each repo and volume image to its `size`; the first two failures below stop the start there. Each disk is then mounted at the `volumes` stage (errors start `volumes:`), and each repo is cloned into its empty volume at the `repo-clone` stage (errors start `repo clone:`), both before `install()`/`startup()` run. Neither is an in-guest provisioner-stage failure, but a cold-start failure here still tears down the VM like any other.

- **Size lowered.** `volume <name>: size <N>G is below the image's <M>G; volumes can't shrink` — a `size` was set below the image's; `devm reconcile` refuses it before stopping anything, a start before the VM boots. Fix: set it back to at least `<M>G`. To start smaller, `devm volume export` the data, remove the entry, restart, `devm volume rm` the orphan, then add it back and `devm volume import`.
- **Too many disks.** `volumes: <N> repos and volumes declared; a VM attaches at most 24`. Fix: merge or drop entries.
- **Disks changed since the VM started.** `volumes: the VM was started with <list>; devm.yaml now declares <list>; restart the project (devm stop, devm start) to apply the change` — repos or volumes were added, removed or resized and approved while the VM ran, and a start then adopted the running VM in place. It still has the disks it booted with, so devm mounts nothing. A VM started outside devm (`tart run`) has no record of its disks and is refused the same way. Fix: `devm stop`, then `devm start`.
- **Missing secret.** `repos.<name>.secret` names a secret not in the store — cold-start aborts before the clone runs; the error names the missing secret. Fix: `devm secret set <name>`.
- **Clone auth failure (401).** Usually a missing iron-proxy substitution rule or an expired token. Cold-start aborts and the VM is torn down; the error names the repo URL. Fix: confirm `repos.<name>.secret` holds a token with clone access to that repo.
- **Wrong URL / network failure.** Same abort-and-teardown shape; the error surfaces git's raw stderr. Fix: check the URL, or `devm denials` if it looks like a network block.
- **Not a checkout.** `repo clone: repo <label>: <path> holds files but no .git …` or `… holds a .git with no commit checked out …` — the repo's volume is not a git checkout, as a first clone killed mid-way leaves it. devm never clones over files and deletes nothing. Fix, as the error says: remove `repos.<name>` from `devm.yaml`, `devm approve`, `devm volume rm <name>`, then put the entry back, `devm approve` and `devm start`.
- **git cannot read the checkout.** `repo clone: repo <label>: git cannot read the checkout in <path>: <git's error>` — git, run as the devm user, refused the checkout (for example dubious ownership). The checkout may be intact; fix what git reports. devm changed nothing.

---

## Provisioner failures

After the VM starts, provisioning walks a series of stages. Each stage emits a marker (`::devm:stage:<name>::`) that drives the `devm start` spinner. Iron-proxy runs in `passthrough` authority mode through the `open`→`startup` stages (MITM'd, audited, secret-substituted, but not allowlist-gated) and flips to `restricted` at `enforce`, so user services always come up under the enforced allowlist. Softnet stays in `FORWARDING` throughout — iron-proxy is the authority.

Any failing command aborts provisioning immediately. On failure the error line is:

```
provision: provision stage "<name>": provisioning script exited <N>
```

`<name>` is the LAST stage marker reached before the abort. `<N>` is the exit code — e.g. `124` means a `timeout`-wrapped `install()`/`startup()` body was killed for exceeding its budget. The output immediately above the error line is the captured non-marker stdout/stderr from the run; read that first.

### Stage reference

| Stage | What it does | Common failure | Fix |
|---|---|---|---|
| `open` | Marker for the start of the provisioning window (iron-proxy is in the path under `passthrough` authority mode — MITM'd, audited, secret-substituted, but not allowlist-gated). Runs whenever there's provisioning-window work to do (first boot, a `startup()` function, or templates); skipped on a warm restart with nothing to run. | Rare | n/a |
| `packages` | `apt-get update` + `apt-get install -y <packages>` on first boot; on a later boot, converges only the added/removed packages if `packages:` changed while stopped. Skipped if there's nothing to do. Runs under `passthrough` authority — `network.allow` is NOT gating here. | Package name typo, or apt mirror hiccup (iron-proxy still MITMs and logs the reach, so denial counters won't fire — this is a package-level failure, not a network one) | Verify package names in `devm.yaml`; read the captured output for the exact apt line that failed |
| `install` | Runs the `install()` function's body from `devm.sh` (if defined), with `$WORKSPACE`, `cfg.env`, and `path:` in scope (first boot only). Has a 600s timeout, overridable via `DEVM_INSTALL_STEP_TIMEOUT_S`. | The function exits non-zero, or exceeds its timeout (exit 124) | Read the captured output above the error; fix the failing command. For long installs, raise `DEVM_INSTALL_STEP_TIMEOUT_S`. |
| `docker` | Installs the Docker engine + shim (only when `docker.enabled: true`; first boot only) | Docker install failure | Read the captured output; if `network.allow` is missing a Docker registry host, add it |
| `templates` | Renders every `services[*].templates` entry into its declared output path. Runs on ANY boot that has templates declared. | Template output path unwritable (e.g. `/etc/foo` without `sudo: true` on the template) or template source render error | Add `sudo: true` to the template if the output is under a root-owned dir; otherwise fix the template source |
| `startup` | Runs the `startup()` function's body from `devm.sh` (if defined) as a single bash process, wrapped in a `timeout` — default 600s, overridable via `DEVM_INSTALL_STEP_TIMEOUT_S`. | The function exits non-zero, or exceeds its timeout | Read the captured output above the error; fix the failing command, or raise `DEVM_INSTALL_STEP_TIMEOUT_S` |
| `enforce` | Stage marker only — no in-guest work. Marks the point after which egress is enforced. | Should not fail | n/a |
| `services` | Enables + starts each declared service unit and health-polls it before `devm.target` (and therefore access) is granted. | Service failed to start (port in use, missing binary, bad config) | `tart exec <vm> systemctl status <unit>` and `tart exec <vm> journalctl -u <unit>` |

A failure at any stage from `bundle` through `enforce` leaves the VM in a bad cold-start state — `devm start` tears it down (the next `devm start` starts clean). Only `services` keeps the VM for in-place debugging via `tart exec` — it's the sole stage that runs after enforcement, so a failure there is a user-declared service being broken *after* everything else worked. `templates` deliberately does not keep the VM even though it runs after `install()`/`docker:`: it runs under open egress, before `enforce` installs the real allowlist, so a VM kept alive on a `templates` failure would be sitting there unenforced.

---

## Workload failures

These occur after a successful provision: the VM is up and provisioned, but code running inside it cannot reach something.

### Connection refused or no such host

```
curl: (7) Failed to connect to api.example.com port 443: Connection refused
curl: (6) Could not resolve host: api.example.com
```

Under the enforced egress policy, only HTTPS (:443), HTTP (:80), and NTP (:123) leave the VM. HTTP/HTTPS goes through iron-proxy on the Mac, which applies `network.allow`. Two things can produce a connection-refused symptom:

1. **iron-proxy blocked it.** The destination is not listed under `network.allow` in `devm.yaml`, so iron-proxy dropped the request. Fix: add the host to `network.allow` (or change to `- "*"` if you actually want no allowlist).
2. **The workload tried a non-HTTP port.** Outbound to a port other than 80 or 443 (e.g. 5432, 3306, 6379 for talking to external Postgres/MySQL/Redis) is dropped before iron-proxy sees it — there's nothing to add to `network.allow` that would help. Fix: front the external service with an HTTPS endpoint, or (for peer VMs on the same Mac) use `direct: true` on the target service and address it by hostname.

Check:

1. `devm.yaml` — confirm the host appears under `network.allow`.
2. Iron-proxy's log, `devm logs --source iron-proxy --project <name>` — it logs every :80/:443 request decision. `<name>` is `project.name` in your `devm.yaml`. If the failing flow isn't logged there at all, it was dropped before iron-proxy saw it (case 2 above).

See `devm skills get routing` for `network.allow` syntax and how routing works.

### HTTPS certificate errors

```
curl: (60) SSL certificate problem: unable to get local issuer certificate
```

Iron-proxy terminates TLS on the Mac and re-signs responses with the guest CA. If the VM does not trust the guest CA, every HTTPS request through the proxy fails with a cert error.

Check the `install devm bundle` step output from the most recent cold start. CA cert installation happens during that step; any CA merge failure surfaces as a `FAIL: devm guest CA installed to CApath but not merged into ca-certificates.crt bundle` line. If it failed, recreate the VM (delete and re-run `devm start`) so the provisioner runs again.

devm keeps two roots under `~/Library/Application Support/devm/ca/`: `guest/root.crt` is what the VM trusts, and `browser/root.crt` is what the Mac's System Keychain trusts. If a `.test` URL fails with a cert error in a Mac browser, check that the browser CA is present and trusted; `devm install` regenerates and re-trusts it.

### Token and secret issues

If an API call fails with unexpected credentials or a 401, check whether iron-proxy's token substitution is working correctly. See `devm skills get secrets` for the full secret flow and how to diagnose substitution failures.

---

## Approve gate refusals

`devm start` and `devm reconcile` refuse when the project's `devm.yaml` (or `devm.me.yaml`, `devm.sh`, `devm.me.sh`, if present) diverges from the last-approved snapshot, or when the folder's git `origin` (the URL a `repos:` entry with no `url:` clones from) differs from the one approved with them:

```
error: approve required
devm.yaml (or devm.me.yaml, devm.sh, devm.me.sh, or the folder's git origin) has changed since it was last approved.
Run `devm approve` in this terminal to review and approve the change.
```

A project with nothing approved yet (a fresh clone, or the first start in a folder) is refused the same way, until its files are approved:

```
error: approve required
This project's devm.yaml (and devm.me.yaml, devm.sh, devm.me.sh) have not been approved yet.
Run `devm approve` in this terminal to review and approve them.
```

A re-approved git origin reaches a running sandbox with `devm reconcile`, which sets the guest checkout's `origin` and scopes the repo's secret to the new host. Until then the daemon keeps the origin the sandbox runs with; when that sandbox records none, its iron-proxy cannot be rebuilt and the daemon log says to run `devm approve`, then `devm reconcile`.

The human must approve at the terminal — there is no `--yes` flag, and scripts cannot approve. `devm approve` is interactive-only; it prints the diff (for a project with nothing approved, the whole of each file) and prompts `y/N` at the terminal.

---

## Where logs live

| Log | Path | Notes |
|---|---|---|
| Daemon | `devm logs` | Start here for daemon errors. Merges every source by time: `daemon`, `vm`, `softnet`, `iron-proxy`, `helper`; `--source` and `--project` narrow it. `--since 30m` for a time window, `-f` to follow |
| Daemon crashes | `~/Library/Logs/com.devm.service.err.log` | Crashes and panics, failures from before the daemon's log opens, and lines the log failed to take. Start here when the daemon won't stay up |
| Iron-proxy | `devm logs --source iron-proxy --project <name>` | Per-project; logs every proxied request. `<name>` = `project.name` in `devm.yaml` |
| In-VM systemd | `tart exec <vm> journalctl -u <unit>` | Use `-xe` for recent system errors; use `-u <unit>` for a specific service |
| Install / uninstall | `~/Library/Logs/devm/install.log` | Subprocess output from `devm install` and `devm uninstall`; last 30 lines are printed automatically on failure |
