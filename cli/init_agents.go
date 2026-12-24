package cli

import (
	"fmt"
	"path/filepath"
	"strings"
)

// `init --agents` writes what a coding agent reads first in a project
// (AGENTS.md, and a Claude Code skill that points at the same place). Both
// name the skills of the checkout the project builds against and the
// commands that print the catalogs, and copy neither, so what an agent
// reads is as old as the toolchain and no older.

// The files --agents writes, relative to the schemas root's parent.
const (
	initAgentsFile      = "AGENTS.md"
	initClaudeSkillFile = ".claude/skills/superschematic/SKILL.md"
)

// agentSkills are the skills of a checkout, under agent/skills, and when an
// agent reads each. A test holds the list to the directory.
var agentSkills = []struct{ name, when string }{
	{"superschematic", "Before changing a schema, a table, a route, a permission or a stack."},
	{"superschematic-implement", "Before writing a handler, a job or a worker."},
	{"superschematic-frontend", "Before writing a page or a client that calls the API."},
	{"superschematic-audit", "Before opening a pull request."},
}

// initAgentFiles are the files --agents writes, by path under repoRoot.
func initAgentFiles(v *initValues, repoRoot, schemasRoot string) (map[string][]byte, error) {
	checkout, err := filepath.Rel(repoRoot, v.checkout)
	if err != nil {
		return nil, err
	}
	schemas, err := filepath.Rel(repoRoot, schemasRoot)
	if err != nil {
		return nil, err
	}
	skills := filepath.ToSlash(filepath.Join(checkout, "agent", "skills"))
	services := filepath.ToSlash(filepath.Join(schemas, initServicesDir))

	var list strings.Builder
	for _, s := range agentSkills {
		fmt.Fprintf(&list, "- %s Read `%s/%s/SKILL.md`.\n", s.when, skills, s.name)
	}
	body := fmt.Sprintf(`This project is built with superschematic: the schemas under
%[1]s declare its tables, routes, permissions and clients, and the
compiler generates the code for them.

## Read first

%[2]s
Those skills belong to the superschematic checkout this project builds
against, so they match its compiler.

## Ask the binary

`+"```sh"+`
superschematic catalog capabilities            # what a need is declared with, and what is generated
superschematic catalog decorators              # every decorator, with its declaration
superschematic catalog scalars                 # every scalar and what it checks
superschematic catalog behaviors               # every behavior, its config and its operations
superschematic catalog runtime --language typescript   # what a handler calls (or go, rust)
`+"```"+`

## Before a change is done

`+"```sh"+`
superschematic check --strict %[1]s
superschematic build-all %[1]s
superschematic audit code %[1]s
`+"```"+`

Never edit %[3]s: the build writes it.
`, services, list.String(), filepath.ToSlash(filepath.Join(schemas, "dist"))+"/")

	return map[string][]byte{
		initAgentsFile: []byte("# Working in this repository\n\n" + body),
		initClaudeSkillFile: []byte(`---
name: superschematic
description: How this project's schemas, handlers, pages and deploys are written with superschematic. Use before changing a schema, a table, a route, a permission, a handler, a page that calls the API, or a stack, and before opening a pull request.
---

` + body),
	}, nil
}
