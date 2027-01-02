package buildcache

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/buildplan"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
)

// The runtime provider packages an API's config lists (D159) sit outside
// its service's tree, by a directory or an npm name in node_modules
// (#608). The build reads each one's manifest (package.json, Cargo.toml,
// superschematic.json and go.mod: the provider it declares and the
// package, crate and module a server links), and the server links its
// code. So an API's hash covers each provider package's whole tree, its
// manifests and its sources, and the hash of a schema that references
// the API, a stack that deploys it, covers them too (sourcesDigest): a
// change to a provider's code rebuilds the APIs that list it and the
// stacks that deploy them.
//
// A provider listed by its directory digests as a service's tree does
// (TreeDigest): what a build writes and a tool keeps, its node_modules,
// dist and target among them, is no input. One listed by its npm name is
// an installed package, whose dist is often all of its code, so it
// digests everything but its own node_modules (installedSkipDirs), and so
// does one listed by its Go module path (D184), the module's tree as the
// go command resolved it, its version's in the module cache as a rule.

// installedSkipDirs are the directories an installed provider package's
// digest leaves out: the packages it installed itself, and a checkout's
// history.
var installedSkipDirs = map[string]bool{".git": true, "node_modules": true}

// providersDigest digests the tree of every runtime provider the
// service's config lists, by entry; "" for a service that lists none. A
// package that does not resolve digests as missing, so installing it
// changes the hash.
func providersDigest(service buildplan.Service) string {
	trees := providerTrees(service)
	if len(trees) == 0 {
		return ""
	}
	var b strings.Builder
	for _, tree := range trees {
		digest := "missing"
		if tree.dir != "" {
			digest = treeDigest(tree.dir, tree.skip)
		}
		_, _ = fmt.Fprintf(&b, "%s=%s\n", tree.entry, digest)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// providerTree is the directory of a runtime provider package, "" for one
// that does not resolve, and the directories under it that are no input.
type providerTree struct {
	entry, dir string
	skip       map[string]bool
}

// providerTrees lists the package of every runtime provider the service's
// config lists, in the order of its entry: a directory as a service's tree,
// an installed package as all but its node_modules and .git, and a link as
// the directory it names, as an install links a package.
func providerTrees(service buildplan.Service) []providerTree {
	if service.Config == nil {
		return nil
	}
	entries := append([]string(nil), service.Config.Providers...)
	sort.Strings(entries)
	trees := make([]providerTree, 0, len(entries))
	for _, entry := range entries {
		dir, err := schemaconfig.ResolveProvider(service.Dir, entry)
		if err != nil {
			trees = append(trees, providerTree{entry: entry})
			continue
		}
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			dir = real
		}
		skip := hashSkipDirs
		if schemaconfig.IsProviderPackageName(entry) || schemaconfig.IsProviderModulePath(entry) {
			skip = installedSkipDirs
		}
		trees = append(trees, providerTree{entry: entry, dir: dir, skip: skip})
	}
	return trees
}
