package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/migrateplan"
)

func timerService(t *testing.T, duration string) string {
	t.Helper()
	db := migrateDB(orderIDField, orderTotalField)
	const uses = `"behaviors":[{"name":"Timers","implements":true,"config":{"permission":"shop.reset","deadlines":{"expire":{"start":{"create":true},"afterMs":`
	db["src/shop.schema.json"] = strings.Replace(db["src/shop.schema.json"], `"fields":`, uses+duration+`}}}}],"fields":`, 1)
	root := writeSchemasRoot(t, t.TempDir(), map[string]map[string]string{"shop-db": db})
	return filepath.Join(root, "shop-db")
}

// The service, published documents and --request must agree on the same
// review. The executable plan must be byte-identical with or without it.
func TestMigratePlanBehaviorImpact(t *testing.T) {
	before, after := timerService(t, "86400000"), timerService(t, "14400000")
	dir := t.TempDir()
	model, _, err := runMigratePlanCmd(t, before, "--print-model")
	require.NoError(t, err)
	modelFile := filepath.Join(dir, "model.json")
	require.NoError(t, os.WriteFile(modelFile, []byte(model), 0o600))
	snapshot := `{"service":"shop-db","asOfMs":18000000,"pending":[
		{"table":"order","row":"a","deadline":"expire","baseAt":0,"dueAt":86400000},
		{"table":"order","row":"b","deadline":"expire","baseAt":10800000,"dueAt":25200000}
	]}`
	snapshotFile := filepath.Join(dir, "pending.json")
	require.NoError(t, os.WriteFile(snapshotFile, []byte(snapshot), 0o600))
	planFile := filepath.Join(dir, "plan.json")
	out, _, err := runMigratePlanCmd(t, after, "--from", before, "--timer-snapshot", snapshotFile, "--format", "behaviors", "--out", planFile)
	require.NoError(t, err)
	var impact migrateplan.BehaviorImpact
	require.NoError(t, json.Unmarshal([]byte(out), &impact))
	require.Len(t, impact.Changes, 1)
	require.Len(t, impact.Changes[0].Deadlines, 1)
	timer := impact.Changes[0].Deadlines[0]
	assert.Equal(t, "preserve", timer.Policy)
	assert.Equal(t, 2, *timer.Pending)
	assert.Equal(t, &migrateplan.TimerProjection{WouldChange: 1, DueImmediately: 1, NewlyDue: 1}, timer.IfRecomputed)
	assert.NotContains(t, out, `"row"`)

	plan, err := os.ReadFile(planFile)
	require.NoError(t, err)
	plain, _, err := runMigratePlanCmd(t, after, "--from", before, "--format", "json")
	require.NoError(t, err)
	assert.Equal(t, plain, string(plan))
	sqlPlan := decodePlan(t, plain)
	assert.Equal(t, sqlPlan.From, sqlPlan.To)
	assert.Empty(t, sqlPlan.Steps)
	for _, format := range []string{"sql", "markdown"} {
		text, _, err := runMigratePlanCmd(t, after, "--from", before, "--format", format, "--timer-snapshot", snapshotFile)
		require.NoError(t, err)
		assert.Contains(t, text, "order.Timers changed")
		assert.Contains(t, text, "expire (preserve) afterMs 86400000 -> 14400000")
		assert.Contains(t, text, "2 pending. Recomputing would change 1, with 1 due immediately (1 newly due).")
	}

	oldDoc := filepath.Join(before, "src/shop.schema.json")
	newDoc := filepath.Join(after, "src/shop.schema.json")
	docOut, _, err := runMigratePlanCmd(t, "--documents", newDoc, "--from", modelFile, "--from-documents", oldDoc, "--format", "behaviors", "--timer-snapshot", snapshotFile)
	require.NoError(t, err)
	assert.Equal(t, out, docOut)
	_, _, err = runMigratePlanCmd(t, after, "--from", modelFile, "--format", "behaviors")
	require.ErrorContains(t, err, "--from-documents")
	_, warning, err := runMigratePlanCmd(t, after, "--from", modelFile)
	require.NoError(t, err)
	assert.Contains(t, warning, "Behavior changes were not compared")

	oldBytes, err := os.ReadFile(oldDoc)
	require.NoError(t, err)
	newBytes, err := os.ReadFile(newDoc)
	require.NoError(t, err)
	request := `{"version":1,"dialect":"postgres","documents":[` + string(newBytes) + `],"from":` + model + `,"behaviorImpact":true,"fromDocuments":[` + string(oldBytes) + `],"timerSnapshot":` + snapshot + `}`
	response, _, err := runMigratePlanIn(t, request, "--request", "-")
	require.NoError(t, err)
	var answer struct {
		Plan   json.RawMessage `json:"plan"`
		Impact json.RawMessage `json:"behaviorImpact"`
	}
	require.NoError(t, json.Unmarshal([]byte(response), &answer))
	assert.JSONEq(t, out, string(answer.Impact))
	assert.Equal(t, plain, string(answer.Plan)+"\n")
}
