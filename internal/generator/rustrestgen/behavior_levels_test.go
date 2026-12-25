package rustrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// audienceLevelsFixture is fixture-audience-levels-api, whose
// DocumentActions are @behaviorOperations(Document) over
// fixture-audience-levels-db, whose Document's @audience lists levels
// (#1324) and inherits its folder's.
var audienceLevelsFixture = behaviorFixture{api: "fixture-audience-levels-api", db: "fixture-audience-levels-db"}

// TestTheBehaviorOperationsOfATableWithLevelsAskTheirLevel: the crate of an
// API that serves the behavior operations of a table whose @audience lists
// levels (#1324) holds each to the level the layout gives it, and a
// proposal of Revisions to what an update of its fields asks, in source
// rustfmt leaves as it is on either database. One over a table with no
// levels, whose Revisions could move no row, asks whether an operation
// writes.
func TestTheBehaviorOperationsOfATableWithLevelsAskTheirLevel(t *testing.T) {
	_, db, reg := audienceLevelsFixture.load(t)
	if !audienceLevelsFixture.generate(t, db).BehaviorLevels() {
		t.Fatal("the behavior operations of fixture-audience-levels-db's Document ask no level")
	}
	_, plainDB, _ := audienceBehaviorsFixture.load(t)
	if audienceBehaviorsFixture.generate(t, plainDB).BehaviorLevels() {
		t.Error("the behavior operations of fixture-audience-behaviors-db's tables, whose audiences list no levels, ask one")
	}
	// A table with no levels that inherits its audience, and has changes
	// proposed to it, holds a proposal to the parent it names.
	document := db.Types["Document"]
	audience := *document.Audience
	audience.Levels, audience.SharePermission, audience.OperationLevels = nil, "", nil
	for _, tc := range []struct {
		name     string
		audience ir.AudienceDef
		want     bool
	}{
		{"inherits", audience, true},
		{"stands alone", func() ir.AudienceDef { a := audience; a.InheritFrom = ""; return a }(), false},
	} {
		output := audienceLevelsFixture.generate(t, db)
		held := document.Audience
		document.Audience = &tc.audience
		if got := output.BehaviorLevels(); got != tc.want {
			t.Errorf("a table with no levels that %s: BehaviorLevels() = %v, want %v", tc.name, got, tc.want)
		}
		document.Audience = held
	}

	deps := behaviorDeps(behaviorLayout(t, db, reg))
	deps.Database = audienceLevelsFixture.db
	deps.DatabaseTypesCrate = "schemas-fixture-audience-levels-db-types"
	deps.DatabaseTypesPath = "../../types/rust/" + audienceLevelsFixture.db
	deps.Buckets = []DepsBucket{rowFeaturesBucket}
	rustfmt, fmtErr := exec.LookPath("rustfmt")
	for _, sqlite := range []bool{false, true} {
		for _, hasTenancy := range []bool{false, true} {
			out := audienceLevelsFixture.generate(t, db)
			out.HasTenancy = hasTenancy
			dialect := deps
			dialect.SQLite = sqlite
			if err := out.SetDeps(dialect); err != nil {
				t.Fatalf("set deps (sqlite=%v, tenancy=%v): %v", sqlite, hasTenancy, err)
			}
			dir := t.TempDir()
			if err := WriteAPI(out, dir); err != nil {
				t.Fatalf("write api (sqlite=%v, tenancy=%v): %v", sqlite, hasTenancy, err)
			}
			path := filepath.Join(dir, "src", "behaviors.rs")
			source, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"orm::AudienceNeed::of_operation(", "proposed(", "require_change(", "fn sharer("} {
				if !strings.Contains(string(source), want) {
					t.Errorf("src/behaviors.rs (sqlite=%v, tenancy=%v) has no %s", sqlite, hasTenancy, want)
				}
			}
			if fmtErr != nil {
				continue
			}
			if diff, err := exec.Command(rustfmt, "--edition", "2021", "--check", path).CombinedOutput(); err != nil {
				t.Errorf("rustfmt lays out src/behaviors.rs otherwise (sqlite=%v, tenancy=%v): %v\n%s", sqlite, hasTenancy, err, diff)
			}
		}
	}
}
