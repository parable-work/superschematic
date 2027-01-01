package loader

import (
	"path/filepath"
	"slices"
	"testing"
)

// A standalone API can project fields added by the database loader even
// when no operation needs to load the database itself.
func TestSourceViewsProjectExternalPartFields(t *testing.T) {
	root := writeService(t, map[string]string{
		"node_modules/@schemas/parts-db/package.json": `{"name":"@schemas/parts-db"}`,
		"node_modules/@schemas/parts-db/index.ts": `
import { agents, auditChain, erasure, imports, moderation, queue } from "@superschematic/db";

@agents("runs") export abstract class AgentRun {}
@auditChain() export abstract class AuditEntry { message: string; }
@erasure("requests") export abstract class ErasureRequest {}
@imports("runs") export abstract class ImportRun {}
@moderation("reports") export abstract class Report {}
@moderation("escalations") @queue() export abstract class Escalation {}
`,
		"parts-api/schema.config.json": `{"name":"parts-api","kind":"API","dependencies":[{"name":"parts-db","kind":"DB"}],"outputs":{}}`,
		"parts-api/tsconfig.json":      viewTSConfig(t),
		"parts-api/src/views.schema.ts": `
import { source } from "@superschematic/api";
import { AgentRun, AuditEntry, ErasureRequest, ImportRun, Report, Escalation } from "@schemas/parts-db";

@source(AgentRun) export abstract class RunView { agentName: string; }
@source(AuditEntry) export abstract class AuditView { message: string; entryHash: string; }
@source(ErasureRequest) export abstract class ErasureView { rootType: string; }
@source(ImportRun) export abstract class ImportView { importer: string; }
@source(Report) export abstract class ReportView { reason: string; }
@source(Escalation) export abstract class EscalationView { escalatedBy: string; }
`,
	})
	schema, err := LoadService(filepath.Join(root, "parts-api"))
	if err != nil {
		t.Fatal(err)
	}
	view := schema.Types["AuditView"]
	if view == nil || view.Source == nil || !slices.Contains(view.Source.OmittedFromSource, "prevHash") {
		t.Fatalf("expected omitted audit chain columns on AuditView, got %+v", view)
	}
}
