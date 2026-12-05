//go:build tools

package tools

import (
	_ "github.com/golangci/golangci-lint/v2/cmd/golangci-lint"
	_ "go.opentelemetry.io/build-tools/multimod"
	_ "golang.org/x/perf/cmd/benchstat"
)
