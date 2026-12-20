// Package helperwire is the request and reply the devm root helper
// (cmd/devm-helper) and its client (internal/helper) exchange over the
// helper's socket, one line of JSON each way, and the flag the
// installer's LaunchDaemon plist starts the helper with.
package helperwire

// LogStoreFlag names the helper's flag, without its dashes, for the log
// store it writes to.
const LogStoreFlag = "log-store"

// Request asks the helper to bind a socket.
type Request struct {
	Op    string `json:"op"`
	IP    string `json:"ip"`
	Port  int    `json:"port"`
	Proto string `json:"proto"`
}

// Reply is the helper's answer. On success the bound socket's FD rides
// the same message via SCM_RIGHTS.
type Reply struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	// InUse is set when the bind failed because another socket already
	// holds the address (EADDRINUSE).
	InUse bool `json:"in_use,omitempty"`
}
