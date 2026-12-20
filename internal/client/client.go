// Package client is the CLI's side of the daemon's Unix-socket API: one
// method per endpoint, decoding the answers into the wire types and
// relaying streamed progress to the terminal.
package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"syscall"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/wire"
)

// Client talks to the devm service over its Unix domain socket: health
// and build checks plus every project endpoint the CLI calls.
type Client struct {
	httpClient *http.Client
}

// New returns a Client targeting cfg.SocketPath().
func New(cfg identity.Config) *Client { return NewWithSocket(cfg.SocketPath()) }

// NewWithSocket returns a Client targeting the given socket.
// Tests use this with a temp socket.
//
// No client-level Timeout — long-running endpoints like /project/start
// (which clones+boots a VM and runs provisioning) can take minutes.
// Per-request callers control timeout via context.WithTimeout.
func NewWithSocket(socketPath string) *Client {
	return &Client{
		httpClient: &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
					if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) {
						return nil, &DaemonDownError{Socket: socketPath}
					}
					return conn, err
				},
			},
		},
	}
}

// DaemonDownError means no daemon serves Socket: there is no socket,
// or nothing listens on it.
type DaemonDownError struct{ Socket string }

func (e *DaemonDownError) Error() string {
	return fmt.Sprintf("the devm daemon is not running (nothing answers on %s); start it with `devm service start`", e.Socket)
}

// send is every Client call's round trip. A daemon that is not running
// comes back as the bare *DaemonDownError, without the request line
// http.Client wraps it in.
func (c *Client) send(req *http.Request) (*http.Response, error) {
	resp, err := c.httpClient.Do(req)
	var down *DaemonDownError
	if errors.As(err, &down) {
		return nil, down
	}
	return resp, err
}

// Health returns nil if the service is up and responsive.
func (c *Client) Health(ctx context.Context) error {
	resp, err := c.do(ctx, "GET", "/health")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("service unhealthy: status %d", resp.StatusCode)
	}
	return nil
}

// BuildInfo returns the build identity the service reports. The CLI
// compares it with its own to tell when the daemon runs a different
// build (cmd/devm main.go, internal/installer service.go, orchestrator
// daemon_probe.go).
func (c *Client) BuildInfo(ctx context.Context) (wire.Build, error) {
	resp, err := c.do(ctx, "GET", "/version")
	if err != nil {
		return wire.Build{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return wire.Build{}, fmt.Errorf("version request failed: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return wire.Build{}, err
	}
	var b wire.Build
	if err := json.Unmarshal(body, &b); err != nil {
		return wire.Build{}, fmt.Errorf("parse version response: %w", err)
	}
	return b, nil
}

// Handshake returns the daemon's build identity and, when name is
// non-empty, that project's iron-proxy health — one round-trip for the
// fingerprint-drift check plus the heal decision daemon-touching commands
// need to make.
func (c *Client) Handshake(ctx context.Context, name string) (wire.HandshakeResponse, error) {
	resp, err := c.do(ctx, "GET", "/handshake?name="+url.QueryEscape(name))
	if err != nil {
		return wire.HandshakeResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return wire.HandshakeResponse{}, fmt.Errorf("handshake request failed: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return wire.HandshakeResponse{}, err
	}
	var out wire.HandshakeResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return wire.HandshakeResponse{}, fmt.Errorf("parse handshake response: %w", err)
	}
	return out, nil
}

// StatusAll returns a cross-project status summary — one entry per
// project the daemon has a persisted StateSnapshot for, combining VM
// running state with iron-proxy health. Backs `devm status --all`.
func (c *Client) StatusAll(ctx context.Context) ([]wire.ProjectStatus, error) {
	resp, err := c.do(ctx, "GET", "/status/all")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("status/all request failed: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var out []wire.ProjectStatus
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("parse status/all response: %w", err)
	}
	return out, nil
}

// Available returns true if the service is reachable. Used by CLI
// commands to decide whether to surface a warning, route through
// the service, etc. Errors are swallowed — "not available" is a
// normal state.
func (c *Client) Available(ctx context.Context) bool {
	return c.Health(ctx) == nil
}

func (c *Client) do(ctx context.Context, method, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://localhost"+path, nil)
	if err != nil {
		return nil, err
	}
	return c.send(req)
}
