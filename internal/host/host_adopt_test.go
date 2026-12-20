package host

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/hostapi"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/softnet"
	"github.com/mdubb86/devm/internal/sshkeys"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/mdubb86/devm/internal/wire"
)

// adoptTestProject is the project a previous daemon left running in
// the adopt tests: its VM runs, its iron-proxy is a stand-in process,
// and its applied config serves web.adoptp.test.
const adoptTestProject = "adoptp"

// adoptFixture is a host a previous daemon left adoptTestProject
// running for. Its helper hands out loopback listeners, the project's
// softnet acks every expose map and passes it to exposed, passes each
// FORWARDING policy it is sent to policies and each contract probe to
// probed, and the
// project's sshd presents the project's managed host key at every
// address.
type adoptFixture struct {
	cfg      identity.Config
	cache    *StateCache
	routes   *route.Routes
	proxy    *ProxyServer
	adopter  *hostAdopter
	svc      *hostService
	host     hostv1.HostServiceClient
	exposed  chan []softnet.ExposePort
	policies chan softnetPolicy
	probed   chan struct{}
}

// runningCheck is a watchdog check that finds the project's VM
// running.
type runningCheck struct{ project string }

func (runningCheck) Name() string { return "running" }

func (c runningCheck) Run(_ context.Context, cache *StateCache, _ GroundTruth) (bool, error) {
	cache.SetVMState(c.project, VMRunning)
	return false, nil
}

func newAdoptFixture(t *testing.T) *adoptFixture {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	resetIronProxyState(t)
	cfg := identity.Prod
	const project = adoptTestProject

	require.NoError(t, WriteStateSnapshot(cfg, project, StateSnapshot{
		Cfg: schema.Config{
			Project: schema.Project{Name: project},
			Services: schema.OrderedMapOf(map[string]schema.Service{
				"web": {Port: 3000, Hostname: "web.adoptp.test"},
			}),
		},
	}))
	policyDir, err := os.MkdirTemp("", "adpol")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(policyDir) })
	cfgPath, err := IronProxyConfigPath(cfg, project)
	require.NoError(t, err)
	require.NoError(t, writeIronProxyConfig(cfgPath, IronProxyConfig{
		HTTPListen:   "127.0.0.1:18080",
		HTTPSListen:  "127.0.0.1:18443",
		DNSListen:    "127.0.0.1:18053",
		DNSProxyIP:   "192.0.2.1",
		CACertPath:   "/tmp/ca.crt",
		CAKeyPath:    "/tmp/ca.key",
		PolicyTarget: "unix://" + filepath.Join(policyDir, "p.sock"),
	}))
	t.Cleanup(func() { policyAuthority.PurgeProject(project) })

	sn := serveAdoptSoftnet(t, cfg, project)
	serveProjectSSHD(t, cfg, project)

	cache := NewStateCache()
	routes := route.New(cfg.TLD)
	hub := watchStores(cache, routes, ironProxyState)
	_, guestCA := newTestCAs(t, cfg)
	proxy := NewProxyServer(cfg, routes, guestCA)
	t.Cleanup(func() {
		proxy.StopAll()
		closeGuestAPIListener(project)
		softnetState.del(project)
		exposeClaims.release(project)
	})

	adopter := &hostAdopter{
		life:        t.Context(),
		cfg:         cfg,
		sup:         supervisor.New(),
		tr:          tart.New(),
		vms:         staticTartList{vms: []tart.VM{{Name: project, Running: true}}},
		proxy:       proxy,
		locks:       NewProjectLocks(),
		starts:      &StartStopRegistry{},
		starter:     &startRunner{ident: cfg},
		watchdog:    NewStateWatchdog(cache, nil, []Check{runningCheck{project}}, time.Hour),
		adoptedExit: func(supervisor.Key) {},
		discover: func(context.Context) ([]DiscoveredIronProxy, error) {
			return []DiscoveredIronProxy{{Process: standInProxy(t), ProjectID: project}}, nil
		},
	}
	svc := &hostService{watch: hub, adopter: adopter}
	hc, closeHost, err := Dial(svc)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeHost()) })
	return &adoptFixture{cfg: cfg, cache: cache, routes: routes, proxy: proxy, adopter: adopter, svc: svc, host: hc, exposed: sn.exposed, policies: sn.policies, probed: sn.probed}
}

// softnetPolicy is a setPolicy request a fake softnet was sent.
type softnetPolicy struct {
	Policy  string    `json:"policy"`
	Targets *Endpoint `json:"forward_targets"`
}

// adoptSoftnet is what a fake softnet was sent.
type adoptSoftnet struct {
	exposed  chan []softnet.ExposePort
	policies chan softnetPolicy
	probed   chan struct{}
}

// serveAdoptSoftnet stands in for project's surviving softnet at its
// control socket: it acks every expose map and passes it on, passes on
// every policy, and answers and passes on every contract probe. It
// handles one connection at a time, in the order they arrive, so a
// probe is passed on only after every request sent before it.
func serveAdoptSoftnet(t *testing.T, cfg identity.Config, project string) adoptSoftnet {
	t.Helper()
	require.NoError(t, ensureSoftnetSockDir(SoftnetSockDir(cfg)))
	sock := SoftnetControlSock(cfg, project)
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close(); os.Remove(sock) })
	sn := adoptSoftnet{
		exposed:  make(chan []softnet.ExposePort, 32),
		policies: make(chan softnetPolicy, 32),
		probed:   make(chan struct{}, 32),
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			func(c net.Conn) {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadString('\n')
				if err != nil {
					return
				}
				switch {
				case strings.Contains(line, `"op":"setExposeMap"`):
					var req struct {
						Expose []softnet.ExposePort `json:"expose"`
					}
					if json.Unmarshal([]byte(line), &req) == nil {
						sn.exposed <- req.Expose
					}
					_, _ = c.Write([]byte(`{"ok":true,"results":[]}` + "\n"))
				case strings.Contains(line, `"op":"setPolicy"`):
					var p softnetPolicy
					if json.Unmarshal([]byte(line), &p) == nil {
						sn.policies <- p
					}
				case strings.Contains(line, `"op":"getContract"`):
					_, _ = c.Write([]byte(`{"ok":true,"sha":"` + softnet.ContractSHA + `"}` + "\n"))
					sn.probed <- struct{}{}
				}
			}(c)
		}
	}()
	return sn
}

// serveProjectSSHD answers every address's :22 with an sshd presenting
// project's managed host key.
func serveProjectSSHD(t *testing.T, cfg identity.Config, project string) {
	t.Helper()
	priv, _, err := sshkeys.EnsureProjectHostKey(cfg, project)
	require.NoError(t, err)
	signer, err := ssh.ParsePrivateKey(priv)
	require.NoError(t, err)
	addr := fakeSSHD(t, signer)
	orig := sshVerifyAddr
	sshVerifyAddr = func(string) string { return addr }
	t.Cleanup(func() { sshVerifyAddr = orig })
}

// waitExposed returns the first expose map the project's softnet is
// sent.
func (f *adoptFixture) waitExposed(t *testing.T) []softnet.ExposePort {
	t.Helper()
	select {
	case ports := <-f.exposed:
		return ports
	case <-time.After(10 * time.Second):
		t.Fatal("the project's softnet was sent no expose map")
		return nil
	}
}

// lastExposed returns the last expose map the project's softnet has
// been sent, or nil when it was sent none since the last call.
func (f *adoptFixture) lastExposed() []softnet.ExposePort {
	var last []softnet.ExposePort
	for {
		select {
		case ports := <-f.exposed:
			last = ports
		default:
			return last
		}
	}
}

// openProjectListeners returns every listener the daemon holds for
// project, by kind, requiring each to be open.
func openProjectListeners(t *testing.T, proxy *ProxyServer, project string) map[string]net.Listener {
	t.Helper()
	proxy.mu.Lock()
	pl := proxy.perProj[project]
	proxy.mu.Unlock()
	all := map[string]net.Listener{
		"guest http":   pl.guestHTTP,
		"guest https":  pl.guestHTTPS,
		"ssh jump":     pl.jumpListener,
		"agent bridge": pl.agentBridgeLn,
	}
	if v, ok := guestAPIListeners.Load(project); ok {
		all["guest API"] = v.(net.Listener)
	}
	open := map[string]net.Listener{}
	for what, ln := range all {
		if ln == nil {
			continue
		}
		require.False(t, listenerClosed(t, ln), "the %s listener is open", what)
		open[what] = ln
	}
	return open
}

// assertListenersClosed asserts every listener in lns is closed.
func assertListenersClosed(t *testing.T, lns map[string]net.Listener) {
	t.Helper()
	for what, ln := range lns {
		assert.True(t, listenerClosed(t, ln), "the %s listener is closed", what)
	}
}

// exposeClaimsOf is the host ports project claims.
func exposeClaimsOf(project string) []string {
	exposeClaims.mu.Lock()
	defer exposeClaims.mu.Unlock()
	var keys []string
	for k, o := range exposeClaims.owner {
		if o == project {
			keys = append(keys, k)
		}
	}
	return keys
}

// listenerClosed reports whether ln has been closed.
func listenerClosed(t *testing.T, ln net.Listener) bool {
	t.Helper()
	if l, ok := ln.(*limitedListener); ok {
		ln = l.Listener
	}
	sc, ok := ln.(syscall.Conn)
	require.True(t, ok, "%T exposes no socket", ln)
	raw, err := sc.SyscallConn()
	require.NoError(t, err)
	return raw.Control(func(uintptr) {}) != nil
}

// waitRebound waits for the project's proxy listeners to be bound
// again.
func (f *adoptFixture) waitRebound(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		st, ok := f.proxy.RebindStatus(adoptTestProject)
		return ok && st.State == wire.RebindOK
	}, 10*time.Second, 10*time.Millisecond, "the project's listeners were not bound again")
}

// assertAddressed asserts the project's address is ip everywhere the
// host holds it: ironProxyState, its routes, and the expose map its
// softnet was sent.
func (f *adoptFixture) assertAddressed(t *testing.T, ip string, exposed []softnet.ExposePort) {
	t.Helper()
	info, ok := ironProxyState.get(adoptTestProject)
	require.True(t, ok)
	assert.Equal(t, ip, info.ProjectIP)
	web, ok := findRoute(f.routes, "web.adoptp.test")
	require.True(t, ok, "the project's route is installed")
	assert.Equal(t, ip, web.BackendHost, "the route dials the address")
	health, ok := f.routes.Lookup("_devm."+adoptTestProject+"."+f.cfg.TLD, adoptTestProject)
	require.True(t, ok, "the reserved health route is installed")
	assert.Equal(t, ip, health.BackendHost)
	require.NotEmpty(t, exposed)
	for _, p := range exposed {
		assert.Equal(t, ip, p.BindIP, "the expose map binds the address")
	}
}

func TestAdopt_SecondCallRefused(t *testing.T) {
	f := newAdoptFixture(t)
	addresses := map[string]string{adoptTestProject: "127.42.0.7"}
	_, err := f.host.AdoptProjects(t.Context(), &hostv1.AdoptProjectsRequest{Addresses: addresses})
	require.NoError(t, err)
	f.waitRebound(t)

	_, err = f.host.AdoptProjects(t.Context(), &hostv1.AdoptProjectsRequest{Addresses: addresses})

	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "error: %v", err)
}

// An adopt given the project's address takes the project in on it:
// nothing is left unaddressed, and the host binds the address, its
// routes dial it and its softnet exposes on it.
func TestAdopt_TakesInTheGivenAddress(t *testing.T) {
	f := newAdoptFixture(t)

	resp, err := f.host.AdoptProjects(t.Context(), &hostv1.AdoptProjectsRequest{Addresses: map[string]string{adoptTestProject: "127.42.0.7"}})

	require.NoError(t, err)
	assert.Empty(t, resp.GetUnaddressed())
	f.waitRebound(t)
	f.assertAddressed(t, "127.42.0.7", f.waitExposed(t))
}

// An address for a project the host finds nothing of is ignored: the
// adopt succeeds and the host holds nothing for it.
func TestAdopt_AnAddressOfAProjectNotFoundIsIgnored(t *testing.T) {
	f := newAdoptFixture(t)
	f.adopter.discover = func(context.Context) ([]DiscoveredIronProxy, error) { return nil, nil }

	resp, err := f.host.AdoptProjects(t.Context(), &hostv1.AdoptProjectsRequest{Addresses: map[string]string{"gone": "127.42.0.9"}})

	require.NoError(t, err)
	assert.Empty(t, resp.GetUnaddressed())
	_, ok := ironProxyState.get("gone")
	assert.False(t, ok, "the host holds an address for a project it did not find")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	watch, err := f.host.Watch(ctx, &hostv1.WatchRequest{})
	require.NoError(t, err)
	assert.NotContains(t, recvFullState(t, watch), "gone")
}

// A watcher open before adopt is told of what adopt takes in: adopt
// writes only the stores the watch hub is hooked into.
func TestAdopt_WritesReachAWatcher(t *testing.T) {
	f := newAdoptFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	watch, err := f.host.Watch(ctx, &hostv1.WatchRequest{})
	require.NoError(t, err)
	recvFullState(t, watch)

	_, err = f.host.AdoptProjects(t.Context(), &hostv1.AdoptProjectsRequest{Addresses: map[string]string{adoptTestProject: "127.42.0.7"}})
	require.NoError(t, err)
	f.waitRebound(t)

	for {
		rec := recvEvent(t, watch).GetProject()
		if rec.GetProject() == adoptTestProject && rec.GetAddressBound() {
			return
		}
	}
}

// An adopted project the host found no address for is addressed by a
// move: the host binds the address, its routes dial it, its softnet
// exposes on it, and its listeners are bound there.
func TestSetProjectAddress_AddressesAnUnaddressedProject(t *testing.T) {
	f := setAddressFixture(t)

	_, err := f.host.SetProjectAddress(t.Context(), &hostv1.SetProjectAddressRequest{Project: adoptTestProject, ProjectIp: "127.42.0.4"})

	require.NoError(t, err)
	f.assertAddressed(t, "127.42.0.4", f.waitExposed(t))
	st, ok := f.proxy.RebindStatus(adoptTestProject)
	require.True(t, ok)
	assert.Equal(t, wire.RebindOK, st.State, "the project's host listeners are bound on its address")
}

// setAddressFixture is an adoptFixture whose host has adopted the
// project with no address.
func setAddressFixture(t *testing.T) *adoptFixture {
	t.Helper()
	f := newAdoptFixture(t)
	resp, err := f.host.AdoptProjects(t.Context(), &hostv1.AdoptProjectsRequest{})
	require.NoError(t, err)
	require.Equal(t, []string{adoptTestProject}, resp.GetUnaddressed())
	return f
}

func TestSetProjectAddress_NotRunningIsRefused(t *testing.T) {
	f := setAddressFixture(t)
	f.cache.SetVMState(adoptTestProject, VMStopped)

	_, err := f.host.SetProjectAddress(t.Context(), &hostv1.SetProjectAddressRequest{Project: adoptTestProject, ProjectIp: "127.42.0.4"})

	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "error: %v", err)
	assert.Contains(t, status.Convert(err).Message(), "adoptp is not running")
	info, _ := ironProxyState.get(adoptTestProject)
	assert.Empty(t, info.ProjectIP, "a refused move binds nothing")
}

// A move of an addressed project drops the routes that dial its old
// address while that address is still the project's, and brings the
// project up on the new one.
func TestSetProjectAddress_DropsRoutesBeforeMoving(t *testing.T) {
	f := setAddressFixture(t)
	_, err := f.host.SetProjectAddress(t.Context(), &hostv1.SetProjectAddressRequest{Project: adoptTestProject, ProjectIp: "127.42.0.4"})
	require.NoError(t, err)
	f.lastExposed()
	var heldAtDrop []string
	orig := dropUserRoutesFn
	t.Cleanup(func() { dropUserRoutesFn = orig })
	dropUserRoutesFn = func(ctx context.Context, routes *route.Routes, proxy *ProxyServer, project string) error {
		info, _ := ironProxyState.get(project)
		heldAtDrop = append(heldAtDrop, info.ProjectIP)
		return orig(ctx, routes, proxy, project)
	}

	_, err = f.host.SetProjectAddress(t.Context(), &hostv1.SetProjectAddressRequest{Project: adoptTestProject, ProjectIp: "127.42.0.5"})

	require.NoError(t, err)
	require.NotEmpty(t, heldAtDrop, "the move drops the routes that dial the old address")
	assert.Equal(t, "127.42.0.4", heldAtDrop[0], "the routes go while the old address is still the project's")
	f.assertAddressed(t, "127.42.0.5", f.lastExposed())
}

// A move closes every listener bound for the project's old address.
func TestSetProjectAddress_MoveClosesTheOldListeners(t *testing.T) {
	f := setAddressFixture(t)
	_, err := f.host.SetProjectAddress(t.Context(), &hostv1.SetProjectAddressRequest{Project: adoptTestProject, ProjectIp: "127.42.0.4"})
	require.NoError(t, err)
	_, _, err = f.proxy.StartSSHJumpListeners(adoptTestProject, f.cfg.RuntimeDir(), nil)
	require.NoError(t, err)
	old := openProjectListeners(t, f.proxy, adoptTestProject)
	require.Len(t, old, 5, "every host listener kind is bound before the move")

	_, err = f.host.SetProjectAddress(t.Context(), &hostv1.SetProjectAddressRequest{Project: adoptTestProject, ProjectIp: "127.42.0.5"})
	require.NoError(t, err)

	assertListenersClosed(t, old)
}

// A move answers with the host's revision once its writes are
// published, and a refused one carries it as a status detail.
func TestSetProjectAddress_CarriesSettledRevision(t *testing.T) {
	f := setAddressFixture(t)

	resp, err := f.host.SetProjectAddress(t.Context(), &hostv1.SetProjectAddressRequest{Project: adoptTestProject, ProjectIp: "127.42.0.4"})
	require.NoError(t, err)
	assert.NotZero(t, resp.GetSettledRevision())
	assert.Equal(t, f.svc.watch.revision(), resp.GetSettledRevision())

	f.cache.SetVMState(adoptTestProject, VMStopped)
	_, err = f.host.SetProjectAddress(t.Context(), &hostv1.SetProjectAddressRequest{Project: adoptTestProject, ProjectIp: "127.42.0.5"})
	require.Equal(t, codes.FailedPrecondition, status.Code(err), "error: %v", err)
	settled := hostapi.SettledRevisionOf(err)
	require.NotNil(t, settled, "the refusal carries the settled revision: %v", err)
	assert.Equal(t, f.svc.watch.revision(), *settled)
}

func TestSetProjectAddress_ReinstallsReservedRoutes(t *testing.T) {
	f := setAddressFixture(t)
	_, ok := f.routes.Lookup("_devm."+adoptTestProject+"."+f.cfg.TLD, adoptTestProject)
	require.False(t, ok, "an unaddressed project has no reserved route")

	_, err := f.host.SetProjectAddress(t.Context(), &hostv1.SetProjectAddressRequest{Project: adoptTestProject, ProjectIp: "127.42.0.4"})
	require.NoError(t, err)

	for host, port := range map[string]int{
		"_devm.":   route.DevmServePort,
		"files.":   route.FilestashServePort,
		"preview.": route.DevmServePort,
	} {
		rt, ok := f.routes.Lookup(host+adoptTestProject+"."+f.cfg.TLD, adoptTestProject)
		require.True(t, ok, "the reserved route %s is installed", host)
		assert.Equal(t, "127.42.0.4", rt.BackendHost)
		assert.Equal(t, port, rt.BackendPort)
	}
}

// A move that fails once the address is bound is undone: the project
// holds no address, no route and no listener, and a later move of it
// is not refused.
func TestSetProjectAddress_ForeignSSHDFails(t *testing.T) {
	f := setAddressFixture(t)
	own := sshVerifyAddr
	foreign, _ := genSigner(t)
	addr := fakeSSHD(t, foreign)
	sshVerifyAddr = func(string) string { return addr }
	// The project reaches one Mac service of its own and the ssh-jump
	// pair, as an ssh-enabled project does.
	const macService = 5432
	jumpPort, bridgePort, err := f.proxy.StartSSHJumpListeners(adoptTestProject, f.cfg.RuntimeDir(), nil)
	require.NoError(t, err)
	before, _ := ironProxyState.get(adoptTestProject)
	before.MacPorts = []int{macService, jumpPort, bridgePort}
	ironProxyState.put(adoptTestProject, before)

	_, err = f.host.SetProjectAddress(t.Context(), &hostv1.SetProjectAddressRequest{Project: adoptTestProject, ProjectIp: "127.42.0.4"})

	assert.Equal(t, codes.Internal, status.Code(err), "error: %v", err)
	assert.Contains(t, status.Convert(err).Message(), "host key mismatch")
	info, ok := ironProxyState.get(adoptTestProject)
	require.True(t, ok)
	assert.Empty(t, info.ProjectIP, "a failed move leaves the project with no address")
	assert.Empty(t, f.routes.AllByProject()[adoptTestProject], "a failed move leaves no route dialing its address")
	_, ok = f.proxy.RebindStatus(adoptTestProject)
	assert.False(t, ok, "a failed move leaves no proxy listener")
	_, ok = guestAPIListeners.Load(adoptTestProject)
	assert.False(t, ok, "a failed move leaves no guest-API listener")
	assert.Zero(t, info.GuestHTTPPort, "a failed move leaves no guest-origin port")
	assert.Zero(t, info.GuestHTTPSPort, "a failed move leaves no guest-origin port")
	assert.Zero(t, info.GuestAPIPort, "a failed move leaves no guest-API port")
	assert.Equal(t, []int{macService}, info.MacPorts, "a failed move leaves no ssh-jump port the guest may reach")
	assert.Equal(t, before.HTTPPort, info.HTTPPort, "iron-proxy's own ports stay")
	assert.Equal(t, before.HTTPSPort, info.HTTPSPort, "iron-proxy's own ports stay")
	exposed := f.lastExposed()
	require.NotNil(t, exposed, "the rollback pushes an expose map")
	assert.Empty(t, exposed, "a failed move leaves softnet exposing nothing")
	assert.Empty(t, exposeClaimsOf(adoptTestProject), "a failed move leaves no host port claimed")

	sshVerifyAddr = own
	_, err = f.host.SetProjectAddress(t.Context(), &hostv1.SetProjectAddressRequest{Project: adoptTestProject, ProjectIp: "127.42.0.4"})
	require.NoError(t, err, "a move after a failed one is not refused")
}

// A move whose guest-origin listeners cannot be bound fails and is
// undone, rather than reporting success without them and the ssh-jump
// pair bound after them.
func TestSetProjectAddress_GuestOriginBindFailureRollsBack(t *testing.T) {
	f := setAddressFixture(t)
	origListen := listenGuestOriginFn
	t.Cleanup(func() { listenGuestOriginFn = origListen })
	listenGuestOriginFn = func() (net.Listener, net.Listener, error) {
		return nil, nil, errors.New("no guest-origin port")
	}

	_, err := f.host.SetProjectAddress(t.Context(), &hostv1.SetProjectAddressRequest{Project: adoptTestProject, ProjectIp: "127.42.0.4"})

	require.Equal(t, codes.Internal, status.Code(err), "error: %v", err)
	assert.Contains(t, status.Convert(err).Message(), "no guest-origin port")
	info, ok := ironProxyState.get(adoptTestProject)
	require.True(t, ok)
	assert.Empty(t, info.ProjectIP, "the failed move leaves the project with no address")
	_, ok = f.proxy.RebindStatus(adoptTestProject)
	assert.False(t, ok, "the failed move leaves no proxy listener")
}

func TestSetProjectAddress_NoBaselineIsRefused(t *testing.T) {
	f := setAddressFixture(t)
	require.NoError(t, RemoveStateCfg(f.cfg, adoptTestProject))

	_, err := f.host.SetProjectAddress(t.Context(), &hostv1.SetProjectAddressRequest{Project: adoptTestProject, ProjectIp: "127.42.0.4"})

	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "error: %v", err)
	assert.Contains(t, status.Convert(err).Message(), "never finished provisioning")
	info, _ := ironProxyState.get(adoptTestProject)
	assert.Empty(t, info.ProjectIP, "a refused move binds nothing")
}

func TestAdopt_BadAddressEntryIsInvalidArgument(t *testing.T) {
	for name, addresses := range map[string]map[string]string{
		"bad project": {"../evil": "127.42.0.4"},
		"no address":  {adoptTestProject: ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAdoptFixture(t)

			_, err := f.host.AdoptProjects(t.Context(), &hostv1.AdoptProjectsRequest{Addresses: addresses})

			assert.Equal(t, codes.InvalidArgument, status.Code(err), "error: %v", err)
			_, ok := ironProxyState.get(adoptTestProject)
			assert.False(t, ok, "a refused adopt takes nothing in")
			_, err = f.host.AdoptProjects(t.Context(), &hostv1.AdoptProjectsRequest{})
			assert.NoError(t, err, "a refused adopt does not count as the host's one adopt")
		})
	}
}

// An unaddressed adopted project is pushed no FORWARDING policy at
// adopt; SetProjectAddress pushes it exactly one, carrying the
// guest-origin and guest-API ports bound for the new address.
func TestSetProjectAddress_IsTheFirstForwardingPush(t *testing.T) {
	f := setAddressFixture(t)
	select {
	case <-f.probed:
	case <-time.After(10 * time.Second):
		t.Fatal("adopt's softnet pass never finished")
	}
	select {
	case p := <-f.policies:
		t.Fatalf("an unaddressed project was pushed a %s policy at adopt", p.Policy)
	default:
	}

	_, err := f.host.SetProjectAddress(t.Context(), &hostv1.SetProjectAddressRequest{Project: adoptTestProject, ProjectIp: "127.42.0.4"})
	require.NoError(t, err)

	info, ok := ironProxyState.get(adoptTestProject)
	require.True(t, ok)
	require.NotZero(t, info.GuestHTTPPort)
	require.NotZero(t, info.GuestAPIPort)
	select {
	case p := <-f.policies:
		assert.Equal(t, "FORWARDING", p.Policy)
		require.NotNil(t, p.Targets)
		assert.Equal(t, ironProxyListenAddr(info.GuestHTTPPort), p.Targets.GuestHTTP)
		assert.Equal(t, ironProxyListenAddr(info.GuestHTTPSPort), p.Targets.GuestHTTPS)
		assert.Equal(t, ironProxyListenAddr(info.GuestAPIPort), p.Targets.GuestAPI)
	case <-time.After(10 * time.Second):
		t.Fatal("SetProjectAddress pushed no FORWARDING policy")
	}
	_, err = probeSoftnetContract(adoptTestProject, SoftnetControlSock(f.cfg, adoptTestProject))
	require.NoError(t, err)
	<-f.probed
	select {
	case p := <-f.policies:
		t.Fatalf("a second %s policy was pushed: %+v", p.Policy, p.Targets)
	default:
	}
}
