package tart

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeFakeTart drops a `tart` shell script into dir with the given
// body. PATH is prepended with dir for the test's lifetime.
func writeFakeTart(t *testing.T, dir, body string) {
	t.Helper()
	script := "#!/bin/sh\n" + body + "\n"
	path := filepath.Join(dir, "tart")
	require.NoError(t, os.WriteFile(path, []byte(script), 0755))
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func TestTart_IP_ParsesOutput(t *testing.T) {
	dir := t.TempDir()
	writeFakeTart(t, dir, `echo "192.168.64.5"`)

	tr := New()
	ip, err := tr.IP(context.Background(), "myproj-sbx")
	require.NoError(t, err)
	assert.Equal(t, "192.168.64.5", ip)
}

func TestTart_Stop_PassesArgvCorrectly(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	writeFakeTart(t, dir, `echo "$@" > `+argsFile+`; exit 0`)
	tr := New()
	require.NoError(t, tr.Stop(context.Background(), "foo-sbx"))
	got, _ := os.ReadFile(argsFile)
	assert.Equal(t, "stop foo-sbx\n", string(got))
}

func TestTart_Exec_CapturesOutputAndExit(t *testing.T) {
	dir := t.TempDir()
	writeFakeTart(t, dir,
		`echo "hello from fake"; >&2 echo "warning"; exit 3`)
	tr := New()
	r := tr.Exec(context.Background(), "foo", []string{"echo", "x"})
	assert.Equal(t, "hello from fake\n", r.Stdout)
	assert.Equal(t, "warning\n", r.Stderr)
	assert.Equal(t, 3, r.ExitCode)
}

func TestTart_Stop_PropagatesError(t *testing.T) {
	dir := t.TempDir()
	writeFakeTart(t, dir, `>&2 echo "vm not found"; exit 1`)
	tr := New()
	err := tr.Stop(context.Background(), "missing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "vm not found")
}

func TestTart_List_ParsesJSON(t *testing.T) {
	dir := t.TempDir()
	body := `cat <<'EOF'
[
  {"Name": "devm-base", "State": "stopped"},
  {"Name": "acme-sbx", "State": "running"}
]
EOF`
	writeFakeTart(t, dir, body)
	tr := New()
	vms, err := tr.List(context.Background())
	require.NoError(t, err)
	require.Len(t, vms, 2)
	assert.Equal(t, "devm-base", vms[0].Name)
	assert.False(t, vms[0].Running)
	assert.Equal(t, "acme-sbx", vms[1].Name)
	assert.True(t, vms[1].Running)
}

func TestTart_Run_ConstructsCorrectArgv(t *testing.T) {
	tr := New()
	cmd, err := tr.Run(context.Background(), "myvm", RunOpts{
		NoGraphics: true,
	})
	require.NoError(t, err)
	// We don't actually run the cmd here — just check the args.
	args := cmd.Args[1:] // [0] is the binary path
	assert.Contains(t, args, "run")
	assert.Contains(t, args, "--no-graphics")
	assert.Contains(t, args, "myvm")
}

func TestTart_Run_DoesNotSetSetsid(t *testing.T) {
	// SysProcAttr.Setsid is the supervisor's responsibility (different
	// supervisors may want different posture). The wrapper must leave it
	// alone.
	tr := New()
	cmd, err := tr.Run(context.Background(), "myvm", RunOpts{NoGraphics: true})
	require.NoError(t, err)
	if cmd.SysProcAttr != nil {
		// Cannot directly check Setsid without importing syscall;
		// the contract is "we don't touch it", so verifying nil is
		// sufficient for the unit test. If a later supervisor sets it,
		// the SysProcAttr will be non-nil.
		t.Fatal("Run() must not touch SysProcAttr; supervisor decides")
	}
}

func TestRunEmitsNetSoftnet(t *testing.T) {
	tr := New()
	cmd, err := tr.Run(context.Background(), "vm", RunOpts{NoGraphics: true, NetSoftnet: true})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(cmd.Args, " ")
	if !strings.Contains(joined, "--net-softnet") {
		t.Fatalf("expected --net-softnet, got %v", cmd.Args)
	}
	if cmd.Args[len(cmd.Args)-1] != "vm" {
		t.Fatalf("name must be last positional arg, got %v", cmd.Args)
	}
}

func TestRun_DisksBeforeName(t *testing.T) {
	tr := New()
	cmd, err := tr.Run(context.Background(), "vm", RunOpts{
		NoGraphics: true,
		NetSoftnet: true,
		Disks:      []string{"/a.img:caching=cached", "/b.img:caching=cached"},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"run", "--no-graphics", "--net-softnet",
		"--disk", "/a.img:caching=cached", "--disk", "/b.img:caching=cached", "vm"}, cmd.Args[1:])
}

func TestExecBinary_StreamsRawBytesAndExit(t *testing.T) {
	// A payload that would be mangled by any line-based scanner:
	// embedded NUL and no trailing newline. The raw byte stream must
	// reach stdout verbatim.
	payload := []byte{0x00, 'a', 0x01, 'b', 0xff, 'c'}
	dir := t.TempDir()
	// Fake tart: echo a fixed payload to stdout, "oops" to stderr,
	// echo stdin to a sidecar file, exit 7. printf %b keeps bytes
	// intact; we use \xNN escapes so the fixture survives the shell.
	fake := filepath.Join(dir, "tart")
	script := `#!/bin/bash
# $5 is <ignored name>, remaining args are argv; emit payload and err.
cat > ` + filepath.Join(dir, "stdin.bin") + `
printf '\x00a\x01b\xffc' >&1
echo oops >&2
exit 7
`
	require.NoError(t, os.WriteFile(fake, []byte(script), 0o755))
	tr := &Tart{Path: fake}

	var stdout, stderr bytes.Buffer
	in := bytes.NewReader([]byte("the-payload-stdin"))
	code, err := tr.ExecBinary(context.Background(), "vm", in, &stdout, &stderr, []string{"true"})
	require.NoError(t, err)
	require.Equal(t, 7, code)
	require.Equal(t, payload, stdout.Bytes())
	require.Equal(t, "oops\n", stderr.String())

	gotStdin, err := os.ReadFile(filepath.Join(dir, "stdin.bin"))
	require.NoError(t, err)
	require.Equal(t, []byte("the-payload-stdin"), gotStdin)
}

func TestExecBinary_NilWritersDoNotPanic(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "tart")
	require.NoError(t, os.WriteFile(fake,
		[]byte("#!/bin/sh\necho stdout-bytes\necho stderr-bytes >&2\nexit 0\n"), 0o755))
	tr := &Tart{Path: fake}

	code, err := tr.ExecBinary(context.Background(), "vm", nil, nil, nil, []string{"true"})
	require.NoError(t, err)
	require.Equal(t, 0, code)
}

func TestTart_SetMemory_PassesArgvCorrectly(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	writeFakeTart(t, dir, `echo "$@" > `+argsFile+`; exit 0`)
	tr := New()
	require.NoError(t, tr.SetMemory(context.Background(), "myproj-sbx", 8192))
	got, _ := os.ReadFile(argsFile)
	assert.Equal(t, "set myproj-sbx --memory 8192\n", string(got))
}

func TestTart_SetCPU_PassesArgvCorrectly(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	writeFakeTart(t, dir, `echo "$@" > `+argsFile+`; exit 0`)
	tr := New()
	require.NoError(t, tr.SetCPU(context.Background(), "myproj-sbx", 6))
	got, _ := os.ReadFile(argsFile)
	assert.Equal(t, "set myproj-sbx --cpu 6\n", string(got))
}

func TestTart_SetMemory_PropagatesError(t *testing.T) {
	dir := t.TempDir()
	writeFakeTart(t, dir, `>&2 echo "vm not found"; exit 1`)
	tr := New()
	err := tr.SetMemory(context.Background(), "missing", 8192)
	require.Error(t, err)
}

func TestTart_SetCPU_PropagatesError(t *testing.T) {
	dir := t.TempDir()
	writeFakeTart(t, dir, `>&2 echo "vm not found"; exit 1`)
	tr := New()
	err := tr.SetCPU(context.Background(), "missing", 6)
	require.Error(t, err)
}

// A guest that writes past the stdout limit fails the exec with an
// *OutputLimitError naming stdout, and the host keeps no more than the
// limit.
func TestTart_ExecStdinWithStdoutLimit_FailsPastTheStdoutLimit(t *testing.T) {
	writeFakeTart(t, t.TempDir(), `head -c 100000 /dev/zero`)
	r := New().ExecStdinWithStdoutLimit(context.Background(), "foo", strings.NewReader(""), []string{"x"}, 1024)
	var over *OutputLimitError
	require.ErrorAs(t, r.Err, &over)
	assert.Equal(t, "stdout", over.Stream)
	assert.Equal(t, int64(1024), over.Limit)
	assert.Equal(t, -1, r.ExitCode)
	assert.LessOrEqual(t, len(r.Stdout), 1024)
}

// stderr is bounded by ExecOutputLimit whatever the stdout limit: only
// a command's stdout is ever legitimately large.
func TestTart_ExecStdinWithStdoutLimit_BoundsStderrByExecOutputLimit(t *testing.T) {
	writeFakeTart(t, t.TempDir(), `head -c `+strconv.Itoa(4*ExecOutputLimit)+` /dev/zero >&2`)
	r := New().ExecStdinWithStdoutLimit(context.Background(), "foo", strings.NewReader(""), []string{"x"}, 8*ExecOutputLimit)
	var over *OutputLimitError
	require.ErrorAs(t, r.Err, &over)
	assert.Equal(t, "stderr", over.Stream)
	assert.Equal(t, int64(ExecOutputLimit), over.Limit)

	writeFakeTart(t, t.TempDir(), `head -c 100000 /dev/zero >&2`)
	r = New().ExecStdinWithStdoutLimit(context.Background(), "foo", strings.NewReader(""), []string{"x"}, 1024)
	require.NoError(t, r.Err, "a small stdout limit does not bound stderr")
	assert.Len(t, r.Stderr, 100000)
}

// Output within the limits is captured whole, with no error.
func TestTart_ExecStdinWithStdoutLimit_KeepsOutputWithinTheLimit(t *testing.T) {
	writeFakeTart(t, t.TempDir(), `head -c 1024 /dev/zero; exit 2`)
	r := New().ExecStdinWithStdoutLimit(context.Background(), "foo", strings.NewReader(""), []string{"x"}, 1024)
	require.NoError(t, r.Err)
	assert.Len(t, r.Stdout, 1024)
	assert.Equal(t, 2, r.ExitCode)
}

// Exec and ExecStdin bound both streams by ExecOutputLimit.
func TestTart_ExecAndExecStdin_AreBoundedByExecOutputLimit(t *testing.T) {
	for _, redirect := range []string{"", " >&2"} {
		writeFakeTart(t, t.TempDir(), `head -c `+strconv.Itoa(ExecOutputLimit+1)+` /dev/zero`+redirect)
		var over *OutputLimitError
		require.ErrorAs(t, New().Exec(context.Background(), "foo", []string{"x"}).Err, &over)
		require.ErrorAs(t, New().ExecStdin(context.Background(), "foo", strings.NewReader(""), []string{"x"}).Err, &over)
	}
}

// A LimitedBuffer fails the write that would take it past its limit.
func TestLimitedBuffer_FailsPastItsLimit(t *testing.T) {
	b := NewLimitedBuffer("stdout", 4)
	_, err := b.Write([]byte("abc"))
	require.NoError(t, err)
	_, err = b.Write([]byte("de"))
	var over *OutputLimitError
	require.ErrorAs(t, err, &over)
	assert.Equal(t, over, b.Err())
	assert.Equal(t, "abc", b.String())
}
