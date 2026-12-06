// Package schemas holds the kubernetes extension's pinned provider schemas:
// one file per Pulumi `kubernetes` resource type the extension emits,
// taken from the pulumi-kubernetes provider at the version
// pulumi-kubernetes.json pins. The provider is native, not bridged from
// Terraform, so the files record no Terraform mapping: a Kubernetes type
// token is an apiVersion and a kind (docs/stack-model.md, section 6.4).
//
// internal/tools/providerschemas writes the files, and its -check mode
// fails when they drift from the pinned provider.
package schemas

import (
	"embed"
	"encoding/json"

	"github.com/parable-work/superschematic/stack/providerschema"
)

//go:embed *.json
var files embed.FS

// PinFile is the file that pins the provider: its version, the upstream
// file the schemas come from with its digest, and the types to pin.
const PinFile = "pulumi-kubernetes.json"

type (
	// Pin is the content of PinFile.
	Pin = providerschema.Pin

	// Schema is one pinned resource type.
	Schema = providerschema.Schema
)

// ReadPin returns the embedded pin.
func ReadPin() (*Pin, error) { return providerschema.ReadPin(files, PinFile) }

// FileName returns the name of the file that pins a type.
func FileName(token string) string { return providerschema.FileName(token) }

// Load returns the embedded schema of a type.
func Load(token string) (*Schema, error) { return providerschema.Load(files, token) }

// ResourceTypes returns the JSON Schema of every pinned type, keyed by
// token. It refuses a pin at another version than version.
func ResourceTypes(version string) (map[string]json.RawMessage, error) {
	return providerschema.ResourceTypes(files, PinFile, version)
}
