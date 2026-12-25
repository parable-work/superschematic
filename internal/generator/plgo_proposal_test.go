package generator

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestPlGoMembersProposal holds a proposal of a change (Revisions) that
// names the members' id in a list or as the owner to the refusal an update
// gets (#1360), before it is stored for somebody to approve.
func TestPlGoMembersProposal(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated ORM's proposals in -short mode")
	}
	const service = "fixture-audience-levels-db"
	schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Outputs["sql"] = map[string]any{"dialects": []any{"postgres", "sqlite"}}
	for _, table := range schema.Types {
		if table.Audience != nil && len(table.Audience.Levels) > 0 {
			audience := *table.Audience
			audience.Public = true
			table.Audience = &audience
		}
	}
	root := testpaths.TempDir(t)
	if _, err := Run(schema, cfg, Options{
		OutputRoot:     root,
		Paths:          testpaths.Local(t),
		Naming:         naming.Default(),
		Clock:          codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		LoadDependency: func(name string) (*ir.Schema, error) { return nil, fmt.Errorf("no fixture %s", name) },
	}); err != nil {
		t.Fatal(err)
	}
	dir := ORMDir(root, service)
	if err := os.WriteFile(filepath.Join(dir, "plgo_proposal_test.go"), []byte(plGoProposalTest), 0o644); err != nil {
		t.Fatal(err)
	}
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	for _, args := range [][]string{{"mod", "tidy"}, {"vet", "."}, {"test", "-count=1", "-run", "^TestMembersProposal$", "."}} {
		batchOpSDKCommand(t, dir, env, "go", args...)
	}
}

const plGoProposalTest = `package orm

import (
	"errors"
	"testing"

	"github.com/parable-work/superschematic/runtime/schema/go/share"
)

func TestMembersProposal(t *testing.T) {
	const somebody = "20000000-0000-4000-8000-000000000001"
	for _, member := range []string{"audienceEdit", "audienceNamed", "audienceComment"} {
		for id, refused := range map[string]bool{somebody: false, share.MembersPrincipal: true} {
			_, _, err := documentProposal(map[string]any{"patch": map[string]any{member: []string{somebody, id}}})
			named := (*MembersNamedError)(nil)
			if errors.As(err, &named) != refused || !refused && err != nil || refused && named.Member != member {
				t.Errorf("a proposal of %s %s: %v", member, id, err)
			}
		}
	}
}
`
