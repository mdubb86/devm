// Package guestbin embeds the guest side of devm, the devm binary that
// devm ships into the VM via the provisioning bundle.
//
// The embed is uncompressed (matches internal/docker/embed.go's runc
// shim) — the binary is small and provisioning-time extraction is
// trivial.
package guestbin

import (
	_ "embed"
)

//go:generate sh -c "cd ../../ && GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o internal/guestbin/embed/devm ./cmd/gdevm"

//go:embed embed/devm
var devmBin []byte

// Devm returns the compiled linux/arm64 devm binary bytes for the
// provisioning bundle (internal/devmbundle) to write to
// /opt/devm/bin/devm. The install.sh bin/* loop then symlinks it to
// /usr/local/bin/devm. Subcommands: pop, propose, run.
func Devm() []byte { return devmBin }
