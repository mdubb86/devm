// Package tart wraps the `tart` CLI (github.com/cirruslabs/tart). The
// devm daemon supervises Tart VMs through this thin shim — we don't
// link against Tart's source (it's a Swift binary), so we shell out
// to its CLI exclusively.
package tart

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Tart wraps the `tart` binary on PATH.
type Tart struct {
	Path string // tart binary path; defaults to "tart" (resolved via PATH)
}

// New constructs a Tart wrapper with the default binary path.
func New() *Tart { return &Tart{Path: "tart"} }

// RunOpts controls `tart run`.
type RunOpts struct {
	NoGraphics bool // adds --no-graphics
	NetSoftnet bool // adds --net-softnet
	// Disks are extra block devices, each passed as `--disk <spec>` in
	// order; the guest numbers them /dev/vdb, /dev/vdc, … in that order.
	Disks []string
}

// ExecResult is the captured output + exit code from `tart exec`.
type ExecResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
	// Err is an *OutputLimitError when the guest wrote more than the
	// exec's limit on either stream; ExitCode is then -1 and the
	// output is cut at the limit.
	Err error
}

// ExecOutputLimit bounds what Exec and ExecStdin keep of each of a
// guest command's two output streams. The guest controls what it
// writes, and the host holds it in memory; every devm command whose
// output Exec or ExecStdin buffers (an install's log, a probe, apt's
// output) writes far less.
const ExecOutputLimit = 16 << 20

// OutputLimitError is a guest command that wrote more than Limit bytes
// to Stream ("stdout" or "stderr").
type OutputLimitError struct {
	Stream string
	Limit  int64
}

func (e *OutputLimitError) Error() string {
	return fmt.Sprintf("the guest command wrote more than %d bytes to %s, the most devm keeps", e.Limit, e.Stream)
}

// LimitedBuffer is a bytes.Buffer that refuses, with an
// *OutputLimitError, the write that would take it past its limit. A
// guest command whose output it collects then fails instead of growing
// the host's memory without bound.
type LimitedBuffer struct {
	stream string
	limit  int64
	buf    bytes.Buffer
	over   *OutputLimitError
}

// NewLimitedBuffer returns an empty buffer for stream that holds at most
// limit bytes.
func NewLimitedBuffer(stream string, limit int64) *LimitedBuffer {
	return &LimitedBuffer{stream: stream, limit: limit}
}

func (b *LimitedBuffer) Write(p []byte) (int, error) {
	if int64(b.buf.Len())+int64(len(p)) > b.limit {
		b.over = &OutputLimitError{Stream: b.stream, Limit: b.limit}
		return 0, b.over
	}
	return b.buf.Write(p)
}

// Err is the *OutputLimitError of the write it refused, or nil. A
// command whose output overflowed usually dies of the closed pipe, so
// its exit status does not carry this error; check here.
func (b *LimitedBuffer) Err() error {
	if b.over == nil {
		return nil
	}
	return b.over
}

// String returns what the buffer holds.
func (b *LimitedBuffer) String() string { return b.buf.String() }

// VM is one entry from `tart list`.
type VM struct {
	Name    string
	Running bool
}

// Pull fetches an image into Tart's local cache.
func (t *Tart) Pull(ctx context.Context, image string) error {
	return t.run(ctx, "pull", image).err
}

// Clone copies an image to a new local VM.
func (t *Tart) Clone(ctx context.Context, src, dst string) error {
	return t.run(ctx, "clone", src, dst).err
}

// SetDiskSize grows the VM's virtual disk to gib gigabytes via
// `tart set <name> --disk-size <gib>`. The VM must be stopped. tart
// resize is GROW-ONLY: a gib smaller than the current disk errors; a
// gib equal to the current size is a no-op that exits 0. Growing the
// raw disk does NOT grow the guest filesystem — the caller must run
// growpart + resize2fs inside the guest afterward.
func (t *Tart) SetDiskSize(ctx context.Context, name string, gib int) error {
	return t.run(ctx, "set", name, "--disk-size", strconv.Itoa(gib)).err
}

// SetMemory sets the VM's memory to mb megabytes via
// `tart set <name> --memory <mb>`. The VM must be stopped. tart
// rejects values exceeding host RAM or below the platform floor;
// devm surfaces the error unchanged.
func (t *Tart) SetMemory(ctx context.Context, name string, mb int) error {
	return t.run(ctx, "set", name, "--memory", strconv.Itoa(mb)).err
}

// SetCPU sets the VM's CPU count to n via `tart set <name> --cpu <n>`.
// The VM must be stopped. tart rejects n larger than host CPU count;
// devm surfaces the error unchanged.
func (t *Tart) SetCPU(ctx context.Context, name string, n int) error {
	return t.run(ctx, "set", name, "--cpu", strconv.Itoa(n)).err
}

// Run prepares an unstarted exec.Cmd for `tart run`. The caller (a
// supervisor) decides how to start, detach, log, and reap it. We DON'T
// set SysProcAttr.Setsid here — that's the supervisor's job (different
// concerns per call site; the supervisor knows what daemon-survivability
// posture is required).
func (t *Tart) Run(ctx context.Context, name string, opts RunOpts) (*exec.Cmd, error) {
	args := []string{"run"}
	if opts.NoGraphics {
		args = append(args, "--no-graphics")
	}
	if opts.NetSoftnet {
		args = append(args, "--net-softnet")
	}
	for _, d := range opts.Disks {
		args = append(args, "--disk", d)
	}
	args = append(args, name)
	return exec.CommandContext(ctx, t.Path, args...), nil
}

// Stop signals the running VM to shut down gracefully.
func (t *Tart) Stop(ctx context.Context, name string) error {
	return t.run(ctx, "stop", name).err
}

// Delete removes a (stopped) VM's disk image.
func (t *Tart) Delete(ctx context.Context, name string) error {
	return t.run(ctx, "delete", name).err
}

// IP returns the VM's current IPv4 address (a 192.168.127.x under
// --net-softnet, the only NIC every VM we launch has). Returns an
// error if the VM isn't running or its network isn't up yet — caller
// can retry with backoff.
//
// --resolver=agent is required: the default "dhcp" resolver reads the
// host's vmnet DHCP lease file, and the "arp" resolver reads the
// host's ARP table — both are vmnet-bridge mechanisms with nothing to
// read under softnet's private gvisor netstack (`tart ip` fails outright
// with "no IP address found", and tart's own --help says as much: "arp
// ... won't work for VMs using the Softnet networking"). "agent" asks
// the in-guest tart-guest-agent directly over vsock, which works
// regardless of NIC type.
func (t *Tart) IP(ctx context.Context, name string) (string, error) {
	r := t.run(ctx, "ip", name, "--resolver=agent")
	if r.err != nil {
		return "", r.err
	}
	return strings.TrimSpace(r.stdout), nil
}

// Exec runs a command inside the VM via `tart exec`. Captures stdout,
// stderr, and exit code, each stream up to ExecOutputLimit. Does NOT
// retry — callers that want defense against transient
// tart-guest-agent transport failures should use ExecWithRetry.
func (t *Tart) Exec(ctx context.Context, name string, argv []string) ExecResult {
	return t.execBuffered(ctx, append([]string{"exec", name}, argv...), nil, ExecOutputLimit)
}

// ExecStdin runs a command inside the VM via `tart exec -i`, piping
// the given reader as the command's stdin. Same capture + exit-code
// semantics as Exec. Use for delivering large binary payloads that
// would overflow an argv slot.
func (t *Tart) ExecStdin(ctx context.Context, name string, stdin io.Reader, argv []string) ExecResult {
	return t.ExecStdinWithStdoutLimit(ctx, name, stdin, argv, ExecOutputLimit)
}

// ExecStdinWithStdoutLimit is ExecStdin keeping up to stdoutLimit bytes
// of stdout, for a command whose stdout can legitimately be larger than
// ExecOutputLimit. stderr is still bounded by ExecOutputLimit: it only
// ever carries a command's messages.
func (t *Tart) ExecStdinWithStdoutLimit(ctx context.Context, name string, stdin io.Reader, argv []string, stdoutLimit int64) ExecResult {
	return t.execBuffered(ctx, append([]string{"exec", "-i", name}, argv...), stdin, stdoutLimit)
}

func (t *Tart) execBuffered(ctx context.Context, args []string, stdin io.Reader, stdoutLimit int64) ExecResult {
	cmd := exec.CommandContext(ctx, t.Path, args...)
	cmd.Stdin = stdin
	so, se := NewLimitedBuffer("stdout", stdoutLimit), NewLimitedBuffer("stderr", ExecOutputLimit)
	cmd.Stdout = so
	cmd.Stderr = se
	err := cmd.Run()
	for _, b := range []*LimitedBuffer{so, se} {
		if over := b.Err(); over != nil {
			return ExecResult{Stdout: so.String(), Stderr: se.String(), ExitCode: -1, Err: over}
		}
	}
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		code = -1
	}
	return ExecResult{Stdout: so.String(), Stderr: se.String(), ExitCode: code}
}

// ExecBinary runs `tart exec -i <name> <argv>`, piping stdin in and
// streaming raw stdout/stderr bytes to the supplied writers unchanged
// (no line scanning). stdout and stderr may be nil to discard. Returns
// the guest command's exit code.
func (t *Tart) ExecBinary(ctx context.Context, name string, stdin io.Reader, stdout, stderr io.Writer, argv []string) (int, error) {
	args := append([]string{"exec", "-i", name}, argv...)
	cmd := exec.CommandContext(ctx, t.Path, args...)
	cmd.Stdin = stdin
	if stdout == nil {
		cmd.Stdout = io.Discard
	} else {
		cmd.Stdout = stdout
	}
	if stderr == nil {
		cmd.Stderr = io.Discard
	} else {
		cmd.Stderr = stderr
	}
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}

// ExecWithRetry runs Exec, and if the result is the specific
// "Transport became inactive" (gRPC unavailable (14)) tart-guest-agent
// flake, sleeps 2s and retries once. Any other non-zero exit is
// returned as-is — a legitimate command failure must reach the caller.
//
// Use this instead of Exec when the failure of a step would kill a
// longer-running operation (e.g. provisioning, snapshot IO, apply-live
// template installs). Do NOT use this in polling loops that already
// have their own retry logic — you'd double-retry.
func (t *Tart) ExecWithRetry(ctx context.Context, name string, argv []string) ExecResult {
	r := t.Exec(ctx, name, argv)
	if IsTransportInactive(r) {
		select {
		case <-ctx.Done():
			return r
		case <-time.After(2 * time.Second):
		}
		r = t.Exec(ctx, name, argv)
	}
	return r
}

// transportFlakeMarkers must match e2e/helpers/tart.py's
// _TRANSPORT_FLAKE_MARKERS (TestTransportFlakeMarkersMatchPythonHelper).
var transportFlakeMarkers = []string{
	"Transport became inactive",
	"unavailable (14)",
	"SendHeader called multiple times",
	"internal error (13)",
}

// IsTransportInactive detects tart-guest-agent's gRPC transport flakes
// — HTTP/2 GOAWAY, connection-drop, or header-send races on the
// guest-side RPC channel. The gRPC codes are stable across versions:
//
//	"unavailable (14)"   — UNAVAILABLE
//	"internal error (13)" — INTERNAL
//
// Manifests as a non-zero exit with one of transportFlakeMarkers in stderr.
func IsTransportInactive(r ExecResult) bool {
	if r.ExitCode == 0 {
		return false
	}
	for _, m := range transportFlakeMarkers {
		if strings.Contains(r.Stderr, m) {
			return true
		}
	}
	return false
}

// List returns all VMs Tart knows about (running or stopped).
func (t *Tart) List(ctx context.Context) ([]VM, error) {
	r := t.run(ctx, "list", "--format", "json")
	if r.err != nil {
		return nil, r.err
	}
	return parseListJSON(r.stdout)
}

type runResult struct {
	stdout string
	stderr string
	err    error
}

func (t *Tart) run(ctx context.Context, args ...string) runResult {
	cmd := exec.CommandContext(ctx, t.Path, args...)
	var so, se bytes.Buffer
	cmd.Stdout = &so
	cmd.Stderr = &se
	err := cmd.Run()
	if err != nil {
		err = fmt.Errorf("tart %s: %w (stderr: %s)",
			strings.Join(args, " "), err, strings.TrimSpace(se.String()))
	}
	return runResult{stdout: so.String(), stderr: se.String(), err: err}
}

// parseListJSON pulls VM names + running state out of `tart list --format json`.
// We do a permissive decode (interface{} → map) because Tart's exact field
// names may shift across versions, and we only need name + state.
func parseListJSON(raw string) ([]VM, error) {
	var entries []map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf("tart list: parse json: %w (raw: %s)", err, raw)
	}
	out := make([]VM, 0, len(entries))
	for _, e := range entries {
		name, _ := e["Name"].(string)
		if name == "" {
			name, _ = e["name"].(string)
		}
		state, _ := e["State"].(string)
		if state == "" {
			state, _ = e["state"].(string)
		}
		out = append(out, VM{Name: name, Running: state == "running"})
	}
	return out, nil
}
