// Package shimargs is the setsid shim's command line: the flag names
// the shim (cmd/devm-setsid-shim) parses and the argument list devm
// starts it with. It embeds nothing, so the shim can import it.
package shimargs

// The shim's flags, without their dashes.
const (
	// LogStore is the log store the child's output is written to.
	LogStore = "log-store"
	// Source is the source of the child's records.
	Source = "source"
	// Project is the project of the child's records.
	Project = "project"
)

// Args is the shim's argument list for running child with its output
// written to the log store at store, as records under source and, when
// it is not empty, project.
func Args(store, source, project string, child []string) []string {
	args := []string{"--" + LogStore, store, "--" + Source, source}
	if project != "" {
		args = append(args, "--"+Project, project)
	}
	return append(append(args, "--"), child...)
}
