package cli

import (
	"crypto/sha256"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/parable-work/superschematic/internal/buildcache"
	"github.com/parable-work/superschematic/internal/buildplan"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/sentinel"
)

// A service's stamp and its cache entry say that its output is what a build
// of the sources its key covers writes. Discovery reads a service's config,
// the plan digests its tree and its build loads its schema one after another,
// and the key covers the files of other services too, so a file saved while a
// build runs may be in the key and not in the output, or the other way round.
// A build stamps those files before it reads any (sourceTrees), and a service
// whose files an editor changed since gets neither stamp nor entry: the next
// build generates it.

// sourceTrees are the files of the services under a services root as they
// were before a build read any of them, but for the ones a build writes
// beside them.
type sourceTrees struct {
	taken time.Time
	// dirs holds each service directory's files, by their paths, and
	// contents the digests of what those files held.
	dirs     map[string]map[string]fileStamp
	contents map[string][sha256.Size]byte
	// shared are the digests of the files every service's key covers.
	shared map[string]string

	mu sync.Mutex
	// written are the digests of what the build's generators wrote where a
	// config has them write beside the sources, by path.
	written map[string][sha256.Size]byte
}

// stampSourceTrees stamps the services under servicesRoot, and the files
// beside them every build under names reads.
func stampSourceTrees(servicesRoot, schemasRoot string, names naming.Naming) *sourceTrees {
	trees := &sourceTrees{
		taken:    time.Now(),
		dirs:     map[string]map[string]fileStamp{},
		contents: map[string][sha256.Size]byte{},
		shared:   buildcache.SharedInputs(schemasRoot, names),
		written:  map[string][sha256.Size]byte{},
	}
	for _, dir := range serviceDirectories(servicesRoot) {
		trees.dirs[dir] = stampSourceTree(dir)
		for path := range trees.dirs[dir] {
			if content, err := os.ReadFile(path); err == nil {
				trees.contents[path] = sha256.Sum256(content)
			}
		}
	}
	return trees
}

// stampSourceTree stamps the files of a service's directory its tree digest
// covers, without those a build writes there.
func stampSourceTree(dir string) map[string]fileStamp {
	files := map[string]fileStamp{}
	_ = buildcache.WalkTree(dir, func(path, rel string, entry os.DirEntry) error {
		info, err := entry.Info()
		if err != nil || writtenByBuild(rel) {
			return nil // removed meanwhile, or the build's
		}
		if stamp, ok := stampOf(path, info); ok {
			files[path] = stamp
		}
		return nil
	})
	return files
}

// writtenByBuild reports whether only a build writes the file at rel,
// relative to its service's directory: the record of its projections'
// migrations, which it renames into place, its sentinel and its generated
// tables. It adds their re-exports to the index too, whose stamp leaves them
// out (stampOf). What it writes among the project's own files it says as it
// writes them (wrote).
func writtenByBuild(rel string) bool {
	return rel == buildcache.ProjectionsLockFile || strings.HasPrefix(rel, "."+buildcache.ProjectionsLockFile+".tmp-") ||
		rel == sentinel.GeneratedFile || rel == sentinel.TablesFile
}

// withConfigsOf has the trees hold each service's config as files does, the
// stamps of when discovery began to read them.
func (t *sourceTrees) withConfigsOf(files map[string]fileStamp) *sourceTrees {
	for dir, tree := range t.dirs {
		for _, name := range schemaconfig.FileNames {
			path := filepath.Join(dir, name)
			read, ok := files[path]
			if _, held := tree[path]; !held || !ok {
				continue
			}
			if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
				if tree[path].editedSince(read) {
					delete(t.contents, path) // not what discovery read
				}
				tree[path] = read
			}
		}
	}
	return t
}

// wrote records that the build wrote content to the file at path: a
// projection's migration or a file of a scaffold (generator.Options.WroteSource).
func (t *sourceTrees) wrote(path string, content []byte) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.written[filepath.Clean(path)] = sha256.Sum256(content)
}

// holdsWritten reports whether the file at path is as the build wrote it.
func (t *sourceTrees) holdsWritten(path string) bool {
	t.mu.Lock()
	written, ok := t.written[path]
	t.mu.Unlock()
	return ok && holds(path, written)
}

// holdsStamped reports whether the file at path holds what it did when the
// trees were stamped, also one written again with the same content since.
func (t *sourceTrees) holdsStamped(path string) bool {
	content, ok := t.contents[path]
	return ok && holds(path, content)
}

// holds reports whether digest is of what the file at path holds.
func holds(path string, digest [sha256.Size]byte) bool {
	content, err := os.ReadFile(path)
	return err == nil && sha256.Sum256(content) == digest
}

// edited lists the files of the service directory dir an editor added,
// changed or removed since the trees were stamped. A file changed and
// changed back while one build ran is none of them.
func (t *sourceTrees) edited(dir string) []string {
	if t == nil {
		return nil
	}
	return slices.DeleteFunc(changedFiles(t.dirs[filepath.Clean(dir)], stampSourceTree(dir)), func(path string) bool {
		return t.holdsWritten(path) || t.holdsStamped(path)
	})
}

// compares reports whether edited(dir) says if an editor changed the file at
// path: a file the trees stamped in dir, the service's index, or one the
// build writes there. A link's target and a directory the digest of dir
// leaves out are no part of it.
func (t *sourceTrees) compares(dir, path string) bool {
	dir = filepath.Clean(dir)
	rel, err := filepath.Rel(dir, path)
	if err != nil || !filepath.IsLocal(rel) {
		return false
	}
	rel = filepath.ToSlash(rel)
	if writtenByBuild(rel) || t.holdsWritten(path) {
		return true
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	_, stamped := t.dirs[dir][path]
	return stamped || rel == sentinel.IndexFile
}

// editedSources lists the files the key of service covers that an editor
// changed since the build stamped them: its own, those of every service it
// reaches, what either reads outside the service directories, and the ones
// every service reads.
//
// A document may import a file of another service's directory. Of a service
// this one reaches, which builds first, it is compared as that service's
// files are. Any other service may build after the document read the file, so
// there what a build writes counts too: the stamp would name a file the
// output does not hold, and the next build writes it no more.
func (ctx *buildAllTaskContext) editedSources(service buildplan.Service) []string {
	if ctx.trees == nil {
		return nil
	}
	var edited []string
	reached := ctx.hasher.Reaches(service)
	for _, name := range reached {
		edited = append(edited, ctx.trees.edited(ctx.serviceByName[name].Dir)...)
		ctx.hasher.OutsideFiles(name, func(path string, info fs.FileInfo) {
			if modified := info.ModTime(); !modified.After(ctx.trees.taken) || modified.After(time.Now()) {
				return
			}
			if !slices.ContainsFunc(reached, func(name string) bool { return ctx.trees.compares(ctx.serviceByName[name].Dir, path) }) {
				edited = append(edited, path)
			}
		})
	}
	// The keys hold the digests of the plan, and an extension may have read
	// one before it.
	planned := ctx.hasher.SharedInputs()
	for path, digest := range buildcache.SharedInputs(ctx.schemasRoot, ctx.naming) {
		if digest != planned[path] || digest != ctx.trees.shared[path] {
			edited = append(edited, path)
		}
	}
	slices.Sort(edited)
	return slices.Compact(edited)
}
