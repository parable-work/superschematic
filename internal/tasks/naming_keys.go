package tasks

import (
	"bytes"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/registry"
)

// NamingKeysFunc says which keys of the naming file a build of a service
// of kind reads, and whether it can bound them (registry.Registry's
// NamingKeys). nil bounds no kind: every schema input holds the whole
// file.
type NamingKeysFunc func(kind string) ([]string, bool)

// ConfigKinds returns the kinds a service's config names, read from its
// tracked text with no config evaluated: the value of every `kind`
// property of each schema.config file of its directory, sorted, with the
// comments stripped. ok is false when the text does not settle the kind:
// no config names one, a config spreads another value into it (`...` in
// TypeScript, `<<:` in YAML), or the word kind stands anywhere but as a
// property whose value is a literal (`kind: SchemaKind.Tasks`,
// `kind: "Tasks"`, or in YAML `kind: Tasks`), as a shorthand property, a
// computed value or a string that says "kind" would. A config whose kind
// is not written out as a literal holds the whole naming file, so the
// text decides no narrower input than the config does. More than one kind
// is the union a config with a service() reference gives
// (`authDb: service({ kind: SchemaKind.DB })`); the input holds what each
// of them reads.
func ConfigKinds(tree registry.TaskTree, root SchemaRoot, service string) ([]string, bool) {
	dir := root.ServiceDir(service)
	kinds := map[string]bool{}
	found := false
	for _, name := range schemaconfig.FileNames {
		file := path.Join(dir, name)
		entry, ok := tree.Entry(file)
		if !ok {
			continue
		}
		if entry.Mode != ModeFile && entry.Mode != ModeExecutable {
			return nil, false
		}
		data, err := tree.Read(file)
		if err != nil {
			return nil, false
		}
		named, ok := kindsOfConfig(file, stripComments(file, data))
		if !ok {
			return nil, false
		}
		found = true
		for _, kind := range named {
			kinds[kind] = true
		}
	}
	if !found || len(kinds) == 0 {
		return nil, false
	}
	out := make([]string, 0, len(kinds))
	for kind := range kinds {
		out = append(out, kind)
	}
	sort.Strings(out)
	return out, true
}

var (
	// kindLiteral is a `kind` property of TypeScript or JSON, with its key
	// quoted or not, and a literal value: a member of SchemaKind or a
	// string, followed by what may follow a property's value.
	kindLiteral = regexp.MustCompile(`^(?:kind|"kind"|'kind')\s*:\s*(?:SchemaKind\.([A-Za-z][A-Za-z0-9_]*)|"([A-Za-z][A-Za-z0-9_-]*)"|'([A-Za-z][A-Za-z0-9_-]*)')(?:\s+as\s+[A-Za-z][A-Za-z0-9_.]*)?\s*(?:[,}\n]|$)`)
	// kindYAML is a YAML `kind` key with a plain or quoted scalar, the rest
	// of its line empty.
	kindYAML = regexp.MustCompile(`^(?:kind|"kind"|'kind')[ \t]*:[ \t]*(?:([A-Za-z][A-Za-z0-9_-]*)|"([A-Za-z][A-Za-z0-9_-]*)"|'([A-Za-z][A-Za-z0-9_-]*)')[ \t]*(?:\n|$)`)
)

// kindsOfConfig reads the kinds one config file names; see ConfigKinds.
func kindsOfConfig(file string, text []byte) ([]string, bool) {
	yaml := strings.HasSuffix(file, ".yaml") || strings.HasSuffix(file, ".yml")
	if yaml {
		if bytes.Contains(text, []byte("<<")) || bytes.Contains(text, []byte("*")) {
			return nil, false
		}
	} else if bytes.Contains(text, []byte("...")) {
		return nil, false
	}
	literal := kindLiteral
	if yaml {
		literal = kindYAML
	}
	var kinds []string
	for _, start := range kindWords(text) {
		// A quoted key starts at its quote.
		if start > 0 && (text[start-1] == '"' || text[start-1] == '\'') {
			start--
		}
		value := literal.FindSubmatch(text[start:])
		if value == nil {
			return nil, false
		}
		for _, group := range value[1:] {
			if len(group) > 0 {
				kinds = append(kinds, string(group))
			}
		}
	}
	return kinds, len(kinds) > 0
}

// kindWords returns where the word kind stands in text as a whole word:
// not as a part of a longer identifier, so `SchemaKind` and `kinds` are
// not found.
func kindWords(text []byte) []int {
	identifier := func(b byte) bool {
		return b == '_' || b == '$' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
	}
	var at []int
	for from := 0; ; {
		i := bytes.Index(text[from:], []byte("kind"))
		if i < 0 {
			return at
		}
		start, end := from+i, from+i+len("kind")
		if (start == 0 || !identifier(text[start-1])) && (end == len(text) || !identifier(text[end])) {
			at = append(at, start)
		}
		from = start + 1
	}
}

// namingKeysOf returns the keys of the naming file a schema input of the
// service holds, sorted, and nil when it holds the whole file: when keysOf
// is nil, when the config's text does not settle its kind, or when a kind
// it names reads keys the registry cannot bound. It also returns the
// kinds the config's text names, nil when it does not settle them.
func namingKeysOf(tree registry.TaskTree, root SchemaRoot, service string, keysOf NamingKeysFunc) (keys, kinds []string) {
	if keysOf == nil {
		return nil, nil
	}
	kinds, ok := ConfigKinds(tree, root, service)
	if !ok {
		return nil, nil
	}
	union := map[string]bool{}
	for _, kind := range kinds {
		read, ok := keysOf(kind)
		if !ok {
			return nil, kinds
		}
		for _, key := range read {
			union[key] = true
		}
	}
	keys = make([]string, 0, len(union))
	for key := range union {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys, kinds
}

// namingSays is what a naming file says to a build of a service that reads
// keys of it: the file's document with every other top-level key and
// table left out, and nil keys leave the document whole. The keys are kept
// only of a file this binary parses: a file it refuses fails every build,
// whatever the build reads of it, so a schema input of a file that does
// not parse holds the whole document.
func namingSays(doc map[string]any, data []byte, name string, keys []string) map[string]any {
	if keys == nil {
		return doc
	}
	if _, err := naming.Parse(data, name); err != nil {
		return doc
	}
	kept := make(map[string]any, len(keys))
	for _, key := range keys {
		if value, ok := doc[key]; ok {
			kept[key] = value
		}
	}
	return kept
}
