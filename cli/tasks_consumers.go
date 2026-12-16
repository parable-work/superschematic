package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"slices"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/tasksgen"
	inttasks "github.com/parable-work/superschematic/internal/tasks"
	"github.com/parable-work/superschematic/internal/tasks/impact"
)

type consumersReport struct {
	Version int                 `json:"version"`
	Changed []string            `json:"changed"`
	Impact  *impact.Report      `json:"impact,omitempty"`
	Base    *inttasks.Consumers `json:"base"`
	Head    *inttasks.Consumers `json:"head"`
}

func newTasksConsumersCmd(a *app) *cobra.Command {
	var repoDir, file, root, reportPath string
	var changed []string
	cmd := &cobra.Command{
		Use:   "consumers <base> <head>",
		Short: "Trace generated changes through both revisions to source files and tasks",
		Long: `Read the tracked build-all graph and resolve task inputs at both commits.
Pass the repository paths of generated files that changed, an API report
from tasks impact or both. The report shows evidence and gaps. It never
permits skipping work.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := tasksgen.CheckInstall(file); err != nil {
				return fmt.Errorf("tasks consumers: --file must name a task file from the repository root")
			}
			if root == "" {
				return fmt.Errorf("tasks consumers: --root must name a schema root")
			}
			if len(changed) == 0 && reportPath == "" {
				return fmt.Errorf("tasks consumers: supply --changed or --impact")
			}
			slices.Sort(changed)
			report := consumersReport{Version: 1, Changed: append([]string{}, slices.Compact(changed)...)}
			if reportPath != "" {
				diff, err := readOperations(reportPath)
				if err != nil {
					return fmt.Errorf("tasks consumers: --impact: %w", err)
				}
				report.Impact = diff
			}
			reg, err := a.resolveRegistry(naming.Default())
			if err != nil {
				return err
			}
			repo, err := inttasks.OpenRepository(repoDir)
			if err != nil {
				return err
			}
			defer func() { _ = repo.Close() }()
			repo.CacheBlobs()
			trace := func(ref string) (*inttasks.Consumers, error) {
				in := inttasks.PlanInput{Registry: reg, Format: repo.Format()}
				var err error
				if in.Commit, err = repo.Commit(ref); err != nil {
					return nil, err
				}
				if in.File, err = readTaskFile(repo, in.Commit, file); err != nil {
					return nil, err
				}
				if in.Tree, err = repo.Tree(in.Commit); err != nil {
					return nil, err
				}
				return inttasks.TraceConsumers(in, root, report.Changed, report.Impact)
			}
			if report.Base, err = trace(args[0]); err != nil {
				return fmt.Errorf("tasks consumers: base: %w", err)
			}
			if report.Head, err = trace(args[1]); err != nil {
				return fmt.Errorf("tasks consumers: head: %w", err)
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&repoDir, "repo", ".", "a directory of the repository")
	flags.StringVar(&file, "file", "", "path of the tracked task file, such as ci/tasks.json")
	flags.StringVar(&root, "root", "", "path of the schema root with a tracked [deps] copy")
	flags.StringArrayVar(&changed, "changed", nil, "path of a changed generated file from the repository root (repeatable)")
	flags.StringVar(&reportPath, "impact", "", "JSON report from tasks impact")
	return cmd
}

func readOperations(file string) (*impact.Report, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var r impact.Report
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return nil, err
	}
	if !json.Valid(data) || r.Version != 1 || r.Service == "" || r.Operations == nil || r.Unknowns == nil {
		return nil, fmt.Errorf("%s: expected a version 1 tasks impact report", file)
	}
	for _, op := range r.Operations {
		if op.Set == "" || op.Name == "" || len(op.Changes) == 0 {
			return nil, fmt.Errorf("%s: invalid operation in tasks impact report", file)
		}
	}
	return &r, nil
}
