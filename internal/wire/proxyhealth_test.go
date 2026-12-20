package wire

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMergeRebind(t *testing.T) {
	ok := &RebindReport{State: RebindOK, Attempts: 1}
	pending := &RebindReport{State: RebindPending, Attempts: 2}
	opFailed := &RebindReport{State: RebindFailed, Attempts: 3, LastError: "bind :80: in use"}
	hostFailed := &RebindReport{State: RebindFailed, Attempts: 1, LastError: "ssh rebind: no known_hosts"}
	for _, tc := range []struct {
		name     string
		op, host *RebindReport
		want     *RebindReport
	}{
		{"both nil", nil, nil, nil},
		{"operator only", ok, nil, ok},
		{"host only", nil, hostFailed, hostFailed},
		{"ok and ok", ok, ok, ok},
		{"ok and failed", ok, hostFailed, hostFailed},
		{"pending and ok", pending, ok, pending},
		{"failed and pending", opFailed, pending, opFailed},
		{"failed and failed", opFailed, hostFailed, &RebindReport{
			State: RebindFailed, Attempts: 3,
			LastError: "bind :80: in use; ssh rebind: no known_hosts",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, MergeRebind(tc.op, tc.host))
		})
	}
}

func TestIronProxyPortClash_StringUnchanged(t *testing.T) {
	c := IronProxyPortClash{Listener: "HTTPS", Proto: "tcp", Addr: "127.0.0.1:8443"}
	require.Equal(t, "HTTPS listen 127.0.0.1:8443/tcp", c.String())
}
