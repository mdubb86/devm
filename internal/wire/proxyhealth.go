package wire

import (
	"fmt"
	"time"
)

type ProxyStatus string

const (
	ProxyOK      ProxyStatus = "ok"
	ProxyMissing ProxyStatus = "missing"
	ProxyStale   ProxyStatus = "stale"
)

// ProxyHealth is the daemon's per-project verdict on the iron-proxy: is
// it present and current, and does the project's config bind any
// host-scoped secrets (NeedsSecrets — informational; consumed by the
// CLI status renderer, format.go). Rebind reports the most recent
// outcome of the host's rebind of this project's guest-origin and
// ssh-jump listeners — nil when no rebind was attempted. PortClash is
// set when the iron-proxy is missing because another process holds one
// of its listen addresses.
type ProxyHealth struct {
	Status       ProxyStatus         `json:"status"`
	NeedsSecrets bool                `json:"needs_secrets"`
	Rebind       *RebindReport       `json:"rebind,omitempty"`
	PortClash    *IronProxyPortClash `json:"port_clash,omitempty"`
}

// RebindReport mirrors the ProxyServer's per-project RebindStatus for
// external consumers (CLI status renderer, tests). Omitted from JSON
// when nil.
type RebindReport struct {
	State     RebindState `json:"state"`
	Attempts  int         `json:"attempts"`
	LastError string      `json:"last_error,omitempty"`
}

// RebindState is one of the outcomes of the daemon-startup rebind pass
// (hostAdopter.adopt) and of SetProjectAddress. Read by /status to surface a
// stuck project to the user instead of silent limbo.
type RebindState string

const (
	RebindNotAttempted RebindState = "not_attempted"
	RebindPending      RebindState = "pending"
	RebindOK           RebindState = "ok"
	RebindFailed       RebindState = "failed"
)

// RebindStatus is the per-project outcome of a listener rebind.
// Attempts is the number of bind attempts made (retries increment).
// LastError is the final error string when State == RebindFailed;
// empty otherwise.
type RebindStatus struct {
	State     RebindState
	Attempts  int
	LastError string
}

// MergeRebind combines the operator's rebind outcome for a project
// (its browser listeners) with the host's (its guest-origin and
// ssh-jump listeners) into the one a reader sees: the worse of the
// two, the reasons of two failures joined. Either may be nil, for no
// rebind attempted on that side.
func MergeRebind(op, host *RebindReport) *RebindReport {
	switch {
	case op == nil:
		return host
	case host == nil:
		return op
	}
	if op.State == RebindFailed && host.State == RebindFailed {
		return &RebindReport{
			State: RebindFailed,
			// Each side retried on its own; a sum would describe no
			// rebind that ran, so this is the longest either tried.
			Attempts:  max(op.Attempts, host.Attempts),
			LastError: op.LastError + "; " + host.LastError,
		}
	}
	if rebindSeverity(host.State) > rebindSeverity(op.State) {
		return host
	}
	return op
}

// rebindSeverity orders rebind states from best to worst.
func rebindSeverity(s RebindState) int {
	switch s {
	case RebindNotAttempted:
		return 0
	case RebindOK:
		return 1
	case RebindPending:
		return 2
	case RebindFailed:
		return 3
	}
	panic(fmt.Sprintf("unknown rebind state %q", s))
}

// IronProxyPortClash is a listen address of a project's iron-proxy that
// another process held when iron-proxy was down. iron-proxy cannot bind
// it, and devm keeps a project's ports for its whole run, so no restart
// recovers: `devm stop && devm start` picks new ports.
type IronProxyPortClash struct {
	Listener string    `json:"listener"` // HTTP, HTTPS or DNS
	Proto    string    `json:"proto"`    // tcp or udp
	Addr     string    `json:"addr"`
	SeenAt   time.Time `json:"seen_at"`
}

// String names the clashing listener. The host's iron-proxy listeners
// name themselves with it too, so a listener reads the same in logs and
// errors.
func (c IronProxyPortClash) String() string {
	return fmt.Sprintf("%s listen %s/%s", c.Listener, c.Addr, c.Proto)
}
