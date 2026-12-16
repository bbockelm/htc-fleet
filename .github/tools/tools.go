//go:build tools

// Package tools pins the programs that CI builds, so that go.sum verifies them
// and Dependabot updates them. Nothing imports it.
package tools

import (
	_ "github.com/golangci/golangci-lint/v2/cmd/golangci-lint"
	_ "github.com/goreleaser/nfpm/v2/cmd/nfpm"
)
