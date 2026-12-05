// Package timeschemas holds the pinned provider schema of the rotation of
// the service-auth keys (docs/stack-model.md, section 9.2): the Pulumi
// `time` provider's Rotating, the node that replaces a key slot every
// rotation period, taken from the pulumi-time release pulumi-time.json
// pins, in the format of package providerschema. pulumi-time is released
// from pulumiverse/pulumi-time, which the pin names.
//
// The root module's internal/tools/providerschemas writes the file beside
// the generic connector's tls pin (package schemas), and its -check mode
// fails when it drifts from the pinned provider. The generic connector
// registers it as the JSON Schema of its type's properties, so resolution
// validates every Rotating node offline in any environment.
package timeschemas

import (
	"embed"
	"encoding/json"

	"github.com/parable-work/superschematic/stack/providerschema"
)

//go:embed *.json
var files embed.FS

// PinFile is the file that pins the provider.
const PinFile = "pulumi-time.json"

// Dir is the directory, from the root of the repository, that holds the
// pin and the pinned schema.
const Dir = "internal/stack/generic/timeschemas"

// ReadPin returns the embedded pin.
func ReadPin() (*providerschema.Pin, error) { return providerschema.ReadPin(files, PinFile) }

// ResourceTypes returns the JSON Schema of every pinned type, keyed by
// token. It refuses a pin at another version than version.
func ResourceTypes(version string) (map[string]json.RawMessage, error) {
	return providerschema.ResourceTypes(files, PinFile, version)
}
