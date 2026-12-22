package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/config"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/termsafe"
)

// resolveProject is how every command that acts on a project finds it
// (TestEveryProjectCommandResolvesThroughResolveProject): the project
// folder found from the cwd, and the project the daemon says the folder
// belongs to. The folder's devm.yaml can be edited at any time,
// project.name included, so the name it gives stands only when the
// folder's record holds it; the daemon refuses it otherwise.
func resolveProject(ident identity.Config) (LocalProject, error) {
	found, err := discoverProjectFn()
	if err != nil {
		return LocalProject{}, err
	}
	name, err := client.New(ident).ResolveProject(context.Background(), found.MacCwd, found.Name)
	if err != nil {
		return LocalProject{}, err
	}
	return LocalProject{Name: name, MacCwd: found.MacCwd}, nil
}

// inProjectFolder reports whether the cwd is in a project folder: a
// devm.yaml in it or a parent. It asks the daemon nothing, and says
// nothing of whose project the folder is.
func inProjectFolder() bool {
	_, err := discoverProjectFn()
	return !errors.Is(err, config.ErrNoConfig)
}

// waitingOut receives the line saying what a command waits for on its
// project; tests capture it.
var waitingOut io.Writer = os.Stderr

// printWaiting tells the user what their command waits for: busy, the
// daemon's description of what holds the project.
func printWaiting(busy string) {
	fmt.Fprintf(waitingOut, "waiting: %s\n", termsafe.String(busy))
}
