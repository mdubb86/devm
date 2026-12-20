package mutagen

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"testing"
)

// Ensure extracts the embedded mutagen binary + its agent bundle under
// <runtimeDir>/bin/ if the sidecar sha does not match the embedded
// blob. Returns the absolute path to the mutagen binary.
//
// The agent bundle (mutagen-agents.tar.gz) must live alongside the
// mutagen binary — the CLI resolves its search path relative to argv[0]
// and refuses to install a guest agent without it, so any code path
// that ships the mutagen binary must ship the bundle in the same
// directory.
//
// In a test binary, Ensure never hands out the real binary: it returns
// only a fake a test has placed in runtimeDir, with the sidecar Ensure
// checks, and crashes the test binary otherwise (refuseRealBinary).
func Ensure(runtimeDir string) (string, error) {
	if testing.Testing() {
		bin, err := ensureInTest(runtimeDir)
		if errors.Is(err, ErrRealBinaryInTest) {
			refuseRealBinary(err)
		}
		return bin, err
	}
	return ensure(runtimeDir)
}

// refuseRealBinary ends a test binary that asked Ensure for the real
// binary. A returned error could be swallowed by the code under test (a
// "continuing" teardown step), leaving the test green; a panic on a
// goroutine of its own cannot be recovered by any caller or by net/http.
// It carries the stack of the call that asked, and the caller blocks
// until it lands. The package's own tests replace it to observe the
// refusal.
var refuseRealBinary = func(err error) {
	stack := debug.Stack()
	go func() { panic(fmt.Sprintf("%v\n\n%s", err, stack)) }()
	select {}
}

// ErrRealBinaryInTest is Ensure's refusal, in a test binary, to hand out
// the real mutagen binary. Any mutagen command run from it may start a
// real mutagen daemon, which outlives the test and keeps running
// untracked; a test points the code under test at a fake instead.
var ErrRealBinaryInTest = errors.New("mutagen: a test must not run the real mutagen binary; give it a fake")

// ensureInTest is Ensure in a test binary: the binary already in
// runtimeDir when it is a fake, else ErrRealBinaryInTest.
func ensureInTest(runtimeDir string) (string, error) {
	target, ok := extracted(runtimeDir)
	if !ok {
		return "", fmt.Errorf("%w: Ensure(%s) would extract it", ErrRealBinaryInTest, runtimeDir)
	}
	isReal, err := isEmbeddedBinary(target)
	if err != nil {
		return "", err
	}
	if isReal {
		return "", fmt.Errorf("%w: %s is the real binary", ErrRealBinaryInTest, target)
	}
	return target, nil
}

// extracted returns runtimeDir's mutagen binary path, and whether the
// binary and its agent bundle are there under a sidecar that matches
// the embedded blob.
func extracted(runtimeDir string) (string, bool) {
	binDir := filepath.Join(runtimeDir, "bin")
	target := filepath.Join(binDir, "mutagen")
	existing, err := os.ReadFile(target + ".sha256")
	if err != nil || string(existing) != embedSha256Hex {
		return target, false
	}
	_, binErr := os.Stat(target)
	_, agentsErr := os.Stat(filepath.Join(binDir, "mutagen-agents.tar.gz"))
	return target, binErr == nil && agentsErr == nil
}

// isEmbeddedBinary reports whether path holds the embedded mutagen
// binary. A file whose size differs from the gzip trailer's
// uncompressed size is not it; one of that size is compared by sha256.
func isEmbeddedBinary(path string) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return false, fmt.Errorf("mutagen: stat %s: %w", path, err)
	}
	if info.Size() != int64(binary.LittleEndian.Uint32(mutagenGz[len(mutagenGz)-4:])) {
		return false, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("mutagen: open %s: %w", path, err)
	}
	defer f.Close()
	got := sha256.New()
	if _, err := io.Copy(got, f); err != nil {
		return false, fmt.Errorf("mutagen: read %s: %w", path, err)
	}
	want := sha256.New()
	if err := decompressTo(want); err != nil {
		return false, err
	}
	return bytes.Equal(got.Sum(nil), want.Sum(nil)), nil
}

func ensure(runtimeDir string) (string, error) {
	binDir := filepath.Join(runtimeDir, "bin")
	agentsTarget := filepath.Join(binDir, "mutagen-agents.tar.gz")
	target, ok := extracted(runtimeDir)
	if ok {
		return target, nil
	}
	sidecar := target + ".sha256"

	if err := os.MkdirAll(binDir, 0755); err != nil {
		return "", fmt.Errorf("mutagen: mkdir %s: %w", binDir, err)
	}

	tmp, err := os.CreateTemp(binDir, "mutagen.*")
	if err != nil {
		return "", fmt.Errorf("mutagen: temp: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if err := decompressTo(tmp); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Chmod(0755); err != nil {
		tmp.Close()
		return "", fmt.Errorf("mutagen: chmod: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("mutagen: close: %w", err)
	}

	if err := os.Rename(tmpPath, target); err != nil {
		return "", fmt.Errorf("mutagen: rename %s -> %s: %w", tmpPath, target, err)
	}

	agentsTmp, err := os.CreateTemp(binDir, "mutagen-agents.*")
	if err != nil {
		return "", fmt.Errorf("mutagen agents: temp: %w", err)
	}
	agentsTmpPath := agentsTmp.Name()
	defer os.Remove(agentsTmpPath)
	if _, err := agentsTmp.Write(mutagenAgentsTarGz); err != nil {
		agentsTmp.Close()
		return "", fmt.Errorf("mutagen agents: write: %w", err)
	}
	if err := agentsTmp.Chmod(0644); err != nil {
		agentsTmp.Close()
		return "", fmt.Errorf("mutagen agents: chmod: %w", err)
	}
	if err := agentsTmp.Close(); err != nil {
		return "", fmt.Errorf("mutagen agents: close: %w", err)
	}
	if err := os.Rename(agentsTmpPath, agentsTarget); err != nil {
		return "", fmt.Errorf("mutagen agents: rename: %w", err)
	}

	if err := os.WriteFile(sidecar, []byte(embedSha256Hex), 0644); err != nil {
		return "", fmt.Errorf("mutagen: sidecar: %w", err)
	}
	return target, nil
}

func decompressTo(w io.Writer) error {
	gz, err := gzip.NewReader(bytes.NewReader(mutagenGz))
	if err != nil {
		return fmt.Errorf("mutagen: gzip: %w", err)
	}
	defer gz.Close()
	if _, err := io.Copy(w, gz); err != nil {
		return fmt.Errorf("mutagen: copy: %w", err)
	}
	return nil
}
