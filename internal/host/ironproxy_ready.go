package host

import (
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/miekg/dns"

	"github.com/mdubb86/devm/internal/wire"
)

// Readiness budget for a freshly spawned iron-proxy: its listeners are
// probed every ironProxyReadyInterval until all answer or
// ironProxyReadyTimeout passes, then the process must still run after
// ironProxyStableWindow.
const (
	ironProxyReadyTimeout  = 2 * time.Second
	ironProxyReadyInterval = 100 * time.Millisecond
	// ironProxyStableWindow is shorter than supervisor.RestartDelay, so
	// an iron-proxy that exits right after its listeners answered is
	// still down between runs when the window ends.
	ironProxyStableWindow = 800 * time.Millisecond
)

// ironProxyReadinessQuery is the name the readiness check resolves.
// iron-proxy answers every A query with dns.proxy_ip; .invalid can
// never be a real name.
const ironProxyReadinessQuery = "devm-readiness.invalid."

// ironProxyListener is one address iron-proxy listens on.
type ironProxyListener struct {
	Name  string // HTTP, HTTPS or DNS
	Proto string // tcp or udp
	Addr  string
}

func (l ironProxyListener) String() string {
	return wire.IronProxyPortClash{Listener: l.Name, Proto: l.Proto, Addr: l.Addr}.String()
}

// listeners are c's listen addresses with the protocol iron-proxy binds
// each on: TCP for HTTP and HTTPS, UDP only for DNS (the protocols
// ironProxyPorts types its ports by).
func (c IronProxyConfig) listeners() []ironProxyListener {
	return []ironProxyListener{
		{Name: "HTTP", Proto: "tcp", Addr: c.HTTPListen},
		{Name: "HTTPS", Proto: "tcp", Addr: c.HTTPSListen},
		{Name: "DNS", Proto: "udp", Addr: c.DNSListen},
	}
}

// ironProxyListenerNotReadyError is a listener that never answered as
// iron-proxy does within the readiness budget.
type ironProxyListenerNotReadyError struct {
	Listener ironProxyListener
	Err      error
}

func (e *ironProxyListenerNotReadyError) Error() string {
	return fmt.Sprintf("iron-proxy %s not ready within %s: %v",
		e.Listener, ironProxyReadyTimeout, e.Err)
}

func (e *ironProxyListenerNotReadyError) Unwrap() error { return e.Err }

// ironProxyExitedError is a spawned iron-proxy that stopped running
// during its readiness check. Its listeners may have answered all the
// same: another process holding one of the addresses answers for it.
type ironProxyExitedError struct {
	Listeners []ironProxyListener
}

func (e *ironProxyExitedError) Error() string {
	names := make([]string, len(e.Listeners))
	for i, l := range e.Listeners {
		names[i] = l.String()
	}
	return fmt.Sprintf("iron-proxy exited after spawn, during its readiness check; another process may hold one of its listen addresses (%s)",
		strings.Join(names, ", "))
}

// waitIronProxyReady proves a freshly spawned iron-proxy with config c
// is serving: its HTTP and HTTPS listeners accept TCP connections, its
// DNS listener answers an A query over UDP with c.DNSProxyIP, and
// running (the supervisor's view of the spawned process) holds
// throughout and after ironProxyStableWindow. The running checks are
// what tell a squatter answering on one of the addresses from
// iron-proxy itself.
func waitIronProxyReady(c IronProxyConfig, running func() bool) error {
	listeners := c.listeners()
	deadline := time.Now().Add(ironProxyReadyTimeout)
	for {
		unready := firstUnreadyListener(listeners, c.DNSProxyIP)
		if !running() {
			return &ironProxyExitedError{Listeners: listeners}
		}
		if unready == nil {
			break
		}
		if !time.Now().Add(ironProxyReadyInterval).Before(deadline) {
			return unready
		}
		time.Sleep(ironProxyReadyInterval)
	}
	time.Sleep(ironProxyStableWindow)
	if !running() {
		return &ironProxyExitedError{Listeners: listeners}
	}
	return nil
}

// firstUnreadyListener probes each listener once and returns the first
// that does not answer as iron-proxy does, or nil when all do.
func firstUnreadyListener(listeners []ironProxyListener, proxyIP string) *ironProxyListenerNotReadyError {
	for _, l := range listeners {
		if err := probeIronProxyListener(l, proxyIP); err != nil {
			return &ironProxyListenerNotReadyError{Listener: l, Err: err}
		}
	}
	return nil
}

// probeIronProxyListener checks once that l answers as iron-proxy
// does: a TCP listener accepts a connection; the DNS listener answers
// an A query with proxyIP.
func probeIronProxyListener(l ironProxyListener, proxyIP string) error {
	switch l.Proto {
	case "tcp":
		conn, err := net.DialTimeout("tcp", l.Addr, ironProxyReadyInterval)
		if err != nil {
			return err
		}
		return conn.Close()
	case "udp":
		return probeIronProxyDNS(l.Addr, proxyIP)
	default:
		return fmt.Errorf("unknown protocol %q", l.Proto)
	}
}

// probeIronProxyDNS sends one A query over UDP to addr and checks the
// answer is exactly proxyIP.
func probeIronProxyDNS(addr, proxyIP string) error {
	q := new(dns.Msg)
	q.SetQuestion(ironProxyReadinessQuery, dns.TypeA)
	client := &dns.Client{Net: "udp", Timeout: ironProxyReadyInterval}
	resp, _, err := client.Exchange(q, addr)
	if err != nil {
		return fmt.Errorf("query %s A: %w", ironProxyReadinessQuery, err)
	}
	var got []string
	for _, rr := range resp.Answer {
		if a, ok := rr.(*dns.A); ok {
			got = append(got, a.A.String())
		}
	}
	if len(got) != 1 || got[0] != proxyIP {
		return fmt.Errorf("query %s A answered %v (rcode %s), want [%s]",
			ironProxyReadinessQuery, got, dns.RcodeToString[resp.Rcode], proxyIP)
	}
	return nil
}
