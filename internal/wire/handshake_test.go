package wire

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The menu app and the CLI decode /handshake; this pins its JSON
// byte for byte.
func TestHandshakeResponse_JSONUnchanged(t *testing.T) {
	resp := HandshakeResponse{
		Build: Build{Version: "v1.2.3", Commit: "abc1234", Date: "2026-12-14T00:00:00Z", Fingerprint: "fp-9f8e", BinaryPath: "/usr/local/bin/devm"},
		Proxy: &ProxyHealth{
			Status:       ProxyMissing,
			NeedsSecrets: true,
			Rebind:       &RebindReport{State: RebindFailed, Attempts: 3, LastError: "bind: address in use"},
			PortClash:    &IronProxyPortClash{Listener: "HTTPS", Proto: "tcp", Addr: "127.0.0.1:8443", SeenAt: time.Date(2026, 12, 14, 9, 30, 0, 0, time.FixedZone("", -8*3600))},
		},
	}
	got, err := json.Marshal(resp)
	require.NoError(t, err)
	require.Equal(t, `{"build":{"version":"v1.2.3","commit":"abc1234","date":"2026-12-14T00:00:00Z","fingerprint":"fp-9f8e","binary_path":"/usr/local/bin/devm"},"proxy":{"status":"missing","needs_secrets":true,"rebind":{"state":"failed","attempts":3,"last_error":"bind: address in use"},"port_clash":{"listener":"HTTPS","proto":"tcp","addr":"127.0.0.1:8443","seen_at":"2026-12-14T09:30:00-08:00"}}}`, string(got))
}
