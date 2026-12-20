package host

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/mdubb86/devm/internal/softnet"
	"github.com/mdubb86/devm/internal/supervisor"
)

// listenTCP holds a TCP listener on a free loopback port for the test.
func listenTCP(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(softnet.HostLoopIP, "0"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().String()
}

// freeTCPAddr is a loopback TCP address nothing listens on.
func freeTCPAddr(t *testing.T) string {
	t.Helper()
	p, err := pickTCPPort()
	require.NoError(t, err)
	return p.listenAddr()
}

// serveDNS answers every A query on a free loopback UDP port with ip.
func serveDNS(t *testing.T, ip string) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", net.JoinHostPort(softnet.HostLoopIP, "0"))
	require.NoError(t, err)
	serveDNSOn(t, pc, ip)
	return pc.LocalAddr().String()
}

func serveDNSOn(t *testing.T, pc net.PacketConn, ip string) *dns.Server {
	t.Helper()
	srv := &dns.Server{PacketConn: pc, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		for _, q := range r.Question {
			m.Answer = append(m.Answer, &dns.A{
				Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET},
				A:   net.ParseIP(ip),
			})
		}
		_ = w.WriteMsg(m)
	})}
	started := make(chan struct{})
	srv.NotifyStartedFunc = func() { close(started) }
	go func() { _ = srv.ActivateAndServe() }()
	<-started
	t.Cleanup(func() { _ = srv.Shutdown() })
	return srv
}

// silentUDP holds a UDP socket that reads queries and never answers:
// another process squatting the DNS port.
func silentUDP(t *testing.T) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", net.JoinHostPort(softnet.HostLoopIP, "0"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = pc.Close() })
	return pc.LocalAddr().String()
}

func alwaysRunning() bool { return true }

func TestWaitIronProxyReady_AcceptsAServingIronProxy(t *testing.T) {
	c := IronProxyConfig{
		HTTPListen:  listenTCP(t),
		HTTPSListen: listenTCP(t),
		DNSListen:   serveDNS(t, interceptedEgressIP),
		DNSProxyIP:  interceptedEgressIP,
	}
	require.NoError(t, waitIronProxyReady(c, alwaysRunning))
}

func TestWaitIronProxyReady_RejectsAWrongDNSAnswer(t *testing.T) {
	c := IronProxyConfig{
		HTTPListen:  listenTCP(t),
		HTTPSListen: listenTCP(t),
		DNSListen:   serveDNS(t, "10.9.8.7"),
		DNSProxyIP:  interceptedEgressIP,
	}
	err := waitIronProxyReady(c, alwaysRunning)
	var notReady *ironProxyListenerNotReadyError
	require.ErrorAs(t, err, &notReady)
	assert.Equal(t, ironProxyListener{Name: "DNS", Proto: "udp", Addr: c.DNSListen}, notReady.Listener)
	assert.Contains(t, err.Error(), c.DNSListen+"/udp")
	assert.Contains(t, err.Error(), "10.9.8.7")
}

func TestWaitIronProxyReady_RejectsNoDNSAnswer(t *testing.T) {
	for name, addr := range map[string]func(*testing.T) string{
		"silent squatter": silentUDP,
		"nothing bound": func(t *testing.T) string {
			p, err := pickUDPPort()
			require.NoError(t, err)
			return p.listenAddr()
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := IronProxyConfig{
				HTTPListen:  listenTCP(t),
				HTTPSListen: listenTCP(t),
				DNSListen:   addr(t),
				DNSProxyIP:  interceptedEgressIP,
			}
			err := waitIronProxyReady(c, alwaysRunning)
			var notReady *ironProxyListenerNotReadyError
			require.ErrorAs(t, err, &notReady)
			assert.Equal(t, ironProxyListener{Name: "DNS", Proto: "udp", Addr: c.DNSListen}, notReady.Listener)
			assert.Contains(t, err.Error(), "DNS listen "+c.DNSListen+"/udp")
		})
	}
}

func TestWaitIronProxyReady_RejectsATCPListenerNobodyAccepts(t *testing.T) {
	c := IronProxyConfig{
		HTTPListen:  listenTCP(t),
		HTTPSListen: freeTCPAddr(t),
		DNSListen:   serveDNS(t, interceptedEgressIP),
		DNSProxyIP:  interceptedEgressIP,
	}
	err := waitIronProxyReady(c, alwaysRunning)
	var notReady *ironProxyListenerNotReadyError
	require.ErrorAs(t, err, &notReady)
	assert.Equal(t, ironProxyListener{Name: "HTTPS", Proto: "tcp", Addr: c.HTTPSListen}, notReady.Listener)
	assert.Contains(t, err.Error(), "HTTPS listen "+c.HTTPSListen+"/tcp")
}

// A squatter on a listen address answers the probes, while the
// iron-proxy that lost the bind has exited.
func TestWaitIronProxyReady_RejectsAnExitedProcessBehindASquatter(t *testing.T) {
	c := IronProxyConfig{
		HTTPListen:  listenTCP(t),
		HTTPSListen: listenTCP(t),
		DNSListen:   serveDNS(t, interceptedEgressIP),
		DNSProxyIP:  interceptedEgressIP,
	}
	err := waitIronProxyReady(c, func() bool { return false })
	var exited *ironProxyExitedError
	require.ErrorAs(t, err, &exited)
	for _, want := range []string{
		"iron-proxy exited after spawn",
		"HTTP listen " + c.HTTPListen + "/tcp",
		"HTTPS listen " + c.HTTPSListen + "/tcp",
		"DNS listen " + c.DNSListen + "/udp",
	} {
		assert.Contains(t, err.Error(), want)
	}
}

// An iron-proxy that exited with nothing answering in its place is
// reported as exited, not as a listener that never answered.
func TestWaitIronProxyReady_ReportsAnExitBeforeItsListenersAnswer(t *testing.T) {
	c := IronProxyConfig{
		HTTPListen:  freeTCPAddr(t),
		HTTPSListen: freeTCPAddr(t),
		DNSListen:   silentUDP(t),
		DNSProxyIP:  interceptedEgressIP,
	}
	err := waitIronProxyReady(c, func() bool { return false })
	var exited *ironProxyExitedError
	require.ErrorAs(t, err, &exited)
}

// The supervisor's restart backoff can catch a crash-looping iron-proxy
// between runs only after its listeners answered; the stability window
// sees it down.
func TestWaitIronProxyReady_RejectsAProcessThatExitsAfterItsListenersAnswer(t *testing.T) {
	c := IronProxyConfig{
		HTTPListen:  listenTCP(t),
		HTTPSListen: listenTCP(t),
		DNSListen:   serveDNS(t, interceptedEgressIP),
		DNSProxyIP:  interceptedEgressIP,
	}
	var calls atomic.Int32
	running := func() bool { return calls.Add(1) == 1 }
	err := waitIronProxyReady(c, running)
	var exited *ironProxyExitedError
	require.ErrorAs(t, err, &exited)
	assert.GreaterOrEqual(t, calls.Load(), int32(2))
}

// fakeIronProxyScript is the fake iron-proxy's process. On SIGTERM (a
// supervisor stop) it says "stop" and waits for the test to answer
// before it exits, so the test releases the fake's listeners while the
// process still runs: the stop, which returns only once the process is
// gone, then finds the ports free, as it does for a real iron-proxy.
// The sleep gets none of the shell's pipes, so the shell's exit ends
// its output.
const fakeIronProxyScript = `trap 'kill $s 2>/dev/null; echo stop; read _; exit 0' TERM
sleep 60 </dev/null >/dev/null 2>&1 & s=$!
echo ready
wait $s
`

// serveFakeIronProxy stands in for a spawned iron-proxy: it listens on
// c's HTTP and HTTPS addresses, answers DNS on c's DNS address with
// c.DNSProxyIP, and registers a live process for projectID with sup, as
// the readiness check requires. Like iron-proxy, its listeners are
// released by the time a stop of that process returns. Everything is
// released when the test ends.
func serveFakeIronProxy(t *testing.T, sup *supervisor.Supervisor, projectID string, c IronProxyConfig) error {
	t.Helper()
	var closers []func()
	closeAll := func() {
		for _, release := range closers {
			release()
		}
	}
	for _, addr := range []string{c.HTTPListen, c.HTTPSListen} {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			closeAll()
			return err
		}
		closers = append(closers, func() { _ = ln.Close() })
	}
	pc, err := net.ListenPacket("udp", c.DNSListen)
	if err != nil {
		closeAll()
		return err
	}
	srv := serveDNSOn(t, pc, c.DNSProxyIP)
	closers = append(closers, func() { _ = srv.Shutdown() })

	cmd := exec.Command("/bin/sh", "-c", fakeIronProxyScript)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		closeAll()
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		closeAll()
		return err
	}
	if err := cmd.Start(); err != nil {
		closeAll()
		return err
	}
	lines := bufio.NewScanner(stdout)
	if !lines.Scan() || lines.Text() != "ready" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		closeAll()
		return fmt.Errorf("fake iron-proxy process did not start: %q, %v", lines.Text(), lines.Err())
	}
	released := make(chan struct{})
	go func() {
		// "stop" on SIGTERM; end of output when it is killed outright.
		stopping := lines.Scan() && lines.Text() == "stop"
		closeAll()
		if stopping {
			_, _ = io.WriteString(stdin, "\n")
		}
		_ = cmd.Wait()
		close(released)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		<-released
	})
	return sup.Adopt(supervisor.Key{ProjectID: projectID, Role: supervisor.RoleProxy}, heldProcess(t, cmd.Process.Pid))
}

// As for a real iron-proxy, the fake's ports are free once its stop
// returns: a probe straight after the stop sees none of them held.
func TestServeFakeIronProxy_ReleasesItsPortsBeforeItsStopReturns(t *testing.T) {
	sup := supervisor.New()
	ports, err := pickIronProxyPorts()
	require.NoError(t, err)
	c := ports.listenOn(IronProxyConfig{DNSProxyIP: interceptedEgressIP})
	for range 5 {
		require.NoError(t, serveFakeIronProxy(t, sup, "fake-release", c))
		require.NoError(t, sup.Stop(context.Background(), supervisor.Key{ProjectID: "fake-release", Role: supervisor.RoleProxy}))
		for _, l := range c.listeners() {
			held, err := listenerHeld(l)
			require.NoError(t, err)
			require.False(t, held, "%s still held after the fake's stop returned", l)
		}
	}
}

// fakeIronProxySpawn is an ironProxySpawn that serves a fake iron-proxy
// (serveFakeIronProxy) on the addresses of the config file cmd names,
// in place of running the shim and iron-proxy.
func fakeIronProxySpawn(t *testing.T) func(context.Context, *supervisor.Supervisor, supervisor.Key, *exec.Cmd, func() bool, supervisor.ShimStore) error {
	return func(_ context.Context, sup *supervisor.Supervisor, key supervisor.Key, cmd *exec.Cmd, _ func() bool, _ supervisor.ShimStore) error {
		return serveFakeIronProxy(t, sup, key.ProjectID, ironProxyConfigOfCmd(t, cmd))
	}
}

// ironProxyConfigOfCmd reads the listen addresses and DNS proxy IP from
// the config file an iron-proxy command line passes with -config.
func ironProxyConfigOfCmd(t *testing.T, cmd *exec.Cmd) IronProxyConfig {
	t.Helper()
	i := slices.Index(cmd.Args, "-config")
	require.True(t, i >= 0 && i+1 < len(cmd.Args), "no -config in %v", cmd.Args)
	blob, err := os.ReadFile(cmd.Args[i+1])
	require.NoError(t, err)
	var raw struct {
		DNS struct {
			Listen  string `yaml:"listen"`
			ProxyIP string `yaml:"proxy_ip"`
		} `yaml:"dns"`
		Proxy struct {
			HTTPListen  string `yaml:"http_listen"`
			HTTPSListen string `yaml:"https_listen"`
		} `yaml:"proxy"`
	}
	require.NoError(t, yaml.Unmarshal(blob, &raw))
	return IronProxyConfig{
		HTTPListen:  raw.Proxy.HTTPListen,
		HTTPSListen: raw.Proxy.HTTPSListen,
		DNSListen:   raw.DNS.Listen,
		DNSProxyIP:  raw.DNS.ProxyIP,
	}
}
