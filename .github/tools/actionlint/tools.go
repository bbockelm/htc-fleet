//go:build tools

// Package tools pins actionlint, whose dependencies conflict with those of the
// linter in the directory above.
package tools

import _ "github.com/rhysd/actionlint/cmd/actionlint"
