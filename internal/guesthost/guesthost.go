// Package guesthost names the ssh host alias of a project's VM,
// devm-<project>: the Host block devm writes to its ssh_config, the
// HostKeyAlias its known_hosts pins, the host every mutagen session's
// guest endpoint uses, and the host tart-mutagen-ssh maps back to a VM.
// It has no dependencies, so the small binaries can use it too.
package guesthost

import "strings"

const prefix = "devm-"

// For returns the ssh host alias of project's VM.
func For(project string) string {
	return prefix + project
}

// Project returns the VM name host stands for: host without For's
// prefix, or host itself when it has none.
func Project(host string) string {
	return strings.TrimPrefix(host, prefix)
}
