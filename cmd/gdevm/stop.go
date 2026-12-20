package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
)

// stopMain implements `devm stop <name>`. POSTs /v1/stop?name=<name>
// to the devm serve daemon, which SIGTERMs the run's process group
// with a short grace window before SIGKILL. Returns 0 on success, 1
// if the run is unknown, could not be stopped, or the daemon is
// unreachable.
func stopMain(args []string) int {
	if len(args) == 0 || args[0] == "" {
		fmt.Fprintln(os.Stderr, "usage: devm stop <name>")
		return 2
	}
	name := args[0]

	u := clientURL("/v1/stop") + "?name=" + url.QueryEscape(name)
	ctx, cancel := context.WithTimeout(context.Background(), shortClientTimeout+stopRunLimit())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "devm stop: build request: %v\n", err)
		return 1
	}
	resp, err := clientDo(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "devm stop: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return 0
	}
	// Non-204: forward the server's error body to stderr.
	_, _ = io.Copy(os.Stderr, resp.Body)
	return 1
}
