// Package topology produces a deterministic, versioned JSON summary of a
// Superschematic repository's stacks, environments, task files, exported
// services, and pinned cross-repository imports (ci/stacks.json).
//
// A forge or control plane reads the committed topology document directly from
// Git without invoking the compiler or executing untrusted repository code.
package topology

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/imports"
	ir "github.com/parable-work/superschematic/ir"
)

// Version is the supported topology manifest format version.
const Version = 1

// DefaultFileName is the conventional filename for a committed topology file.
const DefaultFileName = "stacks.json"

// Document is the versioned repository topology manifest.
type Document struct {
	Version     int            `json:"version"`
	SchemasRoot string         `json:"schemasRoot,omitempty"`
	NpmScope    string         `json:"npmScope,omitempty"`
	Tasks       []TaskFile     `json:"tasks,omitempty"`
	Exports     []ExportedItem `json:"exports,omitempty"`
	Imports     []ImportPin    `json:"imports,omitempty"`
	Stacks      []StackSummary `json:"stacks,omitempty"`
}

// TaskFile identifies one Tasks service and its committed task file path.
type TaskFile struct {
	Service string `json:"service"`
	Install string `json:"install,omitempty"`
}

// ExportedItem identifies one reusable service or task section owned by this
// repository that can be exported in a Schema Bundle.
type ExportedItem struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}

// ImportPin records one [imports.<alias>] dependency and its resolved lock
// provenance.
type ImportPin struct {
	Alias         string `json:"alias"`
	Kind          string `json:"kind"`
	Source        string `json:"source"`
	Repo          string `json:"repo,omitempty"`
	Tag           string `json:"tag,omitempty"`
	Rev           string `json:"rev,omitempty"`
	Schemas       string `json:"schemas,omitempty"`
	Digest        string `json:"digest,omitempty"`
	ContentSHA256 string `json:"contentSha256,omitempty"`
}

// ServiceRef identifies a local or imported service referenced by a stack.
type ServiceRef struct {
	Name   string `json:"name"`
	Kind   string `json:"kind,omitempty"`
	Import string `json:"import,omitempty"`
}

// DeployableRef identifies a deployable exposed by a stack.
type DeployableRef struct {
	Name string `json:"name"`
	Kind string `json:"kind,omitempty"`
}

// ExternalStackUse describes one cross-stack binding declared in an
// environment's `uses` map.
type ExternalStackUse struct {
	Alias       string       `json:"alias"`
	Stack       string       `json:"stack,omitempty"`
	Environment string       `json:"environment,omitempty"`
	Services    []ServiceRef `json:"services,omitempty"`
	URL         string       `json:"url,omitempty"`
}

// EnvironmentSummary describes one environment declared on a Stack service
// after resolving `extends` inheritance for target, domain, parameters, and
// external stack bindings.
type EnvironmentSummary struct {
	Name       string             `json:"name"`
	Extends    string             `json:"extends,omitempty"`
	Target     string             `json:"target,omitempty"`
	Local      bool               `json:"local,omitempty"`
	Parameters []string           `json:"parameters,omitempty"`
	Domain     string             `json:"domain,omitempty"`
	Uses       []ExternalStackUse `json:"uses,omitempty"`
	Imports    []string           `json:"imports,omitempty"`
}

// StackSummary describes one SchemaKind.Stack service in the repository.
type StackSummary struct {
	Name         string               `json:"name"`
	Deploy       []ServiceRef         `json:"deploy,omitempty"`
	Expose       []DeployableRef      `json:"expose,omitempty"`
	Imports      []string             `json:"imports,omitempty"`
	Environments []EnvironmentSummary `json:"environments,omitempty"`
}

// Input holds the discovered repository metadata consumed by Build.
type Input struct {
	SchemasRoot     string
	Naming          naming.Naming
	LockFile        *imports.LockFile
	ResolvedImports map[string]*imports.ResolvedImport
	Tasks           []TaskFile
	Exports         []ExportedItem
	Stacks          []*ir.Stack
}

// Build constructs a deterministic, sorted Document from discovered repository
// metadata.
func Build(in Input) (*Document, error) {
	doc := &Document{
		Version:     Version,
		SchemasRoot: in.SchemasRoot,
		NpmScope:    in.Naming.NpmScope,
	}

	if len(in.Tasks) > 0 {
		doc.Tasks = slices.Clone(in.Tasks)
		slices.SortFunc(doc.Tasks, func(a, b TaskFile) int {
			if a.Service < b.Service {
				return -1
			}
			if a.Service > b.Service {
				return 1
			}
			if a.Install < b.Install {
				return -1
			}
			if a.Install > b.Install {
				return 1
			}
			return 0
		})
	}

	if len(in.Exports) > 0 {
		doc.Exports = slices.Clone(in.Exports)
		slices.SortFunc(doc.Exports, func(a, b ExportedItem) int {
			if a.Name < b.Name {
				return -1
			}
			if a.Name > b.Name {
				return 1
			}
			if a.Kind < b.Kind {
				return -1
			}
			if a.Kind > b.Kind {
				return 1
			}
			return 0
		})
	}

	doc.Imports = buildImports(in.Naming.Imports, in.LockFile, in.ResolvedImports)

	stacks := slices.Clone(in.Stacks)
	slices.SortFunc(stacks, func(a, b *ir.Stack) int {
		an, bn := "", ""
		if a != nil {
			an = a.Name
		}
		if b != nil {
			bn = b.Name
		}
		if an < bn {
			return -1
		}
		if an > bn {
			return 1
		}
		return 0
	})

	for _, st := range stacks {
		if st == nil {
			continue
		}
		summary, err := buildStackSummary(st)
		if err != nil {
			return nil, fmt.Errorf("stack %s: %w", st.Name, err)
		}
		doc.Stacks = append(doc.Stacks, summary)
	}

	return doc, nil
}

func buildImports(
	configured map[string]naming.ImportConfig,
	lockFile *imports.LockFile,
	resolved map[string]*imports.ResolvedImport,
) []ImportPin {
	aliases := map[string]struct{}{}
	for alias := range configured {
		aliases[alias] = struct{}{}
	}
	if lockFile != nil {
		for alias := range lockFile.Imports {
			aliases[alias] = struct{}{}
		}
	}
	for alias := range resolved {
		aliases[alias] = struct{}{}
	}
	if len(aliases) == 0 {
		return nil
	}

	out := make([]ImportPin, 0, len(aliases))
	for _, alias := range slices.Sorted(maps.Keys(aliases)) {
		pin := ImportPin{Alias: alias}
		if cfg, ok := configured[alias]; ok {
			switch {
			case cfg.OCI != "":
				pin.Kind = "oci"
				pin.Source = cfg.OCI
				pin.Tag = cfg.Tag
			case cfg.Git != "":
				pin.Kind = "git"
				pin.Source = cfg.Git
				pin.Rev = cfg.Rev
				pin.Schemas = cfg.Schemas
			case cfg.Path != "":
				pin.Kind = "path"
				pin.Source = cfg.Path
				pin.Schemas = cfg.Schemas
			}
		}
		if lockFile != nil {
			if le, ok := lockFile.Imports[alias]; ok {
				if le.Kind != "" {
					pin.Kind = le.Kind
				}
				if le.Source != "" {
					pin.Source = le.Source
				}
				if le.Tag != "" {
					pin.Tag = le.Tag
				}
				if le.Rev != "" {
					pin.Rev = le.Rev
				}
				if le.Schemas != "" {
					pin.Schemas = le.Schemas
				}
				if le.Digest != "" {
					pin.Digest = le.Digest
				}
				if le.ContentSHA256 != "" {
					pin.ContentSHA256 = le.ContentSHA256
				}
			}
		}
		if res := resolved[alias]; res != nil {
			if res.Lock.Kind != "" {
				pin.Kind = res.Lock.Kind
			}
			if res.Lock.Source != "" {
				pin.Source = res.Lock.Source
			}
			if res.Lock.Tag != "" {
				pin.Tag = res.Lock.Tag
			}
			if res.Lock.Rev != "" {
				pin.Rev = res.Lock.Rev
			}
			if res.Lock.Schemas != "" {
				pin.Schemas = res.Lock.Schemas
			}
			if res.Lock.Digest != "" {
				pin.Digest = res.Lock.Digest
			}
			if res.Lock.ContentSHA256 != "" {
				pin.ContentSHA256 = res.Lock.ContentSHA256
			}
			if res.Bundle != nil {
				if res.Bundle.Source.Repo != "" {
					pin.Repo = res.Bundle.Source.Repo
				}
				if pin.Tag == "" && res.Bundle.Source.Tag != "" {
					pin.Tag = res.Bundle.Source.Tag
				}
				if pin.Rev == "" && res.Bundle.Source.Rev != "" {
					pin.Rev = res.Bundle.Source.Rev
				}
			}
		}
		out = append(out, pin)
	}
	return out
}

func buildStackSummary(st *ir.Stack) (StackSummary, error) {
	summary := StackSummary{Name: st.Name}

	stackImportSet := map[string]struct{}{}
	deployImportSet := map[string]struct{}{}

	for _, ref := range st.Deploy {
		summary.Deploy = append(summary.Deploy, ServiceRef{
			Name:   ref.Name,
			Kind:   string(ref.Kind),
			Import: ref.Import,
		})
		if ref.Import != "" {
			stackImportSet[ref.Import] = struct{}{}
			deployImportSet[ref.Import] = struct{}{}
		}
	}
	slices.SortFunc(summary.Deploy, compareServiceRef)

	for _, ref := range st.Expose {
		var name, kind string
		if ref.Service != nil {
			name = ref.Service.Name
			kind = string(ref.Service.Kind)
		}
		if ref.Deployable != "" {
			name = ref.Deployable
		}
		if ref.App != "" {
			name = ref.App
			kind = string(ir.DeployableApp)
		}
		summary.Expose = append(summary.Expose, DeployableRef{
			Name: name,
			Kind: kind,
		})
	}
	slices.SortFunc(summary.Expose, func(a, b DeployableRef) int {
		if a.Name < b.Name {
			return -1
		}
		if a.Name > b.Name {
			return 1
		}
		if a.Kind < b.Kind {
			return -1
		}
		if a.Kind > b.Kind {
			return 1
		}
		return 0
	})

	envByName := make(map[string]*ir.Environment, len(st.Environments))
	for _, env := range st.Environments {
		if env != nil {
			envByName[env.Name] = env
		}
	}

	for _, env := range st.Environments {
		if env == nil {
			continue
		}
		es, envImports, err := buildEnvironmentSummary(env, envByName, deployImportSet)
		if err != nil {
			return StackSummary{}, err
		}
		for _, imp := range envImports {
			stackImportSet[imp] = struct{}{}
		}
		summary.Environments = append(summary.Environments, es)
	}

	if len(stackImportSet) > 0 {
		summary.Imports = slices.Sorted(maps.Keys(stackImportSet))
	}

	return summary, nil
}

func buildEnvironmentSummary(
	env *ir.Environment,
	all map[string]*ir.Environment,
	deployImports map[string]struct{},
) (EnvironmentSummary, []string, error) {
	chain, err := inheritanceChain(env, all)
	if err != nil {
		return EnvironmentSummary{}, nil, err
	}

	var (
		target     string
		domain     string
		parameters []string
		mergedUses = map[string]*ir.StackUse{}
	)
	for _, step := range chain {
		if step.Target != "" {
			target = step.Target
		}
		if step.Domain != "" {
			domain = step.Domain
		}
		if len(step.Parameters) > 0 {
			parameters = slices.Clone(step.Parameters)
		}
		for _, alias := range slices.Sorted(maps.Keys(step.Uses)) {
			if use := step.Uses[alias]; use != nil {
				mergedUses[alias] = use
			}
		}
	}

	envImportSet := maps.Clone(deployImports)
	if envImportSet == nil {
		envImportSet = map[string]struct{}{}
	}

	var uses []ExternalStackUse
	for _, alias := range slices.Sorted(maps.Keys(mergedUses)) {
		u := mergedUses[alias]
		ext := ExternalStackUse{
			Alias:       alias,
			Stack:       u.Stack,
			Environment: u.Environment,
			URL:         u.URL,
		}
		for _, ref := range u.Services {
			ext.Services = append(ext.Services, ServiceRef{
				Name:   ref.Name,
				Kind:   string(ref.Kind),
				Import: ref.Import,
			})
			if ref.Import != "" {
				envImportSet[ref.Import] = struct{}{}
			}
		}
		slices.SortFunc(ext.Services, compareServiceRef)
		uses = append(uses, ext)
	}

	var envImports []string
	if len(envImportSet) > 0 {
		envImports = slices.Sorted(maps.Keys(envImportSet))
	}

	return EnvironmentSummary{
		Name:       env.Name,
		Extends:    env.Extends,
		Target:     target,
		Local:      target == "local",
		Parameters: parameters,
		Domain:     domain,
		Uses:       uses,
		Imports:    envImports,
	}, envImports, nil
}

// inheritanceChain returns environments from root ancestor down to env.
func inheritanceChain(env *ir.Environment, all map[string]*ir.Environment) ([]*ir.Environment, error) {
	var rev []*ir.Environment
	seen := map[string]bool{}
	cur := env
	for cur != nil {
		if seen[cur.Name] {
			return nil, fmt.Errorf("environment %s has an extends cycle", env.Name)
		}
		seen[cur.Name] = true
		rev = append(rev, cur)
		if cur.Extends == "" {
			break
		}
		parent, ok := all[cur.Extends]
		if !ok {
			return nil, fmt.Errorf("environment %s extends unknown environment %s", cur.Name, cur.Extends)
		}
		cur = parent
	}
	slices.Reverse(rev)
	return rev, nil
}

func compareServiceRef(a, b ServiceRef) int {
	if a.Import < b.Import {
		return -1
	}
	if a.Import > b.Import {
		return 1
	}
	if a.Name < b.Name {
		return -1
	}
	if a.Name > b.Name {
		return 1
	}
	if a.Kind < b.Kind {
		return -1
	}
	if a.Kind > b.Kind {
		return 1
	}
	return 0
}

// Marshal renders doc as deterministic, indented JSON with a trailing newline.
func Marshal(doc *Document) ([]byte, error) {
	if doc == nil {
		return nil, errors.New("topology document is nil")
	}
	if doc.Version == 0 {
		doc.Version = Version
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal topology: %w", err)
	}
	return append(data, '\n'), nil
}

// Unmarshal parses a topology JSON document and checks its version.
func Unmarshal(data []byte) (*Document, error) {
	var doc Document
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse topology: %w", err)
	}
	if doc.Version != Version {
		return nil, fmt.Errorf("topology version %d is not supported (want %d)", doc.Version, Version)
	}
	return &doc, nil
}
