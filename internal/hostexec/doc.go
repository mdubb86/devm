// Package hostexec holds the conformance test that lists every place
// devm's own code starts a process: TestEveryProcessStartIsReviewed.
// The guest writes every byte of a repo's or volume's Mac mirror, and a
// git run there acts on what the guest wrote (a fetch through its
// core.sshCommand, hooks, fsmonitor), so no reviewed site runs a git
// binary with a guest-writable tree as its working directory.
//
// It counts os/exec, os, syscall, x/sys/unix and pexec process starts;
// calls through devm's own wrappers that take the binary as a parameter
// (schema.DefaultExec, mutagen.OSExec, host.NewMutagenCLI); and,
// for devm's types that hold the binary they run in a field
// (mutagen.CLI.Binary, tart.Tart.Path), every composite literal of the
// type (through an alias the package declares, and a key or element
// literal that leaves the type out, through a named slice or map type
// the package declares, included), every conversion to it, and every
// assignment to a field of that name in any file. Those types keep the
// field exported because tests in other packages point it at a fake
// binary, which Go cannot allow to tests alone. It does not see a
// binary field written through a pointer to the field or by reflect; an
// alias, or a named slice or map type, declared in another package; a
// type declared inside a function; a type parameter; a dot-import; a
// process a dependency starts on its own (kardianos/service runs
// launchctl); or Go code outside cmd/ and internal/ (tools/, e2e/,
// image/), none of which is in the CLI or daemon.
package hostexec
