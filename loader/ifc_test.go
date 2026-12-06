package loader

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	ir "github.com/parable-work/superschematic/ir"
)

func TestLoadClassificationPolicyAndExternalEgress(t *testing.T) {
	root := t.TempDir()
	tsBase, err := filepath.Abs(filepath.Join("..", "internal", "loader", "tsreader", "testdata", "tsconfig.base.json"))
	if err != nil {
		t.Fatal(err)
	}

	dbDir := filepath.Join(root, "hr-db")
	if err := os.MkdirAll(filepath.Join(dbDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dbDir, "tsconfig.json"), []byte(`{
  "extends": "`+filepath.ToSlash(tsBase)+`",
  "include": ["src/**/*.ts"]
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dbDir, "schema.config.json"), []byte(`{
  "name": "hr-db",
  "kind": "DB",
  "outputs": { "sql": { "dialects": ["postgres", "sqlite"] } }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dbDir, "src", "hr.schema.ts"), []byte(`
import { Identity } from "superscalar";
import { AutoGenerate, agents, audience, classification, classificationPolicy, key, queue, versioned } from "@superschematic/db";

@classificationPolicy({
  name: "personnel",
  levels: ["none", "internal", "confidential"],
})
export abstract class PersonnelPolicy {}

@audience<CandidateNote>({ owner: "ownerId" })
@classification<CandidateNote>({
  policy: PersonnelPolicy,
  field: "sensitivity",
  monotonic: true,
  overridePermission: "personnel.declassify",
})
export abstract class CandidateNote {
  @key id: AutoGenerate<Identity.UUID>;
  ownerId: Identity.UUID;
  sensitivity: string;
  body: string;
}

@versioned @agents("definitions") export abstract class Agent {}
@agents("runs") export abstract class AgentRun {}
@queue() @agents("requests") export abstract class AgentRunRequest {}
@agents("policies") export abstract class AgentPolicy {}
@agents("approvals") export abstract class AgentApproval {}
@agents("controls") export abstract class AgentControl {}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	schema, err := LoadService(dbDir)
	if err != nil {
		t.Fatalf("LoadService(hr-db): %v", err)
	}
	if _, isType := schema.Types["PersonnelPolicy"]; isType {
		t.Fatal("PersonnelPolicy should not be materialized as a DB table")
	}
	pol := schema.ClassificationPolicy("personnel")
	if pol == nil || pol.ClassName != "PersonnelPolicy" || len(pol.Levels) != 3 {
		t.Fatalf("ClassificationPolicy(personnel) = %+v", pol)
	}
	note := schema.Types["CandidateNote"]
	if note == nil || note.Classification == nil || note.Classification.Field != "sensitivity" || !note.Classification.Monotonic {
		t.Fatalf("CandidateNote.Classification = %+v", note)
	}

	// Verify expanded @agents IFC fields
	def := schema.AgentsTable(ir.AgentDefinitions)
	run := schema.AgentsTable(ir.AgentRuns)
	app := schema.AgentsTable(ir.AgentApprovals)
	hasField := func(td *ir.TypeDef, name string) bool {
		for _, f := range td.Fields {
			if f.Name == name {
				return true
			}
		}
		return false
	}
	for _, name := range []string{"ifcMode", "ifcMaxClearance", "allowUntrustedInternetWithConfidentialReads"} {
		if !hasField(def, name) {
			t.Errorf("Agent definitions missing IFC field %q", name)
		}
	}
	for _, name := range []string{"ifcFlowState", "ifcEgressBlocks", "ifcDeclassifications"} {
		if !hasField(run, name) {
			t.Errorf("Agent runs missing IFC field %q", name)
		}
	}
	if !hasField(app, "ifcDeclassification") {
		t.Errorf("Agent approvals missing IFC field ifcDeclassification")
	}

	// Verify SQL generation succeeds cleanly on both Postgres and SQLite
	out, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: "hr-db"})
	if err != nil {
		t.Fatalf("sqlgen.Generate: %v", err)
	}
	pgDir := t.TempDir()
	if err := sqlgen.WriteDDL(out, pgDir); err != nil {
		t.Fatalf("sqlgen.WriteDDL: %v", err)
	}
	pgBytes, err := os.ReadFile(filepath.Join(pgDir, "create.sql"))
	if err != nil {
		t.Fatalf("read postgres create.sql: %v", err)
	}
	pgSQL := string(pgBytes)
	if !strings.Contains(pgSQL, "ifc_flow_state") || !strings.Contains(pgSQL, "ifc_declassification") {
		t.Fatalf("postgres create.sql missing IFC columns:\n%s", pgSQL)
	}
	if strings.Contains(pgSQL, "personnel_policy") {
		t.Fatalf("postgres create.sql unexpectedly created table for PersonnelPolicy")
	}

	sqliteModel, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: "hr-db"}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("sqlmigrate.BuildModel(SQLite): %v", err)
	}
	sqliteSQL, err := sqlmigrate.CreateSQL(sqliteModel)
	if err != nil {
		t.Fatalf("sqlmigrate.CreateSQL(SQLite): %v", err)
	}
	if !strings.Contains(sqliteSQL, "ifc_flow_state") || !strings.Contains(sqliteSQL, "ifc_declassification") {
		t.Fatalf("sqlite create.sql missing IFC columns:\n%s", sqliteSQL)
	}
	if strings.Contains(sqliteSQL, "personnel_policy") {
		t.Fatalf("sqlite create.sql unexpectedly created table for PersonnelPolicy")
	}
}
