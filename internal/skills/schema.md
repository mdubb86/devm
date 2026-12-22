---
name: schema
description: devm.yaml schema reference — every top-level field, type, and bucket semantics.
---

# devm.yaml schema reference

## Top-level fields

| Field | Type | Bucket | Purpose |
|---|---|---|---|
| `project` | object | recreate | Project identity (required). |
| `base_image` | object | recreate | Accepted for YAML compatibility; has no active fields. |
| `docker` | object | varies | Installs Docker in the VM and makes container egress trust iron-proxy transparently. `enabled` is a required bool when the block is present; `buildCache` optionally sizes the BuildKit cache volume as a `"6G"`-style absolute size or a `"15%"`-style fraction of disk. Omit the block entirely to disable docker. `docker.enabled` is **recreate**; `docker.buildCache` is **restart**. |
| `network` | object | live | Iron-proxy outbound allowlist. |
| `env` | map[string]EnvValue | live | Project-wide environment variables forwarded to all services. |
| `services` | map[string]Service | varies | Named service definitions; bucket depends on which sub-field changes (see Services section). |
| `packages` | []string | live | Apt packages. A running VM converges under the project's current `network.allow` — the Debian mirrors need to be reachable; a stopped VM converges during the next boot's provisioning window. |
| `volumes` | map[string]Volume | restart | Per-project named persistent stores, each its own disk image. Key = volume name; value is either a bare guest path string or a `{path, size}` mapping. See the `volumes` section below. |
| `repos` | map[string]RepoConfig | restart | The project's git repos, each cloned into its own disk image, keyed by name. Exactly one entry is the primary workspace repo. Optional — omit for utility VMs with no repo. See the `repos` section below. |
| `path` | []string | live | Directories prepended to `$PATH` inside the VM. |
| `disk` | string | recreate | Override the guest's virtual disk size in GB (e.g. `"64GB"`). Defaults to 32 (baked into devm-base). tart's disk resize is grow-only, so values below 32 GB are rejected. |
| `memory` | string | restart | Override the VM's RAM, e.g. `"8G"`, `"16G"`. Unset is devm's default: 4096 MB, the same for every VM. Requires a G/GB suffix; the magnitude must be a positive integer. Removing it resets the VM to the default on the next restart. Not overridable in `devm.me.yaml`. |
| `cpu` | int | restart | Override the VM's virtual CPU count. Unset is devm's default: 4 CPUs, the same for every VM. Must be a positive integer. Removing it resets the VM to the default on the next restart. Not overridable in `devm.me.yaml`. |
| `swap` | string | restart | Override the guest's swap size as an absolute (`"16G"`) or a percent of RAM (`"30%"`). Unset defaults to 50% of RAM. Validated at load time via the shared size/percent parser. |
| `snapshots` | map[string]Snapshot | restart | Declared hook-driven captures of in-guest data to compressed Mac-side archives. Each entry pairs with `backup_<name>` / `restore_<name>` functions in `devm.sh`. Adding, removing, or changing an entry is a restart change, applied by `devm reconcile` on approval. See the `snapshots` section below. |
| `cron` | map[string]string | live | Scheduled runs of `devm.sh` functions: key is the function name, value is a five-field cron expression. Entries merge with `devm.me.yaml` per key. Changes apply on `devm reconcile`. See the `cron` section below. |
| `guest` | object | live | Gates the requests the guest's `devm` may send to the daemon. Sub-field `passthrough` is a boolean defaulting to `true`; set to `false` to refuse guest passthrough requests with 403. A change takes effect once approved and applied by `devm reconcile` or `devm start`. Project-wide by design — not overridable in `devm.me.yaml`. |
| `mac_services` | []{name, port} | live | Mac loopback ports this VM may reach. Guest URL: `<name>.host.test:<port>`. Each `name` is a DNS label (used in the URL only); `port` is the authorization. Reserved ports 53/80/123/443 are refused at load. `host.test` is a reserved zone — no route hostname may fall under it. Project-wide trust; not overridable in `devm.me.yaml`. |
| `peer_services` | []{project} | live | Cooperating devm projects this VM may reach by their native hostnames (`*.<project>.test`). Grants reach to every hostname the peer project declares. The peer's own TLS cert is presented (both VMs trust the guest CA). Unknown or self peers are refused at load. Project-wide trust; not overridable in `devm.me.yaml`. |
| `ssh` | []string | recreate | Mac ssh config aliases the guest may reach through a per-project SSH jump. Each alias is resolved via `ssh -G` on the Mac at apply time; `ProxyJump` chains are rejected (no multi-hop in v1). The guest's ssh client config ships with one `Host <alias>` block per entry and `PreferredAuthentications publickey` on every target. |

---

## `guest`

Gates what the in-VM `devm` binary may ask the daemon to do:

- **`passthrough`**: the guest's `devm passthrough <duration> --reason "..."` submits a request for a passthrough egress window awaiting Mac-side approval. Defaults `true`. Set to `false` and the daemon refuses with 403. Mac-side `devm passthrough open` is not affected — the host is always in control of its own egress.
- The daemon checks the gate against the config applied to the VM (while a start is provisioning, the config it is applying), never the working-copy `devm.yaml`. A change takes effect after `devm approve` and then `devm reconcile` (or `devm start`); approving alone changes nothing.
- The gate fails closed: if the daemon has no readable applied config for the project, guest passthrough requests are refused with 403 and the reason.

Example:

```yaml
guest:
  passthrough: false    # the guest cannot ask for open-egress windows
```

---

## `project`

Required. Identifies the project.

| Field | Type | Required | Purpose |
|---|---|---|---|
| `name` | string | yes | Project name. Serves as both the devm-owned identity namespace (secrets, routes, state, iron-proxy, ssh keys) and the literal Tart VM instance name. At most 63 characters of letters, digits and `-`, starting and ending with a letter or digit (it is the VM's name and the project's hostname, so it is a DNS label). Fixed for the folder once it is approved or started there; renaming takes `devm teardown` first (see `devm skills get lifecycle`). |

Validation: `name` is required.

Changing any `project` field is in the **recreate** bucket — the VM must be deleted and recreated from scratch.

---

## `network`

Controls outbound access enforced by iron-proxy (bucket: **live**).

| Field | Type | Purpose |
|---|---|---|
| `allow` | []AllowEntry | Hostnames the VM is permitted to reach, matched by SNI for TLS connections or HTTP Host header for plain HTTP. Each entry is a bare host scalar or a `{host, secrets}` mapping. |

On a running VM, `devm reconcile` applies `allow` changes automatically by regenerating iron-proxy's config and respawning it — no VM restart, no prompt. On a stopped VM, changes take effect at the next `devm start` cold start.

Each allow entry accepts two forms:

- **Bare scalar** — just the hostname string: `- api.example.com`
- **Mapping** — `{host, secrets}`: names a host and lists which `!secret` values iron-proxy may inject on requests to that host only. Secrets not named in any allow entry are omitted from iron-proxy config and never injected.

Bare `*` is the wildcard sentinel: it matches any destination host, permitting unrestricted outbound access through iron-proxy.

A host may carry a path pattern: everything from the first `/` scopes reachability to matching request paths. A pattern ending `/*` matches the whole subtree; anything else must match exactly. Query strings never participate in matching — drop them. Secrets on a path-scoped entry still inject host-wide.

```yaml
network:
  allow:
    - api.example.com                        # bare scalar — whole host
    - cdn.example.com/dl/v2/*                # only this path subtree
    - host: api.other.com
      secrets: [my_api_key]                  # inject my_api_key only to this host
    - "*"                                    # wildcard — any host
```

---

## `env`

`map[string]EnvValue` — bucket: **live**.

Project-wide environment variables injected into all services. Values are literal strings or `!secret` references resolved from the on-disk secret store:

```yaml
env:
  RAILS_ENV: development
  API_KEY: !secret my-api-key
```

Reserved keys (devm-injected; cannot be overridden): `WORKSPACE`, `DEVM_SIDE` (= `guest` inside the VM, = `host` under `devm run`).

Substitution rules in values:
- `$WORKSPACE` (or `${WORKSPACE}`) expands to the primary repo's GUEST path (`/home/devm/<primary-label>`), or `/home/devm` when no repos are declared. Substitution happens at load time on the Mac; the expanded value lands in `/etc/environment` inside the guest, so `$WORKSPACE` in scripts resolves the same way at guest-shell run time.
- `$$` → literal `$`.
- Any other `$VAR` reference is an error.

Per-service `env` entries win over top-level `env` on key collision.

Note: `devm reconcile` detects env changes via per-service `env` entries only. A change to top-level `env` with no corresponding per-service change produces no diff output; it takes effect on the next `devm start` cold start.

---

## `path`

`[]string` — bucket: **live**.

Directories prepended to `$PATH` inside the VM. Changes take effect in new interactive shells and newly-started services; running processes keep their current `$PATH`.

Final `$PATH` shape inside the VM:

```
<path[0]>:<path[1]>:...:/opt/devm/scripts:$PATH
```

Rules:
- Entries must be absolute (start with `/` or `$WORKSPACE`).
- `$WORKSPACE` expands to the primary repo's guest path (`/home/devm/<primary-label>`, or `/home/devm` when no repos are declared). See the `env` section for the full substitution rules. `$$` → literal `$`.
- Empty entries and `~` expansion are rejected.

---

## `devm.sh`

Not a `devm.yaml` field — a sibling file at the project root. `devm.sh` is
a bash function library: every top-level `name() { ... }` (or `function
name { ... }`) declaration becomes a callable function, named
`[a-z][a-z0-9-]*` (kebab-case, starting with a letter).

Two function names are magic, called automatically by the provisioner:

- **`install()`** — runs once, on first boot only (gated by
  `/var/lib/devm/provisioned`, same as before). Use for one-time setup:
  `sudo apt-get install -y <pkg>`, toolchain downloads, anything that
  shouldn't repeat on every boot.
- **`startup()`** — runs on every boot that opens the provisioning
  window (first boot, or any service declares `templates:`), before the
  allowlist restricts egress. Use for per-boot setup that needs
  unrestricted network (fetch/refresh something, warm a cache).

Both run as the guest `devm` user under `passthrough` authority mode
(iron-proxy in the path, MITM'd and audited, but not allowlist-gated
yet), with NOPASSWD sudo available. A failing `install()` or `startup()`
aborts provisioning: `devm.target` never starts, no access is granted,
and the VM is torn down.

Every other function name is only called where something references it:

- `repos.<name>.commands` — function names runnable against that repo
  via `devm run <name>` from the guest shell.
- `services.<name>.exec` (string form) — the function backing that
  service's process; devm renders a wrapper unit that invokes it.
- `cron.<name>` — the function that runs on that schedule.
- from inside `devm.sh` itself — functions can call each other like any
  bash script.

`devm.me.sh` is a per-machine override: same shape, sourced after
`devm.sh` so its definitions win on name collision (last-source-wins),
same pairing as `devm.me.yaml`.

An approved edit to either file, or deleting `devm.me.sh`, is a **live**
change: `devm reconcile` copies the approved files to the running VM,
where the snapshot hooks read them. It does not re-run `install()` or
`startup()`; see `devm skills get lifecycle` for when those run.

---

## `packages`

`[]string` — bucket: **live**.

Apt package names installed via `apt-get install -y`. Adding or removing entries converges without a teardown: on a running VM, the daemon runs the apt diff under the project's current `network.allow` — no allowlist widening or restoring. Add `deb.debian.org` and `security.debian.org` (plus `download.docker.com` when `docker.enabled: true`) to `network.allow`, or open a `devm passthrough open` window and re-run, if the diff 403s (`devm denials` shows the blocked mirrors). On a stopped VM, the same diff converges during the next boot's provisioning window, which runs under open egress regardless. Reordering the list is a no-op — only membership changes trigger a converge.

```yaml
packages:
  - postgresql-client
  - redis-tools
```

Note: if `packages` is empty, `apt-get update` is skipped entirely during provisioning.

---

## `services`

`map[string]Service` — bucket varies by sub-field.

Named service definitions. Each key is the service name and its systemd unit name; names starting with `devm-` or `gdevm-` are reserved and refused at load.

| Field | Type | Bucket | Purpose |
|---|---|---|---|
| `port` | int or "IP:PORT" | live | VM-side listen port. String form (`"0.0.0.0:8080"`) is parsed for a bind IP, but that IP is silently ignored: every service's host-side listener binds on the project's allocated `127.42.0.N` address (its own loopback IP, one per project). For LAN reachability of a service's hostname, use `expose_host: true` (below) — that opts the hostname into devm's shared LAN dispatcher on `0.0.0.0:42000`, which is the correct mechanism. |
| `hostname` | string | live | Hostname this service answers to, dispatched by the daemon's ProxyServer (from the Mac) and its guest-origin listener (from inside the VM). Must end in `.test`. May be a single-label TLS-style wildcard (`*.pieces.test`), matching exactly one consumed label; cross-project overlaps are rejected at `route apply`. See routing skill for details. |
| `direct` | bool | live | Treat this service as raw TCP end-to-end instead of HTTP-fronted: skips the daemon's ProxyServer hostname dispatch and its guest-origin listener. DNS still answers `hostname` with the project's `127.42.0.N` on the Mac (and `127.0.0.1` inside the VM), and the client connects directly — every service with `hostname` + `port` is exposed on softnet regardless of `direct`; this flag only controls how it's fronted. Use for non-HTTP protocols (Postgres, gRPC) a reverse proxy can't front. Requires `hostname`. Default `false`. |
| `expose_host` | bool | live | Opt this service's `hostname` into devm's shared LAN dispatcher (host `0.0.0.0:42000`), so other devices on the LAN can reach it by hostname. Requires `hostname`. Independent of `direct`. Default `false`. |
| `env` | map[string]EnvValue | live | Per-service environment variables (same `!secret` syntax as top-level `env`). |
| `templates` | []Template | live | Files rendered from source scripts and written into the VM. Each has `source` (project-relative path), `output` (absolute path in VM), and optional `sudo` (default `false`; set `true` when `output` is under a root-owned dir like `/etc` so the installer escalates and the resulting file lands root-owned). A `source` that is `devm.yaml`, `devm.me.yaml`, `devm.sh` or `devm.me.sh` renders from the approved copy; one with those names in a subfolder is refused. A template may not call itself. |
| `exec` | string or []string | live | The service's process. A single string names a `devm.sh`/`devm.me.sh` function to run (devm renders a wrapper unit that invokes it); a list is a literal argv (command + arguments) run directly. |
| `workdir` | string | live | Working directory for the service process. |
| `restart` | string | live | Restart policy: `no`, `on-failure`, or `always`. |
| `after` | []string | live | Service names this service waits for at start (ordering only). |
| `user` | string | live | Unix user to run the service as. |
| `systemd` | string | live | Name of an existing systemd unit to manage. Mutually exclusive with `exec`, `restart`, `after`, `workdir`, and `user`. |

Validation rules:
- A service must define at least one of `port`, `exec`, or `systemd`.
- `hostname` must end in `.test`.
- `direct: true` requires a `hostname`.
- `expose_host: true` requires a `hostname`.
- Port values must be in range 1–65535; no two services may share a port or a hostname.
- Template `source` must be project-relative (no `../` traversal); `output` must be absolute.
- Template `sudo` defaults to `false` (installer runs as the guest user, file lands owned by that user). Set `true` for outputs under `/etc`, `/usr`, `/var` where the guest user cannot write; the installer then uses `sudo install -o root -g root` and the file lands root-owned.

---

## `volumes`

Per-project named persistent stores. State that outlives `devm teardown` — Postgres data, browser caches, credential caches, anything a user rebuilds by hand today because it dies with the VM.

```yaml
volumes:
  postgres-data: /var/lib/postgresql/data
  claude-cache: /home/devm/.cache/claude
  design-tokens:
    path: /home/devm/design-tokens
    size: 20G
```

- **Name** (the map key): must match `[a-z0-9][a-z0-9._-]*` and be at most 64 characters (it names the image file), and may not also be a `repos` key. Scoped to the project — different projects can reuse the same name without collision.
- **Value**: either a bare guest path string, or a mapping with `path` and `size`.
  - **`path`**: required; absolute; no `..` traversal; can't be `/home/devm` or above it, or a repo's clone (`/home/devm/<label>`) or inside one.
  - **`size`**: optional. The volume's cap in whole GiB, written `<N>G` (minimum `1G`). Defaults to `10G`. A size can be raised but never lowered: `devm reconcile` and a start refuse a `size` below the image's, and reconcile does so before it stops the VM.

Each repo and each volume is its own disk image on the Mac, under `~/Library/Application Support/devm/<projectID>/volumes/`, attached to the VM at boot and mounted at its guest path. The image is sparse: it takes only the space written to it, up to its `size`. `devm teardown` keeps the images; `devm purge` deletes them once the project is gone. The images belong to the Mac folder that made them: a folder at another path that takes the same `project.name` is refused until they are deleted (`devm purge` once the project is torn down, or `devm volume rm` for each from the old folder). A folder made again at the same path (its real path: symlinks resolved, any case), by a re-clone, a restore or a move to a new Mac, takes them over. A VM attaches at most 24 repos and volumes.

The first time a new image is set up, whatever the guest already has at its path is copied into it, so adding a volume over a path that holds data (say `/var/lib/docker` on a VM that has run) keeps that data. Later starts mount the image as it is.

Adding, removing, resizing, moving or relabeling a repo or volume is a **restart** change: `devm reconcile` stops and starts the VM to attach the new set of disks. Until then the VM keeps the disks it started with. Removing or renaming an entry leaves its image behind as an orphan, never deletes it.

Commands, run on the Mac from the project root:

- `devm volume ls` — every repo, volume and orphaned image, with its kind, guest path, size, space used and state: `attached` (the VM devm last started has it, until `devm stop`, a crash or Mac restart included), `declared` (stopped, or waiting for a restart) or `orphaned` (shown `attached until stop` while the VM still has it).
- `devm volume rm <name> [--yes]` — delete an orphaned image, after asking. A name still declared, or one the VM was started with (until `devm stop`, even after a crash or a Mac restart), is refused.
- `devm volume import <name> <folder|file.tar> [--replace] [--yes]` — copy a Mac folder or tar file into a repo or volume of the running project, over ssh. The volume must be empty; `--replace` replaces what it holds, after asking. The import lands beside the contents first and moves into place only once all of it has arrived, so one cut short (Ctrl-C, a dropped connection) changes nothing, and `--replace` needs room in the volume for the old and the new data at once; a top-level `.devm-import` in the source is refused. Into a repo, the source must be a git checkout: a folder at the top of a work tree with a commit checked out, or a tar holding `.git/HEAD` at its top (as `devm volume export` writes); anything else is refused before anything changes. A folder's files arrive owned by the devm user; a tar is extracted with its owners, except into a repo, whose files and top directory are the devm user's (git checks them).
- `devm volume export <name> <file.tar>` — write a repo or volume of the running project to a tar file on the Mac, owners and modes included. A volume mounted inside it is left out.

---

## `repos`

`map[string]RepoConfig` — bucket: **restart**, like `volumes` (any change attaches a new set of disks).

Declares the project's git repos, keyed by name (the map key). Each repo is its own disk image, as a volume is (see `volumes` above, which also covers `devm volume`). At each start devm clones a repo through iron-proxy into its volume when the volume is empty; a repo with content keeps its work. Optional — omit entirely for a utility VM that runs only tools, with no repo checkout.

`origin`: a repo already there keeps the `origin` you set, except that the next start sets it to the approved `url` when `url` changed since the last start, for a repo added since the last start, and on a new or recreated sandbox.

```yaml
repos:
  main:
    secret: gh_token
    primary: true
  data:
    url: https://github.com/me/data.git
    secret: gh_token
    label: data
    size: 20G
```

| Field | Type | Required | Purpose |
|---|---|---|---|
| `url` | string | only for non-primary entries | Git clone URL. Omit only on the primary entry — its URL derives from `git remote get-url origin` in the Mac-side project directory, recorded by `devm approve`; a changed origin must be approved again, and is **live** (`devm reconcile` sets the guest checkout's `origin` and the secret's host). |
| `secret` | string | yes | Names a devm secret-store entry; iron-proxy substitutes it into the clone's `Authorization` header. |
| `label` | string | no | Names the repo's guest directory, `/home/devm/<label>`. Defaults to the bare clone name (`git@github.com:me/foo.git` → `foo`) when `url` is set, or to the Mac-side project directory's basename for the URL-omitted primary. Explicit or derived, it must be at most 255 letters, digits, `.`, `_` or `-`, starting with a letter or digit. |
| `primary` | bool | no | Marks this entry as the project's primary workspace repo. |
| `size` | string | no | The repo's cap in whole GiB, written `<N>G` (minimum `1G`). Defaults to `10G`. Can be raised, never lowered. |
| `commands` | []string | no | Function names (from `devm.sh`/`devm.me.sh`) runnable against this repo via `devm run <name>`. |

##### `commands:` (optional)

A list of function names, defined in the project's `devm.sh` (or `devm.me.sh`), runnable against this repo via `devm run <name>` from the guest. Names must match `/^[a-z][a-z0-9-]*$/`. Uniqueness is per-repo; two repos can both list a `test` function — the guest-side `devm run <name>` dispatcher picks the right one from `$PWD`.

Example:

```yaml
repos:
  main:
    secret: gh_token
    commands:
      - install
      - test
      - lint
```

**Primary determination** — exactly one of these must hold across `repos`:
- one entry sets `primary: true` explicitly, or
- exactly one entry omits `url:` (that omission implies it's primary, deriving its URL from `git remote get-url origin`).

Zero or multiple explicit `primary: true` entries, or zero or multiple `url`-omitted entries, is a validation error at load time. Non-primary entries must always declare `url:` explicitly.

**Validation**:
- **Names**: a repo name must match `[a-z0-9][a-z0-9._-]*` and be at most 64 characters, and may not also be a `volumes` key — repos and volumes share one namespace.
- **Labels**: a repo's label, explicit or derived, must match `[A-Za-z0-9][A-Za-z0-9._-]*` — one directory name under `/home/devm`. A derived label outside that asks for an explicit `label:`.
- **Guest path collisions**: two entries — repo-repo or repo-volume — with the same guest path, ignoring case, are rejected; set a different `label:` (or volume `path`) on one.
- **Reserved project names**: `project.name` may not collide with a devm-internal storage directory name (`bin`, `state`, `iron-proxy`, `ssh`, `secrets`, `ca`, `softnet-bin`, `volumes`, `recipes`) — a project's images and snapshots live under a directory named for it, and a name collision would shadow devm's internals.

---

## `snapshots`

`map[string]Snapshot` — bucket: **restart**.

Declared captures of in-guest data to compressed Mac-side archives. An entry name starts with a letter or digit and contains only letters, digits, `.`, `_` and `-`; two names that differ only in case are refused. The snapshot commands use the config applied to the VM, never the working-copy `devm.yaml`: while a `devm start` is provisioning, the config it is applying (so `install()` can restore), otherwise the one the last successful start applied. An entry is usable once the restart that applies it has started. Each entry runs in one of two mutually exclusive modes:

- **Path mode** — set `path:` to a guest-side filesystem path and devm captures the files under it directly. Optional `pre_backup_<name>` / `post_backup_<name>` / `pre_restore_<name>` / `post_restore_<name>` hooks in `devm.sh` wrap the copy.
- **Stream mode** — leave `path:` unset and devm pipes `backup_<name>`'s stdout into the archive and feeds `restore_<name>`'s stdin on the way back. Both hooks are required.

Having `path:` set AND a bare `backup_<name>` / `restore_<name>` function declared is ambiguous and rejected at load.

| Field | Type | Required | Purpose |
|---|---|---|---|
| `path` | string | no | Guest-side filesystem path for path-mode capture. Unset ⇒ stream mode. |
| `cron` | string | no | Five-field cron expression (`"0 3 * * *"`) scheduling periodic captures. Requires `keep`. |
| `keep` | int | with `cron` | Retention count; older archives beyond this count are pruned after a successful capture. Must be `> 0`. |
| `on_stop` | bool | no | Capture before `devm stop`. Default `false`. |
| `on_teardown` | bool | no | Capture before `devm teardown`. Default `false`. |
| `timeout` | map | no | Per-phase deadlines: `{ pre, step, post }`. See below. |

`timeout` sub-fields (all optional Go duration strings, e.g. `"30s"`, `"10m"`):

| Field | Default | Purpose |
|---|---|---|
| `pre` | `30s` | Deadline for the pre-hook (`pre_backup_<name>` / `pre_restore_<name>`). |
| `step` | `10m` | Deadline for the main capture / restore step (the path copy, or `backup_<name>` / `restore_<name>`). |
| `post` | `30s` | Deadline for the post-hook (`post_backup_<name>` / `post_restore_<name>`). |

Validation:
- Stream mode (`path:` unset) requires both `backup_<name>` and `restore_<name>`.
- Path mode (`path:` set) rejects bare `backup_<name>` / `restore_<name>`; use the `pre_`/`post_` wrappers.
- `cron` requires `keep`; `keep` is optional without `cron`.
- `keep` must be a positive integer.
- Each `timeout.<phase>` must parse as a Go duration string.
- Only standard five-field cron is accepted; macros like `@hourly` or `@reboot` are rejected at load.

```yaml
snapshots:
  postgres:
    cron: "0 3 * * *"
    keep: 7
    on_teardown: true
    timeout:
      step: 20m
  claude:
    path: /home/devm/.claude
    cron: "0 */4 * * *"
    keep: 7
```

Matching hooks in `devm.sh`:

```sh
backup_postgres()  { pg_dumpall -U postgres; }
restore_postgres() { psql -U postgres postgres; }

backup_buildkit()  { sudo tar c -C /var/lib/buildkit .; }
restore_buildkit() { sudo tar x -C /var/lib/buildkit; }
```

**Hook environment.** Hooks run inside the guest as the `devm` user with passwordless sudo available. Use `sudo` inside the hook body when the data you're capturing or restoring is root-owned (e.g. `/var/lib/buildkit`).

**Stream contract.** `backup_<name>` writes its payload to stdout; devm pipes that through `zstd` into the archive. `restore_<name>` reads the decompressed stream on its stdin. The hook author picks the on-wire format — `pg_dumpall` SQL, `tar`, a raw binary stream, anything else.

**Archive location.** Archives land on the Mac at `~/Library/Application Support/devm/<projectID>/snapshots/<name>/<ts>.zst` (`devm-e2e/` for the e2e identity). Retention (`keep:`) is enforced per entry after each successful capture.

**Cron scheduling.** Cron expressions are translated to a systemd `OnCalendar` timer installed in the guest. Five-field cron only; macros (`@hourly`, `@daily`, `@reboot`, …) are rejected.

**Lifecycle semantics.** On `devm stop` and `devm teardown`, entries with `on_stop: true` or `on_teardown: true` in the config applied to the sandbox (not the working copy) are captured serially in declaration order before the stop/teardown runs. Failures are collected — the remaining opted-in entries still run — and any failure aborts the stop/teardown. Pass `--skip-snapshot` on `devm stop` / `devm teardown` to skip the whole lifecycle pass.

**CLI.** `devm snapshot create|list|restore|prune|show <name>` from the Mac; the same `devm snapshot ...` from inside the guest.

---

## `cron`

`map[string]string` — bucket: **live**.

Runs `devm.sh` (or `devm.me.sh`) functions on a schedule inside the guest. Each key is a function name; each value is a five-field cron expression. `devm.me.yaml` can add entries or override one by key, like `env:`.

```yaml
cron:
  sync-devm-docs: "0 * * * *"
  prune-cache: "30 3 * * *"
```

Validation:
- The key must be a function defined in `devm.sh` or `devm.me.sh`.
- `install` and `startup` are rejected; devm already runs them.
- Only standard five-field cron is accepted; macros like `@hourly` or `@reboot` are rejected at load.

**Execution.** Each run is a systemd timer in the guest, as the `devm` user with the project's `env:` and `path:`, under the normal network allowlist, through the same wrapper as function-form services.

**Timing.** At boot, timers start only after services are up (after network enforcement). A run missed while the VM was stopped is skipped, and a run that would overlap a still-running one is skipped.

**Logs.** `journalctl -u devm-cron-<function>` in the guest.

**Applying changes.** Adding, removing, or changing an entry applies on `devm reconcile`; no restart.

---

## `base_image`

Object — bucket: **recreate**.

Accepted for YAML compatibility; has no active fields. Tart VM images are configured via the image pipeline, not per-project YAML flags. The block is an empty struct; structural equality means a devm.yaml edit cannot produce a detectable `base_image` change, so the recreate bucket entry for this field is unreachable in practice.

---

## See also

- `devm skills get devm` — `devm pop <path>` for opening a guest file on the Mac side from inside the VM.
- `devm skills get lifecycle` — how `devm reconcile` applies each bucket.

---

## Bucket glossary

**live** — Devm applies the change without stopping the VM or ending active sessions. Env, path, template, and package changes are applied directly inside the guest. Network (`allow`) and secret changes are applied by regenerating iron-proxy's config and respawning it — no VM restart, no prompt.

**restart** — VM stop + cold start, no teardown/data-loss. `devm reconcile` reports it as a distinct category from recreate and, on approval, stops and cold-starts the VM itself (see `devm skills get lifecycle`). Sits here: `memory`/`cpu`/`swap` overrides, `docker.buildCache`, `snapshots:` entries, and adding, removing or changing any `repos:` or `volumes:` entry (each is a disk attached at boot). `devm.sh`/`devm.me.sh` edits are live, not restart: reconcile copies the approved files to the VM without re-running `install()`/`startup()` — see `devm skills get lifecycle`.

**recreate** — the VM must be fully deleted and recreated. `devm reconcile` prints the pending changes and, on approval, tears the VM down and cold-starts a fresh one itself (see `devm skills get lifecycle`). Fields in this bucket are baked in at VM creation time and cannot be patched onto a running VM: `base_image`, `project` identity fields, the `docker.enabled` toggle, and `disk` size.

---

<!-- migration-note-start -->
> **Migration note:** There is no legacy-key migration layer. Any key not in the current schema — including removed ones like `project.id`, `project.vm_name`, or `network.allowed_domains` — fails to load with an `unknown field` error listing the valid keys for that block.
<!-- migration-note-end -->
