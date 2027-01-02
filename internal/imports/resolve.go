package imports

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/fsutil"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/sentinel"
)

const (
	// MaterializedSubdir is the gitignored directory under <schemas-root>
	// where imported TypeScript sentinels and declarations are materialized.
	MaterializedSubdir = ".superschematic/imports"
)

// ResolvedImport is one resolved [imports.<alias>] entry ready for consumption
// by build, build-all, check, tasks, and stack commands.
type ResolvedImport struct {
	Alias           string
	Config          naming.ImportConfig
	Overridden      bool
	Bundle          *Bundle
	Lock            LockEntry
	MaterializedDir string
}

// ResolveOptions configures ResolveAll.
type ResolveOptions struct {
	SchemasRoot      string
	Naming           naming.Naming
	CacheRoot        string
	OnlyAliases      []string
	Sync             bool
	Check            bool
	Materialize      bool
	HTTPClient       *http.Client
	AllowInsecureOCI bool
	Log              io.Writer

	// Unresolved, when set, takes the error of each import that does not
	// resolve, and ResolveAll resolves the others. Without it the first
	// such error is ResolveAll's.
	Unresolved func(alias string, err error)
}

// DefaultCacheRoot returns the local cache directory for fetched OCI bundles
// and Git checkouts.
func DefaultCacheRoot() string {
	if dir := strings.TrimSpace(os.Getenv("SUPERSCHEMATIC_IMPORT_CACHE_DIR")); dir != "" {
		return dir
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" {
		return filepath.Join(xdg, "superschematic", "imports")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".cache", "superschematic", "imports")
	}
	return filepath.Join(os.TempDir(), "superschematic-imports")
}

// MaterializedDir returns <schemasRoot>/.superschematic/imports/<alias>.
func MaterializedDir(schemasRoot, alias string) string {
	return filepath.Join(schemasRoot, filepath.FromSlash(MaterializedSubdir), alias)
}

// ResolveAll resolves every [imports.<alias>] declared in opts.Naming,
// verifies or updates superschematic.lock, materializes TypeScript sentinels
// when opts.Materialize is true, and returns the resolved map keyed by alias.
func ResolveAll(ctx context.Context, opts ResolveOptions) (map[string]*ResolvedImport, *LockFile, error) {
	if len(opts.Naming.Imports) == 0 {
		return nil, nil, nil
	}
	cacheRoot := opts.CacheRoot
	if cacheRoot == "" {
		cacheRoot = DefaultCacheRoot()
	}

	existingLock, lockErr := ReadLockFile(opts.SchemasRoot)
	hasLock := lockErr == nil
	if lockErr != nil && !errors.Is(lockErr, os.ErrNotExist) {
		return nil, nil, lockErr
	}
	if opts.Check && !hasLock {
		return nil, nil, fmt.Errorf("%s not found in %s; run `superschematic import sync`", LockFileName, opts.SchemasRoot)
	}

	overridden := detectOverriddenAliases(opts.SchemasRoot, opts.Naming.Imports)
	nextLock := NewLockFile()
	resolved := make(map[string]*ResolvedImport, len(opts.Naming.Imports))

	aliases := sortedKeys(opts.Naming.Imports)
	if len(opts.OnlyAliases) > 0 {
		allow := make(map[string]bool, len(opts.OnlyAliases))
		for _, a := range opts.OnlyAliases {
			allow[a] = true
		}
		var filtered []string
		for _, a := range aliases {
			if allow[a] {
				filtered = append(filtered, a)
			}
		}
		aliases = filtered
	}

	resolve := func(alias string) error {
		cfg := opts.Naming.Imports[alias]
		isOverridden := overridden[alias]

		var lockedEntry *LockEntry
		if hasLock && !isOverridden {
			if e, ok := existingLock.Imports[alias]; ok {
				cp := e
				lockedEntry = &cp
			}
		}

		bundle, lockEntry, err := resolveOne(ctx, alias, cfg, opts, cacheRoot, lockedEntry)
		if err != nil {
			return fmt.Errorf("import %q: %w", alias, err)
		}

		if !isOverridden {
			if opts.Check {
				if lockedEntry == nil {
					return fmt.Errorf("import %q is missing from %s; run `superschematic import sync`", alias, LockFileName)
				}
				if !lockedEntry.Equal(lockEntry) {
					return fmt.Errorf("import %q is out of sync with %s (got %s, locked %s); run `superschematic import sync`",
						alias, LockFileName, lockEntry.ContentSHA256, lockedEntry.ContentSHA256)
				}
			} else if !opts.Sync && lockedEntry != nil && lockedEntry.ContentSHA256 != "" && lockedEntry.ContentSHA256 != lockEntry.ContentSHA256 {
				return fmt.Errorf("import %q content digest %s does not match %s (%s); run `superschematic import sync`",
					alias, lockEntry.ContentSHA256, LockFileName, lockedEntry.ContentSHA256)
			}
		}

		nextLock.Imports[alias] = lockEntry
		matDir := ""
		if opts.Materialize && opts.SchemasRoot != "" {
			matDir = MaterializedDir(opts.SchemasRoot, alias)
			if err := MaterializeImport(matDir, alias, bundle, opts.Naming); err != nil {
				return fmt.Errorf("import %q: materialize TypeScript: %w", alias, err)
			}
		}
		resolved[alias] = &ResolvedImport{
			Alias:           alias,
			Config:          cfg,
			Overridden:      isOverridden,
			Bundle:          bundle,
			Lock:            lockEntry,
			MaterializedDir: matDir,
		}
		return nil
	}
	var unresolved []string
	for _, alias := range aliases {
		err := resolve(alias)
		if err == nil {
			continue
		}
		if opts.Unresolved == nil {
			return nil, nil, err
		}
		opts.Unresolved(alias, err)
		unresolved = append(unresolved, alias)
	}

	if opts.Check && hasLock {
		for _, alias := range sortedKeys(existingLock.Imports) {
			if _, ok := opts.Naming.Imports[alias]; !ok {
				return nil, nil, fmt.Errorf("%s contains undeclared import %q; run `superschematic import sync`", LockFileName, alias)
			}
		}
	}

	if opts.Materialize && opts.SchemasRoot != "" {
		if err := writeImportsTSConfig(opts.SchemasRoot, resolved, unresolved); err != nil {
			return nil, nil, fmt.Errorf("write imports tsconfig: %w", err)
		}
	}

	if opts.Sync && opts.SchemasRoot != "" {
		// Never write local co-dev overrides (SUPERSCHEMATIC_IMPORT_* or
		// superschematic.local.toml) into superschematic.lock: preserve any
		// prior locked entry for overridden aliases and omit new ones.
		for alias, isOv := range overridden {
			if !isOv {
				continue
			}
			if hasLock {
				if prev, ok := existingLock.Imports[alias]; ok {
					nextLock.Imports[alias] = prev
					continue
				}
			}
			delete(nextLock.Imports, alias)
		}
		if err := WriteLockFile(opts.SchemasRoot, nextLock); err != nil {
			return nil, nil, err
		}
	}

	return resolved, nextLock, nil
}

// ApplyTaskSections populates every `[tasks.sections.<name>]` entry in names
// that declares `from = "<alias>"` from the resolved imports map.
func ApplyTaskSections(names *naming.Naming, resolved map[string]*ResolvedImport) error {
	if names == nil || len(names.Tasks.Sections) == 0 {
		return nil
	}
	for _, secName := range sortedKeys(names.Tasks.Sections) {
		sec := names.Tasks.Sections[secName]
		if sec.From == "" {
			continue
		}
		imp, ok := resolved[sec.From]
		if !ok {
			// When ResolveAll ran with OnlyAliases for a non-Tasks build,
			// unrequested aliases are omitted from resolved.
			continue
		}
		if imp == nil || imp.Bundle == nil {
			return fmt.Errorf("[tasks.sections.%s]: import %q is not resolved", secName, sec.From)
		}
		bts, ok := imp.Bundle.TaskSections[secName]
		if !ok {
			return fmt.Errorf("[tasks.sections.%s]: import %q does not export task section %q", secName, sec.From, secName)
		}
		sec.SetSchemas(bts.File, bts.Task)
		names.Tasks.Sections[secName] = sec
	}
	return nil
}

func resolveOne(
	ctx context.Context,
	alias string,
	cfg naming.ImportConfig,
	opts ResolveOptions,
	cacheRoot string,
	locked *LockEntry,
) (*Bundle, LockEntry, error) {
	switch cfg.Kind() {
	case "path":
		return resolvePathImport(cfg, opts.SchemasRoot)
	case "git":
		return resolveGitImport(ctx, cfg, opts, cacheRoot)
	case "oci":
		return resolveOCIImport(ctx, cfg, opts, cacheRoot, locked)
	default:
		return nil, LockEntry{}, fmt.Errorf("invalid import configuration for %q", alias)
	}
}

// PathSource locates what a path import reads: a bundle's file, or the
// services root of a schema tree. A relative path is relative to schemasRoot.
func PathSource(cfg naming.ImportConfig, schemasRoot string) (bundle, servicesRoot string, err error) {
	target := filepath.FromSlash(cfg.Path)
	if !filepath.IsAbs(target) {
		target = filepath.Join(schemasRoot, target)
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return "", "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", "", fmt.Errorf("path %s: %w", cfg.Path, err)
	}
	if !info.IsDir() {
		return abs, "", nil
	}
	if file := filepath.Join(abs, BundleFileName); fileExists(file) {
		return file, "", nil
	}
	servicesRoot, err = locateServicesRoot(abs)
	return "", servicesRoot, err
}

func resolvePathImport(cfg naming.ImportConfig, schemasRoot string) (*Bundle, LockEntry, error) {
	bundle, servicesRoot, err := PathSource(cfg, schemasRoot)
	if err != nil {
		return nil, LockEntry{}, err
	}
	var b *Bundle
	if bundle != "" {
		b, err = ReadBundle(bundle)
	} else {
		b, err = Export(ExportOptions{
			ServicesRoot: servicesRoot,
		})
	}
	if err != nil {
		return nil, LockEntry{}, err
	}
	digest, err := ContentDigest(b)
	if err != nil {
		return nil, LockEntry{}, err
	}
	return b, LockEntry{
		Kind:          "path",
		Source:        cfg.Path,
		ContentSHA256: digest,
	}, nil
}

func resolveGitImport(ctx context.Context, cfg naming.ImportConfig, opts ResolveOptions, cacheRoot string) (*Bundle, LockEntry, error) {
	key := sha256Digest([]byte(cfg.Git + "\n" + cfg.Rev + "\n" + cfg.SchemasSubdir()))
	shortKey := strings.TrimPrefix(key, "sha256:")[:16]
	checkoutDir := filepath.Join(cacheRoot, "git", shortKey)
	stampFile := filepath.Join(checkoutDir, ".superschematic-git-rev")
	cachedBundle := filepath.Join(checkoutDir, BundleFileName)

	if data, err := os.ReadFile(stampFile); err == nil && strings.TrimSpace(string(data)) == cfg.Rev {
		if b, readErr := ReadBundle(cachedBundle); readErr == nil {
			digest, err := ContentDigest(b)
			if err != nil {
				return nil, LockEntry{}, err
			}
			return b, LockEntry{
				Kind:          "git",
				Source:        cfg.Git,
				Rev:           cfg.Rev,
				Schemas:       cfg.SchemasSubdir(),
				ContentSHA256: digest,
			}, nil
		}
	}

	if data, err := os.ReadFile(stampFile); err != nil || strings.TrimSpace(string(data)) != cfg.Rev {
		if err := fetchGitCheckout(ctx, cfg.Git, cfg.Rev, checkoutDir, opts.Log); err != nil {
			return nil, LockEntry{}, err
		}
		if err := fsutil.WriteFileAtomic(stampFile, []byte(cfg.Rev+"\n"), 0o644); err != nil {
			return nil, LockEntry{}, err
		}
	}

	schemasDir := filepath.Join(checkoutDir, filepath.FromSlash(cfg.SchemasSubdir()))
	servicesRoot, err := locateServicesRoot(schemasDir)
	if err != nil {
		return nil, LockEntry{}, fmt.Errorf("git %s@%s: %w", cfg.Git, cfg.Rev, err)
	}

	// Patch missing authoring package paths (@superschematic/*, superscalar) in
	// the cached git checkout using the consumer's resolved tsconfig paths so
	// fresh clones without a local vendor checkout still typecheck cleanly.
	_ = patchCheckoutTSConfig(filepath.Dir(servicesRoot), opts.SchemasRoot, opts.Naming)

	b, err := Export(ExportOptions{
		ServicesRoot: servicesRoot,
		Repo:         cfg.Git,
		Rev:          cfg.Rev,
	})
	if err != nil {
		return nil, LockEntry{}, err
	}
	_ = WriteBundleDir(checkoutDir, b)
	digest, err := ContentDigest(b)
	if err != nil {
		return nil, LockEntry{}, err
	}
	return b, LockEntry{
		Kind:          "git",
		Source:        cfg.Git,
		Rev:           cfg.Rev,
		Schemas:       cfg.SchemasSubdir(),
		ContentSHA256: digest,
	}, nil
}

// patchCheckoutTSConfig fills missing @superschematic/* and superscalar path
// mappings in a cached git checkout's tsconfig.base.json from the consumer's
// tsconfig.base.json.
func patchCheckoutTSConfig(checkoutSchemasDir, consumerSchemasRoot string, consumerNaming naming.Naming) error {
	if checkoutSchemasDir == "" || consumerSchemasRoot == "" {
		return nil
	}
	consumerPaths := readTSConfigPaths(filepath.Join(consumerSchemasRoot, "tsconfig.base.json"), consumerSchemasRoot)
	if len(consumerPaths) == 0 {
		return nil
	}

	// Derive fallback mappings for @superschematic/* and superscalar.
	fallbacks := map[string][]string{}
	var packagesRoot string
	for _, k := range slices.Sorted(maps.Keys(consumerPaths)) {
		targets := consumerPaths[k]
		if k == "@superschematic/*" || strings.HasPrefix(k, "@superschematic/") {
			fallbacks[k] = targets
			if packagesRoot == "" {
				for _, t := range targets {
					if idx := strings.Index(t, string(filepath.Separator)+"packages"+string(filepath.Separator)); idx >= 0 {
						packagesRoot = t[:idx]
					}
				}
			}
		}
		if k == "superscalar" {
			fallbacks["superscalar"] = targets
		}
	}
	if _, ok := fallbacks["@superschematic/*"]; !ok && packagesRoot != "" {
		fallbacks["@superschematic/*"] = []string{filepath.Join(packagesRoot, "packages", "*", "src", "index.ts")}
	}
	if _, ok := fallbacks["superscalar"]; !ok {
		if packagesRoot != "" {
			cand := filepath.Join(packagesRoot, "third_party", "superscalar", "bindings", "typescript", "src", "index.ts")
			if fileExists(cand) {
				fallbacks["superscalar"] = []string{cand}
			}
		}
	}
	if _, ok := fallbacks["superscalar"]; !ok {
		for _, alias := range slices.Sorted(maps.Keys(consumerNaming.PackageAliases)) {
			if consumerNaming.PackageAliases[alias] == "superscalar" {
				if t, found := consumerPaths[alias]; found {
					fallbacks["superscalar"] = t
					break
				}
			}
		}
	}
	if len(fallbacks) == 0 {
		return nil
	}

	tsPath := filepath.Join(checkoutSchemasDir, "tsconfig.base.json")
	raw, err := os.ReadFile(tsPath)
	if err != nil {
		return nil
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	co, _ := doc["compilerOptions"].(map[string]any)
	if co == nil {
		co = map[string]any{}
		doc["compilerOptions"] = co
	}
	pathsMap, _ := co["paths"].(map[string]any)
	if pathsMap == nil {
		pathsMap = map[string]any{}
		co["paths"] = pathsMap
	}

	targetExists := func(entry any) bool {
		arr, ok := entry.([]any)
		if !ok || len(arr) == 0 {
			return false
		}
		for _, item := range arr {
			s, _ := item.(string)
			if s == "" {
				continue
			}
			check := s
			if !filepath.IsAbs(check) {
				check = filepath.Join(checkoutSchemasDir, check)
			}
			if strings.Contains(check, "*") {
				// Replace wildcard with "schema" to test whether the packages dir exists.
				check = strings.ReplaceAll(check, "*", "schema")
			}
			if fileExists(check) {
				return true
			}
		}
		return false
	}

	changed := false
	for k, targets := range fallbacks {
		existing, has := pathsMap[k]
		if !has || !targetExists(existing) {
			anyArr := make([]any, len(targets))
			for i, t := range targets {
				anyArr[i] = t
			}
			pathsMap[k] = anyArr
			changed = true
		}
	}
	if !changed {
		return nil
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	return fsutil.WriteFileAtomic(tsPath, out, 0o644)
}

func readTSConfigPaths(tsPath, baseDir string) map[string][]string {
	raw, err := os.ReadFile(tsPath)
	if err != nil {
		return nil
	}
	var doc struct {
		CompilerOptions struct {
			Paths map[string][]string `json:"paths"`
		} `json:"compilerOptions"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	out := make(map[string][]string, len(doc.CompilerOptions.Paths))
	for k, vals := range doc.CompilerOptions.Paths {
		resolved := make([]string, 0, len(vals))
		for _, v := range vals {
			p := v
			if !filepath.IsAbs(p) {
				p = filepath.Clean(filepath.Join(baseDir, p))
			}
			resolved = append(resolved, p)
		}
		out[k] = resolved
	}
	return out
}

func fetchGitCheckout(ctx context.Context, repoURL, rev, destDir string, log io.Writer) error {
	if err := os.MkdirAll(filepath.Dir(destDir), 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(destDir), ".git-fetch-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	if log != nil {
		_, _ = fmt.Fprintf(log, "Fetching %s @ %s...\n", repoURL, rev)
	}
	runGit := func(args ...string) error {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = tmp
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if err := runGit("init", "--quiet"); err != nil {
		return err
	}
	if err := runGit("remote", "add", "origin", repoURL); err != nil {
		return err
	}
	if err := runGit("fetch", "--quiet", "--depth", "1", "origin", rev); err != nil {
		return err
	}
	if err := runGit("checkout", "--quiet", "--detach", "FETCH_HEAD"); err != nil {
		return err
	}
	_ = os.RemoveAll(destDir)
	return os.Rename(tmp, destDir)
}

func resolveOCIImport(
	ctx context.Context,
	cfg naming.ImportConfig,
	opts ResolveOptions,
	cacheRoot string,
	locked *LockEntry,
) (*Bundle, LockEntry, error) {
	refTarget := cfg.Digest
	if refTarget == "" && !opts.Sync && locked != nil && locked.Digest != "" && locked.Tag == cfg.Tag {
		refTarget = locked.Digest
	}
	if refTarget == "" {
		refTarget = cfg.Tag
	}

	var (
		b              *Bundle
		manifestDigest string
		err            error
	)

	if strings.HasPrefix(refTarget, "sha256:") {
		cached := filepath.Join(cacheRoot, "oci", strings.TrimPrefix(refTarget, "sha256:"), BundleFileName)
		if data, readErr := os.ReadFile(cached); readErr == nil {
			if b, err = UnmarshalBundle(data); err == nil {
				manifestDigest = refTarget
			}
		}
	}

	if b == nil {
		b, manifestDigest, err = PullOCI(ctx, cfg.OCI, refTarget, OCIOptions{
			HTTPClient:    opts.HTTPClient,
			AllowInsecure: opts.AllowInsecureOCI,
		})
		if err != nil {
			return nil, LockEntry{}, err
		}
		if manifestDigest != "" {
			cacheDir := filepath.Join(cacheRoot, "oci", strings.TrimPrefix(manifestDigest, "sha256:"))
			_ = WriteBundleDir(cacheDir, b)
		}
	}

	contentDigest, err := ContentDigest(b)
	if err != nil {
		return nil, LockEntry{}, err
	}
	return b, LockEntry{
		Kind:          "oci",
		Source:        cfg.OCI,
		Tag:           cfg.Tag,
		Digest:        manifestDigest,
		ContentSHA256: contentDigest,
	}, nil
}

// MaterializeImport writes TypeScript sentinels (with `import: "<alias>"`) and
// declaration stubs for every service in b under dir so tsc and Corsa resolve
// `<npmScope>/<service>` imports with full autocomplete.
func MaterializeImport(dir, alias string, b *Bundle, consumerNaming naming.Naming) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	npmScope := b.Source.NpmScope
	if npmScope == "" {
		npmScope = "@" + alias
	}
	for _, svcName := range sortedKeys(b.Services) {
		svc := b.Services[svcName]
		if svc == nil || svc.Schema == nil {
			continue
		}
		svcDir := filepath.Join(dir, "services", svcName)
		srcDir := filepath.Join(svcDir, "src")
		if err := os.MkdirAll(srcDir, 0o755); err != nil {
			return err
		}
		pkgJSON := fmt.Sprintf("{\n  \"name\": %q,\n  \"private\": true,\n  \"main\": \"./src/index.ts\"\n}\n", npmScope+"/"+svcName)
		if err := fsutil.WriteFileAtomic(filepath.Join(svcDir, "package.json"), []byte(pkgJSON), 0o644); err != nil {
			return err
		}

		typesContent := b.TypeScript[svcName+"/types.d.ts"]
		hasTypes := strings.TrimSpace(typesContent) != ""
		if hasTypes {
			if err := fsutil.WriteFileAtomic(filepath.Join(srcDir, "types.d.ts"), []byte(typesContent), 0o644); err != nil {
				return err
			}
		}

		handleTypes := sentinel.HandleTypes{
			Jobs:     sentinel.JobsOf(svc.Schema),
			Workers:  sentinel.WorkersOf(svc.Schema),
			Derivers: sentinel.DeriversOf(svc.Schema),
			Apps:     sentinel.AppsOf(svc.Schema),
			Import:   alias,
		}
		if hasTypes {
			handleTypes.Config = ConfigTypeForBundle(svc.Schema)
		}
		sentinelContent := sentinel.HandleContent(svcName, svc.Schema.Kind, consumerNaming, handleTypes)
		if err := fsutil.WriteFileAtomic(filepath.Join(srcDir, "service.generated.ts"), []byte(sentinelContent), 0o644); err != nil {
			return err
		}

		var indexBuf strings.Builder
		indexBuf.WriteString("// Code generated by superschematic import. DO NOT EDIT.\n")
		indexBuf.WriteString("export * from \"./service.generated\";\n")
		if hasTypes {
			indexBuf.WriteString("export * from \"./types\";\n")
		}
		if err := fsutil.WriteFileAtomic(filepath.Join(srcDir, "index.ts"), []byte(indexBuf.String()), 0o644); err != nil {
			return err
		}
	}

	if len(b.Images) > 0 {
		var imgBuf strings.Builder
		imgBuf.WriteString("// Code generated by superschematic import. DO NOT EDIT.\n")
		imgBuf.WriteString("export const Images = {\n")
		for _, k := range sortedKeys(b.Images) {
			fmt.Fprintf(&imgBuf, "  %q: %q,\n", k, b.Images[k])
		}
		imgBuf.WriteString("} as const;\n")
		if err := fsutil.WriteFileAtomic(filepath.Join(dir, "images.ts"), []byte(imgBuf.String()), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// importsTSConfig is the file, under MaterializedSubdir, that maps each
// import's npm scope to its materialized sentinels.
const importsTSConfig = "tsconfig.imports.json"

// ImportsTSConfigPath returns the path of the tsconfig every resolution of
// schemasRoot's imports writes.
func ImportsTSConfigPath(schemasRoot string) string {
	return filepath.Join(schemasRoot, filepath.FromSlash(MaterializedSubdir), importsTSConfig)
}

// writeImportsTSConfig maps the npm scope of each resolved import to what it
// materialized. An unresolved one keeps the mapping it had, as it keeps the
// files an earlier resolution materialized.
func writeImportsTSConfig(schemasRoot string, resolved map[string]*ResolvedImport, unresolved []string) error {
	if len(resolved) == 0 && len(unresolved) > 0 {
		return nil // nothing to map that was not before
	}
	paths := map[string][]string{}
	if len(unresolved) > 0 {
		for scope, targets := range readTSConfigPaths(ImportsTSConfigPath(schemasRoot), "") {
			for _, alias := range unresolved {
				if slices.Equal(targets, []string{filepath.FromSlash(materializedTarget(alias))}) {
					paths[scope] = []string{"./" + materializedTarget(alias)}
				}
			}
		}
	}
	for _, alias := range sortedKeys(resolved) {
		imp := resolved[alias]
		scope := imp.Bundle.Source.NpmScope
		if scope == "" {
			scope = "@" + alias
		}
		paths[scope+"/*"] = []string{"./" + materializedTarget(alias)}
	}
	doc := map[string]any{
		"compilerOptions": map[string]any{
			"baseUrl": "../..",
			"paths":   paths,
		},
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	path := ImportsTSConfigPath(schemasRoot)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, data, 0o644)
}

// materializedTarget is where a module of an import's npm scope is, relative
// to the schemas root.
func materializedTarget(alias string) string {
	return MaterializedSubdir + "/" + alias + "/services/*/src/index.ts"
}

func detectOverriddenAliases(schemasRoot string, imports map[string]naming.ImportConfig) map[string]bool {
	out := map[string]bool{}
	for alias := range imports {
		if strings.TrimSpace(os.Getenv(naming.ImportEnvOverrideKey(alias))) != "" {
			out[alias] = true
		}
	}
	if schemasRoot == "" {
		return out
	}
	localPath := filepath.Join(schemasRoot, naming.LocalOverridesFileName)
	data, err := os.ReadFile(localPath)
	if err != nil {
		return out
	}
	// Parse local overrides minimally to record which aliases were overridden.
	var tmp naming.Naming
	tmp.Imports = make(map[string]naming.ImportConfig, len(imports))
	for k, v := range imports {
		tmp.Imports[k] = v
	}
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[imports.") && strings.HasSuffix(trimmed, "]") {
			alias := strings.TrimSuffix(strings.TrimPrefix(trimmed, "[imports."), "]")
			if _, ok := imports[alias]; ok {
				out[alias] = true
			}
		}
	}
	return out
}

func locateServicesRoot(dir string) (string, error) {
	candidates := []string{
		filepath.Join(dir, "services"),
		filepath.Join(dir, "schemas", "services"),
		dir,
	}
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && info.IsDir() {
			// Check if c contains at least one service dir or is named "services".
			if filepath.Base(c) == "services" {
				return c, nil
			}
		}
	}
	return "", fmt.Errorf("no services/ directory found under %s", dir)
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// LookupService finds an imported service by alias and bare service name.
func LookupService(resolved map[string]*ResolvedImport, alias, serviceName string) (*ResolvedImport, *BundleService, bool) {
	imp, ok := resolved[alias]
	if !ok || imp == nil || imp.Bundle == nil {
		return nil, nil, false
	}
	svc, ok := imp.Bundle.Services[serviceName]
	if !ok || svc == nil {
		return nil, nil, false
	}
	return imp, svc, true
}

// ComputeHash returns a short deterministic hash for cache keys.
func ComputeHash(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
