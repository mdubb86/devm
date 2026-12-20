package schema

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveEnvInjectsWorkspaceAndDevmSide(t *testing.T) {
	cfg := Config{}
	require.NoError(t, ResolveEnv(&cfg, "/Users/me/proj"))
	assert.Equal(t, "/Users/me/proj", cfg.Env["WORKSPACE"].Literal)
	assert.Equal(t, "guest", cfg.Env["DEVM_SIDE"].Literal)
}

func TestResolveEnvExpandsWorkspaceInTopLevelValues(t *testing.T) {
	cfg := Config{Env: map[string]EnvValue{"CLAUDE_CONFIG_DIR": {Literal: "$WORKSPACE/.claude"}}}
	require.NoError(t, ResolveEnv(&cfg, "/Users/me/proj"))
	assert.Equal(t, "/Users/me/proj/.claude", cfg.Env["CLAUDE_CONFIG_DIR"].Literal)
}

func TestResolveEnvExpandsBraceForm(t *testing.T) {
	cfg := Config{Env: map[string]EnvValue{"X": {Literal: "${WORKSPACE}/x"}}}
	require.NoError(t, ResolveEnv(&cfg, "/r"))
	assert.Equal(t, "/r/x", cfg.Env["X"].Literal)
}

func TestResolveEnvExpandsInPerServiceEnv(t *testing.T) {
	cfg := Config{Services: OrderedMapOf(map[string]Service{
		"caddy": {Port: 8080, Env: map[string]EnvValue{"ROOT": {Literal: "$WORKSPACE/site"}}},
	})}
	require.NoError(t, ResolveEnv(&cfg, "/r"))
	assert.Equal(t, "/r/site", cfg.Services.Entries["caddy"].Env["ROOT"].Literal)
}

func TestResolveEnvEscapeDoubleDollar(t *testing.T) {
	cfg := Config{Env: map[string]EnvValue{"X": {Literal: "price $$5"}}}
	require.NoError(t, ResolveEnv(&cfg, "/r"))
	assert.Equal(t, "price $5", cfg.Env["X"].Literal)
}

func TestResolveEnvErrorsOnUnknownVarTopLevel(t *testing.T) {
	cfg := Config{Env: map[string]EnvValue{"X": {Literal: "$HOME/x"}}}
	err := ResolveEnv(&cfg, "/r")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "env.X")
	assert.Contains(t, err.Error(), "$HOME")
}

func TestResolveEnvErrorsOnUnknownVarBraceForm(t *testing.T) {
	cfg := Config{Env: map[string]EnvValue{"X": {Literal: "${HOME}/x"}}}
	err := ResolveEnv(&cfg, "/r")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "$HOME")
}

func TestResolveEnvErrorsOnUnknownVarPerService(t *testing.T) {
	cfg := Config{Services: OrderedMapOf(map[string]Service{
		"caddy": {Port: 8080, Env: map[string]EnvValue{"X": {Literal: "$NOPE"}}},
	})}
	err := ResolveEnv(&cfg, "/r")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "services.caddy.env.X")
	assert.Contains(t, err.Error(), "$NOPE")
}

func TestResolveEnvErrorsOnReservedKeyTopLevelWorkspace(t *testing.T) {
	cfg := Config{Env: map[string]EnvValue{"WORKSPACE": {Literal: "/tmp/x"}}}
	err := ResolveEnv(&cfg, "/r")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "WORKSPACE")
	assert.Contains(t, err.Error(), "reserved")
}

func TestResolveEnvErrorsOnReservedKeyTopLevelDevmSide(t *testing.T) {
	cfg := Config{Env: map[string]EnvValue{"DEVM_SIDE": {Literal: "host"}}}
	err := ResolveEnv(&cfg, "/r")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "DEVM_SIDE")
	assert.Contains(t, err.Error(), "reserved")
}

func TestResolveEnvErrorsOnReservedKeyPerService(t *testing.T) {
	cfg := Config{Services: OrderedMapOf(map[string]Service{
		"caddy": {Port: 8080, Env: map[string]EnvValue{"WORKSPACE": {Literal: "/tmp/x"}}},
	})}
	err := ResolveEnv(&cfg, "/r")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "services.caddy.env.WORKSPACE")
	assert.Contains(t, err.Error(), "reserved")
}

// An env key reaches `export` lines and service units, so it must be a
// shell variable name, top level and per service alike.
func TestResolveEnvErrorsOnAKeyThatIsNotAVariableName(t *testing.T) {
	for _, key := range []string{"A-B", "1X", "A B", "X;rm -rf /", "A=B", "", "X\n"} {
		cfg := Config{Env: map[string]EnvValue{key: {Literal: "v"}}}
		err := ResolveEnv(&cfg, "/r")
		require.Error(t, err, "key %q", key)
		assert.Contains(t, err.Error(), "env: ")
		assert.Contains(t, err.Error(), "is not a valid variable name: use letters, digits and _, not starting with a digit")
		_, injected := cfg.Env["WORKSPACE"]
		assert.False(t, injected, "nothing is injected on error")
	}
	cfg := Config{Services: OrderedMapOf(map[string]Service{
		"caddy": {Port: 8080, Env: map[string]EnvValue{"BAD-KEY": {Literal: "v"}}},
	})}
	err := ResolveEnv(&cfg, "/r")
	require.EqualError(t, err, `services.caddy.env: "BAD-KEY" is not a valid variable name: use letters, digits and _, not starting with a digit`)
}

// With bad keys in more than one service, the error names the same one
// on every run: the first service by name.
func TestResolveEnvNamesTheSameServiceEveryRun(t *testing.T) {
	for range 50 {
		cfg := Config{Services: OrderedMapOf(map[string]Service{
			"zeta":  {Port: 8081, Env: map[string]EnvValue{"Z-KEY": {Literal: "v"}}},
			"alpha": {Port: 8080, Env: map[string]EnvValue{"A-KEY": {Literal: "v"}}},
		})}
		err := ResolveEnv(&cfg, "/r")
		require.EqualError(t, err, `services.alpha.env: "A-KEY" is not a valid variable name: use letters, digits and _, not starting with a digit`)
	}
}

func TestResolveEnvAcceptsVariableNames(t *testing.T) {
	cfg := Config{Env: map[string]EnvValue{"_x": {Literal: "1"}, "Ab_9": {Literal: "2"}}}
	require.NoError(t, ResolveEnv(&cfg, "/r"))
}

func TestResolveEnvNoSideEffectsOnError(t *testing.T) {
	cfg := Config{Env: map[string]EnvValue{"X": {Literal: "$HOME"}}}
	_ = ResolveEnv(&cfg, "/r")
	// On error, no injection should have happened.
	_, hasWS := cfg.Env["WORKSPACE"]
	_, hasSide := cfg.Env["DEVM_SIDE"]
	assert.False(t, hasWS, "WORKSPACE should not be injected on error")
	assert.False(t, hasSide, "DEVM_SIDE should not be injected on error")
}

func TestResolveEnvNilCfgEnvGetsPopulated(t *testing.T) {
	cfg := Config{Env: nil}
	require.NoError(t, ResolveEnv(&cfg, "/r"))
	require.NotNil(t, cfg.Env)
	assert.Equal(t, "/r", cfg.Env["WORKSPACE"].Literal)
}

func TestResolveEnvErrorMentionsFileLine_TBD(t *testing.T) {
	// File:line context is captured at YAML unmarshal time via yaml.Node.
	// Today's schema decoders don't preserve line info for env map values,
	// so error messages currently only name the field path (env.X /
	// services.NAME.env.X). Pinning future-improvement here so we don't
	// silently regress when line info becomes available.
	cfg := Config{Env: map[string]EnvValue{"X": {Literal: "$NOPE"}}}
	err := ResolveEnv(&cfg, "/r")
	require.Error(t, err)
	// Today: contains field path. Future: also contains "devm.yaml:NN".
	assert.True(t, strings.Contains(err.Error(), "env.X"))
}

// ---------- Path field tests ----------

func TestResolveEnvExpandsWorkspaceInPath(t *testing.T) {
	cfg := Config{Path: []string{"$WORKSPACE/.cargo/bin", "${WORKSPACE}/node_modules/.bin", "/opt/extra/bin"}}
	require.NoError(t, ResolveEnv(&cfg, "/r"))
	assert.Equal(t, []string{
		"/r/.cargo/bin",
		"/r/node_modules/.bin",
		"/opt/extra/bin",
	}, cfg.Path)
}

func TestResolveEnvPathEmptyEntryRejected(t *testing.T) {
	cfg := Config{Path: []string{"/usr/local/bin", ""}}
	err := ResolveEnv(&cfg, "/r")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "path[1]")
	assert.Contains(t, err.Error(), "empty")
}

func TestResolveEnvPathTildeRejected(t *testing.T) {
	cfg := Config{Path: []string{"~/bin"}}
	err := ResolveEnv(&cfg, "/r")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "path[0]")
	assert.Contains(t, err.Error(), "~")
}

func TestResolveEnvPathRelativeRejected(t *testing.T) {
	cfg := Config{Path: []string{"bin"}}
	err := ResolveEnv(&cfg, "/r")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "path[0]")
	assert.Contains(t, err.Error(), "absolute")
}

func TestResolveEnvPathUnknownVarRejected(t *testing.T) {
	cfg := Config{Path: []string{"$NOPE/bin"}}
	err := ResolveEnv(&cfg, "/r")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "path[0]")
}
