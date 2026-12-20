package main

import (
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
)

// sshAgentBridgeMain runs the guest-side half of the ssh-agent bridge:
// a unix-socket listener on --sock, forwarding each accepted stream
// to --mac-host:--mac-port. No filtering here — the Mac-side bridge
// is where the filter lives. Returns 0 on clean shutdown (signal /
// socket closed), non-zero on fatal bind error.
func sshAgentBridgeMain(args []string) int {
	f, err := parseAgentBridgeFlags(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ssh-agent-bridge: %v\n", err)
		return 2
	}

	ln, err := listenAgentSock(f.sockPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ssh-agent-bridge: %v\n", err)
		return 1
	}
	defer ln.Close()
	serveAgentBridge(ln, f.macHost, f.macPort)
	return 0
}

// agentBridgeFlags is the parsed ssh-agent-bridge command line.
type agentBridgeFlags struct {
	sockPath string
	macHost  string
	macPort  int
}

// parseAgentBridgeFlags parses args; --mac-host and --mac-port are
// required.
func parseAgentBridgeFlags(args []string) (agentBridgeFlags, error) {
	fs := flag.NewFlagSet("ssh-agent-bridge", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var f agentBridgeFlags
	fs.StringVar(&f.sockPath, "sock", "/run/devm/ssh-agent.sock", "unix socket path")
	fs.StringVar(&f.macHost, "mac-host", "", "Mac-side NAT alias IP")
	fs.IntVar(&f.macPort, "mac-port", 0, "Mac-side bridge TCP port")
	if err := fs.Parse(args); err != nil {
		return agentBridgeFlags{}, err
	}
	if f.macHost == "" || f.macPort == 0 {
		return agentBridgeFlags{}, fmt.Errorf("--mac-host and --mac-port are required")
	}
	return f, nil
}

// listenAgentSock binds sockPath with 0600 perms. Connects succeed as
// soon as it returns, before serveAgentBridge accepts them.
func listenAgentSock(sockPath string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir: %w", err)
	}
	_ = os.Remove(sockPath)
	oldUmask := syscall.Umask(0o177) // ensure 0600 on created socket
	ln, err := net.Listen("unix", sockPath)
	syscall.Umask(oldUmask)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", sockPath, err)
	}
	return ln, nil
}

// serveAgentBridge splices each connection on ln to the Mac bridge
// until ln is closed.
func serveAgentBridge(ln net.Listener, macHost string, macPort int) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go spliceToMac(c, macHost, macPort)
	}
}

func spliceToMac(guest net.Conn, macHost string, macPort int) {
	defer guest.Close()
	mac, err := net.Dial("tcp", net.JoinHostPort(macHost, strconv.Itoa(macPort)))
	if err != nil {
		fmt.Fprintf(os.Stderr, "ssh-agent-bridge: dial %s:%d: %v\n", macHost, macPort, err)
		return
	}
	defer mac.Close()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(mac, guest)
		if t, ok := mac.(*net.TCPConn); ok {
			_ = t.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(guest, mac)
		if u, ok := guest.(*net.UnixConn); ok {
			_ = u.CloseWrite()
		}
	}()
	wg.Wait()
}
