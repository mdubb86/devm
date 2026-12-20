# devm e2e tests

Python + pexpect + pytest harness for devm end-to-end tests.

## Run

First bootstrap the parallel `devm-e2e` install (idempotent-forward; prompts for Touch ID on first run):

```
just e2e-bootstrap
```

All `devm`-marker tests:

```
just e2e
```

One or more tests by name (OR-joined `-k` filter):

```
just e2e test_01_cold_start
```

`install`-marker tests (mutate the shared daemon's install state — run separately; prompts once for sudo):

```
just e2e-install
```

`recipe`-marker tests (prove a `recipes/**/*.md` recipe end to end; slow, needs the network):

```
just e2e-recipe
```

Upstream contract pins (`contract` marker: tart, iron-proxy, mutagen, macOS, OpenSSH, the Debian image; no devm daemon), and the ones that change macOS system state and need sudo (`contract_system`):

```
just e2e-contract
just e2e-contract-system
```

Offline tests of the harness itself (`selftest` marker; no VM, no daemon, no sudo):

```
just e2e-selftest
```

List discovered tests:

```
just e2e-list
```

Manual cleanup of leftovers from a hard-killed prior run:

```
just e2e-clean
```

## Layout

- `pyproject.toml` — uv project, deps, pytest config.
- `conftest.py` — shared fixtures (workspace, devm, sandbox_name, tart_sandbox, inspector_vm).
- `helpers/` — Python modules wrapping devm / tart / iron-proxy / pexpect.
- `scripts/run.sh` — bash wrapper that owns the registry file + signal escalation + pytest invocation.
- `test_NN_*.py` — devm-driver scenarios (one file per scenario).
- `test_*contract*.py` — upstream contract pins (no devm): tart, iron-proxy, mutagen, macOS, OpenSSH, loopback, the Debian image.
- `tests/` — offline selftests of the harness (no tart, no devm).

## Conventions

- Each test gets a unique sandbox name + workspace. Fixtures register these before creating; cleanup happens on test end (or via the bash wrapper sweep if pytest is hard-killed).
- Set `@pytest.mark.timeout(N)` based on observed time: run the new test once with the default 120s ceiling, see how long it takes, set `N = observed + ~50%`. Operation-level timeouts already live in the helpers.
- Use `Shell.run_check(cmd, expect_zero=True)` for in-VM assertions — it uses an `echo "TAG=$?"` pattern internally to dodge command-echo desync.
- Tests run against the bootstrapped, launchd-managed `devm-e2e` install (`just e2e-bootstrap`), coexisting with any real prod `devm` install on the same Mac (see `internal/identity` for the split: separate plists, runtime dir, DNS port, TLD, and lo0 pool range).
