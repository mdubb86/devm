// Package main is the devm root helper daemon.
//
// Runs as a root LaunchDaemon (com.devm.helper). On startup it
// provisions lo0 aliases for the devm project-IP pool (127.42.0.1..20),
// then serves bind requests from the user-mode devm daemon over a UDS
// at /var/run/devm-helper.sock. Each request is one line of JSON:
//
//	{"op":"bind","ip":"127.42.0.5","port":80,"proto":"tcp"}
//
// The helper binds the requested socket and hands the FD back via
// SCM_RIGHTS. Access control is the socket file's mode and owner alone:
// mode 0660, owner root, group _devm, so only root and _devm members can
// connect. There is no per-connection credential check. If the group
// cannot be set the socket keeps the group it was created with, not
// _devm, so the devm daemon cannot connect: it fails closed.
//
// With --log-store DIR (the installer passes
// identity.Config.HelperLogStoreDir, under /Library/Logs) it logs into
// that store, readable by the user so `devm logs` can show it; without
// it, to stderr.
//
// (prod identity values shown above; e2e install uses
// com.devm.e2e.helper, /var/run/devm-e2e-helper.sock, _devm-e2e, and
// 127.42.0.21..40 — see internal/identity.E2E.)
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"strconv"
	"strings"
	"syscall"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/helper/helperwire"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/logstore"
)

// cfg is this binary's compiled-in daemon identity (prod vs. e2e),
// loaded once at package init via the -X identity.Profile ldflag.
var cfg = identity.Load()

const usage = "usage: devm-helper [--" + helperwire.LogStoreFlag + " DIR]"

func main() {
	log.SetPrefix("devm-helper: ")
	log.SetFlags(log.LstdFlags)
	store, err := parseArgs(os.Args[1:])
	if err != nil {
		log.Fatalf("%v\n%s", err, usage)
	}
	if store != nil {
		// A helper that cannot log to its store still serves binds,
		// which every project's ports depend on; its log stays on
		// stderr, which launchd keeps in the helper's err file.
		if _, err := logToStore(*store); err != nil {
			daemonlog.Errorf(context.Background(), "%v; logging to stderr instead", err)
		}
	}
	if err := run(); err != nil {
		daemonlog.Errorf(context.Background(), "%v", err)
		os.Exit(1)
	}
}

// parseArgs returns the log store the helper writes to, nil when it
// was not given one, in which case it logs to stderr.
func parseArgs(args []string) (*string, error) {
	fs := flag.NewFlagSet("devm-helper", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	store := fs.String(helperwire.LogStoreFlag, "", "")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	set := false
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == helperwire.LogStoreFlag })
	if !set {
		return nil, nil
	}
	if *store == "" {
		return nil, fmt.Errorf("--%s is empty", helperwire.LogStoreFlag)
	}
	return store, nil
}

// logToStore makes the store at dir the destination of the helper's
// log: each line one JSON record with source daemonlog.SourceHelper, as
// the daemon writes its own. The store and its segments are readable by
// their group, which they take from the dir above (devm's group, so the
// user's `devm logs` can read them), and by no one else.
func logToStore(dir string) (*logstore.Writer, error) {
	w, err := logstore.OpenWriterWith(dir, logstore.Options{Limits: logstore.ChildLimits, DirMode: 0o750, FileMode: 0o640})
	if err != nil {
		return nil, err
	}
	// The record's source names the helper; the prefix would repeat it.
	log.SetPrefix("")
	daemonlog.Install(w, daemonlog.SourceHelper)
	return w, nil
}

func run() error {
	if err := provisionAliases(); err != nil {
		return fmt.Errorf("provision aliases: %w", err)
	}
	return serve()
}

// provisionAliases adds each pool address as an lo0 alias. Idempotent:
// re-adding an existing alias succeeds with no output on macOS.
func provisionAliases() error {
	for _, ip := range cfg.PoolIPs() {
		cmd := exec.Command("/sbin/ifconfig", "lo0", "alias", ip, "up")
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("ifconfig lo0 alias %s: %w (%s)", ip, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// serve opens the UDS, handles one request per accepted connection, and
// closes. Runs until a SIGTERM/SIGINT arrives (launchd's `bootout` sends
// SIGTERM) or Accept fails outright.
func serve() error {
	socketPath := cfg.HelperSocketPath
	_ = os.Remove(socketPath) // remove any stale socket from a prior run
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return fmt.Errorf("listen %s: %w", socketPath, err)
	}
	defer ln.Close()
	defer os.Remove(socketPath)

	// Without this, SIGTERM (what launchctl bootout sends) kills the
	// process before any deferred cleanup runs, leaving the UDS file on
	// disk — a stale socket a subsequent install/status probe trips
	// over. Catching the signal lets serve return normally instead, so
	// the defers above unlink the socket before we exit.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		ln.Close() // unblocks the Accept loop below
	}()

	// Chmod to 0660; chown to root:cfg.GroupName() (root is default; only
	// chgrp needed). The group is created at install time; if it doesn't
	// exist, chmod still applies and the devm daemon cannot connect until
	// install completes.
	if err := os.Chmod(socketPath, 0o660); err != nil {
		return fmt.Errorf("chmod %s: %w", socketPath, err)
	}
	grp, err := lookupDevmGroup()
	if err != nil {
		log.Printf("group %s not found (%v); the devm daemon cannot connect to %s until install creates it", cfg.GroupName(), err, socketPath)
	} else if err := os.Chown(socketPath, 0, grp); err != nil {
		log.Printf("chgrp %s to %s: %v; the devm daemon cannot connect to it", socketPath, cfg.GroupName(), err)
	}

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil // graceful shutdown: ln.Close() above caused this Accept error
			}
			log.Printf("accept: %v", err)
			continue
		}
		go handle(conn)
	}
}

// handle reads exactly one line of JSON, replies with a JSON status,
// and — on success — passes the newly-bound FD via SCM_RIGHTS.
func handle(conn net.Conn) {
	defer conn.Close()
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return
	}

	br := bufio.NewReader(uc)
	line, err := br.ReadBytes('\n')
	if err != nil {
		return
	}
	req, err := parseRequest(bytes.TrimRight(line, "\n"))
	if err != nil {
		writeErr(uc, err.Error())
		return
	}
	if err := validateIPInPool(req.IP); err != nil {
		writeErr(uc, err.Error())
		return
	}
	if req.Proto != "tcp" {
		writeErr(uc, "unsupported proto: "+req.Proto)
		return
	}

	fd, err := bindTCP(req.IP, req.Port)
	if err != nil {
		resp, _ := json.Marshal(bindErrorReply(err))
		_, _ = uc.Write(resp)
		return
	}

	// Reply payload = JSON status; FD rides SCM_RIGHTS on the same write.
	resp, _ := json.Marshal(helperwire.Reply{OK: true})
	oob := syscall.UnixRights(fd)
	if _, _, err := uc.WriteMsgUnix(resp, oob, nil); err != nil {
		log.Printf("write reply: %v", err)
		syscall.Close(fd)
		return
	}
	// Wait for the client to close the unix socket before closing our
	// fd copy. On macOS, closing the sender's fd before the client's
	// recvmsg has consumed the SCM_RIGHTS message leaves the client's
	// dup'd fd in a broken state where its first Accept returns a
	// connection whose Read sees EOF with no data. Read-to-EOF here
	// (returns when the client closes its end of the unix socket)
	// serializes the close.
	_, _ = uc.Read(make([]byte, 1))
	syscall.Close(fd)
}

func writeErr(uc *net.UnixConn, msg string) {
	resp, _ := json.Marshal(helperwire.Reply{OK: false, Error: msg})
	_, _ = uc.Write(resp)
}

// bindErrorReply is the reply to a failed bind. It says when another
// socket holds the address, which the daemon's pool-IP check relies on.
func bindErrorReply(err error) helperwire.Reply {
	return helperwire.Reply{OK: false, Error: err.Error(), InUse: errors.Is(err, syscall.EADDRINUSE)}
}

// parseRequest decodes a bind request. Rejects unknown ops early.
func parseRequest(raw []byte) (helperwire.Request, error) {
	var req helperwire.Request
	if err := json.Unmarshal(raw, &req); err != nil {
		return req, err
	}
	if req.Op == "" {
		return req, errors.New("missing op")
	}
	if req.Op != "bind" {
		return req, fmt.Errorf("unknown op: %s", req.Op)
	}
	return req, nil
}

// validateIPInPool returns nil iff ip is exactly a devm pool address
// (127.42.0.N for N in cfg.PoolStart..cfg.PoolEnd).
func validateIPInPool(ip string) error {
	for _, pooled := range cfg.PoolIPs() {
		if ip == pooled {
			return nil
		}
	}
	return fmt.Errorf("ip not in devm pool: %s", ip)
}

// bindTCP opens a TCP listening socket bound to ip:port and returns the
// FD. The caller is responsible for closing it (we duplicate via
// SCM_RIGHTS, so the client's copy stays open after our syscall.Close).
func bindTCP(ip string, port int) (int, error) {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		return 0, fmt.Errorf("socket: %w", err)
	}
	if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); err != nil {
		syscall.Close(fd)
		return 0, fmt.Errorf("setsockopt SO_REUSEADDR: %w", err)
	}
	addr := &syscall.SockaddrInet4{Port: port}
	copy(addr.Addr[:], net.ParseIP(ip).To4())
	if err := syscall.Bind(fd, addr); err != nil {
		syscall.Close(fd)
		return 0, fmt.Errorf("bind %s:%d: %w", ip, port, err)
	}
	if err := syscall.Listen(fd, 128); err != nil {
		syscall.Close(fd)
		return 0, fmt.Errorf("listen %s:%d: %w", ip, port, err)
	}
	return fd, nil
}

// lookupDevmGroup returns the numeric gid for cfg's helper group.
// Returns an error if the group doesn't exist (install hasn't run yet).
func lookupDevmGroup() (int, error) {
	g, err := user.LookupGroup(cfg.GroupName())
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(g.Gid)
}
