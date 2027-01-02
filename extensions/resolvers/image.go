package resolvers

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/tasks"
)

// imageSpec is the JSON Schema of an image input's spec.
var imageSpec = []byte(`{
	"type": "object",
	"required": ["dockerfile"],
	"additionalProperties": false,
	"properties": {
		"dockerfile": {"type": "string", "minLength": 1},
		"context": {"type": "string", "minLength": 1}
	}
}`)

// imageUnitsSpec is the JSON Schema of an image task family's over.spec.
var imageUnitsSpec = []byte(`{
	"type": "object",
	"required": ["paths"],
	"additionalProperties": false,
	"properties": {
		"paths": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}},
		"context": {"type": "string", "minLength": 1}
	}
}`)

// imageInput is an image input's spec: the Dockerfile, from the
// repository root, and the build context, the Dockerfile's directory
// when it is left out and `.` for the repository root.
type imageInput struct {
	Dockerfile string `json:"dockerfile"`
	Context    string `json:"context,omitempty"`
}

// imageUnitsInput is an image task family's over.spec: patterns matching
// tracked Dockerfiles, and an optional shared build context.
type imageUnitsInput struct {
	Paths   []string `json:"paths"`
	Context string   `json:"context"`
}

// unitsImage discovers image units from tracked Dockerfiles matching `paths`,
// excluding any `.dockerignore` files. When `context` is set, it is validated
// and propagated to each unit's input spec.
func unitsImage(req registry.TaskUnitsRequest) ([]registry.TaskUnit, error) {
	var spec imageUnitsInput
	if err := json.Unmarshal(req.Spec, &spec); err != nil {
		return nil, err
	}
	if len(spec.Paths) == 0 {
		return nil, fmt.Errorf("image units spec requires at least one path pattern")
	}
	for _, p := range spec.Paths {
		if err := tasks.CheckPattern(p); err != nil {
			return nil, fmt.Errorf("paths: %w", err)
		}
	}
	contextStr := ""
	if spec.Context != "" {
		ctxDir, err := cleanDir(spec.Context)
		if err != nil {
			return nil, fmt.Errorf("context: %w", err)
		}
		contextStr = show(ctxDir)
	}

	seen := map[string]bool{}
	var matched []string
	for _, p := range spec.Paths {
		for _, df := range registry.MatchTaskPaths(req.Tree, p) {
			if strings.HasSuffix(path.Base(df), ".dockerignore") {
				continue
			}
			if seen[df] {
				continue
			}
			seen[df] = true
			matched = append(matched, df)
		}
	}
	sort.Strings(matched)

	root := ""
	if len(spec.Paths) == 1 {
		root = literalPrefix(spec.Paths[0])
		if root != "" && has(req.Tree, root) {
			root = parentOf(root)
		}
	}

	var units []registry.TaskUnit
	for _, df := range matched {
		unitSpec, err := encodeSpec(imageInput{Dockerfile: df, Context: contextStr})
		if err != nil {
			return nil, err
		}
		units = append(units, registry.TaskUnit{
			Dir:       parentOf(df),
			File:      df,
			FileBased: true,
			Root:      root,
			Spec:      unitSpec,
		})
	}
	return units, nil
}

// resolveImage is the `image` resolver. An image resolves to:
//
//   - its Dockerfile, and the ignore file of its context;
//   - each file of the context a `COPY` or an `ADD` names, a directory
//     with all under it, and a pattern with all it matches;
//   - each file of the context a `RUN --mount=type=bind` mounts;
//   - less what the ignore file leaves out of the context, which no
//     instruction can then read.
//
// The ignore file is `<Dockerfile>.dockerignore` when the commit holds
// one, and the context's `.dockerignore` otherwise, as BuildKit chooses.
// Its lines are read as Docker reads them: a pattern from the context's
// root, `*` and `?` within one segment and `**` across them, a pattern
// that matches a directory leaving out all under it, and a line that
// starts with `!` taking files back in, the last matching line deciding.
//
// A source that holds a variable (`COPY ${DIR} /app`) cannot be read
// from the Dockerfile, so the whole context is taken. A source the
// commit does not hold, such as a binary an earlier task builds, is
// reported as generated.
//
// Not read: a `COPY --from` of another stage or image, whose files are
// not the context's; an `ADD` of a URL; and the base images, which a
// Dockerfile holds to their bytes by naming a digest.
func resolveImage(req registry.TaskResolveRequest) (registry.TaskResolution, error) {
	return newImageResolver()(req)
}

// Several images can use the same Dockerfile with different contexts,
// or the same ignore file with different Dockerfiles. Only file-derived
// facts are shared. Matches, paths and generated inputs depend on the spec.
type imageFiles struct {
	mu      sync.Mutex
	sources map[string][]string
	rules   map[string][]ignoreRule
}

func newImageResolver() registry.TaskResolveFunc {
	files := &imageFiles{sources: map[string][]string{}, rules: map[string][]ignoreRule{}}
	return files.resolve
}

func (files *imageFiles) resolve(req registry.TaskResolveRequest) (registry.TaskResolution, error) {
	files.mu.Lock()
	defer files.mu.Unlock()

	var spec imageInput
	if err := json.Unmarshal(req.Spec, &spec); err != nil {
		return registry.TaskResolution{}, err
	}
	dockerfile, err := cleanDir(spec.Dockerfile)
	if err != nil {
		return registry.TaskResolution{}, err
	}
	if dockerfile == "" || !has(req.Tree, dockerfile) {
		return registry.TaskResolution{}, fmt.Errorf("the commit holds no Dockerfile at %s", spec.Dockerfile)
	}
	context := parentOf(dockerfile)
	if spec.Context != "" {
		if context, err = cleanDir(spec.Context); err != nil {
			return registry.TaskResolution{}, err
		}
	}
	sources, ok := files.sources[dockerfile]
	if !ok {
		data, err := req.Tree.Read(dockerfile)
		if err != nil {
			return registry.TaskResolution{}, err
		}
		sources = dockerSources(string(data))
		files.sources[dockerfile] = sources
	}
	r := newResolution(req.Tree)
	// The ignore file in effect, whose lines leave files out of the
	// context. Both names are the image's when the commit holds them: a
	// change to either may change which is read.
	var rules []ignoreRule
	for _, name := range []string{dockerfile + ".dockerignore", file(context, ".dockerignore")} {
		if !has(req.Tree, name) {
			continue
		}
		rules, ok = files.rules[name]
		if !ok {
			ignore, err := req.Tree.Read(name)
			if err != nil {
				return registry.TaskResolution{}, err
			}
			if rules, err = parseDockerignore(string(ignore)); err != nil {
				return registry.TaskResolution{}, fmt.Errorf("%s: %w", name, err)
			}
			files.rules[name] = rules
		}
		break
	}
	ignore := ignoreMatcher{rules: rules, dirs: make(map[string]int)}
	// take adds a file of the context unless the ignore file leaves it
	// out.
	take := func(p string) {
		rel := strings.TrimPrefix(strings.TrimPrefix(p, context), "/")
		if !ignore.ignored(rel) {
			r.paths[p] = true
		}
	}
	takeContext := func() {
		for _, entry := range registry.TaskEntriesUnder(req.Tree.Entries(), context) {
			take(entry.Path)
		}
	}
	for _, source := range sources {
		if source == wholeContext {
			takeContext()
			continue
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(source, "/"), "./")
		target, err := joinDir(context, rel, dockerfile)
		if err != nil {
			return registry.TaskResolution{}, err
		}
		if target == context {
			takeContext()
			continue
		}
		matched := matchSources(req.Tree, target)
		if len(matched) == 0 {
			if prefix := literalPrefix(target); prefix != "" && prefix != context {
				r.generate(prefix, dockerfile)
			}
			continue
		}
		for _, p := range matched {
			take(p)
		}
	}
	// The Dockerfile and the ignore files are the image's whatever the
	// ignore file says of them.
	r.add(dockerfile)
	r.add(dockerfile + ".dockerignore")
	r.add(file(context, ".dockerignore"))
	return r.result(), nil
}

// ignoreRule is one line of an ignore file: a pattern, compiled as
// Docker compiles it, and whether the line takes files back in.
type ignoreRule struct {
	match  *regexp.Regexp
	prefix string
	suffix string
	negate bool
}

// parseDockerignore reads an ignore file's lines as Docker does: a blank
// line and a line that starts with `#` say nothing; `!` first takes
// files back in; a pattern is cleaned as a path, and a leading or a
// trailing slash does not matter.
func parseDockerignore(text string) ([]ignoreRule, error) {
	var rules []ignoreRule
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		pattern := strings.TrimSpace(line)
		if pattern == "" || strings.HasPrefix(pattern, "#") {
			continue
		}
		rule := ignoreRule{}
		if strings.HasPrefix(pattern, "!") {
			rule.negate = true
			pattern = strings.TrimSpace(pattern[1:])
		}
		pattern = strings.TrimPrefix(path.Clean("/"+pattern), "/")
		if pattern == "" {
			// The context's root: every file.
			pattern = "**"
		}
		compiled, err := compileDockerignore(pattern)
		if err != nil {
			return nil, fmt.Errorf("pattern %q: %w", line, err)
		}
		rule.match = compiled
		rule.prefix, _ = compiled.LiteralPrefix()
		// Patterns such as **/*.test.ts and **/node_modules have no
		// literal prefix. A match must still end in the literal part
		// of the final segment. Leave classes, escapes and malformed
		// UTF-8 to the regexp (it reads bad bytes as U+FFFD).
		if !strings.ContainsAny(pattern, "[\\\uFFFD") {
			rule.suffix = pattern[strings.LastIndexAny(pattern, "/*?")+1:]
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

// compileDockerignore turns one pattern into the regular expression
// Docker matches paths with: `**/` is any number of directories, `**` at
// the end is anything, `*` is any run of characters within a segment,
// `?` is one of them, and a bracket is a class.
func compileDockerignore(pattern string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	runes := []rune(pattern)
	for i := 0; i < len(runes); i++ {
		switch ch := runes[i]; ch {
		case '*':
			if i+1 < len(runes) && runes[i+1] == '*' {
				i++
				if i+1 < len(runes) && runes[i+1] == '/' {
					i++
				}
				if i+1 == len(runes) {
					b.WriteString(".*")
				} else {
					b.WriteString("(.*/)?")
				}
				continue
			}
			b.WriteString("[^/]*")
		case '?':
			b.WriteString("[^/]")
		case '.', '$', '+', '(', ')', '|', '{', '}', '^':
			b.WriteString(`\` + string(ch))
		case '\\':
			if i+1 < len(runes) {
				i++
				b.WriteString(regexp.QuoteMeta(string(runes[i])))
			}
		default:
			b.WriteRune(ch)
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

// An ignoreMatcher belongs to one build context. Siblings share the
// last rule that matched their parent, including any match inherited
// from further up the tree. A later rule can still reverse that match.
type ignoreMatcher struct {
	rules []ignoreRule
	dirs  map[string]int
}

func (m *ignoreMatcher) ignored(rel string) bool {
	if len(m.rules) == 0 {
		return false
	}
	i := m.lastMatch(rel)
	return i >= 0 && !m.rules[i].negate
}

// lastMatch returns the index of the winning rule, or -1 for no match.
// Cache directories only. Most files are visited just once.
func (m *ignoreMatcher) lastMatch(rel string) int {
	inherited := -1
	if slash := strings.LastIndexByte(rel, '/'); slash >= 0 {
		dir := rel[:slash]
		idx, ok := m.dirs[dir]
		if !ok {
			idx = m.lastMatch(dir)
			m.dirs[dir] = idx
		}
		inherited = idx
	}
	for i := len(m.rules) - 1; i > inherited; i-- {
		rule := m.rules[i]
		if strings.HasPrefix(rel, rule.prefix) && strings.HasSuffix(rel, rule.suffix) && rule.match.MatchString(rel) {
			return i
		}
	}
	return inherited
}

// matchSources returns the tracked files a source names: the files a
// pattern matches, each directory it matches with all under it.
func matchSources(tree registry.TaskTree, pattern string) []string {
	var out []string
	for _, entry := range registry.TaskEntriesUnder(tree.Entries(), literalPrefix(pattern)) {
		// A source matches a file or a directory by its whole path, so a
		// file under a directory it matches is one of its files.
		segments := strings.Split(entry.Path, "/")
		for n := len(strings.Split(pattern, "/")); n <= len(segments); n++ {
			if matchDir(pattern, strings.Join(segments[:n], "/")) {
				out = append(out, entry.Path)
				break
			}
		}
	}
	return out
}

// wholeContext stands for a source that takes the whole build context.
const wholeContext = "\x00context"

// dockerSources reads a Dockerfile and returns the sources its
// instructions take from the build context: a path or a pattern relative
// to the context, or wholeContext.
func dockerSources(text string) []string {
	var sources []string
	for _, instruction := range dockerInstructions(text) {
		name, rest, _ := strings.Cut(instruction, " ")
		switch strings.ToUpper(name) {
		case "COPY", "ADD":
			sources = append(sources, copySources(rest)...)
		case "RUN":
			sources = append(sources, mountSources(rest)...)
		}
	}
	return sources
}

// dockerInstructions splits a Dockerfile into its instructions: a line
// that ends with the escape character runs on into the next, a comment
// line is dropped, and the body of a here-document is skipped.
func dockerInstructions(text string) []string {
	escape := `\`
	var out []string
	var current strings.Builder
	var heredocs []string
	directives := true
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if len(heredocs) > 0 {
			if strings.TrimSpace(line) == heredocs[0] {
				heredocs = heredocs[1:]
			}
			continue
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			// A parser directive may set the escape character, before
			// any instruction.
			if value, ok := strings.CutPrefix(strings.ReplaceAll(strings.ToLower(strings.TrimSpace(trimmed[1:])), " ", ""), "escape="); ok && directives && len(value) == 1 {
				escape = value
			}
			continue
		}
		if trimmed == "" {
			continue
		}
		directives = false
		if continued, ok := strings.CutSuffix(trimmed, escape); ok {
			current.WriteString(continued)
			current.WriteString(" ")
			continue
		}
		current.WriteString(trimmed)
		instruction := current.String()
		current.Reset()
		out = append(out, instruction)
		heredocs = heredocTerminators(instruction)
	}
	if current.Len() > 0 {
		out = append(out, current.String())
	}
	return out
}

// heredocTerminators returns the words that end the here-documents an
// instruction opens (`<<EOF`, `<<-EOF`, `<<"EOF"`), in order.
func heredocTerminators(instruction string) []string {
	var out []string
	for _, word := range strings.Fields(instruction) {
		rest, ok := strings.CutPrefix(word, "<<")
		if !ok {
			continue
		}
		rest = strings.Trim(strings.TrimPrefix(rest, "-"), `"'`)
		if rest != "" && !strings.ContainsAny(rest, "<>|&;") {
			out = append(out, rest)
		}
	}
	return out
}

// copySources reads the arguments of a COPY or an ADD: its flags, then
// its sources and a destination, as words or as a JSON list.
func copySources(rest string) []string {
	rest = strings.TrimSpace(rest)
	fromOtherStage := false
	for strings.HasPrefix(rest, "--") {
		flag, remainder, _ := strings.Cut(rest, " ")
		if strings.HasPrefix(flag, "--from=") {
			fromOtherStage = true
		}
		rest = strings.TrimSpace(remainder)
	}
	if fromOtherStage {
		return nil
	}
	var words []string
	if strings.HasPrefix(rest, "[") {
		if json.Unmarshal([]byte(rest), &words) != nil {
			return []string{wholeContext}
		}
	} else {
		words = strings.Fields(rest)
	}
	if len(words) < 2 {
		return nil
	}
	var out []string
	for _, word := range words[:len(words)-1] {
		if source, ok := contextSource(word); ok {
			out = append(out, source)
		}
	}
	return out
}

// contextSource reads one source word: a path of the context, the whole
// context for a word that holds a variable, and nothing for a URL or a
// here-document.
func contextSource(word string) (string, bool) {
	word = strings.Trim(word, `"'`)
	switch {
	case word == "" || strings.HasPrefix(word, "<<"):
		return "", false
	case strings.Contains(word, "://") || strings.HasPrefix(word, "git@"):
		return "", false
	case strings.Contains(word, "$"):
		return wholeContext, true
	case word == "." || word == "./" || word == "/":
		return wholeContext, true
	}
	return strings.TrimSuffix(word, "/"), true
}

// mountSources reads the `--mount` flags of a RUN. A bind mount with no
// `from` mounts the context: the path its `source` names, or all of it.
// A mount with no `type` is a bind mount.
func mountSources(rest string) []string {
	var out []string
	for _, word := range strings.Fields(rest) {
		options, ok := strings.CutPrefix(word, "--mount=")
		if !ok {
			if !strings.HasPrefix(word, "--") {
				break
			}
			continue
		}
		kind, source, from := "bind", "", false
		for _, option := range strings.Split(options, ",") {
			key, value, _ := strings.Cut(option, "=")
			switch key {
			case "type":
				kind = value
			case "source", "src":
				source = value
			case "from":
				from = true
			}
		}
		if kind != "bind" || from {
			continue
		}
		if source == "" {
			out = append(out, wholeContext)
			continue
		}
		if read, ok := contextSource(source); ok {
			out = append(out, read)
		}
	}
	return out
}
