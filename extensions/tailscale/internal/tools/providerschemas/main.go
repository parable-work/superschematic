// Command providerschemas writes the Tailscale extension's pinned provider
// schemas into schemas/, one file per type that schemas/pulumi-tailscale.json
// lists, from the pulumi-tailscale release it pins.
//
// Run from extensions/tailscale: go run ./internal/tools/providerschemas
// With -check the command exits 1 when a committed file differs from what it
// would write. With -version it moves the pin to another release.
package main

import (
	"github.com/parable-work/superschematic/extensions/tailscale/schemas"
	"github.com/parable-work/superschematic/stack/providerschema/pintool"
)

func main() { pintool.Main(schemas.PinFile) }
