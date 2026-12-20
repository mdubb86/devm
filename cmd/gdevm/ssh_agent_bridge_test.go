package main

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSSHAgentBridge_SplicesBytes(t *testing.T) {
	// Fake Mac bridge: echoes everything.
	macLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer macLn.Close()
	go func() {
		c, _ := macLn.Accept()
		if c == nil {
			return
		}
		defer c.Close()
		_, _ = io.Copy(c, c)
	}()
	macPort := macLn.Addr().(*net.TCPAddr).Port

	// os.MkdirTemp (not t.TempDir()) keeps the UDS path short enough to
	// stay under macOS's ~104-byte sun_path limit; t.TempDir() embeds the
	// test name and overruns it.
	sockDir, err := os.MkdirTemp("", "devm-agent-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "ssh-agent.sock")

	ln, err := listenAgentSock(sock)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { serveAgentBridge(ln, "127.0.0.1", macPort); close(done) }()
	t.Cleanup(func() { ln.Close(); <-done })

	fi, err := os.Stat(sock)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode %o, want 0600", fi.Mode().Perm())
	}

	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	msg := []byte("roundtrip bytes")
	if _, err := c.Write(msg); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatal(err)
	}
	if string(got) != string(msg) {
		t.Fatalf("got %q", got)
	}
}

func TestParseAgentBridgeFlags(t *testing.T) {
	got, err := parseAgentBridgeFlags([]string{"--sock", "/s.sock", "--mac-host", "10.0.0.1", "--mac-port", "2222"})
	if err != nil {
		t.Fatal(err)
	}
	want := agentBridgeFlags{sockPath: "/s.sock", macHost: "10.0.0.1", macPort: 2222}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	got, err = parseAgentBridgeFlags([]string{"--mac-host", "10.0.0.1", "--mac-port", "2222"})
	if err != nil {
		t.Fatal(err)
	}
	if got.sockPath != "/run/devm/ssh-agent.sock" {
		t.Fatalf("default sock = %q", got.sockPath)
	}

	for _, args := range [][]string{
		{"--mac-port", "2222"},
		{"--mac-host", "10.0.0.1"},
		{"--mac-host", "10.0.0.1", "--mac-port", "nope"},
		{"--bogus"},
	} {
		if _, err := parseAgentBridgeFlags(args); err == nil {
			t.Fatalf("%v: want an error", args)
		}
	}
}

func TestSSHAgentBridgeMain_MissingFlagsExit2(t *testing.T) {
	if rc := sshAgentBridgeMain([]string{"--mac-host", "10.0.0.1"}); rc != 2 {
		t.Fatalf("rc = %d, want 2", rc)
	}
}
