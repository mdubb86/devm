package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// resolveEndpoint is the daemon's /resolve route on the per-project
// guest-API listener. Softnet forwards guest TCP 192.168.127.1:81 to
// that listener (see cmd/gdevm/pop.go's popEndpoint for the pattern).
const resolveEndpoint = "http://192.168.127.1:81/resolve"

// resolveBody is the on-wire shape POST /resolve expects. Mirrors
// internal/host.ResolveRequest.
type resolveBody struct {
	GuestPath string `json:"guest_path"`
}

const resolveUsage = `usage: devm resolve <path>

Print the Mac-side mirror path for <path> to stdout.

<path> can be absolute (/home/devm/repo/foo.txt) or relative to the
current directory. The guest absolutizes the path before posting it
to the daemon.

Exit codes:
  0  <path> is inside a known workspace; stdout holds the Mac path.
  1  Transport error reaching the daemon, or a daemon 5xx.
  2  <path> is not inside any known devm workspace, or the <path>
     argument is missing or malformed.

Flags:
  -h, --help          Print this help.
`

// resolveMain implements `devm resolve`. Returns the process exit code.
func resolveMain(args []string) int {
	return runResolve(args, resolveEndpoint)
}

// runResolve is the testable body of resolveMain: the endpoint is
// injected so tests can swap in an httptest server.
func runResolve(args []string, endpoint string) int {
	var path string

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			fmt.Print(resolveUsage)
			return 0
		default:
			if strings.HasPrefix(args[i], "-") {
				fmt.Fprintf(os.Stderr, "devm resolve: unknown flag %q\n%s", args[i], resolveUsage)
				return 2
			}
			if path != "" {
				fmt.Fprintf(os.Stderr, "devm resolve: unexpected extra arg %q\n%s", args[i], resolveUsage)
				return 2
			}
			path = args[i]
		}
	}

	if path == "" {
		fmt.Fprint(os.Stderr, "devm resolve: <path> is required\n"+resolveUsage)
		return 2
	}

	absPath, err := absolutizeGuestPath(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "devm resolve: %v\n", err)
		return 1
	}

	return doResolvePost(endpoint, absPath)
}

// doResolvePost sends the resolve request and translates the daemon's
// response into a process exit code. On 200, the daemon's body — a
// single line holding the Mac mirror path — is forwarded verbatim to
// stdout. A 404 is exit 2 ("not in any mirror"); anything else is
// exit 1.
func doResolvePost(endpoint, guestPath string) int {
	body, _ := json.Marshal(resolveBody{GuestPath: guestPath})
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		fmt.Fprintf(os.Stderr, "devm resolve: %v\n", err)
		return 1
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "devm resolve: cannot reach devm daemon on 192.168.127.1:81 — is the VM properly started?\n%v\n", err)
		return 1
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusOK {
		fmt.Print(string(respBody))
		return 0
	}
	fmt.Fprintf(os.Stderr, "devm resolve: daemon returned %d: %s\n", resp.StatusCode, strings.TrimSpace(string(respBody)))
	if resp.StatusCode == http.StatusNotFound {
		return 2
	}
	return 1
}
