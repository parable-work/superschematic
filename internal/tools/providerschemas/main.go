// Command providerschemas writes the pinned provider schemas of the core's
// generic connector (docs/stack-model.md, sections 6.2, 6.4 and 9.2, D63):
// into internal/stack/generic/schemas, one file per type its
// pulumi-tls.json lists, from the pulumi-tls release it pins, and into
// internal/stack/generic/timeschemas, the same from the pulumi-time
// release its pulumi-time.json pins, the Rotating node that rotates the
// service-auth keys. It is package pintool over each pin; that package
// says how.
//
// Run from the repository's root: go run ./internal/tools/providerschemas
// With -check the command exits 1 when a committed file differs from what
// it would write, which is how CI keeps the files in step with the pins.
// With -package and -version it moves one pin to another release and
// records the new digests; generic.ProviderVersion, or
// generic.RotationProviderVersion, must then move with it.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/parable-work/superschematic/stack/providerschema/pintool"

	"github.com/parable-work/superschematic/internal/stack/generic/schemas"
	"github.com/parable-work/superschematic/internal/stack/generic/timeschemas"
)

func main() {
	check := flag.Bool("check", false, "exit 1 when a committed file differs from the generated one")
	pkg := flag.String("package", "", "the one pin to write or check, tls or time; both when empty")
	version := flag.String("version", "", "move the -package pin to this provider release (without the v) and record its digests")
	flag.Parse()
	if err := run(*pkg, *version, *check); err != nil {
		fmt.Fprintln(os.Stderr, "providerschemas:", err)
		os.Exit(1)
	}
}

func run(pkg, version string, check bool) error {
	pins := []struct{ pkg, dir, file string }{
		{"tls", schemas.Dir, schemas.PinFile},
		{"time", timeschemas.Dir, timeschemas.PinFile},
	}
	if version != "" && pkg == "" {
		return errors.New("-version moves one pin: name it with -package tls or -package time")
	}
	ran := false
	var errs []error
	for _, pin := range pins {
		if pkg != "" && pkg != pin.pkg {
			continue
		}
		ran = true
		if err := pintool.Run(pin.dir, pin.file, version, check, pintool.FetchCached); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", pin.file, err))
		}
	}
	if !ran {
		return fmt.Errorf("-package is %q; want tls or time", pkg)
	}
	return errors.Join(errs...)
}
