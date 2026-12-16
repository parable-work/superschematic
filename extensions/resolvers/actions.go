package resolvers

import (
	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Keep working directories as separate arguments. Unit paths come from the
// commit and must never become shell source. Tool versions come from the
// family's pinned image or toolchain.
var goActions = map[string]registry.TaskAction{
	"test": {Run: []string{"go", "-C", "{unit.dir}", "test", "./..."}},
	"vet":  {Run: []string{"go", "-C", "{unit.dir}", "vet", "./..."}},
	"lint": {
		Run:        []string{"env", "-C", "{unit.dir}", "golangci-lint", "run", "--allow-parallel-runners", "./..."},
		InputPaths: []string{"**/.golangci.*"},
	},
	"build-commands": {
		Run:     []string{"go", "-C", "{unit.dir}", "build", "-trimpath", "-buildvcs=false", "-o", "bin/", "./cmd/..."},
		Outputs: []ir.TaskOutput{{Name: "bin", Paths: []string{"{unit.dir}/bin"}, KeyBy: ir.TaskOutputKeyByContent}},
	},
}

// The manifest selects the package even when its name differs from the
// normalized unit name. Cargo reads the lockfile from the workspace.
var rustActions = map[string]registry.TaskAction{
	"test": {Run: []string{"cargo", "test", "--locked", "--manifest-path", "{unit.file}", "--all-targets"}},
	"nextest": {
		Run:        []string{"cargo", "nextest", "run", "--locked", "--manifest-path", "{unit.file}", "--all-targets", "--no-tests=pass"},
		InputPaths: []string{"**/.config/nextest.toml"},
	},
}

var jsActions = map[string]registry.TaskAction{
	"test":      {Run: []string{"bun", "run", "--cwd", "{unit.dir}", "test"}},
	"build":     {Run: []string{"bun", "run", "--cwd", "{unit.dir}", "build"}},
	"typecheck": {Run: []string{"env", "-C", "{unit.dir}", "bun", "x", "--no-install", "tsc", "--noEmit"}},
	"vitest": {
		Run:        []string{"env", "-C", "{unit.dir}", "bun", "x", "--no-install", "vitest", "run"},
		InputPaths: []string{"**/vite.config.*", "**/vitest.config.*", "**/vitest.workspace.*"},
	},
}
