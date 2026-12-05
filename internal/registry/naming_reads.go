package registry

import (
	"slices"
	"sort"

	ir "github.com/parable-work/superschematic/ir"
)

// What a build reads of the naming file (D203). A schema input of a
// Tasks schema holds what the naming file says, as a build of the service
// reads it. When the registry can bound what a build of a service of a
// kind reads of the file, the input holds those keys alone, so an edit to
// another key moves no key of a task that builds it. When it cannot, the
// input holds the whole file.

// NamingReader is what an extension implements, beside Extension, to say
// which keys of the naming file its code reads: the top-level keys and
// tables, such as "go_module_root" or "paths", that any generator, check,
// decorator, document, section or renderer it registers reads, through
// Options.Naming, GenerateContext or Registry.Naming. Its own
// [extension.<name>] table is read by every build and needs no listing.
// An empty list says it reads none. An extension that does not implement
// it may read any key, so a kind whose builds run its code holds the
// whole file.
type NamingReader interface {
	NamingKeys() []string
}

// EveryBuildNamingKeys are the keys of the naming file every build reads,
// whatever the kind of the service: the tables and keys the registry, the
// loader and the naming file's own load read before any kind's code runs.
// auth_provider is checked by Finalize, authoring_packages and
// package_aliases decide which imports a schema and a sentinel may make,
// behaviors names the project's behaviors the registry assembles with,
// every [extension.<name>] table is its extension's to read when it
// registers, and [tasks] names the section schemas the load reads. A
// value the naming file refuses fails every build, which a reader of the
// file covers by holding the whole file when the file does not parse.
var EveryBuildNamingKeys = []string{"auth_provider", "authoring_packages", "behaviors", "extension", "package_aliases", "tasks"}

// NamingKeys returns the keys of the naming file a build of a service of
// kind reads, sorted, and whether the registry can bound them. It cannot
// when the kind is not registered, when the kind declares no
// KindSpec.NamingKeys, or when an extension whose code runs in such a
// build does not say what it reads (NamingReader). The keys are
// EveryBuildNamingKeys, the kind's own, and those of each extension whose
// code runs in the build: the kind's, and an extension's generator that
// runs for the kind, check, decorator or document the kind admits, scalar
// catalog, and, for the Tasks kind, task section with a Verify and CI
// renderer that renders a Tasks service.
func (r *Registry) NamingKeys(kind string) ([]string, bool) {
	spec, ok := r.kinds[kind]
	if !ok || spec.NamingKeys == nil {
		return nil, false
	}
	keys := map[string]bool{}
	for _, key := range EveryBuildNamingKeys {
		keys[key] = true
	}
	for _, key := range spec.NamingKeys {
		keys[key] = true
	}
	for _, ext := range r.namingParticipants(kind, spec) {
		declared, ok := r.namingReads[ext]
		if !ok {
			return nil, false
		}
		for _, key := range declared {
			keys[key] = true
		}
	}
	out := make([]string, 0, len(keys))
	for key := range keys {
		out = append(out, key)
	}
	sort.Strings(out)
	return out, true
}

// namingParticipants returns the extensions whose code runs in a build of
// a service of kind, sorted.
func (r *Registry) namingParticipants(kind string, spec KindSpec) []string {
	exts := map[string]bool{}
	note := func(ext string) {
		if ext != "" {
			exts[ext] = true
		}
	}
	admits := func(kinds []string) bool { return len(kinds) == 0 || slices.Contains(kinds, kind) }
	note(spec.Extension)
	for _, gen := range r.generators {
		if slices.Contains(gen.Kinds, kind) || slices.Contains(spec.Pipeline, gen.Name) {
			note(gen.Extension)
		}
	}
	for _, check := range r.checks {
		if check.AllowsKind(kind) {
			note(check.Extension)
		}
	}
	for _, dec := range r.decorators {
		if admits(dec.Kinds) {
			note(dec.Extension)
		}
	}
	for _, doc := range r.documents {
		if admits(doc.Kinds) {
			note(doc.Extension)
		}
	}
	// A catalog of scalars is the core's when no extension installed one.
	note(r.scalarsOwnerExtension())
	if kind == string(ir.SchemaKindTasks) {
		for _, section := range r.tasks.sections {
			if section.Verify != nil {
				note(section.Extension)
			}
		}
		for _, renderer := range r.stack.ciRenderers {
			if renderer.RenderTasks != nil {
				note(renderer.Extension)
			}
		}
	}
	out := make([]string, 0, len(exts))
	for ext := range exts {
		out = append(out, ext)
	}
	sort.Strings(out)
	return out
}

// scalarsOwnerExtension is the extension that installed the scalar
// catalog, "" when the core's is in force.
func (r *Registry) scalarsOwnerExtension() string {
	if r.scalars == nil {
		return ""
	}
	return r.scalarsOwner
}

// noteNamingReads records what ext says it reads of the naming file.
func (r *Registry) noteNamingReads(ext Extension) {
	reader, ok := ext.(NamingReader)
	if !ok {
		return
	}
	r.namingReads[ext.Name()] = append([]string{}, reader.NamingKeys()...)
}
