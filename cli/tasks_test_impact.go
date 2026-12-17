package cli

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/generator/naming"
	inttasks "github.com/parable-work/superschematic/internal/tasks"
)

func newTasksTestImpactCmd(a *app) *cobra.Command {
	var scope inttasks.TestScope
	var dir, inventory string
	cmd := &cobra.Command{
		Use:   "test-impact <base> <head> --kind vitest|go|rust",
		Short: "Trace changes to test candidates and preview their shards",
		Long: `Compare two Git trees and report candidate test files, Go packages or
Rust crates as JSON. Unknown inputs keep the whole suite. This advisory
report never runs tests or changes the plan. Never use it to skip checks.`,
		Example: "  superschematic tasks test-impact HEAD^ HEAD --kind vitest --dir web --shards 4",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			reg, err := a.resolveRegistry(naming.Default())
			if err != nil {
				return err
			}
			repo, err := inttasks.OpenRepository(dir)
			if err != nil {
				return err
			}
			defer func() { _ = repo.Close() }()
			repo.CacheBlobs()
			base, err := repo.Commit(args[0])
			if err != nil {
				return err
			}
			head, err := repo.Commit(args[1])
			if err != nil {
				return err
			}
			before, err := repo.Tree(base)
			if err != nil {
				return err
			}
			after, err := repo.Tree(head)
			if err != nil {
				return err
			}
			if inventory != "" {
				data, err := os.ReadFile(inventory)
				if err != nil {
					return err
				}
				if err := json.Unmarshal(data, &scope.Tests); err != nil || scope.Tests == nil {
					return fmt.Errorf("--tests needs a JSON array of test paths")
				}
			}
			scope.Format = repo.Format()
			report, err := inttasks.CompareTests(before, after, reg, scope)
			if err != nil {
				return fmt.Errorf("tasks test-impact: %w", err)
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
		},
	}
	cmd.Flags().StringVar(&dir, "repo", ".", "repository to compare")
	cmd.Flags().StringVar(&scope.Kind, "kind", "", "vitest, go or rust")
	cmd.Flags().StringVar(&scope.Dir, "dir", ".", "test root, Go module or Cargo workspace relative to the repository")
	cmd.Flags().StringArrayVar(&scope.Inputs, "input", nil, "additional source path relative to the repository (repeatable)")
	cmd.Flags().StringVar(&inventory, "tests", "", "local JSON array of repository-relative Vitest files at head")
	cmd.Flags().StringVar(&scope.File, "file", "", "committed task file for --task")
	cmd.Flags().StringVar(&scope.Task, "task", "", "scope a Vitest inventory to a hermetic JS task and its producers")
	cmd.Flags().StringVar(&scope.SuiteDir, "suite-dir", "", "project a scoped Vitest comparison onto one repository-relative test directory")
	cmd.Flags().IntVar(&scope.Shards, "shards", 1, "maximum number of nonempty shards")
	cmd.Flags().StringVar(&scope.Weights, "weights", "", "committed JSON file mapping paths relative to --dir to integer costs")
	return cmd
}
