// Package gofmtcheck holds the conformance test that every Go file the
// repo tracks is gofmt-clean: TestEveryTrackedGoFileIsGofmtClean. It
// checks the same files as CI's gofmt step (`git ls-files '*.go'`), so
// `go test ./...` catches formatting drift before a push does.
package gofmtcheck
