// Package buildcache implements the cross-worktree cache for schema outputs.
package buildcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/parable-work/superschematic/internal/buildplan"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

const (
	CacheVersion    = "v1"
	CacheFormat     = "v2"
	RepoPlaceholder = "@@REPO_ROOT@@"
)

var hashSkipDirs = map[string]bool{
	".git": true, "node_modules": true, "dist": true, "bin": true, "target": true,
	"__pycache__": true, ".venv": true, ".pytest_cache": true, ".ruff_cache": true,
}

// HashSkipDirs returns the directory names a tree's digest leaves out,
// sorted: what a build writes and a tool keeps. A task's schema input
// leaves the same names out of its set (internal/tasks, SkippedDirs), and
// a test holds the two lists equal.
func HashSkipDirs() []string {
	names := make([]string, 0, len(hashSkipDirs))
	for name := range hashSkipDirs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

var linkDirNames = map[string]bool{"node_modules": true}
var storeSkipDirs = map[string]bool{"target": true}
var precleanKeep = map[string]bool{"node_modules": true, "target": true}
var toolchainFingerprintOnce sync.Once
var toolchainFingerprintValue string

// DefaultRoot returns the schema build cache root when no --cache-root flag
// is given: the SUPERSCHEMATIC_BUILD_CACHE_DIR environment variable, then the
// [cache] root from superschematic.toml, then the XDG cache directory.
func DefaultRoot(configured string) string {
	if env := os.Getenv("SUPERSCHEMATIC_BUILD_CACHE_DIR"); env != "" {
		return filepath.Join(expandHome(env), CacheFormat)
	}
	if configured != "" {
		return filepath.Join(expandHome(configured), CacheFormat)
	}
	xdg := os.Getenv("XDG_CACHE_HOME")
	if xdg == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			home = "."
		}
		xdg = filepath.Join(home, ".cache")
	}
	return filepath.Join(xdg, "superschematic", "build", CacheFormat)
}

func expandHome(path string) string {
	if path == "~" {
		home, err := os.UserHomeDir()
		if err == nil {
			return home
		}
	}
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

// TreeDigest returns a deterministic content digest of root.
func TreeDigest(root string) string {
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return "missing"
	}
	var entries []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		if d.IsDir() && hashSkipDirs[d.Name()] {
			return filepath.SkipDir
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			entries = append(entries, "L "+rel+" "+target)
			return nil
		}
		if d.IsDir() {
			return nil
		}
		sum, err := fileSHA256(path)
		if err != nil {
			return err
		}
		entries = append(entries, "F "+rel+" "+sum)
		return nil
	})
	if err != nil {
		return "error"
	}
	sort.Strings(entries)
	h := sha256.Sum256([]byte(strings.Join(entries, "\n")))
	return hex.EncodeToString(h[:])
}

func fileSHA256(path string) (sum string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() {
		if closeErr := f.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
	}()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// SchemasDir is the schemas root's directory name under the repository root
// ("<repoRoot>/<SchemasDir>/services", "<repoRoot>/<SchemasDir>/dist").
// Every command that builds a service sets it with SetSchemasRoot from the
// schemas root it resolved; the default matches the layout the README
// describes.
var SchemasDir = "schemas"

// SetSchemasRoot points the stamps, the authoring-import depfiles and the
// workspace inputs at schemasRoot, whose parent is the repository root.
func SetSchemasRoot(schemasRoot string) {
	SchemasDir = filepath.Base(filepath.Clean(schemasRoot))
}

// toolDigestOverride is the tool component SetToolDigest pins. Empty means
// the running executable's hash.
var toolDigestOverride string

// SetToolDigest makes digest the tool component of every cache key in place
// of the running executable's hash. A distribution that links extensions sets
// it (through cli.Config.ToolDigest) to a digest of the sources that shape its
// outputs, so two builds of the same sources share cache entries even when
// their executables differ byte for byte. Empty restores the executable hash.
// Call it before any build starts.
func SetToolDigest(digest string) {
	toolDigestOverride = digest
}

// ToolDigest is the tool component of every cache key: the digest
// SetToolDigest pinned, or else a hash of the running executable, so a
// rebuilt binary invalidates entries built by the previous one. The
// executable is hashed once per process.
func ToolDigest() string {
	if toolDigestOverride != "" {
		return toolDigestOverride
	}
	toolDigestOnce.Do(func() {
		exe, err := executable()
		if err != nil {
			toolDigestValue = "unknown"
			return
		}
		toolDigestValue = fileHashOrMissing(exe)
	})
	return toolDigestValue
}

var (
	// executable locates the running binary; tests point it at other files.
	executable      = os.Executable
	toolDigestOnce  sync.Once
	toolDigestValue string
)

// ToolchainFingerprint returns versions of external tools that shape outputs.
func ToolchainFingerprint() string {
	toolchainFingerprintOnce.Do(func() {
		toolchainFingerprintValue = computeToolchainFingerprint()
	})
	return toolchainFingerprintValue
}

func computeToolchainFingerprint() string {
	commands := [][]string{
		{"go", "version"},
		{"bun", "--version"},
		{"rustc", "--version"},
		{"cargo", "--version"},
	}
	parts := make([]string, 0, len(commands))
	for _, args := range commands {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		out, err := exec.CommandContext(ctx, args[0], args[1:]...).Output()
		cancel()
		value := "absent"
		if err == nil {
			value = strings.TrimSpace(string(out))
		}
		parts = append(parts, args[0]+"="+value)
	}
	return strings.Join(parts, ";")
}

// InputHasher computes per-service input hashes. The expensive shared parts
// (toolchain digest, per-service tree digests) are computed once at
// construction; Recompute re-reads only the per-service volatile inputs (the
// depfiles and the files they list), which is what changes during a build.
type InputHasher struct {
	base           string
	repoRoot       string
	serviceDigests map[string]string
	serviceDirs    map[string]string
	// surfaces are each service's hash without its calls, which HashAll
	// fills and Recompute reads.
	surfaces map[string]string

	// services are the discovered services by name, whose configs the
	// digest of a schema reference follows (references.go).
	services map[string]buildplan.Service

	// cacheRoot is the cache HashAll reads a service's depfiles from when
	// dist holds no build of it (depfiles.go), "" for none.
	cacheRoot string
	// cachedDepfiles are the depfiles read from the cache, by service.
	cachedDepfiles map[string]map[string][]byte

	// names is the resolved naming the build runs under, wholeNaming the
	// digest of all of it, and namingDigests the digest of what a build of
	// each kind reads of it, by kind, which WithRegistry fills before any
	// hash is computed.
	names         naming.Naming
	wholeNaming   string
	namingDigests map[ir.SchemaKind]string
}

// NewInputHasher digests the shared inputs for the given services. names is
// the resolved naming the build runs under (superschematic.toml or the
// --naming file): the key covers its values rather than the file bytes, so a
// missing file and one spelling out the defaults hash alike and a --naming
// override cannot reuse entries built under different names. Its [cache]
// inputs (repo-relative files generation reads from outside the schema
// tree, such as a permissions file) are hashed by path in the order
// declared. [deps] is left out: it says where build-all copies the
// dependency graph after every service has built, not what a service
// generates. Each service's key covers every key of the naming file
// unless WithRegistry bounds what a build of its kind reads.
func NewInputHasher(services []buildplan.Service, repoRoot string, names naming.Naming) *InputHasher {
	names = names.OrDefault()
	names.Deps = naming.DepsConfig{}
	tool := ToolDigest()
	var extra strings.Builder
	for _, rel := range names.Cache.Inputs {
		_, _ = fmt.Fprintf(&extra, "%s=%s;", rel, fileHashOrMissing(filepath.Join(repoRoot, filepath.FromSlash(rel))))
	}
	workspace := fileHashOrMissing(filepath.Join(repoRoot, SchemasDir, "package.json"))
	lock := fileHashOrMissing(filepath.Join(repoRoot, SchemasDir, "bun.lock"))
	base := fmt.Sprintf("%s|%s|%s|%s|%s|%s", CacheVersion, tool, extra.String(), workspace, lock, ToolchainFingerprint())

	serviceDigests := make(map[string]string, len(services))
	serviceDirs := make(map[string]string, len(services))
	byName := make(map[string]buildplan.Service, len(services))
	for _, service := range services {
		serviceDigests[service.Name] = TreeDigest(service.Dir)
		serviceDirs[service.Name] = service.Dir
		byName[service.Name] = service
	}
	return &InputHasher{base: base, repoRoot: repoRoot, serviceDigests: serviceDigests, serviceDirs: serviceDirs, services: byName, cachedDepfiles: map[string]map[string][]byte{}, names: names, wholeNaming: namingDigest(names)}
}

// WithRegistry bounds each service's key to the keys of the naming file a
// build of its kind reads, as reg says (Registry.NamingKeys, D203): an
// edit to another key leaves the key, and the entry it names, as they
// were. A service of a kind reg cannot bound, or of no kind reg holds,
// keys on the whole naming. nil bounds no kind.
func (ih *InputHasher) WithRegistry(reg *registry.Registry) *InputHasher {
	ih.namingDigests = map[ir.SchemaKind]string{}
	if reg == nil {
		return ih
	}
	for _, service := range ih.services {
		if service.Config == nil {
			continue
		}
		kind := service.Config.Kind
		if _, done := ih.namingDigests[kind]; done {
			continue
		}
		keys, ok := reg.NamingKeys(string(kind))
		if !ok {
			ih.namingDigests[kind] = ih.wholeNaming
			continue
		}
		// The digest names the keys it covers, so two kinds that read
		// different keys of one naming never share it by accident.
		ih.namingDigests[kind] = namingDigest(registry.NamingWithKeys(ih.names, keys)) + ":" + strings.Join(keys, ",")
	}
	return ih
}

// namingDigest is the digest of a resolved naming's values.
func namingDigest(names naming.Naming) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%+v", names)))
	return hex.EncodeToString(sum[:])
}

// namingOf is the digest of the naming a service's key covers: what a build
// of its kind reads of it when WithRegistry bounds that, else all of it.
func (ih *InputHasher) namingOf(service buildplan.Service) string {
	if service.Config != nil {
		if digest, ok := ih.namingDigests[service.Config.Kind]; ok {
			return digest
		}
	}
	return ih.wholeNaming
}

// WithCache lets HashAll read the depfiles of a service that dist holds no
// build of from the newest entry under cacheRoot built from the same
// sources (depfiles.go), so a fresh checkout or a removed dist restores a
// service whose key covers files a depfile lists. "" reads dist alone.
func (ih *InputHasher) WithCache(cacheRoot string) *InputHasher {
	ih.cacheRoot = cacheRoot
	return ih
}

// Tree is the digest of a service's own directory, which a cache entry
// records beside the depfiles its build wrote (StoreEntry).
func (ih *InputHasher) Tree(name string) string {
	return ih.serviceDigests[name]
}

// HashAll computes hashes for services that TopologicalSort ordered: each
// service's build dependencies precede it, so the Merkle chain over them
// resolves. A service's hash is its surface (its own inputs, the surfaces
// of its build dependencies and the services its schema references), plus
// the surface of each API it calls, whose SDK its generated Deps imports (docs/stack-model.md, section
// 3.3). The surfaces leave the calls out, so two APIs that call each other
// hash without a cycle: what a caller's output reads of a callee is its
// SDK and types, which the callee's surface covers.
func (ih *InputHasher) HashAll(services []buildplan.Service) map[string]string {
	ih.surfaces = make(map[string]string, len(services))
	for _, service := range services {
		ih.surfaces[service.Name] = ih.surface(service, true)
	}
	hashes := make(map[string]string, len(services))
	for _, service := range services {
		hashes[service.Name] = ih.withCalls(service, ih.surfaces[service.Name])
	}
	return hashes
}

// Recompute hashes one service again after HashAll. Called after a build
// so the freshly written authoring-import and schema-reference depfiles are
// part of the stored key (see authoring.go for why storing under the
// pre-build hash would be unsound). It reads them from dist alone, where
// the build wrote them.
func (ih *InputHasher) Recompute(service buildplan.Service) string {
	return ih.withCalls(service, ih.surface(service, false))
}

// RecomputeWithTree hashes service again using tree in place of its initial
// directory digest without mutating the hasher. Used after a build or cache
// restore wrote a file inside service.Dir (such as projections.lock) so the
// post-write stamp and cache key match what the next build-all will hash.
// Like Recompute, it reads depfiles from dist alone.
func (ih *InputHasher) RecomputeWithTree(service buildplan.Service, tree string) string {
	return ih.withCalls(service, ih.surfaceWithTree(service, tree, false))
}

// UpdateTree records tree as service's current directory digest and
// refreshes its surface from dist's depfiles. Call sequentially (between
// parallel phases or during cache resolution) so dependent services hash
// against the updated tree.
func (ih *InputHasher) UpdateTree(service buildplan.Service, tree string) {
	ih.serviceDigests[service.Name] = tree
	if ih.surfaces == nil {
		ih.surfaces = make(map[string]string)
	}
	ih.surfaces[service.Name] = ih.surfaceWithTree(service, tree, false)
}

// surface hashes a service's own inputs, the surfaces of its build
// dependencies (its authDb and declared dependencies) and the services its
// schema's decorator arguments reference. fromCache lets it read the
// depfiles of a service dist holds no build of from the cache.
func (ih *InputHasher) surface(service buildplan.Service, fromCache bool) string {
	return ih.surfaceWithTree(service, ih.serviceDigests[service.Name], fromCache)
}

func (ih *InputHasher) surfaceWithTree(service buildplan.Service, tree string, fromCache bool) string {
	h := sha256.New()
	_, _ = h.Write([]byte(ih.base))
	_, _ = h.Write([]byte("|naming:" + ih.namingOf(service)))
	_, _ = h.Write([]byte("|service:" + tree))
	if providers := providersDigest(service); providers != "" {
		// The manifests of the runtime provider packages its config lists,
		// which sit outside its tree (D159, #608, providers.go).
		_, _ = h.Write([]byte("|providers:" + providers))
	}
	if service.Config.AuthDB != "" {
		// The authDb's own hash covers its dependencies: the API go.mod
		// requires the Go types modules its ORM reaches through them.
		authHash := ih.surfaces[service.Config.AuthDB]
		if authHash == "" {
			authDir := ih.serviceDirs[service.Config.AuthDB]
			if authDir == "" {
				authDir = filepath.Join(ih.repoRoot, SchemasDir, "services", service.Config.AuthDB)
			}
			authHash = TreeDigest(authDir)
		}
		_, _ = fmt.Fprintf(h, "|authdb:%s:%s", service.Config.AuthDB, authHash)
	}
	files := ih.depfiles(service.Name, fromCache)
	for _, rel := range parseAuthoringImports(files["authoring-imports"]) {
		_, _ = fmt.Fprintf(h, "|authoring:%s:%s", rel, fileHashOrMissing(filepath.Join(ih.repoRoot, filepath.FromSlash(rel))))
	}
	var deps []string
	for _, dep := range service.Config.Dependencies {
		deps = append(deps, dep.Name)
	}
	sort.Strings(deps)
	for _, dep := range deps {
		depHash := ih.surfaces[dep]
		if depHash == "" {
			depHash = "unknown"
		}
		_, _ = fmt.Fprintf(h, "|dep:%s:%s", dep, depHash)
	}
	// The services the schema's decorator arguments name, from the depfile
	// its last build wrote (references.go).
	ih.writeReferences(h, parseSchemaReferences(files["schema-references"]))
	// A stack resolves each local environment for the checkout it builds
	// in, whose containers and ports environment.json then names (D30,
	// amended), so a stack's entry is its checkout's alone.
	if service.Config.Kind == ir.SchemaKindStack {
		_, _ = fmt.Fprintf(h, "|checkout:%s", ih.checkout())
		// The workflow of a stack with CI runs the binary that builds the
		// whole services root, which the apps of every stack choose
		// (D78), so its entry is the other stacks' too.
		if _, ok := service.Config.Outputs["ci"]; ok {
			ih.writeOtherStacks(h, service.Name, fromCache)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// writeOtherStacks adds to a hash the sources of every stack but name and
// of the services each one's schema references, the services it deploys
// among them, with all they reach through their configs.
func (ih *InputHasher) writeOtherStacks(h io.Writer, name string, fromCache bool) {
	var stacks []string
	for other, service := range ih.services {
		if other != name && service.Config != nil && service.Config.Kind == ir.SchemaKindStack {
			stacks = append(stacks, other)
		}
	}
	sort.Strings(stacks)
	for _, other := range stacks {
		_, _ = fmt.Fprintf(h, "|stack:%s:%s", other, ih.serviceDigests[other])
		for _, ref := range parseSchemaReferences(ih.depfiles(other, fromCache)["schema-references"]).References {
			_, _ = fmt.Fprintf(h, "|stack-ref:%s:%s:%s", other, ref, ih.sourcesDigest(ref))
		}
	}
}

// checkout is the schemas root the hasher's services build in, absolute
// with its symlinks resolved, as a stack's resolution reads it.
func (ih *InputHasher) checkout() string {
	root, err := filepath.Abs(filepath.Join(ih.repoRoot, SchemasDir))
	if err != nil {
		return filepath.Join(ih.repoRoot, SchemasDir)
	}
	if real, err := filepath.EvalSymlinks(root); err == nil {
		return real
	}
	return root
}

// withCalls adds the surface of each API service calls to its surface. A
// service that calls nothing hashes to its surface.
func (ih *InputHasher) withCalls(service buildplan.Service, surface string) string {
	if len(service.Config.Calls) == 0 {
		return surface
	}
	var calls []string
	for _, call := range service.Config.Calls {
		calls = append(calls, call.Name)
	}
	sort.Strings(calls)
	h := sha256.New()
	_, _ = h.Write([]byte(surface))
	for _, call := range calls {
		callHash := ih.surfaces[call]
		if callHash == "" {
			callHash = "unknown"
		}
		_, _ = fmt.Fprintf(h, "|calls:%s:%s", call, callHash)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ComputeInputHashes returns per-service Merkle hashes for topologically
// sorted services.
func ComputeInputHashes(services []buildplan.Service, repoRoot string, names naming.Naming) (map[string]string, error) {
	return NewInputHasher(services, repoRoot, names).HashAll(services), nil
}

func fileHashOrMissing(path string) string {
	if info, err := os.Stat(path); err != nil || info.IsDir() {
		return "missing"
	}
	sum, err := fileSHA256(path)
	if err != nil {
		return "missing"
	}
	return sum
}

func entryDir(cacheRoot, kind, name, inputHash string) string {
	prefix := inputHash
	if len(prefix) > 16 {
		prefix = prefix[:16]
	}
	return filepath.Join(cacheRoot, kind, name, prefix)
}

// FindEntry returns a cache entry path when its manifest exists.
func FindEntry(cacheRoot, kind, name, inputHash string) string {
	entry := entryDir(cacheRoot, kind, name, inputHash)
	if info, err := os.Stat(filepath.Join(entry, "manifest.json")); err == nil && !info.IsDir() {
		return entry
	}
	return ""
}

// EntryOutputRels returns the repo-relative output dirs recorded in an entry.
func EntryOutputRels(entry string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(entry, "manifest.json"))
	if err != nil {
		return nil, err
	}
	var m manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	rels := make([]string, 0, len(m.Outputs))
	for _, out := range m.Outputs {
		rels = append(rels, out.Rel)
	}
	return rels, nil
}

type manifest struct {
	Kind      string           `json:"kind"`
	Name      string           `json:"name"`
	InputHash string           `json:"input_hash"`
	Outputs   []manifestOutput `json:"outputs"`
	Created   int64            `json:"created"`
	// Tree is the digest of the service's own directory its build read,
	// and Depfiles the depfiles it kept (depfiles.go). An entry with no
	// tree keeps none.
	Tree     string   `json:"tree,omitempty"`
	Depfiles []string `json:"depfiles,omitempty"`
	// ProjectionsLock is the service's projections.lock when its build
	// produced one (projections_lock.go). Nil for services without one and
	// for older cache entries.
	ProjectionsLock *manifestFile `json:"projections_lock,omitempty"`
}

type manifestOutput struct {
	Index int    `json:"index"`
	Rel   string `json:"rel"`
	Files int    `json:"files"`
}

// StoreEntry atomically stores existing output dirs under the cache key.
// tree is the digest of the service's own directory (InputHasher.Tree):
// the entry records it, with the depfiles the build left under the schemas
// root's dist, so a build whose dist holds none finds them (depfiles.go).
// "" keeps no depfiles. When serviceDir is non-empty and contains a
// projections.lock file, the entry also stages it (projections_lock.go).
func StoreEntry(cacheRoot, kind, name, inputHash, repoRoot string, outputRels []string, tree, serviceDir string) error {
	final := entryDir(cacheRoot, kind, name, inputHash)
	if FindEntry(cacheRoot, kind, name, inputHash) != "" {
		return nil
	}
	staging := filepath.Join(cacheRoot, "tmp", fmt.Sprintf("%s-%s-%d", name, shortHash(inputHash), os.Getpid()))
	if err := os.RemoveAll(staging); err != nil {
		return err
	}

	var outputs []manifestOutput
	for i, rel := range outputRels {
		src := filepath.Join(repoRoot, filepath.FromSlash(rel))
		if info, err := os.Stat(src); err != nil || !info.IsDir() {
			continue
		}
		count, err := transferTree(src, filepath.Join(staging, "outputs", fmt.Sprint(i)), repoRoot, true, false)
		if err != nil {
			_ = os.RemoveAll(staging)
			return err
		}
		outputs = append(outputs, manifestOutput{Index: i, Rel: rel, Files: count})
	}
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return err
	}
	var kept []string
	if tree != "" {
		var err error
		if kept, err = stageDepfiles(staging, repoRoot, name); err != nil {
			_ = os.RemoveAll(staging)
			return err
		}
	}
	projectionsLock, err := stageProjectionsLock(staging, repoRoot, serviceDir)
	if err != nil {
		_ = os.RemoveAll(staging)
		return err
	}
	data, err := json.MarshalIndent(manifest{
		Kind:            kind,
		Name:            name,
		InputHash:       inputHash,
		Outputs:         outputs,
		Created:         time.Now().Unix(),
		Tree:            tree,
		Depfiles:        kept,
		ProjectionsLock: projectionsLock,
	}, "", "  ")
	if err != nil {
		_ = os.RemoveAll(staging)
		return err
	}
	if err := os.WriteFile(filepath.Join(staging, "manifest.json"), data, 0o644); err != nil {
		_ = os.RemoveAll(staging)
		return err
	}
	if err := os.MkdirAll(filepath.Dir(final), 0o755); err != nil {
		_ = os.RemoveAll(staging)
		return err
	}
	if err := os.Rename(staging, final); err != nil {
		_ = os.RemoveAll(staging)
		return nil
	}
	return nil
}

func shortHash(inputHash string) string {
	if len(inputHash) <= 16 {
		return inputHash
	}
	return inputHash[:16]
}

// RestoreEntry restores a cache entry into repoRoot, with the depfiles and
// projections.lock it kept.
func RestoreEntry(entry, repoRoot string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(entry, "manifest.json"))
	if err != nil {
		return nil, err
	}
	var m manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	stagedLock, err := loadStagedProjectionsLock(entry, repoRoot, m)
	if err != nil {
		return nil, err
	}
	var restored []string
	for _, out := range m.Outputs {
		dest := filepath.Join(repoRoot, filepath.FromSlash(out.Rel))
		if err := CleanOutputDirWithKeep(dest, map[string]bool{"target": true}); err != nil {
			return nil, err
		}
		count, err := transferTree(filepath.Join(entry, "outputs", fmt.Sprint(out.Index)), dest, repoRoot, false, false)
		if err != nil {
			return nil, err
		}
		if count != out.Files {
			return nil, fmt.Errorf("cache entry %s is damaged: %s restored %d files, expected %d", filepath.Base(entry), out.Rel, count, out.Files)
		}
		restored = append(restored, out.Rel)
	}
	if err := restoreDepfiles(entry, repoRoot, m); err != nil {
		return nil, err
	}
	if err := writeStagedProjectionsLock(repoRoot, stagedLock); err != nil {
		return nil, err
	}
	return restored, nil
}

// DropEntry deletes a cache entry.
func DropEntry(cacheRoot, kind, name, inputHash string) error {
	return os.RemoveAll(entryDir(cacheRoot, kind, name, inputHash))
}

// PruneEntries keeps the newest entries for a name.
func PruneEntries(cacheRoot, kind, name string, keep int) error {
	parent := filepath.Join(cacheRoot, kind, name)
	entries, err := os.ReadDir(parent)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	type entryInfo struct {
		path    string
		modTime time.Time
	}
	var infos []entryInfo
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		infos = append(infos, entryInfo{path: filepath.Join(parent, entry.Name()), modTime: info.ModTime()})
	}
	sort.Slice(infos, func(i, j int) bool {
		return infos[i].modTime.After(infos[j].modTime)
	})
	if len(infos) > keep {
		for _, info := range infos[keep:] {
			if err := os.RemoveAll(info.path); err != nil {
				return err
			}
		}
	}
	return pruneTmp(filepath.Join(cacheRoot, "tmp"))
}

func pruneTmp(tmp string) error {
	entries, err := os.ReadDir(tmp)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			if err := os.RemoveAll(filepath.Join(tmp, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// CleanOutputDir removes dest contents except node_modules and target.
func CleanOutputDir(dest string) error {
	return CleanOutputDirWithKeep(dest, precleanKeep)
}

// CleanOutputDirWithKeep removes dest contents except keep entries.
func CleanOutputDirWithKeep(dest string, keep map[string]bool) error {
	entries, err := os.ReadDir(dest)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if keep[entry.Name()] {
			continue
		}
		path := filepath.Join(dest, entry.Name())
		if entry.IsDir() && entry.Type()&os.ModeSymlink == 0 {
			if err := os.RemoveAll(path); err != nil {
				return err
			}
			continue
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}

func transferTree(src, dst, repoRoot string, storing bool, inLinkZone bool) (int, error) {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())
		if entry.Type()&os.ModeSymlink != 0 {
			if err := transferSymlink(srcPath, dstPath, repoRoot, storing); err != nil {
				return count, err
			}
			count++
			continue
		}
		if entry.IsDir() {
			if storing && storeSkipDirs[entry.Name()] && fileExists(filepath.Join(src, "Cargo.toml")) {
				continue
			}
			zone := inLinkZone || linkDirNames[entry.Name()]
			n, err := transferTree(srcPath, dstPath, repoRoot, storing, zone)
			count += n
			if err != nil {
				return count, err
			}
			continue
		}
		if inLinkZone {
			if err := linkOrCopy(srcPath, dstPath); err != nil {
				return count, err
			}
		} else if err := copyFile(srcPath, dstPath); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

func transferSymlink(src, dst, repoRoot string, storing bool) error {
	target, err := os.Readlink(src)
	if err != nil {
		return err
	}
	repoPrefix := repoRoot + string(os.PathSeparator)
	if storing && strings.HasPrefix(target, repoPrefix) {
		target = RepoPlaceholder + string(os.PathSeparator) + strings.TrimPrefix(target, repoPrefix)
	}
	if !storing && strings.HasPrefix(target, RepoPlaceholder) {
		suffix := strings.TrimPrefix(target, RepoPlaceholder)
		suffix = strings.TrimPrefix(suffix, "/")
		target = filepath.Join(repoRoot, filepath.FromSlash(suffix))
	}
	return os.Symlink(target, dst)
}

func linkOrCopy(src, dst string) error {
	if err := os.Link(src, dst); err == nil {
		return nil
	}
	return copyFile(src, dst)
}

func copyFile(src, dst string) (err error) {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := in.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
	}()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		if closeErr := out.Close(); closeErr != nil {
			return fmt.Errorf("copying %s to %s: %w (closing destination: %v)", src, dst, err, closeErr)
		}
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func stampPath(repoRoot, name string) string {
	return filepath.Join(repoRoot, SchemasDir, "dist", ".build-stamps", name)
}

// ReadStamp reads the worktree-local stamp for a schema.
func ReadStamp(repoRoot, name string) string {
	data, err := os.ReadFile(stampPath(repoRoot, name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// WriteStamp writes the worktree-local stamp for a schema.
func WriteStamp(repoRoot, name, inputHash string) error {
	path := stampPath(repoRoot, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(inputHash+"\n"), 0o644)
}
