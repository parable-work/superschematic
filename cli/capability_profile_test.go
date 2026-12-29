package cli

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	validator "github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	yaml "go.yaml.in/yaml/v3"

	"github.com/parable-work/superschematic/internal/agentcatalog"
	"github.com/parable-work/superschematic/registry"
)

// hosted is an extension that registers a capability profile, as a
// downstream platform's does. With a nil profile it registers nothing, so a
// binary that links it differs from a profiled one by the profile alone.
type hosted struct {
	profile func(r *registry.Registry) registry.CapabilityProfile
}

func (hosted) Name() string { return "hosted" }

func (h hosted) Register(r *registry.Registry) error {
	if h.profile == nil {
		return nil
	}
	return r.RegisterCapabilityProfile(h.profile(r))
}

// everything is the profile that allows all the registry holds.
func everything(r *registry.Registry) registry.CapabilityProfile {
	return registry.CapabilityProfile{
		Name:         "hosted",
		Kinds:        r.Kinds(),
		Decorators:   r.DecoratorNames(),
		TypeWrappers: r.TypeWrapperNames(),
		Behaviors:    r.BehaviorNames(),
		Bundles:      r.BundleNames(),
	}
}

// tables is a small profile: DB, API and General schemas, a table's basic
// decorators and wrappers, an operation's route, and the Workflow behavior.
func tables(*registry.Registry) registry.CapabilityProfile {
	return registry.CapabilityProfile{
		Name:         "hosted",
		Kinds:        []string{"API", "DB", "General"},
		Decorators:   []string{"behavior", "index", "key", "rest", "table", "unique"},
		TypeWrappers: []string{"AutoGenerate", "Default", "Nullable", "Relation", "Validate"},
		Behaviors:    []string{"Workflow"},
	}
}

// prohibitedMention matches a construct of the registry the profile does
// not list, written as code: @name for a decorator, and a code span, a
// quoted name or a generic for a type wrapper, a behavior or a bundle.
func prohibitedMention(t *testing.T, profile registry.CapabilityProfile) *regexp.Regexp {
	t.Helper()
	reg := registry.New(registry.DefaultNaming())
	quote := func(registered, allowed []string) []string {
		var out []string
		for _, name := range registered {
			if !slices.Contains(allowed, name) {
				out = append(out, regexp.QuoteMeta(name))
			}
		}
		return out
	}
	decorators := quote(reg.DecoratorNames(), profile.Decorators)
	names := quote(reg.TypeWrapperNames(), profile.TypeWrappers)
	for _, name := range quote(reg.BehaviorNames(), profile.Behaviors) {
		// A bundle the profile allows keeps a behavior of its name.
		if !slices.Contains(profile.Bundles, name) {
			names = append(names, name)
		}
	}
	for _, name := range quote(reg.BundleNames(), profile.Bundles) {
		if !slices.Contains(profile.Behaviors, name) {
			names = append(names, name)
		}
	}
	require.NotEmpty(t, decorators)
	require.NotEmpty(t, names)
	alternatives := strings.Join(names, "|")
	return regexp.MustCompile(
		`@(?:` + strings.Join(decorators, "|") + `)\b[^/]` +
			"|`(?:" + alternatives + ")[`.<]" +
			`|"(?:` + alternatives + `)"` +
			`|\b(?:` + alternatives + `)<`)
}

// Each catalog of a profiled binary leaves out what the profile prohibits:
// no page names a disallowed decorator, type wrapper, behavior or bundle,
// and each still holds what the profile allows.
func TestCatalogOfAProfiledBinaryOmitsWhatTheProfileProhibits(t *testing.T) {
	profiled := []registry.Extension{hosted{profile: tables}}
	mention := prohibitedMention(t, tables(nil))

	pages := map[string]string{}
	for _, name := range agentcatalog.Names() {
		out, err := runCommandWith(t, profiled, "catalog", name)
		require.NoError(t, err, name)
		pages[name] = out
		if found := mention.FindAllString(out, 5); len(found) > 0 {
			t.Errorf("catalog %s names what the profile prohibits: %q", name, found)
		}
	}

	decorators := pages[agentcatalog.Decorators]
	for _, kept := range []string{"### `@table`", "### `@key`", "### `@rest`\n\n```ts\nfunction rest(method: HttpMethod, path?: string): MethodDecorator\n```", "type Validate<T, C extends ValidateConfig<T>>", "type Relation<T, Opts extends RelationOptions<T> = {}>"} {
		assert.Contains(t, decorators, kept)
	}
	for _, gone := range []string{"### `@rawSql`", "### `@stack`", "type Secret<T>", "type FileUpload<", "type Timers<", "## `@superschematic/stack`", "## `@superschematic/tasks`", "## `@superschematic/memory-store`"} {
		assert.NotContains(t, decorators, gone)
	}
	// The kinds a package's row lists are the profile's.
	assert.Contains(t, decorators, "| `@superschematic/db` | DB |\n")
	assert.NotRegexp(t, `\| .*\b(Stack|Tasks|Bucket|Site|MemoryStore)\b.* \|\n`, decorators)

	behaviors := pages[agentcatalog.Behaviors]
	assert.Contains(t, behaviors, "## `Workflow`")
	assert.Contains(t, behaviors, "Workflow: WorkflowConfig;")
	for _, gone := range []string{"## `Timers`", "## `Comments`", "Timers: TimersConfig;", "interface TimersConfig", "interface CommentsConfig"} {
		assert.NotContains(t, behaviors, gone)
	}

	capabilities := pages[agentcatalog.Capabilities]
	assert.Contains(t, capabilities, "# Capability map\n")
	assert.Contains(t, capabilities, "`Validate<T, { min, max, minLength, maxLength, pattern, in }>`")
	assert.Contains(t, capabilities, "with a `@key`")
	assert.NotContains(t, capabilities, "@requireOwnership")

	// Validate is allowed, so the scalars page still points at it; without
	// it the page does not.
	assert.Contains(t, pages[agentcatalog.Scalars], "Validate<T, { ... }>")
	assert.Contains(t, pages[agentcatalog.Scalars], "| `Contact.Email` | An email address | `CITEXT` |")
	withoutValidate := []registry.Extension{hosted{profile: func(r *registry.Registry) registry.CapabilityProfile {
		p := tables(r)
		p.TypeWrappers = []string{"Nullable"}
		return p
	}}}
	scalars, err := runCommandWith(t, withoutValidate, "catalog", "scalars")
	require.NoError(t, err)
	assert.NotContains(t, scalars, "Validate<")
	assert.Contains(t, scalars, "| `Contact.Email` | An email address | `CITEXT` |")
}

// A binary whose profile allows everything, and one with no profile, print
// what a binary without the profile prints, byte for byte: every catalog
// and the JSON Schema.
func TestAProfileThatAllowsEverythingChangesNoOutput(t *testing.T) {
	plain := []registry.Extension{hosted{}}
	whole := []registry.Extension{hosted{profile: everything}}
	commands := [][]string{{"json-schema"}}
	for _, name := range agentcatalog.Names() {
		commands = append(commands, []string{"catalog", name})
	}
	for _, args := range commands {
		want, err := runCommandWith(t, plain, args...)
		require.NoError(t, err)
		got, err := runCommandWith(t, whole, args...)
		require.NoError(t, err)
		if got != want {
			t.Errorf("%s: a profile that allows everything changed the output", strings.Join(args, " "))
		}
	}
}

// documentValidator compiles the Document definition of what json-schema
// prints for a binary with exts.
func documentValidator(t *testing.T, exts []registry.Extension) *validator.Schema {
	t.Helper()
	out, err := runCommandWith(t, exts, "json-schema")
	require.NoError(t, err)
	resource, err := validator.UnmarshalJSON(strings.NewReader(out))
	require.NoError(t, err)
	const url = "superschematic://schema-file.json"
	compiler := validator.NewCompiler()
	require.NoError(t, compiler.AddResource(url, resource))
	compiled, err := compiler.Compile(url + "#/$defs/Document")
	require.NoError(t, err)
	return compiled
}

// noteDocument is a DB document the tables profile allows, in YAML, with
// room for one more property of the type, of the field and of the document.
const noteDocument = `kind: %s
types:
  Note:
    name: Note
    role: DBTable
    sqlName: notes%s
    fields:
      - name: id
        typeRef: { name: Identity.UUID }
        required: true
        key: true
        autoGenerated: true%s
%s`

// The JSON Schema a profiled binary prints takes a document of what the
// profile allows and refuses one that uses a prohibited kind, behavior,
// bundle or property, from JSON and from YAML, checked by validating the
// documents against it.
func TestJSONSchemaOfAProfiledBinaryRefusesWhatTheProfileProhibits(t *testing.T) {
	unprofiled := documentValidator(t, []registry.Extension{hosted{}})
	profiled := documentValidator(t, []registry.Extension{hosted{profile: tables}})

	cases := []struct {
		name string
		// kind, and one more property of the type, the field and the
		// document.
		kind, onType, onField, onDocument string
		// want is where the validator points, empty for a document the
		// profile allows.
		want string
		// grammar marks a document a binary with no profile takes: the
		// profile alone refuses it.
		grammar bool
	}{
		{name: "what the profile allows", kind: "DB", grammar: true},
		{name: "an allowed behavior", kind: "DB", grammar: true, onType: "\n    behaviors:\n      - name: Workflow\n        field: status\n        config: { states: [open, done], transitions: [{ from: open, to: done }] }"},
		{name: "a prohibited kind", kind: "Stack", grammar: true, want: "/kind"},
		{name: "a prohibited kind of a referenced service", kind: "DB", grammar: true, onDocument: "references:\n  - { name: edge, kind: Stack }\n", want: "/references/0/kind"},
		{name: "a prohibited behavior", kind: "DB", onType: "\n    behaviors:\n      - name: Numbering\n        field: number", want: "/types/Note/behaviors/0/name"},
		{name: "a prohibited bundle", kind: "DB", onType: "\n    bundles:\n      - name: Mailbox", want: "/types/Note/bundles"},
		{name: "a prohibited decorator's property on a type", kind: "DB", grammar: true, onType: "\n    optimistic: true", want: "'optimistic'"},
		{name: "a prohibited decorator's property on a field", kind: "DB", grammar: true, onField: "\n        blindIndex: true", want: "'blindIndex'"},
		{name: "a prohibited type wrapper's property", kind: "DB", grammar: true, onField: "\n        secret: true", want: "'secret'"},
		{name: "a prohibited decorator's list of the document", kind: "DB", onDocument: "jobs: []\n", want: "'jobs'"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source := sprintf4(noteDocument, tc.kind, tc.onType, tc.onField, tc.onDocument)
			var decoded map[string]any
			require.NoError(t, yaml.Unmarshal([]byte(source), &decoded))
			asJSON, err := json.MarshalIndent(decoded, "", "  ")
			require.NoError(t, err)
			// The YAML document and its JSON twin are one value to a
			// validator, as they are to the readers.
			document, err := validator.UnmarshalJSON(bytes.NewReader(asJSON))
			require.NoError(t, err)
			if tc.grammar {
				assert.NoError(t, unprofiled.Validate(document), "a binary with no profile")
			}
			err = profiled.Validate(document)
			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			if assert.Error(t, err) {
				assert.Contains(t, err.Error(), tc.want)
			}
		})
	}
}

func sprintf4(format, a, b, c, d string) string {
	for _, arg := range []string{a, b, c, d} {
		format = strings.Replace(format, "%s", arg, 1)
	}
	return format
}
