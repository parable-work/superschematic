package tsreader

import (
	"slices"
	"testing"

	"github.com/parable-work/superschematic/registry"
)

func TestReviewAndClockOnSameWorkflow(t *testing.T) {
	schema, _, err := LoadService(decoratorTestService(t, "DB", map[string]string{"src/release.schema.ts": `
import { Checklist, Evidence, ServiceClock, Workflow } from "@superschematic/db";

export abstract class Source implements Evidence<Source, {}> { text: string; }

export abstract class Release implements
    Evidence<Release, { schemas: ["Source"]; gatedStates: ["published"]; reviewPermission: "docs.review" }>,
    Checklist<Release, { items: { qa: { resetOn: ["artifact"] } }; gates: { published: ["qa"] } }>,
    ServiceClock<Release, { active: ["draft"]; stopped: ["published"]; hours: { mon: [["09:00", "16:00"]] };
      timeZone: "America/New_York"; calendarVersion: "winter"; targetMs: 7200000 }> {
  artifact: string;
  status: Workflow<{ states: ["draft", "published"]; transitions: [{ from: "draft"; to: "published" }] }>;
}
`}))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	var reads []string
	for _, ref := range schema.Types["Release"].TableBehaviors() {
		names = append(names, ref.Name)
		reads = append(reads, registry.BehaviorReads(ref.Name, ref.Config)...)
	}
	if !slices.Equal(names, []string{"Evidence", "Checklist", "ServiceClock", "Workflow"}) || !slices.Equal(reads, []string{"Source"}) {
		t.Fatalf("release uses %v and reads %v", names, reads)
	}
	if source := schema.Types["Source"].TableBehaviors(); len(source) != 1 || source[0].Name != "Evidence" || len(registry.BehaviorReads(source[0].Name, source[0].Config)) != 0 {
		t.Fatalf("source reads: %+v", source)
	}
}
