package pintool

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/stack/providerschema"
)

// The fixture provider: one resource with a renamed scalar, a list the
// bridge pluralized, a block of at most one with a nested pluralized list,
// a map and an enum, and descriptions the tool leaves out.
const fixtureSchema = `{
  "name": "gcp",
  "resources": {
    "gcp:test/widget:Widget": {
      "description": "a widget",
      "inputProperties": {
        "name": {"type": "string", "description": "its name"},
        "invokerIamDisabled": {"type": "boolean"},
        "labels": {"type": "object", "additionalProperties": {"type": "string"}},
        "kind": {"$ref": "#/types/gcp:test/WidgetKind:WidgetKind"},
        "envs": {"type": "array", "items": {"$ref": "#/types/gcp:test/WidgetEnv:WidgetEnv"}},
        "template": {"$ref": "#/types/gcp:test/WidgetTemplate:WidgetTemplate", "deprecationMessage": "use spec"}
      },
      "requiredInputs": ["template", "name"]
    },
    "gcp:test/other:Other": {"inputProperties": {}}
  },
  "types": {
    "gcp:test/WidgetKind:WidgetKind": {"type": "string", "enum": [{"name": "Big", "value": "BIG", "description": "big"}]},
    "gcp:test/WidgetEnv:WidgetEnv": {"type": "object", "properties": {"name": {"type": "string"}, "valueSource": {"type": "string"}}, "required": ["name"]},
    "gcp:test/WidgetTemplate:WidgetTemplate": {"type": "object", "properties": {"containers": {"type": "array", "items": {"$ref": "#/types/gcp:test/WidgetContainer:WidgetContainer"}}}},
    "gcp:test/WidgetContainer:WidgetContainer": {"type": "object", "properties": {"commands": {"type": "array", "items": {"type": "string"}}, "imageUri": {"type": "string"}}},
    "gcp:test/Unused:Unused": {"type": "object", "properties": {}}
  }
}`

const fixtureMetadata = `{
  "auto-aliasing": {
    "resources": {
      "google_test_widget": {
        "current": "gcp:test/widget:Widget",
        "fields": {
          "env": {"maxItemsOne": false},
          "template": {"maxItemsOne": true, "elem": {"fields": {"containers": {"maxItemsOne": false, "elem": {"fields": {"command": {"maxItemsOne": false}}}}}}}
        }
      },
      "google_test_other": {"current": "gcp:test/other:Other"}
    }
  }
}`

// pinFile is the fixture's pin file, of package gcp.
const pinFile = "pulumi-gcp.json"

// fixture writes a pin for the widget at version 1.0.0 into a new
// directory and returns it with a fetcher that serves the fixture files.
func fixture(t *testing.T, schema, metadata string) (string, Fetcher) {
	t.Helper()
	dir := t.TempDir()
	pin := `{"package": "gcp", "version": "1.0.0", "sources": [], "types": ["gcp:test/widget:Widget"]}`
	if err := os.WriteFile(filepath.Join(dir, pinFile), []byte(pin), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, func(url string) ([]byte, error) {
		if !strings.Contains(url, "/v1.0.0/") {
			t.Errorf("fetched %s, not at the pinned version", url)
		}
		if !strings.HasPrefix(url, "https://raw.githubusercontent.com/pulumi/pulumi-gcp/") || !strings.Contains(url, "/provider/cmd/pulumi-resource-gcp/") {
			t.Errorf("fetched %s, not from the gcp provider's repository", url)
		}
		if strings.HasSuffix(url, "/"+schemaFile) {
			return []byte(schema), nil
		}
		return []byte(metadata), nil
	}
}

func TestExtract(t *testing.T) {
	dir, fetch := fixture(t, fixtureSchema, fixtureMetadata)
	if err := Run(dir, pinFile, "", false, fetch); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "test.widget.Widget.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "description") || strings.Contains(string(data), "Unused") {
		t.Errorf("the pinned file keeps descriptions or an unreferenced type:\n%s", data)
	}
	var s providerschema.Schema
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	if s.Token != "gcp:test/widget:Widget" || s.Terraform.Type != "google_test_widget" {
		t.Errorf("token %s is Terraform %s", s.Token, s.Terraform.Type)
	}
	wantRenames := map[string]string{
		"invokerIamDisabled":           "invoker_iam_disabled",
		"envs":                         "env",
		"envs.valueSource":             "value_source",
		"template.containers.commands": "command",
		"template.containers.imageUri": "image_uri",
	}
	if !reflect.DeepEqual(s.Terraform.Renames, wantRenames) {
		t.Errorf("renames = %v, want %v", s.Terraform.Renames, wantRenames)
	}
	var types []string
	for token := range s.Types {
		types = append(types, token)
	}
	if len(types) != 4 {
		t.Errorf("types = %v, want the four the inputs reach", types)
	}
	if got := strings.Join(s.RequiredInputs, ","); got != "name,template" {
		t.Errorf("required inputs = %s", got)
	}
	if p := s.Property("template"); p == nil || p.DeprecationMessage != "use spec" {
		t.Errorf("template = %+v, want its deprecation kept", p)
	}
	if p := s.Property("template", "containers", "commands"); p == nil || p.Type != "array" {
		t.Errorf("template.containers.commands = %+v", p)
	}

	var pin providerschema.Pin
	pinData, err := os.ReadFile(filepath.Join(dir, pinFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(pinData, &pin); err != nil {
		t.Fatal(err)
	}
	if len(pin.Sources) != 2 || pin.Sources[0].Name != schemaFile || len(pin.Sources[0].SHA256) != 64 {
		t.Errorf("pin sources = %+v, want both files by digest", pin.Sources)
	}

	// The schema compiles, and the files check.
	if _, err := s.JSONSchema(); err != nil {
		t.Error(err)
	}
	if err := Run(dir, pinFile, "", true, fetch); err != nil {
		t.Errorf("-check after a write: %v", err)
	}
}

func TestCheckFindsDrift(t *testing.T) {
	dir, fetch := fixture(t, fixtureSchema, fixtureMetadata)
	if err := Run(dir, pinFile, "", false, fetch); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "test.widget.Widget.json")
	if err := os.WriteFile(path, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Run(dir, pinFile, "", true, fetch); err == nil {
		t.Error("-check passed an edited file")
	}
	if err := Run(dir, pinFile, "", false, fetch); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, "test.other.Other.json")
	if err := os.WriteFile(stale, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Run(dir, pinFile, "", true, fetch); err == nil {
		t.Error("-check passed a file for a type the pin does not list")
	}
	if err := Run(dir, pinFile, "", false, fetch); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("a write kept a file for a type the pin does not list")
	}
}

func TestDigestMismatch(t *testing.T) {
	dir, fetch := fixture(t, fixtureSchema, fixtureMetadata)
	if err := Run(dir, pinFile, "", false, fetch); err != nil {
		t.Fatal(err)
	}
	changed := func(url string) ([]byte, error) {
		data, err := fetch(url)
		if strings.HasSuffix(url, "/"+schemaFile) {
			data = append(data, ' ')
		}
		return data, err
	}
	for _, check := range []bool{true, false} {
		if err := Run(dir, pinFile, "", check, changed); err == nil || !strings.Contains(err.Error(), "records") {
			t.Errorf("check=%v: err = %v, want a digest mismatch", check, err)
		}
	}
}

// TestRenamesTable: a provider without auto-aliasing entries, as one the
// bridge maps through the Terraform plugin framework is, names its
// Terraform type in its renames table. With no list fields known, a list
// property is refused.
func TestRenamesTable(t *testing.T) {
	schema := `{"name": "gcp", "resources": {"gcp:test/widget:Widget": {"inputProperties": {"rsaBits": {"type": "integer"}}, "requiredInputs": []}}}`
	metadata := `{"renames": {"resources": {"gcp:test/widget:Widget": "google_test_widget"}}}`
	dir, fetch := fixture(t, schema, metadata)
	if err := Run(dir, pinFile, "", false, fetch); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "test.widget.Widget.json"))
	if err != nil {
		t.Fatal(err)
	}
	var s providerschema.Schema
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	if s.Terraform.Type != "google_test_widget" || s.Terraform.Renames["rsaBits"] != "rsa_bits" {
		t.Errorf("terraform = %+v", s.Terraform)
	}

	listy := strings.Replace(schema, `"rsaBits": {"type": "integer"}`, `"names": {"type": "array", "items": {"type": "string"}}`, 1)
	dir, fetch = fixture(t, listy, metadata)
	if err := Run(dir, pinFile, "", false, fetch); err == nil || !strings.Contains(err.Error(), "property names") {
		t.Fatalf("err = %v, want names refused for want of a list field", err)
	}
}

// TestNestedAttributeFields: the plugin framework's single nested attribute
// has no element, and its auto-aliasing entry lists its list fields
// directly, as pulumi-cloudflare's account token's condition does. The
// bridge pluralizes a list there, `in` to `ins`, as it does in a block.
func TestNestedAttributeFields(t *testing.T) {
	schema := `{"name": "gcp", "resources": {"gcp:test/widget:Widget": {"inputProperties": {
		"condition": {"$ref": "#/types/gcp:test/WidgetCondition:WidgetCondition"}
	}, "requiredInputs": []}}, "types": {
		"gcp:test/WidgetCondition:WidgetCondition": {"type": "object", "properties": {"requestIp": {"$ref": "#/types/gcp:test/WidgetIp:WidgetIp"}}},
		"gcp:test/WidgetIp:WidgetIp": {"type": "object", "properties": {"ins": {"type": "array", "items": {"type": "string"}}}}
	}}`
	metadata := `{"auto-aliasing": {"resources": {"google_test_widget": {"current": "gcp:test/widget:Widget", "fields": {
		"condition": {"fields": {"request_ip": {"fields": {"in": {"maxItemsOne": false}}}}}
	}}}}}`
	dir, fetch := fixture(t, schema, metadata)
	if err := Run(dir, pinFile, "", false, fetch); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "test.widget.Widget.json"))
	if err != nil {
		t.Fatal(err)
	}
	var s providerschema.Schema
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	if got := s.Terraform.Renames["condition.requestIp.ins"]; got != "in" {
		t.Errorf("condition.requestIp.ins renames to %q, want in; renames %v", got, s.Terraform.Renames)
	}
}

func TestUnmatchedList(t *testing.T) {
	metadata := strings.Replace(fixtureMetadata, `"env": {"maxItemsOne": false},`, "", 1)
	dir, fetch := fixture(t, fixtureSchema, metadata)
	err := Run(dir, pinFile, "", false, fetch)
	if err == nil || !strings.Contains(err.Error(), "property envs") {
		t.Fatalf("err = %v, want envs refused for want of a list field", err)
	}
}

// TestPinNamesItsPackage refuses a pin whose package is not the one its
// file name says, since the package picks the repository fetched from.
func TestPinNamesItsPackage(t *testing.T) {
	dir, fetch := fixture(t, fixtureSchema, fixtureMetadata)
	if err := os.Rename(filepath.Join(dir, pinFile), filepath.Join(dir, "pulumi-cloudflare.json")); err != nil {
		t.Fatal(err)
	}
	err := Run(dir, "pulumi-cloudflare.json", "", false, fetch)
	if err == nil || !strings.Contains(err.Error(), `pins package "gcp"`) {
		t.Errorf("err = %v, want the package refused", err)
	}
}

// TestRepository: a pin that names its repository fetches from it, as the
// `time` provider's does from pulumiverse, and keeps the name.
func TestRepository(t *testing.T) {
	dir, fetch := fixture(t, fixtureSchema, fixtureMetadata)
	pin := `{"package": "gcp", "version": "1.0.0", "repository": "pulumiverse/pulumi-gcp", "sources": [], "types": ["gcp:test/widget:Widget"]}`
	if err := os.WriteFile(filepath.Join(dir, pinFile), []byte(pin), 0o644); err != nil {
		t.Fatal(err)
	}
	var fetched []string
	elsewhere := func(url string) ([]byte, error) {
		fetched = append(fetched, url)
		return fetch(strings.Replace(url, "/pulumiverse/", "/pulumi/", 1))
	}
	if err := Run(dir, pinFile, "", false, elsewhere); err != nil {
		t.Fatal(err)
	}
	if len(fetched) != 2 || !strings.HasPrefix(fetched[0], "https://raw.githubusercontent.com/pulumiverse/pulumi-gcp/v1.0.0/") {
		t.Errorf("fetched %v, want both files from pulumiverse/pulumi-gcp", fetched)
	}
	data, err := os.ReadFile(filepath.Join(dir, pinFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"repository": "pulumiverse/pulumi-gcp"`) {
		t.Errorf("the pin lost its repository:\n%s", data)
	}
}

// TestNative: a native provider's pin, such as kubernetes', fetches
// schema.json alone and pins each type with no Terraform mapping, even a
// list whose name no bridge field names; the files' types still reach
// every object type.
func TestNative(t *testing.T) {
	dir := t.TempDir()
	const kubePin = "pulumi-kubernetes.json"
	pin := `{"package": "kubernetes", "version": "1.0.0", "native": true, "sources": [], "types": ["kubernetes:test/v1:Widget"]}`
	if err := os.WriteFile(filepath.Join(dir, kubePin), []byte(pin), 0o644); err != nil {
		t.Fatal(err)
	}
	schema := strings.ReplaceAll(strings.ReplaceAll(fixtureSchema, "gcp:test/widget:Widget", "kubernetes:test/v1:Widget"), `"gcp:test/`, `"kubernetes:test/`)
	schema = strings.ReplaceAll(schema, "#/types/gcp:test/", "#/types/kubernetes:test/")
	var fetched []string
	fetch := func(url string) ([]byte, error) {
		fetched = append(fetched, url)
		return []byte(schema), nil
	}
	if err := Run(dir, kubePin, "", false, fetch); err != nil {
		t.Fatal(err)
	}
	if len(fetched) != 1 || !strings.HasSuffix(fetched[0], "/pulumi-resource-kubernetes/schema.json") {
		t.Errorf("fetched %v, want schema.json alone", fetched)
	}
	data, err := os.ReadFile(filepath.Join(dir, providerschema.FileName("kubernetes:test/v1:Widget")))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"terraform"`) {
		t.Errorf("a native type records a Terraform mapping:\n%s", data)
	}
	var s providerschema.Schema
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	if len(s.Types) != 4 || s.Types["kubernetes:test/WidgetContainer:WidgetContainer"] == nil {
		t.Errorf("types = %v, want the four the inputs reach", s.Types)
	}
	if err := Run(dir, kubePin, "", true, fetch); err != nil {
		t.Errorf("-check after a write: %v", err)
	}
}

func TestVersionMovesThePin(t *testing.T) {
	dir, fetch := fixture(t, fixtureSchema, fixtureMetadata)
	if err := Run(dir, pinFile, "", false, fetch); err != nil {
		t.Fatal(err)
	}
	var fetched []string
	moved := func(url string) ([]byte, error) {
		fetched = append(fetched, url)
		return fetch(strings.Replace(url, "/v2.0.0/", "/v1.0.0/", 1))
	}
	if err := Run(dir, pinFile, "2.0.0", false, moved); err != nil {
		t.Fatal(err)
	}
	if len(fetched) != 2 || !strings.Contains(fetched[0], "/v2.0.0/") {
		t.Errorf("fetched %v, want both files at v2.0.0", fetched)
	}
	data, err := os.ReadFile(filepath.Join(dir, pinFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"version": "2.0.0"`) {
		t.Errorf("the pin is not at 2.0.0:\n%s", data)
	}
	if err := Run(dir, pinFile, "3.0.0", true, moved); err == nil {
		t.Error("-check with -version passed")
	}
}

func TestNames(t *testing.T) {
	for in, want := range map[string]string{"invokerIamDisabled": "invoker_iam_disabled", "name": "name", "ipv4Enabled": "ipv4_enabled"} {
		if got := toSnake(in); got != want {
			t.Errorf("toSnake(%s) = %s, want %s", in, got, want)
		}
	}
	if got := toCamel("depends_on"); got != "dependsOn" {
		t.Errorf("toCamel(depends_on) = %s", got)
	}
	if got := plurals("policy"); !reflect.DeepEqual(got, []string{"policys", "policyes", "policies"}) {
		t.Errorf("plurals(policy) = %v", got)
	}
}
