package main

import (
	"fmt"
	"net"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/identity"
)

func TestParseRequest_Bind_OK(t *testing.T) {
	req, err := parseRequest([]byte(`{"op":"bind","ip":"127.42.0.5","port":80,"proto":"tcp"}`))
	assert.NoError(t, err)
	assert.Equal(t, "bind", req.Op)
	assert.Equal(t, "127.42.0.5", req.IP)
	assert.Equal(t, 80, req.Port)
	assert.Equal(t, "tcp", req.Proto)
}

func TestParseRequest_BadJSON_Errors(t *testing.T) {
	_, err := parseRequest([]byte(`{`))
	assert.Error(t, err)
}

func TestParseRequest_UnknownOp_Errors(t *testing.T) {
	_, err := parseRequest([]byte(`{"op":"nuke","ip":"127.42.0.5","port":80,"proto":"tcp"}`))
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "op")
}

func TestValidateIPInPool_OK(t *testing.T) {
	// validateIPInPool reads the package-level cfg, which defaults to
	// identity.Prod (Profile is only overridden via an ldflag at build
	// time, never in `go test`).
	for i := identity.Prod.PoolStart; i <= identity.Prod.PoolEnd; i++ {
		ip := "127.42.0." + itoa(i)
		assert.NoError(t, validateIPInPool(ip), "IP %s should be in pool", ip)
	}
}

func TestValidateIPInPool_OutOfRange_Errors(t *testing.T) {
	for _, bad := range []string{
		"127.42.0." + itoa(identity.Prod.PoolStart-1),
		"127.42.0." + itoa(identity.Prod.PoolEnd+1),
		"127.42.0.100", "127.0.0.1", "192.168.1.1", "notanip",
	} {
		err := validateIPInPool(bad)
		assert.Error(t, err, "IP %s should NOT be in pool", bad)
	}
}

// itoa is a local helper to avoid importing strconv in the test file preamble;
// keeps the test focused on the two functions under test.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [8]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return strings.TrimLeft(string(buf[:]), "\x00")
}

// A bind on an address another listening socket holds is answered
// in_use; the daemon's pool-IP check reads that field.
func TestBindErrorReply_AddressHeldIsInUse(t *testing.T) {
	held, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer held.Close()
	port := held.Addr().(*net.TCPAddr).Port

	_, err = bindTCP("127.0.0.1", port)
	require.Error(t, err)
	reply := bindErrorReply(err)
	assert.True(t, reply.InUse, reply.Error)
	assert.False(t, reply.OK)
}

func TestBindErrorReply_OtherFailureIsNotInUse(t *testing.T) {
	reply := bindErrorReply(fmt.Errorf("bind 127.42.0.5:22: %w", syscall.EACCES))
	assert.False(t, reply.InUse)
	assert.Contains(t, reply.Error, "permission denied")
}
