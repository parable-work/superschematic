// Command providerschemas writes the kubernetes extension's pinned
// provider schemas into schemas/, one file per type that
// schemas/pulumi-kubernetes.json lists, from the pulumi-kubernetes release
// it pins. The provider is native, so the pin fetches schema.json alone.
//
// Run from extensions/kubernetes: go run ./internal/tools/providerschemas
// With -check the command exits 1 when a committed file differs from what
// it would write. With -version it moves the pin to another release.
package main

import (
	"github.com/parable-work/superschematic/extensions/kubernetes/schemas"
	"github.com/parable-work/superschematic/stack/providerschema/pintool"
)

func main() { pintool.Main(schemas.PinFile) }
