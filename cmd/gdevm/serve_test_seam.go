package main

import "sync"

// This file holds serveMain's test-observability seam, kept apart from
// serve.go so the daemon's actual startup/shutdown logic isn't mixed
// with test-only plumbing. Nothing here does anything in production:
// the address is never read outside tests, and the hook is nil unless a
// test sets it.

var (
	servedAddrMu sync.Mutex
	servedAddr   string
)

// setServeAddrForTest records the actual bound address once the
// listener starts. It's harmless in production (any caller could read
// the current bound addr) but only tests care, since
// DEVM_SERVE_ADDR=127.0.0.1:0 picks an ephemeral port whose
// number isn't known until net.Listen returns.
func setServeAddrForTest(addr string) {
	servedAddrMu.Lock()
	defer servedAddrMu.Unlock()
	servedAddr = addr
}

// readServeAddrForTest returns the last address a running serveMain
// bound, or "" if none is currently up.
func readServeAddrForTest() string {
	servedAddrMu.Lock()
	defer servedAddrMu.Unlock()
	return servedAddr
}

// addrPublishedHookForTest, when non-nil, is invoked synchronously by
// serveMain immediately after it publishes the bound address via
// setServeAddrForTest — the same instant a test polling
// readServeAddrForTest would first observe it. A test uses this to send
// itself a signal from exactly that point in serveMain's own goroutine,
// which proves deterministically whether the shutdown signal handler
// was already registered by then: if it wasn't, the signal hits
// OS-default disposition and kills the process outright rather than
// being caught. Always nil outside tests.
var addrPublishedHookForTest func()

// runEventHookForTest, when non-nil, is called at named points of a
// run: "started" (bash, its forwarder and reaper are running),
// "forward" and "forwarded" (before and after a read of its output is
// passed on), "output-ended" (the forwarder read the output's end),
// "reaped" (bash reaped), "catching-up" (the reaper passes on the
// output bash left), "exit-seen" (an attached stream saw bash exit),
// "catch-up-frame" (it wrote an output frame queued before that) and
// "exit-frame" (it wrote the exit frame). A test blocks in it to force
// an order between them. Always nil outside tests.
var runEventHookForTest func(event string)

func runEventForTest(event string) {
	if h := runEventHookForTest; h != nil {
		h(event)
	}
}
