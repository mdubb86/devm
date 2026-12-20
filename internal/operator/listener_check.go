package operator

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/wire"
)

// operatorListenerRetryDelay is how long the operator's listener check
// waits before probing a project a second time. A var so tests can
// zero it.
var operatorListenerRetryDelay = 500 * time.Millisecond

// listenerProbeLabels lead the Host (and, on :443, the SNI) of the
// operator's listener probe, under the daemon's TLD. The "_devm."
// prefix is reserved to the daemon, so no user route can claim it, and
// no project's health route is "_devm._listener-probe": the browser
// proxy answers it itself, before any route lookup (ServeHTTP).
const listenerProbeLabels = "_devm._listener-probe."

func isListenerProbeHost(host string) bool {
	return strings.HasPrefix(host, listenerProbeLabels)
}

// probeTransport dials afresh for every probe: a pooled connection
// accepted before a listener died would still answer and hide it.
func probeTransport(tlsConfig *tls.Config) *http.Client {
	return &http.Client{
		Timeout: 2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: tlsConfig},
	}
}

// operatorListenerCheck watches the operator's browser listeners: each
// running project's :80 and :443 listeners must answer HTTP. One that
// fails two probes is closed and rebound. A project the address rule
// keeps bound whose listeners are missing, with no bind under way, is
// unhealthy and bound again through the rule.
type operatorListenerCheck struct {
	view   *operatorView
	proxy  *operatorProxy
	keeper *addressKeeper
	host   string
	// interval is how often run checks.
	interval time.Duration

	httpClient *http.Client
	// httpsOnce builds httpsClient, which trusts only the browser CA,
	// on the first :443 probe.
	httpsOnce   sync.Once
	httpsClient *http.Client
	httpsErr    error

	mu     sync.Mutex
	health map[string]bool
}

func newOperatorListenerCheck(view *operatorView, proxy *operatorProxy, keeper *addressKeeper, tld string, interval time.Duration) *operatorListenerCheck {
	return &operatorListenerCheck{
		view:       view,
		proxy:      proxy,
		keeper:     keeper,
		host:       listenerProbeLabels + tld,
		interval:   interval,
		httpClient: probeTransport(nil),
		health:     map[string]bool{},
	}
}

// run checks every interval until ctx ends.
func (c *operatorListenerCheck) run(ctx context.Context) {
	t := time.NewTicker(c.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.runOnce(ctx)
		}
	}
}

// runOnce checks every running project's listeners. A project it
// reaches no verdict on has none afterwards: one whose bind is under
// way, one the rule does not keep bound, and one a stop closed while
// it was being repaired.
func (c *operatorListenerCheck) runOnce(ctx context.Context) {
	judged := map[string]bool{}
	for _, project := range c.view.running() {
		pctx := daemonlog.WithProject(ctx, project)
		var healthy, known bool
		if ip, ok := c.proxy.bound(project); ok {
			healthy, known = c.checkBound(pctx, project, ip)
		} else {
			healthy, known = c.checkUnbound(pctx, project)
		}
		if known {
			judged[project] = true
			c.record(project, healthy)
		}
	}
	c.mu.Lock()
	for project := range c.health {
		if !judged[project] {
			delete(c.health, project)
		}
	}
	c.mu.Unlock()
}

// checkBound probes project's listeners, bound on ip, and repairs them
// after two failures.
func (c *operatorListenerCheck) checkBound(ctx context.Context, project, ip string) (healthy, known bool) {
	if c.probe(ctx, project) {
		return true, true
	}
	select {
	case <-ctx.Done():
		return false, true
	case <-time.After(operatorListenerRetryDelay):
	}
	if c.probe(ctx, project) {
		return true, true
	}
	return c.repair(ctx, project, ip)
}

// checkUnbound binds project's missing listeners again when the address
// rule keeps them bound and no bind is under way.
func (c *operatorListenerCheck) checkUnbound(ctx context.Context, project string) (healthy, known bool) {
	if s, ok := c.proxy.rebindStatus(project); ok && s.State == wire.RebindPending {
		return false, false
	}
	done, wantBound := c.keeper.apply(project)
	if !wantBound {
		return false, false
	}
	if done != nil {
		select {
		case <-ctx.Done():
			return false, true
		case <-done:
		}
	}
	if _, ok := c.proxy.bound(project); ok && c.probe(ctx, project) {
		daemonlog.Infof(ctx, "watchdog: drift on browser-listener for %s: unbound, rebound and recovered", project)
		return true, true
	}
	daemonlog.Errorf(ctx, "watchdog: drift on browser-listener for %s: unbound, and binding again failed", project)
	return false, true
}

// repair closes and rebinds project's listeners on ip, waits for the
// rebind and probes once more. known is false when a stop closed the
// listeners first: there is nothing to repair.
func (c *operatorListenerCheck) repair(ctx context.Context, project, ip string) (healthy, known bool) {
	done, reopened := c.proxy.reopen(ctx, project, ip)
	if !reopened {
		return false, false
	}
	select {
	case <-ctx.Done():
		return false, true
	case <-done:
	}
	if c.probe(ctx, project) {
		daemonlog.Infof(ctx, "watchdog: drift on browser-listener for %s: healthy → false, respawned and recovered", project)
		return true, true
	}
	daemonlog.Errorf(ctx, "watchdog: drift on browser-listener for %s: healthy → false, respawned but still unhealthy", project)
	return false, true
}

// probe reports whether both of project's listeners answer HTTP at all.
func (c *operatorListenerCheck) probe(ctx context.Context, project string) bool {
	httpAddr, httpsAddr, ok := c.proxy.listenAddrs(project)
	if !ok {
		return false
	}
	httpsClient, err := c.tlsClient()
	if err != nil {
		daemonlog.Errorf(ctx, "watchdog: browser-listener probe for %s: %v", project, err)
		return false
	}
	return c.probeOne(ctx, project, c.httpClient, "http://"+httpAddr+"/") &&
		c.probeOne(ctx, project, httpsClient, "https://"+httpsAddr+"/")
}

func (c *operatorListenerCheck) probeOne(ctx context.Context, project string, client *http.Client, url string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		daemonlog.Errorf(ctx, "watchdog: browser-listener probe for %s: %v", project, err)
		return false
	}
	req.Host = c.host
	resp, err := client.Do(req)
	if err != nil {
		daemonlog.Infof(ctx, "watchdog: browser-listener probe for %s at %s: %v", project, url, err)
		return false
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return true
}

// errBrowserRootUnreadable is a browser CA whose root PEM holds no
// certificate the probe can trust.
var errBrowserRootUnreadable = errors.New("the browser CA's root PEM holds no certificate")

// tlsClient is the :443 probe's client: it verifies the listener's
// certificate against the browser CA, for the probe's own name.
func (c *operatorListenerCheck) tlsClient() (*http.Client, error) {
	c.httpsOnce.Do(func() {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(c.proxy.browserCA.RootPEM()) {
			c.httpsErr = errBrowserRootUnreadable
			return
		}
		c.httpsClient = probeTransport(&tls.Config{RootCAs: pool, ServerName: c.host})
	})
	return c.httpsClient, c.httpsErr
}

func (c *operatorListenerCheck) record(project string, healthy bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.health[project] = healthy
}

// listenerHealth is project's verdict from the last pass; known is
// false when that pass reached none.
func (c *operatorListenerCheck) listenerHealth(project string) (healthy bool, known bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	healthy, known = c.health[project]
	return healthy, known
}
