package registry

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	validator "github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/parable-work/superschematic/internal/jsonschemas"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/tasks"
)

// The Tasks kind's two seams (D203): an input resolver turns a task's
// input into tracked files of a commit, and a task section is a part of
// the task file that one forge owns and reads. The core computes with the
// first and only copies the second.

// TaskTreeEntry is one tracked entry of a commit's tree.
type TaskTreeEntry struct {
	// Path is the entry's path from the repository root, slash-separated.
	Path string
	// Mode is the entry's mode as git writes it: 100644 a file, 100755 an
	// executable file, 120000 a symbolic link, 160000 a submodule.
	Mode string
	// ID is the entry's object id, in the repository's object format.
	ID string
}

// TaskFileTooLargeError is a tree's refusal to read a file over its limit.
type TaskFileTooLargeError struct {
	Path  string
	Size  int64
	Limit int64
}

func (e *TaskFileTooLargeError) Error() string {
	return fmt.Sprintf("%s is %d bytes, over the %d a resolver reads of one file", e.Path, e.Size, e.Limit)
}

// TaskTree is a commit as an input resolver reads it: its tracked entries
// and their bytes. It holds nothing of a working tree, so a file that is
// generated, ignored or not yet committed is not in it.
type TaskTree interface {
	// Entries returns the tracked entries sorted by path. The caller must
	// not change the slice.
	Entries() []TaskTreeEntry
	// Entry returns the entry at path.
	Entry(path string) (TaskTreeEntry, bool)
	// Read returns the bytes of the tracked file at path. It refuses a
	// path the commit does not hold, a submodule, and a file larger than
	// the tree's limit for one file. The last returns a *TaskFileTooLargeError.
	Read(path string) ([]byte, error)
}

// TaskResolveRequest is what an input resolver receives.
type TaskResolveRequest struct {
	// Tree is the commit.
	Tree TaskTree
	// Task is the name of the task the input belongs to, for errors.
	Task string
	// Spec is the input's spec, which has passed the resolver's schema.
	Spec json.RawMessage
}

// TaskResolution is what an input resolves to.
type TaskResolution struct {
	// Paths are the tracked files the input covers, each an entry of the
	// tree, in any order and with repeats allowed.
	Paths []string
	// Generated lists the paths a tracked manifest or source file names
	// that the commit lacks. The plan requires an output the task uses
	// to cover each path. An error identifies the path and its source.
	Generated []TaskGeneratedPath
	// Values are the parts of the input that are no file's bytes: what a
	// tracked file says, as the resolver reads it. Each enters the
	// input's digest by its name and the SHA-256 of its data, so a file
	// read by value changes the digest when what it says changes, and not
	// when its comments or its layout do. A resolver that gives a file's
	// value leaves the file out of Paths. As a path's, a value is a
	// function of the commit alone.
	Values []TaskValue
}

// TaskValue is one value of an input: a name that says what it is the
// value of, unique among the input's values and of one line, and the
// bytes that stand for it.
type TaskValue struct {
	Name string
	Data []byte
}

// TaskGeneratedAccess describes what a consumer reads at a generated
// path. The zero value requires the full output. A full request or
// conflicting access modes for one path always require the full output.
type TaskGeneratedAccess string

const (
	// TaskCargoManifest loads a workspace sibling's manifest and target
	// entry point without compiling the crate.
	TaskCargoManifest TaskGeneratedAccess = "cargo-manifest"
	// TaskLiteralFile reads only the named file's bytes. Rust's
	// include_str! and include_bytes! read this way. An include! or
	// #[path] reads code that may itself reference other files.
	TaskLiteralFile TaskGeneratedAccess = "literal-file"
)

// TaskGeneratedPath describes an input the commit expects a build to write.
type TaskGeneratedPath struct {
	// Path is the file or directory from the repository root.
	Path string
	// From is the tracked manifest or source file that names it.
	From string
	// Access is how this input uses the generated path.
	Access TaskGeneratedAccess
}

// TaskUnitsRequest is what an input resolver's Units function receives when
// expanding a task family over a commit.
type TaskUnitsRequest struct {
	// Tree is the commit.
	Tree TaskTree
	// Family is the name of the task family being expanded, for errors.
	Family string
	// Spec is the family's over.spec, which has passed the resolver's UnitsSpec.
	Spec json.RawMessage
}

// TaskUnit is one discovered unit of a task family.
type TaskUnit struct {
	// Name is the resolver-derived name of the unit (such as its manifest name
	// or directory basename).
	Name string
	// Dir is the unit's directory from the repository root ("" for the root).
	Dir string
	// File is the unit's manifest or file path from the repository root.
	File string
	// FileBased is true when the unit is a single file (such as a Dockerfile)
	// rather than a directory.
	FileBased bool
	// Root is the root directory this unit was discovered under, if any.
	Root string
	// Nested lists directories of nested units inside Dir whose files belong
	// to those nested units rather than this one.
	Nested []string
	// Spec is the input spec to pass to the resolver's Resolve for this unit.
	Spec json.RawMessage
}

// TaskResolveFunc resolves one task input against the supplied tree.
type TaskResolveFunc = func(TaskResolveRequest) (TaskResolution, error)

// TaskAction describes work that the resolver can run on each of its units.
// The compiler lowers it into an ordinary family. InputPaths and Outputs
// supplement the family's declarations. Run and output paths may use unit
// placeholders. Treat the registered templates as immutable.
type TaskAction struct {
	Run        []string
	InputPaths []string
	Outputs    []ir.TaskOutput
}

// TaskResolverSpec registers an input resolver: the code that turns one
// kind of input into tracked files (D203).
//
// A resolver runs before anything is generated, on a commit somebody else
// may have written, and the keys it feeds decide what a forge reuses. So it
// reads tracked files only, through req.Tree; it runs no build tool and
// starts no process; it uses no network; and it executes nothing the tree
// holds. A path that a manifest or source file names but the tree
// lacks is reported in Generated, never read from a working tree.
type TaskResolverSpec struct {
	// Kind is the registry key and the `kind` an input names (`path`).
	Kind string

	// Extension is the registering extension's Name(); "" for core.
	Extension string

	// Spec is the JSON Schema of the input's spec. nil means the kind
	// takes no spec.
	Spec json.RawMessage

	// Resolve returns the tracked files the input covers. It is pure: one
	// tree and one spec give one answer.
	Resolve TaskResolveFunc

	// ForPlan optionally binds Resolve to one planning pass. Calls use
	// the same immutable commit tree, so a resolver can share parsed
	// manifests between distinct inputs. The returned function must
	// produce the same results and errors as Resolve. Its state must
	// never outlive the plan or be shared with another plan.
	ForPlan func() TaskResolveFunc

	// UnitsSpec is the JSON Schema of a task family's over.spec. nil means
	// the resolver's Units takes no spec. Setting UnitsSpec without Units
	// is refused at registration.
	UnitsSpec json.RawMessage

	// Units discovers the units of a task family from a commit's tree. It
	// follows the same purity rules as Resolve. nil means the resolver does
	// not support task family expansion.
	Units func(TaskUnitsRequest) ([]TaskUnit, error)

	// Actions maps the names accepted by @taskFamily to their templates.
	// Only resolvers that discover units can provide actions.
	Actions map[string]TaskAction

	compiledSpec      *validator.Schema
	compiledUnitsSpec *validator.Schema
}

// TaskSectionRequest is what a task section's Verify receives: the parts
// of the section a schema holds, with the names of the schema's tasks and
// task families, and the assembled Tasks IR.
type TaskSectionRequest struct {
	// File is the section's part that belongs to the file, or nil.
	File json.RawMessage
	// Tasks holds the section's part of each task that has one, by task
	// name.
	Tasks map[string]json.RawMessage
	// Names are the names of every task of the schema, sorted.
	Names []string
	// Families holds the section's base part of each task family that has
	// one, by family name.
	Families map[string]json.RawMessage
	// UnitSections holds the merged section JSON (family base shallow-merged
	// with unit override) for each family and unit that declares a unit
	// override for this section, keyed by family name then unit name.
	UnitSections map[string]map[string]json.RawMessage
	// FamilyNames are the names of every task family of the schema, sorted.
	FamilyNames []string
	// Decl is the assembled Tasks IR of the schema.
	Decl *ir.Tasks
}

// TaskSectionSpec registers a task section: a part of the task file that
// one forge owns (D203). The core checks each part against its schema,
// runs Verify, copies the parts into the file under `sections.<name>`, and
// reads nothing in them. A forge's triggers, tiers, runner placement and
// timeouts are a section; the core holds none of them.
type TaskSectionSpec struct {
	// Name is the registry key and the key under `sections`.
	Name string

	// Extension is the registering extension's Name(). It is "" for a
	// section the naming file registers as data.
	Extension string

	// File is the JSON Schema of the section's part that belongs to the
	// file, and Task the schema of its part of one task. nil means the
	// section has no such part, and a schema that gives one is refused.
	File json.RawMessage
	Task json.RawMessage

	// Verify checks what a JSON Schema cannot say, such as a trigger that
	// names a tier the section does not declare. It reports through r.
	// nil adds no check; a section registered as data has none, and its
	// forge checks the rest when it reads the file.
	Verify func(req TaskSectionRequest, r VerifyReporter)

	compiledFile *validator.Schema
	compiledTask *validator.Schema
}

// taskSpecs holds the Tasks kind's registrations.
type taskSpecs struct {
	resolvers map[string]TaskResolverSpec
	sections  map[string]TaskSectionSpec
}

func newTaskSpecs() taskSpecs {
	return taskSpecs{resolvers: map[string]TaskResolverSpec{}, sections: map[string]TaskSectionSpec{}}
}

var taskNamePattern = regexp.MustCompile(tasks.NamePattern)

// RegisterTaskResolver adds an input resolver. It refuses a malformed or
// duplicate kind, a missing Resolve and a Spec that does not compile.
func (r *Registry) RegisterTaskResolver(spec TaskResolverSpec) error {
	if err := r.registrable("task resolver " + spec.Kind); err != nil {
		return err
	}
	if !taskNamePattern.MatchString(spec.Kind) {
		return fmt.Errorf("registry: task resolver kind %q must be lowercase words joined by hyphens", spec.Kind)
	}
	if _, dup := r.tasks.resolvers[spec.Kind]; dup {
		return fmt.Errorf("registry: task resolver %q is already registered", spec.Kind)
	}
	if spec.Resolve == nil {
		return fmt.Errorf("registry: task resolver %q has no Resolve function", spec.Kind)
	}
	if spec.Spec != nil {
		compiled, err := compileSchema(spec.Spec, "superschematic://tasks/resolvers/"+spec.Kind+".json")
		if err != nil {
			return fmt.Errorf("registry: task resolver %q Spec: %w", spec.Kind, err)
		}
		spec.compiledSpec = compiled
	}
	if spec.UnitsSpec != nil && spec.Units == nil {
		return fmt.Errorf("registry: task resolver %q declares UnitsSpec without a Units function", spec.Kind)
	}
	if len(spec.Actions) != 0 && spec.Units == nil {
		return fmt.Errorf("registry: task resolver %q declares actions without a Units function", spec.Kind)
	}
	for _, name := range keysOf(spec.Actions) {
		action := spec.Actions[name]
		if !taskNamePattern.MatchString(name) || len(action.Run) == 0 || action.Run[0] == "" {
			return fmt.Errorf("registry: task resolver %q action %q needs a lowercase hyphenated name and a command", spec.Kind, name)
		}
	}
	if spec.UnitsSpec != nil {
		compiled, err := compileSchema(spec.UnitsSpec, "superschematic://tasks/resolvers/"+spec.Kind+"-units.json")
		if err != nil {
			return fmt.Errorf("registry: task resolver %q UnitsSpec: %w", spec.Kind, err)
		}
		spec.compiledUnitsSpec = compiled
	}
	r.tasks.resolvers[spec.Kind] = spec
	r.noteExtension(spec.Extension)
	return nil
}

// TaskResolver returns the resolver of an input kind.
func (r *Registry) TaskResolver(kind string) (TaskResolverSpec, bool) {
	spec, ok := r.tasks.resolvers[kind]
	return spec, ok
}

// TaskResolvers returns the registered input kinds, sorted.
func (r *Registry) TaskResolvers() []string { return keysOf(r.tasks.resolvers) }

// TaskUnitResolvers returns the registered input kinds whose resolver
// discovers task family units (Units != nil), sorted.
func (r *Registry) TaskUnitResolvers() []string {
	var out []string
	for kind, spec := range r.tasks.resolvers {
		if spec.Units != nil {
			out = append(out, kind)
		}
	}
	sort.Strings(out)
	return out
}

// CheckTaskUnits checks a task family's over.kind and over.spec against its
// resolver's UnitsSpec schema. It refuses an unregistered kind, a resolver
// whose Units is nil, a non-empty spec for a resolver whose UnitsSpec is nil,
// and a spec the UnitsSpec schema refuses.
func (r *Registry) CheckTaskUnits(kind string, spec json.RawMessage) error {
	resolver, ok := r.tasks.resolvers[kind]
	if !ok {
		return fmt.Errorf("unit kind %q has no resolver (registered for units: %v)", kind, r.TaskUnitResolvers())
	}
	if resolver.Units == nil {
		return fmt.Errorf("resolver %q does not support task family units (supported: %v)", kind, r.TaskUnitResolvers())
	}
	trimmed := bytes.TrimSpace(spec)
	if resolver.compiledUnitsSpec == nil {
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			return fmt.Errorf("unit kind %q takes no spec", kind)
		}
		return nil
	}
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		spec = json.RawMessage("{}")
	}
	if err := jsonschemas.Validate(resolver.compiledUnitsSpec, spec); err != nil {
		return fmt.Errorf("unit kind %q spec: %w", kind, err)
	}
	return nil
}

// CheckTaskInput checks an input's spec against its resolver's schema. It
// refuses a kind no resolver registers, a spec for a kind that takes none,
// and a spec the schema refuses.
func (r *Registry) CheckTaskInput(kind string, spec json.RawMessage) error {
	resolver, ok := r.tasks.resolvers[kind]
	if !ok {
		return fmt.Errorf("input kind %q has no resolver (registered: %v)", kind, r.TaskResolvers())
	}
	if resolver.compiledSpec == nil {
		if len(bytes.TrimSpace(spec)) > 0 && !bytes.Equal(bytes.TrimSpace(spec), []byte("null")) {
			return fmt.Errorf("input kind %q takes no spec", kind)
		}
		return nil
	}
	if len(bytes.TrimSpace(spec)) == 0 {
		spec = json.RawMessage("null")
	}
	if err := jsonschemas.Validate(resolver.compiledSpec, spec); err != nil {
		return fmt.Errorf("input kind %q spec: %w", kind, err)
	}
	return nil
}

// RegisterTaskSection adds a task section. It refuses a malformed or
// duplicate name, a section with neither part, and a schema that does not
// compile.
func (r *Registry) RegisterTaskSection(spec TaskSectionSpec) error {
	if err := r.registrable("task section " + spec.Name); err != nil {
		return err
	}
	if !taskNamePattern.MatchString(spec.Name) {
		return fmt.Errorf("registry: task section name %q must be lowercase words joined by hyphens", spec.Name)
	}
	if _, dup := r.tasks.sections[spec.Name]; dup {
		return fmt.Errorf("registry: task section %q is already registered", spec.Name)
	}
	if spec.File == nil && spec.Task == nil {
		return fmt.Errorf("registry: task section %q has neither a File nor a Task schema, so it holds nothing", spec.Name)
	}
	for _, part := range []struct {
		name   string
		schema json.RawMessage
	}{
		{"file", spec.File},
		{"task", spec.Task},
	} {
		if part.schema == nil {
			continue
		}
		compiled, err := compileSchema(part.schema, "superschematic://tasks/sections/"+spec.Name+"/"+part.name+".json")
		if err != nil {
			return fmt.Errorf("registry: task section %q %s schema: %w", spec.Name, part.name, err)
		}
		if part.name == "file" {
			spec.compiledFile = compiled
		} else {
			spec.compiledTask = compiled
		}
	}
	r.tasks.sections[spec.Name] = spec
	r.noteExtension(spec.Extension)
	return nil
}

// TaskSection returns a registered task section.
func (r *Registry) TaskSection(name string) (TaskSectionSpec, bool) {
	spec, ok := r.tasks.sections[name]
	return spec, ok
}

// TaskSections returns the registered task sections' names, sorted.
func (r *Registry) TaskSections() []string { return keysOf(r.tasks.sections) }

// CheckTaskSectionFile checks the part of section name that belongs to the
// file, and CheckTaskSectionTask its part of one task. Each refuses a
// section nothing registers, a part the section does not have, and a part
// its schema refuses.
func (r *Registry) CheckTaskSectionFile(name string, part json.RawMessage) error {
	return r.checkTaskSection(name, "file", part)
}

// CheckTaskSectionTask is CheckTaskSectionFile for a task's part.
func (r *Registry) CheckTaskSectionTask(name string, part json.RawMessage) error {
	return r.checkTaskSection(name, "task", part)
}

func (r *Registry) checkTaskSection(name, part string, value json.RawMessage) error {
	section, ok := r.tasks.sections[name]
	if !ok {
		return fmt.Errorf("section %q is not registered (registered: %v); an extension registers a section, or the naming file's [tasks.sections.%s] names its schemas", name, r.TaskSections(), name)
	}
	compiled, where := section.compiledFile, "for the file"
	if part == "task" {
		compiled, where = section.compiledTask, "for a task"
	}
	if compiled == nil {
		return fmt.Errorf("section %q has no part %s", name, where)
	}
	if err := jsonschemas.Validate(compiled, value); err != nil {
		return fmt.Errorf("section %q: %w", name, err)
	}
	return nil
}

// TaskEntriesUnder returns the entries of a tree's sorted list that are
// dir or sit under it, found by search and not by a scan of the whole
// tree. dir "" is the repository root, and gives every entry.
func TaskEntriesUnder(entries []TaskTreeEntry, dir string) []TaskTreeEntry {
	if dir == "" {
		return entries
	}
	var out []TaskTreeEntry
	if i := sort.Search(len(entries), func(i int) bool { return entries[i].Path >= dir }); i < len(entries) && entries[i].Path == dir {
		out = append(out, entries[i])
	}
	prefix := dir + "/"
	start := sort.Search(len(entries), func(i int) bool { return entries[i].Path >= prefix })
	end := start
	for end < len(entries) && strings.HasPrefix(entries[end].Path, prefix) {
		end++
	}
	return append(out, entries[start:end]...)
}

// MatchTaskPaths returns the paths of the tree's entries that pattern
// covers, as tasks.Covers reads a pattern: a path or a glob from the
// repository root, where a pattern that names a directory covers every
// file under it.
func MatchTaskPaths(tree TaskTree, pattern string) []string {
	var out []string
	for _, entry := range TaskEntriesUnder(tree.Entries(), tasks.LiteralPrefix(pattern)) {
		if tasks.Covers(pattern, entry.Path) {
			out = append(out, entry.Path)
		}
	}
	return out
}
