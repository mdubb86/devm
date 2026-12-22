package config

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/mdubb86/devm/internal/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644)
	assert.NoError(t, err)
}

// A key removed from a repos: or volumes: entry is refused, through the
// whole load, with what replaced it.
func TestLoad_RemovedNestedKeySaysWhatReplacedIt(t *testing.T) {
	for yaml, want := range map[string]string{
		"repos:\n  app:\n    url: https://example.com/app.git\n    primary: true\n    ignore: [node_modules]\n": "`repos.<name>.ignore` was removed",
		"repos:\n  app:\n    url: https://example.com/app.git\n    primary: true\n    volume: true\n":           "`repos.<name>.volume` was removed",
		"volumes:\n  data:\n    path: /var/lib/data\n    label: data\n":                                         "`volumes.<name>.label` was removed",
		"volumes:\n  data:\n    path: /var/lib/data\n    ignore: [tmp]\n":                                       "`volumes.<name>.ignore` was removed",
	} {
		dir := t.TempDir()
		writeFile(t, dir, "devm.yaml", "project:\n  name: test\n"+yaml)
		_, err := Load(dir)
		require.Error(t, err, yaml)
		assert.Contains(t, err.Error(), want, yaml)
	}
}

func TestLoadBaseOnly(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "devm.yaml", `
project:
  name: test
services:
  webapp:
    port: 3000
    hostname: test.test
`)

	cfg, err := Load(dir)
	assert.NoError(t, err)
	assert.Equal(t, "test", cfg.Project.Name)
	assert.Equal(t, 3000, cfg.Services.Entries["webapp"].Port)
}

// Reproduces a real bug hit during a shelfmates cold-start:
//
//	scripts:
//	  install-gsd-core:
//	    - cd "$WORKSPACE" && npx ...
//
//	provisioning fails with:
//	  bash: line 1: cd: /Users/michael/workspace/shelfmates:
//	                    No such file or directory
//
// The `cd "$WORKSPACE"` line runs INSIDE THE GUEST. The guest resolves
// $WORKSPACE from its shell env, which is populated from /etc/environment
// (see internal/render/etc_environment.go), which is emitted from
// cfg.Env["WORKSPACE"]. Load must set that env value to a path the guest
// can chdir into — the guest workspace lives at
// `/home/devm/<primary-label>`, NOT the Mac cwd (the Mac project
// folder is not shared into the guest at its Mac path).
//
// Test uses an explicit `label:` on the primary so the expected guest
// path is known ahead of time (the URL-omitted-primary default label is
// filepath.Base(macCwd), a tempdir name that would be awkward to spell
// here).
func TestLoad_WorkspaceEnvIsPrimaryRepoGuestPath(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "devm.yaml", `
project:
  name: test
repos:
  main:
    label: work
    secret: gh_token
env:
  CLAUDE_CONFIG_DIR: $WORKSPACE/.claude
`)

	cfg, err := Load(dir)
	require.NoError(t, err)
	assert.Equal(t, "/home/devm/work", cfg.Env["WORKSPACE"].Literal,
		"WORKSPACE must resolve to the primary repo's GUEST path — /home/devm/<label> — not the Mac cwd")
	assert.Equal(t, "/home/devm/work/.claude", cfg.Env["CLAUDE_CONFIG_DIR"].Literal,
		"$WORKSPACE-composed values inherit the same guest-path substitution")
	assert.Equal(t, "guest", cfg.Env["DEVM_SIDE"].Literal,
		"DEVM_SIDE must be injected by Load via ResolveEnv")
}

// Utility VMs with no `repos:` still need a valid WORKSPACE — scripts
// may reference $WORKSPACE without any repo declared. Fall back to
// /home/devm so `cd "$WORKSPACE"` lands somewhere sane.
func TestLoad_WorkspaceEnvFallsBackToHomeWhenNoRepos(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "devm.yaml", `
project:
  name: test
env:
  CACHE_DIR: $WORKSPACE/.cache
`)

	cfg, err := Load(dir)
	require.NoError(t, err)
	assert.Equal(t, "/home/devm", cfg.Env["WORKSPACE"].Literal,
		"WORKSPACE must fall back to /home/devm when no repos are declared")
	assert.Equal(t, "/home/devm/.cache", cfg.Env["CACHE_DIR"].Literal)
}

// TestLoad_SnapshotsHooksEnumerate pins the end-to-end validation
// chain for the snapshots feature: devm.yaml declares an entry, the
// companion devm.sh declares the backup_<name> / restore_<name> hooks
// the snapshots spec mandates, and config.Load walks both — scriptfile
// parsing enumerates the underscored names (now permitted by
// FunctionNameRE), schema.validateSnapshots sees them in the function
// set, and Config.Snapshots surfaces the entry unchanged. This test
// stays green as long as "underscored hooks declared in devm.sh are
// what the yaml block refers to" stays true.
func TestLoad_SnapshotsHooksEnumerate(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "devm.yaml", `
project:
  name: test
snapshots:
  pg:
    on_stop: false
`)
	writeFile(t, dir, "devm.sh", `
backup_pg() { echo backing-up; }
restore_pg() { cat > /dev/null; }
`)

	cfg, err := Load(dir)
	require.NoError(t, err)
	require.Contains(t, cfg.Snapshots.Entries, "pg")
	assert.Equal(t, []string{"pg"}, cfg.Snapshots.Order)
	assert.Contains(t, cfg.Functions, "backup_pg")
	assert.Contains(t, cfg.Functions, "restore_pg")
}

func TestLoadReportsReservedEnvKeyError(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "devm.yaml", `
project:
  name: test
env:
  WORKSPACE: /tmp/sneaky
`)

	_, err := Load(dir)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "WORKSPACE")
	assert.Contains(t, err.Error(), "reserved")
}

func TestLoad_RejectsLegacyHostnameApex_InBase(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "devm.yaml", `
project:
  name: foo
  hostname_apex: foo.local
`)

	_, err := Load(dir)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unknown field")
	assert.Contains(t, err.Error(), "hostname_apex")
	assert.Contains(t, err.Error(), "devm.yaml",
		"error should identify which file is offending")
}

func TestLoad_RejectsUnknownProjectKey_InOverride(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "devm.yaml", `
project:
  name: foo
`)
	writeFile(t, dir, "devm.me.yaml", `
project:
  hostname_apex: foo.local
`)

	_, err := Load(dir)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unknown field")
	assert.Contains(t, err.Error(), "hostname_apex")
	assert.Contains(t, err.Error(), "devm.me.yaml",
		"error should identify the override file as offending")
}

func TestLoad_RejectsUnknownTopLevelField_InBase(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "devm.yaml", `
project:
  name: foo
volumez:
  /data: 1G
`)

	_, err := Load(dir)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), `unknown field`)
	assert.Contains(t, err.Error(), `volumez`)
	assert.Contains(t, err.Error(), `devm.yaml`,
		"error should identify which file is offending")
}

func TestLoad_RejectsUnknownTopLevelField_InOverride(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "devm.yaml", `
project:
  name: foo
`)
	writeFile(t, dir, "devm.me.yaml", `
volumez:
  /data: 1G
`)

	_, err := Load(dir)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), `unknown field`)
	assert.Contains(t, err.Error(), `devm.me.yaml`)
}

// TestLoad_RejectsUnknownNestedField pins that yaml.v3's KnownFields(true)
// catches typos and removed fields ANYWHERE in the document, not just at
// the top level. Common examples: nested service field typos, a
// reintroduced-then-removed key, an unfamiliar block someone copied from
// a docs example.
func TestLoad_RejectsUnknownNestedField(t *testing.T) {
	cases := []struct {
		name, yaml, wantIn string
	}{
		{
			name: "unknown service field",
			yaml: `
project:
  name: foo
services:
  api:
    exec: ["/bin/true"]
    replicaz: 3
`,
			wantIn: "replicaz",
		},
		{
			name: "unknown network field",
			yaml: `
project:
  name: foo
network:
  allowlist:
    - example.com
`,
			wantIn: "allowlist",
		},
		{
			name: "typo inside project",
			yaml: `
project:
  name: foo
  proxxy: on
`,
			wantIn: "proxxy",
		},
		{
			// project.proxy was removed (F13): a devm.yaml still
			// carrying it must fail loud via the same unknown-field
			// path as any other removed/typo'd key, not silently no-op.
			name: "removed project.proxy field",
			yaml: `
project:
  name: foo
  proxy: caddy
`,
			wantIn: "proxy",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, dir, "devm.yaml", tc.yaml)
			_, err := Load(dir)
			require.Error(t, err, "expected unknown-field rejection")
			assert.Contains(t, err.Error(), tc.wantIn,
				"error should name the offending key: %s", err)
		})
	}
}

func TestLoadMissingConfigIsErrNoConfig(t *testing.T) {
	_, err := Load(t.TempDir())
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrNoConfig)
}

func TestLoadInvalidConfigIsNotErrNoConfig(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "devm.yaml", `
project:
  name: test
  vm_name: legacy
`)

	_, err := Load(dir)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrNoConfig,
		"an invalid devm.yaml must not be mistaken for a missing one")
}

func TestLoadStrictFailsOnMissingRequiredField(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "devm.yaml", `
project:
  # missing name
`)

	_, err := Load(dir)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "name")
}

func TestLoad_ReposMap(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "devm.yaml", `
project:
  name: test
repos:
  main:
    secret: github
    primary: true
`)

	cfg, err := Load(dir)
	require.NoError(t, err)
	require.Contains(t, cfg.Repos, "main")
	assert.Equal(t, "github", cfg.Repos["main"].Secret)
}

func TestLoad_RejectsLegacyTopLevelRepo(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "devm.yaml", `
project:
  name: test
repo:
  secret: github
`)

	_, err := Load(dir)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unknown field")
	assert.Contains(t, err.Error(), "repo")
}

func TestLoad_RejectsMappingShapeCommands(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "devm.yaml", `
project:
  name: test
repos:
  main:
    secret: gh
    commands:
      install:
        exec: pnpm install
`)
	_, err := Load(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "!!map")
}

func TestLoad_RepoCommandsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "devm.yaml", `
project:
  name: test
repos:
  main:
    secret: gh
    commands:
      - install
      - lint
`)
	writeFile(t, dir, "devm.sh", `
install() { true; }
lint() { true; }
`)
	cfg, err := Load(dir)
	require.NoError(t, err)
	require.Contains(t, cfg.Repos, "main")
	assert.Equal(t, []string{"install", "lint"}, cfg.Repos["main"].Commands)
}

func TestReadProjectName_ReturnsProjectName(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"),
		[]byte("project:\n  name: shelfmates\n"), 0o644))
	name, err := ReadProjectName(dir)
	require.NoError(t, err)
	require.Equal(t, "shelfmates", name)
}

func TestReadProjectName_MissingFile(t *testing.T) {
	dir := t.TempDir()
	_, err := ReadProjectName(dir)
	require.ErrorIs(t, err, ErrNoConfig)
}

func TestReadProjectName_MissingProjectName(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"),
		[]byte("project:\n  # no name here\n"), 0o644))
	_, err := ReadProjectName(dir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing project.name")
}

func TestReadProjectName_ParseError(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"),
		[]byte("project: :\n"), 0o644))
	_, err := ReadProjectName(dir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "parse")
}

func TestLoad_PopulatesFunctionsFromDevmSH(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"),
		[]byte("project:\n  name: p\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.sh"),
		[]byte(`
install() { echo hi; }
run-tests() { true; }
`), 0o644))
	cfg, err := Load(dir)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"install", "run-tests"}, cfg.Functions)
}

func TestLoad_MergesDevmMeSHFunctions(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"),
		[]byte("project:\n  name: p\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.sh"),
		[]byte(`install() { true; }`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.me.sh"),
		[]byte(`install() { true; }
extra() { true; }`), 0o644))
	cfg, err := Load(dir)
	require.NoError(t, err)
	// install appears once (dedup); extra is added.
	assert.ElementsMatch(t, []string{"install", "extra"}, cfg.Functions)
}

func TestLoad_NoDevmSHYieldsEmptyFunctions(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"),
		[]byte("project:\n  name: p\n"), 0o644))
	cfg, err := Load(dir)
	require.NoError(t, err)
	assert.Empty(t, cfg.Functions)
}

func TestLoad_CronRejectsNestedShape(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "devm.yaml", `
project:
  name: test
cron:
  x:
    y: 1
`)
	_, err := Load(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot unmarshal !!map into string")
	assert.NotContains(t, err.Error(), "unknown")
}

func TestLoad_CronLoadsWithDefinedFunction(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "devm.yaml", `
project:
  name: test
cron:
  fn: "0 * * * *"
`)
	writeFile(t, dir, "devm.sh", "fn() { echo hi; }\n")
	cfg, err := Load(dir)
	require.NoError(t, err)
	assert.Equal(t, "0 * * * *", cfg.Cron["fn"])
}

func TestLoad_MeYamlCronUndefinedFunctionFails(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "devm.yaml", "project:\n  name: test\n")
	writeFile(t, dir, "devm.me.yaml", "cron:\n  ghost: \"0 * * * *\"\n")
	_, err := Load(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cron.ghost:")
}

func TestReadProjectName_AppliesDevmMeOverride(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"),
		[]byte("project:\n  name: shelfmates\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.me.yaml"),
		[]byte("project:\n  name: shelfmates-mine\n"), 0o644))
	name, err := ReadProjectName(dir)
	require.NoError(t, err)
	require.Equal(t, "shelfmates-mine", name)
}

func TestReadProjectName_IgnoresFieldsOutsideProjectName(t *testing.T) {
	dir := t.TempDir()
	// docker: true no longer decodes into the schema; the name is still
	// readable so stop/teardown can act on the project.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"),
		[]byte("project:\n  name: p\ndocker: true\ninstall: [x]\n"), 0o644))
	_, loadErr := Load(dir)
	require.Error(t, loadErr)
	name, err := ReadProjectName(dir)
	require.NoError(t, err)
	require.Equal(t, "p", name)
}

func TestReadProjectName_EmptyOverride(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"),
		[]byte("project:\n  name: p\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.me.yaml"),
		[]byte("project:\n  name: \"\"\n"), 0o644))
	_, err := ReadProjectName(dir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "devm.me.yaml")
}

// TestReadProjectName_AgreesWithLoad locks the two readers of the
// project name together: for any config Load accepts, ReadProjectName
// must return the same name, or stop/teardown on an invalid config
// would act on a different VM than start created.
func TestReadProjectName_AgreesWithLoad(t *testing.T) {
	cases := map[string]map[string]string{
		"base only": {"devm.yaml": "project:\n  name: base\n"},
		"me override": {
			"devm.yaml":    "project:\n  name: base\n",
			"devm.me.yaml": "project:\n  name: mine\n",
		},
		"me without project": {
			"devm.yaml":    "project:\n  name: base\n",
			"devm.me.yaml": "env:\n  FOO: bar\n",
		},
	}
	for label, files := range cases {
		t.Run(label, func(t *testing.T) {
			dir := t.TempDir()
			for f, body := range files {
				require.NoError(t, os.WriteFile(filepath.Join(dir, f), []byte(body), 0o644))
			}
			cfg, err := Load(dir)
			require.NoError(t, err)
			name, err := ReadProjectName(dir)
			require.NoError(t, err)
			require.Equal(t, cfg.Project.Name, name)
		})
	}
}

// TestReadProjectName_RejectsUnsafeNames pins that the name stop and
// teardown act on is checked by the same rules Load applies, even when
// the rest of the config is not: teardown removes paths built from it.
func TestReadProjectName_RejectsUnsafeNames(t *testing.T) {
	for _, tc := range []struct{ file, name, want string }{
		{"devm.yaml", "../escape", "not allowed"},
		{"devm.yaml", "a b", "whitespace"},
		{"devm.yaml", "secrets", "devm-internal storage dir"},
		{"devm.me.yaml", "../escape", "not allowed"},
	} {
		t.Run(tc.file+"/"+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			base := "project:\n  name: ok\n"
			if tc.file == "devm.yaml" {
				base = fmt.Sprintf("project:\n  name: %q\n", tc.name)
			} else {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.me.yaml"),
					[]byte(fmt.Sprintf("project:\n  name: %q\n", tc.name)), 0o644))
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"), []byte(base), 0o644))
			_, err := ReadProjectName(dir)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// TestReadProjectName_DanglingSymlinkIsNotErrNoConfig: a devm.yaml
// that exists as a broken symlink is reported as unreadable, never as
// "no devm.yaml".
func TestReadProjectName_DanglingSymlinkIsNotErrNoConfig(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, "devm.yaml")))
	_, err := ReadProjectName(dir)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrNoConfig)
	assert.Contains(t, err.Error(), "devm.yaml")
}

// TestLoad_DanglingSymlinksAreErrors: each config file devm reads is
// absent only when no entry exists; a broken symlink is an error, never
// "no devm.yaml" and never a silently skipped optional file.
func TestLoad_DanglingSymlinksAreErrors(t *testing.T) {
	for _, name := range []string{"devm.yaml", "devm.me.yaml", "devm.sh", "devm.me.sh"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if name != "devm.yaml" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"), []byte("project:\n  name: p\n"), 0o644))
			}
			require.NoError(t, os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, name)))
			_, err := Load(dir)
			require.Error(t, err)
			assert.NotErrorIs(t, err, ErrNoConfig)
			assert.Contains(t, err.Error(), name)
		})
	}
}

func TestReadProjectName_DanglingOverrideIsError(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"), []byte("project:\n  name: p\n"), 0o644))
	require.NoError(t, os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, "devm.me.yaml")))
	_, err := ReadProjectName(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "devm.me.yaml")
}

func TestReadOptional(t *testing.T) {
	dir := t.TempDir()
	_, present, err := ReadOptional(filepath.Join(dir, "absent"))
	require.NoError(t, err)
	assert.False(t, present)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644))
	body, present, err := ReadOptional(filepath.Join(dir, "f"))
	require.NoError(t, err)
	assert.True(t, present)
	assert.Equal(t, "x", string(body))

	require.NoError(t, os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, "dangling")))
	_, _, err = ReadOptional(filepath.Join(dir, "dangling"))
	require.Error(t, err, "a present but unreadable file is an error, not absent")
}

// Parse decodes the bytes it is given, never the files in dir: the
// daemon parses the approved copies of a project's config files while
// the working copies on disk may say something else.
func TestParse_UsesGivenBytesNotFilesOnDisk(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "devm.yaml", "project:\n  name: on-disk\n")
	writeFile(t, dir, "devm.sh", "disk_only() { true; }\n")

	given := schema.ConfigFiles{
		DevmYAML: []byte("project:\n  name: given\nenv:\n  FOO: given\n"),
		MeYAML:   []byte("env:\n  BAR: me\n"),
		DevmSH:   []byte("install() { true; }\n"),
		DevmMeSH: []byte("extra() { true; }\n"),
	}
	cfg, err := Parse(dir, given)
	require.NoError(t, err)
	assert.Equal(t, "given", cfg.Project.Name)
	assert.Equal(t, "given", cfg.Env["FOO"].Literal)
	assert.Equal(t, "me", cfg.Env["BAR"].Literal)
	assert.ElementsMatch(t, []string{"install", "extra"}, cfg.Functions)
	// The config carries the bytes it was parsed from: what devm ships
	// of devm.sh and devm.me.sh, and a template sourced from one of the
	// four, come from these.
	assert.Equal(t, given, cfg.Files)
}

func TestReadFiles_AbsentOptionalFilesAreNil(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "devm.yaml", "project:\n  name: p\n")
	writeFile(t, dir, "devm.sh", "")

	f, err := ReadFiles(dir)
	require.NoError(t, err)
	assert.Equal(t, []byte("project:\n  name: p\n"), f.DevmYAML)
	assert.Nil(t, f.MeYAML)
	assert.NotNil(t, f.DevmSH, "an empty devm.sh is present, not absent")
	assert.Nil(t, f.DevmMeSH)

	_, err = ReadFiles(t.TempDir())
	assert.ErrorIs(t, err, ErrNoConfig)
}

// A config file that is a live symlink is refused, never read through:
// it could point devm at any file the user can read.
func TestReadOptional_RefusesAnythingButARegularFile(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte("API_KEY=secret\n"), 0o600))
	require.NoError(t, os.Symlink(".env", filepath.Join(dir, "link")))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "dir"), 0o755))
	require.NoError(t, syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600))

	for name, kind := range map[string]string{"link": "is a symlink", "dir": "is a directory", "fifo": "is not a regular file"} {
		t.Run(name, func(t *testing.T) {
			body, present, err := ReadOptional(filepath.Join(dir, name))
			var nr *NotRegularFileError
			require.ErrorAs(t, err, &nr)
			assert.Contains(t, err.Error(), kind)
			assert.False(t, present)
			assert.Nil(t, body)
		})
	}
}

func TestLoad_RefusesASymlinkedConfigFile(t *testing.T) {
	for _, name := range []string{"devm.yaml", "devm.me.yaml", "devm.sh", "devm.me.sh"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "real"), []byte("project:\n  name: p\n"), 0o644))
			if name != "devm.yaml" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"), []byte("project:\n  name: p\n"), 0o644))
			}
			require.NoError(t, os.Symlink("real", filepath.Join(dir, name)))
			_, err := ReadFiles(dir)
			var nr *NotRegularFileError
			require.ErrorAs(t, err, &nr)
			assert.Contains(t, err.Error(), name)
		})
	}
}

// A config file over the cap is refused, like a non-regular one; one at
// the cap is read.
func TestReadOptional_RefusesAFileOverTheCap(t *testing.T) {
	dir := t.TempDir()
	at := filepath.Join(dir, "at")
	require.NoError(t, os.WriteFile(at, make([]byte, MaxConfigFileBytes), 0o644))
	body, present, err := ReadOptional(at)
	require.NoError(t, err)
	assert.True(t, present)
	assert.Len(t, body, MaxConfigFileBytes)

	over := filepath.Join(dir, "over")
	require.NoError(t, os.WriteFile(over, make([]byte, MaxConfigFileBytes+1), 0o644))
	_, _, err = ReadOptional(over)
	var tooLarge *ConfigFileTooLargeError
	require.ErrorAs(t, err, &tooLarge)
	assert.ErrorIs(t, err, ErrRefusedConfigFile)
}

func TestNotRegularFileError_IsARefusal(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Symlink("x", filepath.Join(dir, "l")))
	_, _, err := ReadOptional(filepath.Join(dir, "l"))
	assert.ErrorIs(t, err, ErrRefusedConfigFile)
}
