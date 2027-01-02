package workerdconfig_test

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/stack/workerdconfig"
)

func TestWorkerdServicePathsAndBindings(t *testing.T) {
	var b strings.Builder
	workerdconfig.WriteD1Service(&b, "/tmp/a\"b/d1")
	workerdconfig.WriteR2Service(&b, "data")
	workerdconfig.WriteMemoryStoreService(&b, "data/do")
	workerdconfig.WriteSecretsService(&b, map[string]string{"z": "ENV_Z", "a": "ENV_A"})
	if err := workerdconfig.WriteWorkflowsService(&b, "data/workflows", []workerdconfig.WorkflowOwner{
		{Name: "ship", Service: "orders"},
		{Name: "collect", Service: "payments"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := workerdconfig.WriteCronService(&b, "data/cron", map[string]workerdconfig.CronTarget{
		"worker": {Service: "worker", Crons: []string{"* * * * *"}},
		"bundle": {Service: "app", Crons: []string{"0 12 * * *"}},
	}); err != nil {
		t.Fatal(err)
	}
	config := b.String()
	if count := strings.Count(config, `compatibilityDate = "`+workerdconfig.InternalCompatibilityDate+`"`); count != 6 {
		t.Errorf("got %d backing services with the internal date, want 6", count)
	}
	// Secret and cron bindings sort by name, workflow bindings retain
	// declaration order, and the JSON keys are sorted in both services.
	for _, want := range []string{
		`(name = "d1-storage", disk = (path = "/tmp/a\"b/d1", writable = true))`,
		`(name = "r2-storage", disk = (path = "data", writable = true))`,
		`(name = "do-storage", disk = (path = "data/do", writable = true))`,
		`(name = "env:a", fromEnvironment = "ENV_A"),` + "\n" + `        (name = "env:z", fromEnvironment = "ENV_Z")`,
		`(name = "workflow:ship", durableObjectNamespace = (className = "miniflare-workflows-ship", serviceName = "orders")),` + "\n" +
			`        (name = "workflow:collect", durableObjectNamespace = (className = "miniflare-workflows-collect", serviceName = "payments"))`,
		`(name = "WORKFLOWS", json = "{\"collect\":{},\"ship\":{}}")`,
		`(name = "CRONS", json = "{\"bundle\":[\"0 12 * * *\"],\"worker\":[\"* * * * *\"]}")`,
		`(name = "bundle", service = "app"),` + "\n" + `        (name = "worker", service = "worker")`,
	} {
		if !strings.Contains(config, want) {
			t.Errorf("missing %s", want)
		}
	}
}

func TestApplicationWorkerModulesAndFlags(t *testing.T) {
	var b strings.Builder
	modules := workerdconfig.BundleModules("dist/api/main.js", []string{"z.wasm", "a.wasm"})
	workerdconfig.WriteWorkerStart(&b, "app\"name", modules, "2026-09-15", []string{"nodejs_compat", "x\"y"})
	want := `    (name = "app\"name", worker = (
      modules = [
        (name = "main.js", esModule = embed "dist/api/main.js"),
        (name = "z.wasm", wasm = embed "dist/api/z.wasm"),
        (name = "a.wasm", wasm = embed "dist/api/a.wasm"),
      ],
      compatibilityDate = "2026-09-15",
      compatibilityFlags = ["nodejs_compat", "x\"y"],
`
	if b.String() != want {
		t.Errorf("application worker start:\n%s\nwant:\n%s", b.String(), want)
	}
	b.Reset()
	workerdconfig.WriteWorkerStart(&b, "local", []workerdconfig.Module{{Name: "runner.js", Path: "runner.js"}}, "2026-09-15", nil)
	if !strings.Contains(b.String(), `(name = "runner.js", esModule = embed "runner.js")`) || strings.Contains(b.String(), "compatibilityFlags") {
		t.Errorf("local worker start:\n%s", b.String())
	}
}
