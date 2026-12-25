package cli

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/fsutil"
	"github.com/parable-work/superschematic/internal/generator/tasksgen"
	"github.com/parable-work/superschematic/internal/imports"
	"github.com/parable-work/superschematic/internal/topology"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

func init() {
	registerStackCommands(newStackTopologyCmd)
}

type stackTopologyFlags struct {
	out        string
	check      bool
	namingPath string
}

func newStackTopologyCmd(a *app) *cobra.Command {
	flags := &stackTopologyFlags{}
	cmd := &cobra.Command{
		Use:   "topology [services-root]",
		Short: "Emit a deterministic repository topology manifest (stacks, environments, tasks, imports, and exports)",
		Long: `topology inspects a schema services root and renders a deterministic JSON
manifest describing every Stack service, its declared environments (with
extends inheritance resolved), cross-stack bindings, Tasks services, reusable
exported services, and pinned [imports.*] entries from superschematic.lock.

A forge or control plane reads the committed file (for example ci/stacks.json)
directly from Git without invoking the compiler or executing repository code.

With --out <path>, writes the file atomically. With --check (requires --out),
writes nothing and fails when the committed file is missing or differs from
what the schemas produce.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			servicesRoot := ""
			if len(args) == 1 {
				servicesRoot = args[0]
			}
			return runStackTopology(cmd, a, flags, servicesRoot)
		},
	}
	cmd.Flags().StringVar(&flags.out, "out", "", "write the topology JSON to this path (for example ci/stacks.json)")
	cmd.Flags().BoolVar(&flags.check, "check", false, "write nothing; fail when --out is missing or differs from the rendered topology")
	addNamingFlag(cmd, &flags.namingPath, "(default <services-root>/../superschematic.toml)")
	return cmd
}

func runStackTopology(cmd *cobra.Command, a *app, flags *stackTopologyFlags, servicesRootArg string) error {
	if flags.check && flags.out == "" {
		return errors.New("--check requires --out <path>")
	}
	if servicesRootArg == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("reading working directory: %w", err)
		}
		servicesRootArg = defaultServicesRoot(cwd)
	}
	servicesRoot, err := filepath.Abs(servicesRootArg)
	if err != nil {
		return fmt.Errorf("resolving services root: %w", err)
	}
	if info, err := os.Stat(servicesRoot); err != nil || !info.IsDir() {
		return fmt.Errorf("services root not found: %s", servicesRoot)
	}
	schemasRoot := filepath.Dir(servicesRoot)

	var discoveredDirs []string
	if entries, readErr := os.ReadDir(servicesRoot); readErr == nil {
		for _, e := range entries {
			if e.IsDir() {
				discoveredDirs = append(discoveredDirs, filepath.Join(servicesRoot, e.Name()))
			}
		}
	}

	activeNaming, reg, resolvedImports, err := a.openNamingForServices(cmd.Context(), flags.namingPath, schemasRoot, discoveredDirs)
	if err != nil {
		return err
	}

	lockFile, err := imports.ReadLockFile(schemasRoot)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	version, err := openSchemaVersion(servicesRoot, activeNaming, reg)
	if err != nil {
		return err
	}
	defer version.close()

	var (
		taskFiles []topology.TaskFile
		exports   []topology.ExportedItem
		stacks    []*ir.Stack
	)

	for _, svc := range version.services {
		switch svc.Config.Kind {
		case ir.SchemaKindStack:
			schema, _, err := version.load(svc.Name)
			if err != nil {
				return fmt.Errorf("load stack %s: %w", svc.Name, err)
			}
			st := ir.StackOf(schema)
			if st == nil {
				return fmt.Errorf("stack %s declares no @stack class", svc.Name)
			}
			stacks = append(stacks, st)
		case ir.SchemaKindTasks:
			install := ""
			if outputs, err := registry.ParseOutputs(svc.Config.Outputs, reg); err == nil {
				var opts tasksgen.Options
				if err := registry.DecodeOutput(outputs, tasksgen.Name, &opts); err == nil {
					install = opts.Install
				}
			}
			taskFiles = append(taskFiles, topology.TaskFile{
				Service: svc.Name,
				Install: install,
			})
		case ir.SchemaKindDB, ir.SchemaKindAPI, ir.SchemaKindGeneral, ir.SchemaKindSite, ir.SchemaKindBucket, ir.SchemaKindMemoryStore:
			exports = append(exports, topology.ExportedItem{
				Name: svc.Name,
				Kind: string(svc.Config.Kind),
			})
		}
	}

	// Include repository-owned [tasks.sections.*] (those not imported via `from`).
	for _, secName := range slices.Sorted(maps.Keys(activeNaming.Tasks.Sections)) {
		sec := activeNaming.Tasks.Sections[secName]
		if sec.From == "" {
			exports = append(exports, topology.ExportedItem{
				Name: secName,
				Kind: "TaskSection",
			})
		}
	}

	repoRoot := filepath.Dir(schemasRoot)
	if gitRoot, err := tasksgen.GitRoot(servicesRoot); err == nil && gitRoot != "" {
		repoRoot = gitRoot
	}
	schemasRel := filepath.Base(schemasRoot)
	if rel, err := filepath.Rel(repoRoot, schemasRoot); err == nil && rel != "" && !strings.HasPrefix(rel, "..") {
		schemasRel = filepath.ToSlash(rel)
	}

	doc, err := topology.Build(topology.Input{
		SchemasRoot:     schemasRel,
		Naming:          activeNaming,
		LockFile:        lockFile,
		ResolvedImports: resolvedImports,
		Tasks:           taskFiles,
		Exports:         exports,
		Stacks:          stacks,
	})
	if err != nil {
		return err
	}

	data, err := topology.Marshal(doc)
	if err != nil {
		return err
	}

	if flags.out == "" {
		_, err = cmd.OutOrStdout().Write(data)
		return err
	}

	if flags.check {
		existing, err := os.ReadFile(flags.out)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("topology file %s is missing; run `superschematic stack topology --out %s`", flags.out, flags.out)
			}
			return fmt.Errorf("read %s: %w", flags.out, err)
		}
		if !bytes.Equal(existing, data) {
			return fmt.Errorf("topology file %s is out of date (%s); run `superschematic stack topology --out %s`",
				flags.out, firstDiffLine(existing, data), flags.out)
		}
		return nil
	}

	if err := os.MkdirAll(filepath.Dir(flags.out), 0o755); err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(flags.out, data, 0o644)
}

func firstDiffLine(got, want []byte) string {
	gotLines := strings.Split(string(got), "\n")
	wantLines := strings.Split(string(want), "\n")
	limit := len(gotLines)
	if len(wantLines) > limit {
		limit = len(wantLines)
	}
	for i := 0; i < limit; i++ {
		var g, w string
		if i < len(gotLines) {
			g = gotLines[i]
		}
		if i < len(wantLines) {
			w = wantLines[i]
		}
		if g != w {
			return fmt.Sprintf("line %d differs: got %q, want %q", i+1, g, w)
		}
	}
	return "contents differ"
}
