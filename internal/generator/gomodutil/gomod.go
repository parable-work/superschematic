// Package gomodutil reads and rebases Go module replacements shared by the
// SDK and server generators.
package gomodutil

import (
	"os"

	"golang.org/x/mod/modfile"

	"github.com/parable-work/superschematic/internal/generator/naming"
)

// Replacements reads every replace directive in file, in source order.
// Scaffolds check all replacements, while SDKs copy only local targets.
func Replacements(file string) ([]*modfile.Replace, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	mod, err := modfile.Parse(file, data, nil)
	if err != nil {
		return nil, err
	}
	return mod.Replace, nil
}

// ReplacePath makes target relative to moduleDir and keeps a leading ./
// when needed to distinguish a directory from a module path in go.mod.
func ReplacePath(moduleDir, target string) (string, error) {
	rel, err := naming.RelPath(moduleDir, target)
	if err != nil {
		return "", err
	}
	if rel != "" && !modfile.IsDirectoryPath(rel) {
		rel = "./" + rel
	}
	return rel, nil
}
