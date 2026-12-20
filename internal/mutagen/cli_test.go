package mutagen

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type execCall struct {
	bin  string
	args []string
	env  []string
}

// fakeExec is an ExecFn double keyed by "<bin> <args joined by space>" so
// each test can script canned stdout/stderr/exit/err per invocation while
// still recording every call for argv assertions. A key with a queue in
// results answers successive calls from that queue instead, so a test can
// make the same command fail and then succeed.
type fakeExec struct {
	calls   []execCall
	stdout  map[string]string
	stderr  map[string]string
	exit    map[string]int
	failErr map[string]error
	results map[string][]fakeResult
}

type fakeResult struct {
	stdout, stderr string
	exit           int
}

func newFakeExec() *fakeExec {
	return &fakeExec{
		stdout:  map[string]string{},
		stderr:  map[string]string{},
		exit:    map[string]int{},
		failErr: map[string]error{},
		results: map[string][]fakeResult{},
	}
}

func (f *fakeExec) Run(_ context.Context, bin string, args []string, env []string) (string, string, int, error) {
	f.calls = append(f.calls, execCall{bin: bin, args: append([]string(nil), args...), env: append([]string(nil), env...)})
	key := bin + " " + strings.Join(args, " ")
	if err, ok := f.failErr[key]; ok {
		return "", "", 0, err
	}
	if queue, ok := f.results[key]; ok {
		if len(queue) == 0 {
			panic("fakeExec: result queue exhausted for " + key)
		}
		r := queue[0]
		f.results[key] = queue[1:]
		return r.stdout, r.stderr, r.exit, nil
	}
	return f.stdout[key], f.stderr[key], f.exit[key], nil
}

func (f *fakeExec) lastCall() execCall {
	return f.calls[len(f.calls)-1]
}

func TestSyncCreate_BuildsArgvAndReturnsID(t *testing.T) {
	fake := newFakeExec()
	fake.stdout["/bin/mutagen sync create --name devm-p-l --label devm-project=p --label devm-entity=l --configuration-file /cfg.yml -i /key -o StrictHostKeyChecking=yes /mac/mirror devm@10.0.0.5:/home/devm/repo"] =
		"Created session sync_abc123\n"

	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}
	id, err := cli.SyncCreate(context.Background(), "p", "l",
		"/mac/mirror", "devm@10.0.0.5:/home/devm/repo",
		"/cfg.yml",
		[]string{"-i", "/key", "-o", "StrictHostKeyChecking=yes"})
	require.NoError(t, err)
	assert.Equal(t, "sync_abc123", id)

	assert.Equal(t, []string{
		"sync", "create",
		"--name", "devm-p-l",
		"--label", "devm-project=p",
		"--label", "devm-entity=l",
		"--configuration-file", "/cfg.yml",
		"-i", "/key", "-o", "StrictHostKeyChecking=yes",
		"/mac/mirror", "devm@10.0.0.5:/home/devm/repo",
	}, fake.lastCall().args)
}

func TestSyncCreate_ParsesRealMutagenCreatedSessionLine(t *testing.T) {
	// Real v0.18.1 output interleaves a \r-terminated progress line
	// ("Creating session...") before the final "Created session <id>"
	// line, with no trailing newline separating them from the spinner.
	fake := newFakeExec()
	fake.stdout["/bin/mutagen sync create --name devm-p-n --label devm-project=p --label devm-entity=n --configuration-file /c.yml a b"] =
		"\rCreating session...                    \r  \rCreated session sync_P2RCcdZEjjwil6xBG02\n"

	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}
	id, err := cli.SyncCreate(context.Background(), "p", "n", "a", "b", "/c.yml", nil)
	require.NoError(t, err)
	assert.Equal(t, "sync_P2RCcdZEjjwil6xBG02", id)
}

func TestSyncCreate_NonZeroExitReturnsError(t *testing.T) {
	fake := newFakeExec()
	fake.stdout["/bin/mutagen sync create --name devm-p-n --label devm-project=p --label devm-entity=n --configuration-file /c.yml a b"] = ""
	fake.exit["/bin/mutagen sync create --name devm-p-n --label devm-project=p --label devm-entity=n --configuration-file /c.yml a b"] = 1

	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}
	_, err := cli.SyncCreate(context.Background(), "p", "n", "a", "b", "/c.yml", nil)
	require.Error(t, err)
}

func TestSyncCreate_ExecErrorPropagates(t *testing.T) {
	fake := newFakeExec()
	fake.failErr["/bin/mutagen sync create --name devm-p-n --label devm-project=p --label devm-entity=n --configuration-file /c.yml a b"] = errors.New("boom")

	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}
	_, err := cli.SyncCreate(context.Background(), "p", "n", "a", "b", "/c.yml", nil)
	require.Error(t, err)
}

func TestSyncList_SelectsByLabelAndReadsLabels(t *testing.T) {
	fake := newFakeExec()
	fake.stdout["/bin/mutagen sync list --label-selector devm-project=p --template {{json .}}"] = `[` +
		`{"identifier":"sync_a","name":"devm-p-l","labels":{"devm-project":"p","devm-entity":"l"},"status":"watching"}` +
		`]`

	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}
	sessions, err := cli.SyncList(context.Background(), ProjectSelector("p"))
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	assert.Equal(t, SyncSession{
		ID: "sync_a", Name: "devm-p-l", Status: "watching",
		Labels: map[string]string{"devm-project": "p", "devm-entity": "l"},
	}, sessions[0])
}

// pausedLocalSessionJSON is a real `sync list --template '{{json .}}'`
// row from the embedded mutagen v0.18.1: a paused local-to-local session
// created from a devm-style configuration file (identifier, paths and
// times renamed). The alpha path was given through a symlink (/tmp) and
// is reported as given.
const pausedLocalSessionJSON = `[{"identifier":"sync_Q7","version":1,"creationTime":"2026-11-22T23:39:10.648444Z",` +
	`"creatingVersion":"0.18.1",` +
	`"alpha":{"protocol":"local","path":"/tmp/x/a","ignore":{},"symlink":{},"watch":{},"permissions":{},"compression":{},"connected":false},` +
	`"beta":{"protocol":"local","path":"/private/tmp/x/b","ignore":{},"symlink":{},"watch":{},"permissions":{},"compression":{},"connected":false},` +
	`"mode":"two-way-resolved","scanMode":"accelerated","ignore":{"paths":["*","!devm.yaml"],"vcs":false},` +
	`"symlink":{},"watch":{},"permissions":{},"compression":{},"name":"t1","paused":true,"status":"disconnected"}]`

func TestSyncList_ReadsEndpointsAndConfiguration(t *testing.T) {
	fake := newFakeExec()
	fake.stdout["/bin/mutagen sync list --template {{json .}}"] = pausedLocalSessionJSON

	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}
	sessions, err := cli.SyncList(context.Background(), "")
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	assert.Equal(t, SyncSession{
		ID: "sync_Q7", Name: "t1", Status: "disconnected", Paused: true,
		AlphaPath: "/tmp/x/a", BetaPath: "/private/tmp/x/b",
		Config: SessionConfig{SyncMode: "two-way-resolved", ScanMode: "accelerated", Ignores: []string{"*", "!devm.yaml"}},
	}, sessions[0])
}

func TestSyncList_EmptySelectorListsAll(t *testing.T) {
	fake := newFakeExec()
	fake.stdout["/bin/mutagen sync list --template {{json .}}"] = `[]`

	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}
	sessions, err := cli.SyncList(context.Background(), "")
	require.NoError(t, err)
	assert.Empty(t, sessions)
}

func TestSyncControlCommands_BuildCorrectArgv(t *testing.T) {
	fake := newFakeExec()
	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}

	require.NoError(t, cli.syncFlush(context.Background(), "sync_a"))
	assert.Equal(t, []string{"sync", "flush", "sync_a"}, fake.lastCall().args)

	require.NoError(t, cli.SyncPause(context.Background(), "sync_a"))
	assert.Equal(t, []string{"sync", "pause", "sync_a"}, fake.lastCall().args)

	require.NoError(t, cli.SyncResume(context.Background(), "sync_a"))
	assert.Equal(t, []string{"sync", "resume", "sync_a"}, fake.lastCall().args)

	require.NoError(t, cli.SyncTerminate(context.Background(), "sync_a"))
	assert.Equal(t, []string{"sync", "terminate", "sync_a"}, fake.lastCall().args)
}

// fakeStart is a StartFn double that records each start.
type fakeStart struct {
	calls []execCall
	err   error
}

func (f *fakeStart) Start(bin string, args []string, env []string) error {
	f.calls = append(f.calls, execCall{bin: bin, args: append([]string(nil), args...), env: append([]string(nil), env...)})
	return f.err
}

func TestDaemonStart_RunsTheDaemonAndFindsItsPIDViaLsof(t *testing.T) {
	fake := newFakeExec()
	fake.stdout["lsof -t /data/daemon/daemon.lock"] = "54321\n"
	start := &fakeStart{}

	cli := &CLI{Binary: "/bin/mutagen", DataDir: "/data", ExtraEnv: []string{"MUTAGEN_SSH_PATH=/ssh"}, Exec: fake.Run}
	pid, err := cli.DaemonStart(start.Start)
	require.NoError(t, err)
	assert.Equal(t, 54321, pid)

	require.Len(t, start.calls, 1)
	assert.Equal(t, "/bin/mutagen", start.calls[0].bin)
	assert.Equal(t, []string{"daemon", "run"}, start.calls[0].args)
	assert.Contains(t, start.calls[0].env, "MUTAGEN_DATA_DIRECTORY=/data")
	assert.Contains(t, start.calls[0].env, "MUTAGEN_SSH_PATH=/ssh")

	require.Len(t, fake.calls, 1)
	assert.Equal(t, "lsof", fake.calls[0].bin)
	assert.Equal(t, []string{"-t", "/data/daemon/daemon.lock"}, fake.calls[0].args)
}

// The started daemon takes its lock a moment after start returns.
func TestDaemonStart_WaitsForTheDaemonToTakeItsLock(t *testing.T) {
	fake := newFakeExec()
	fake.results["lsof -t /data/daemon/daemon.lock"] = []fakeResult{{exit: 1}, {exit: 1}, {stdout: "777\n"}}

	cli := &CLI{Binary: "/bin/mutagen", DataDir: "/data", Exec: fake.Run}
	pid, err := cli.DaemonStart((&fakeStart{}).Start)
	require.NoError(t, err)
	assert.Equal(t, 777, pid)
	assert.Len(t, fake.calls, 3)
}

// shortLockWait makes DaemonStart give up on the lock after 300ms.
func shortLockWait(t *testing.T) {
	orig := daemonLockWait
	t.Cleanup(func() { daemonLockWait = orig })
	daemonLockWait = 300 * time.Millisecond
}

// The timeout names the lock file and the wait, and the caller's
// "mutagen:" is the only one.
func TestDaemonStart_FailsWhenNoDaemonTakesTheLock(t *testing.T) {
	shortLockWait(t)
	fake := newFakeExec()
	fake.exit["lsof -t /data/daemon/daemon.lock"] = 1

	cli := &CLI{Binary: "/bin/mutagen", DataDir: "/data", Exec: fake.Run}
	begin := time.Now()
	_, err := cli.DaemonStart((&fakeStart{}).Start)
	require.EqualError(t, err, "no process holds /data/daemon/daemon.lock 300ms after mutagen daemon run started: lsof: exit 1: ")
	assert.GreaterOrEqual(t, time.Since(begin), 300*time.Millisecond)
	assert.Less(t, time.Since(begin), 3*time.Second)
}

func TestDaemonStart_FailsWhenStartFails(t *testing.T) {
	fake := newFakeExec()
	start := &fakeStart{err: errors.New("no shim")}

	cli := &CLI{Binary: "/bin/mutagen", DataDir: "/data", Exec: fake.Run}
	_, err := cli.DaemonStart(start.Start)
	require.ErrorContains(t, err, "no shim")
	assert.Empty(t, fake.calls, "no pid lookup after a failed start")
}

func TestDaemonStart_RequiresDataDir(t *testing.T) {
	start := &fakeStart{}
	cli := &CLI{Binary: "/bin/mutagen", Exec: newFakeExec().Run}
	_, err := cli.DaemonStart(start.Start)
	require.Error(t, err)
	assert.Empty(t, start.calls)
}

// Every mutagen command devm runs against the daemon disables mutagen's
// autostart, so a command that finds no daemon fails rather than starting
// one; only DaemonStart starts a daemon.
func TestCLI_OnlyDaemonStartMayStartADaemon(t *testing.T) {
	const disable = "MUTAGEN_DISABLE_AUTOSTART=1"
	ctx := context.Background()
	fake := newFakeExec()
	fake.stdout["/bin/mutagen sync list --template {{json .}}"] = "[]"
	fake.stdout["/bin/mutagen sync list --template {{json .}} s"] = "[]"
	fake.stdout["/bin/mutagen sync create --name devm-p-e --label devm-project=p --label devm-entity=e --configuration-file /cfg a b"] = "Created session s\n"
	fake.stdout["lsof -t /data/daemon/daemon.lock"] = "1\n"
	cli := &CLI{Binary: "/bin/mutagen", DataDir: "/data", Exec: fake.Run}

	_, err := cli.SyncList(ctx, "")
	require.NoError(t, err)
	_, err = cli.SyncCreate(ctx, "p", "e", "a", "b", "/cfg", nil)
	require.NoError(t, err)
	require.NoError(t, cli.SyncPause(ctx, "s"))
	require.NoError(t, cli.SyncResume(ctx, "s"))
	require.NoError(t, cli.SyncTerminate(ctx, "s"))
	_, err = cli.SyncProgress(ctx, "s")
	require.Error(t, err, "the fake lists no session s")
	for _, c := range fake.calls {
		assert.True(t, slices.Contains(c.env, disable), "mutagen %v runs without %s", c.args, disable)
	}

	start := &fakeStart{}
	_, err = cli.DaemonStart(start.Start)
	require.NoError(t, err)
	assert.Equal(t, []string{"daemon", "run"}, start.calls[0].args)
	assert.False(t, slices.Contains(start.calls[0].env, disable), "the daemon itself runs without %s", disable)
}

func TestCLI_ExtraEnvAppendedToEveryCall(t *testing.T) {
	fake := newFakeExec()
	fake.stdout["/bin/mutagen sync flush sync_a"] = ""

	cli := &CLI{Binary: "/bin/mutagen", ExtraEnv: []string{"FOO=bar"}, Exec: fake.Run}
	require.NoError(t, cli.syncFlush(context.Background(), "sync_a"))
	assert.Contains(t, fake.lastCall().env, "FOO=bar")
}

func TestOSExec_RunsRealCommand(t *testing.T) {
	stdout, _, code, err := OSExec(context.Background(), "/bin/echo", []string{"hello"}, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, "hello\n", stdout)
}

func TestOSExec_NonZeroExitNoError(t *testing.T) {
	_, _, code, err := OSExec(context.Background(), "/usr/bin/false", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, code)
}

const createKey = "/bin/mutagen sync create --name devm-p-n --label devm-project=p --label devm-entity=n --configuration-file /c.yml a b"

const prompterNotFoundStderr = "Error: unable to create session: unable to connect to beta: " +
	"unable to dial agent endpoint: unable to message prompter: prompter not found"

func TestSyncCreate_RetriesOnceOnPrompterNotFound(t *testing.T) {
	fake := newFakeExec()
	fake.results[createKey] = []fakeResult{
		{stderr: prompterNotFoundStderr, exit: 1},
		{stdout: "Created session sync_retry\n"},
	}
	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}
	id, err := cli.SyncCreate(context.Background(), "p", "n", "a", "b", "/c.yml", nil)
	require.NoError(t, err)
	assert.Equal(t, "sync_retry", id)
	require.Len(t, fake.calls, 2)
	assert.Equal(t, fake.calls[0].args, fake.calls[1].args)
}

func TestSyncCreate_PrompterNotFoundTwiceNamesBothErrors(t *testing.T) {
	fake := newFakeExec()
	fake.results[createKey] = []fakeResult{
		{stderr: prompterNotFoundStderr, exit: 1},
		{stderr: "Error: second failure", exit: 1},
	}
	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}
	_, err := cli.SyncCreate(context.Background(), "p", "n", "a", "b", "/c.yml", nil)
	require.Error(t, err)
	assert.Len(t, fake.calls, 2)
	assert.Contains(t, err.Error(), "prompter not found")
	assert.Contains(t, err.Error(), "second failure")
}

func TestSyncCreate_OtherErrorIsNotRetried(t *testing.T) {
	fake := newFakeExec()
	fake.results[createKey] = []fakeResult{
		{stderr: "Error: unable to connect to beta: connection refused", exit: 1},
		{stdout: "Created session sync_never\n"},
	}
	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}
	_, err := cli.SyncCreate(context.Background(), "p", "n", "a", "b", "/c.yml", nil)
	require.Error(t, err)
	assert.Len(t, fake.calls, 1)
	assert.Contains(t, err.Error(), "connection refused")
}

func TestPrompterNotFoundRetry_ReviewedForEmbeddedMutagen(t *testing.T) {
	require.Equal(t, prompterRaceReviewedFor, EmbeddedVersion(),
		"mutagen version changed: check pkg/service/prompting/server.go Host in the new version — "+
			"if it now registers the prompter before stream.Send, delete isPrompterNotFound and the SyncCreate retry; "+
			"otherwise bump prompterRaceReviewedFor")
}

// A flush that does not finish ends when its context does: the real
// process is killed, not waited on.
func TestOSExec_KilledWhenTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, _, err := OSExec(ctx, "/bin/sleep", []string{"30"}, os.Environ())
	require.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second)
}

// syncFlush passes its context to the exec, so a caller's deadline
// reaches the mutagen process.
func TestSyncFlush_PassesItsContext(t *testing.T) {
	var got context.Context
	cli := &CLI{Binary: "/bin/mutagen", Exec: func(ctx context.Context, _ string, _ []string, _ []string) (string, string, int, error) {
		got = ctx
		return "", "", 0, nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, cli.syncFlush(ctx, "s1"))
	require.NotNil(t, got)
	assert.ErrorIs(t, got.Err(), context.Canceled)
}

// An ssh beta's host is read from the row (mutagen v0.18.1's Endpoint
// shape, as in flush_test.go).
func TestSyncList_ReadsTheBetaHost(t *testing.T) {
	fake := newFakeExec()
	fake.stdout["/bin/mutagen sync list --template {{json .}}"] = `[{"identifier":"sync_a","name":"devm-p-repo","paused":false,"status":"watching",` +
		`"alpha":{"protocol":"local","path":"/m"},"beta":{"protocol":"ssh","user":"devm","host":"devm-p","path":"/home/devm/repo"}}]`
	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}
	sessions, err := cli.SyncList(context.Background(), "")
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	assert.Equal(t, "devm-p", sessions[0].BetaHost)
	assert.Equal(t, "/home/devm/repo", sessions[0].BetaPath)
}

// A session created with symlink.mode set lists it under "symlink".
func TestSyncList_ReadsTheSymlinkMode(t *testing.T) {
	fake := newFakeExec()
	fake.stdout["/bin/mutagen sync list --template {{json .}}"] = strings.Replace(pausedLocalSessionJSON,
		`"symlink":{},"watch":{},"permissions":{},"compression":{},"name"`,
		`"symlink":{"mode":"ignore"},"watch":{},"permissions":{},"compression":{},"name"`, 1)

	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}
	sessions, err := cli.SyncList(context.Background(), "")
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	require.NotNil(t, sessions[0].Config.SymlinkMode)
	assert.Equal(t, SymlinkModeIgnore, *sessions[0].Config.SymlinkMode)
}
