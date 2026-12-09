package cloudflare

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// The Cloudflare Durable Object memory store platform (D75, #652): a
// MemoryStore deployable lowers to a private Worker (`workers.dev` and
// previews off) exporting `MemoryStoreObject` (`memorystore-object.js`) with a
// SQLite Durable Object migration (`newSqliteClasses: ["MemoryStoreObject"]`).
//
// All three Worker nodes (`.worker`, `.version`, `.deployment`) live in
// `PhaseInfrastructure` so the Durable Object class is deployed before any
// server, job, or drainer Worker binds to it cross-script via a
// `durable_object_namespace` binding (`className` + `scriptName`). Each
// environment — and each member of a parameterized preview environment — gets
// its own Worker named via `workerName`, isolating its Durable Object storage
// with no shared namespace across environments.

// Platform, module, class, and connector constants for cloudflare.memorystore.
const (
	// MemoryStorePlatform places a memory store on Cloudflare SQLite-backed
	// Durable Objects (D75, #652).
	MemoryStorePlatform = "cloudflare.memorystore"

	// MemoryStoreModule is the embedded Worker ES module exporting
	// MemoryStoreClassName.
	MemoryStoreModule = "memorystore-object.js"

	// MemoryStoreClassName is the Durable Object class name exported by
	// MemoryStoreModule.
	MemoryStoreClassName = "MemoryStoreObject"

	// MemoryStoreSelfBinding is the Durable Object namespace binding name used
	// by local workerd test harnesses for MemoryStoreObject. It is NOT attached
	// to the deployed WorkerVersion alongside its SQLite migration (Cloudflare
	// Workers Versions API refuses code 100123); callers bind cross-script.
	MemoryStoreSelfBinding = "MEMORY_STORE"

	// WorkersMemoryStoreConnector, CronMemoryStoreConnector, and
	// DrainerMemoryStoreConnector realize memoryStore edges from Cloudflare
	// Workers servers, Cron jobs, and queue drainers to cloudflare.memorystore.
	WorkersMemoryStoreConnector = "cloudflare.workers-memorystore"
	CronMemoryStoreConnector    = "cloudflare.cron-memorystore"
	DrainerMemoryStoreConnector = "cloudflare.drainer-memorystore"
)

//go:embed memorystore-object.js
var memoryStoreObjectScript string

// MemoryStoreObjectScript returns the embedded Worker + SQLite Durable Object
// module deployed for every `cloudflare.memorystore` deployable.
func MemoryStoreObjectScript() string { return memoryStoreObjectScript }

// memoryStoreSettings is the JSON Schema of a memory store's settings on
// `cloudflare.memorystore`: Workers Logs (on by default) and an optional
// compatibilityDate override.
const memoryStoreSettings = `{
  "type": "object",
  "properties": {
    "logs": {"type": "boolean"},
    "compatibilityDate": {"type": "string", "pattern": "^[0-9]{4}-[0-9]{2}-[0-9]{2}$"}
  },
  "additionalProperties": false
}`

func memoryStorePlatform() registry.PlatformSpec {
	return registry.PlatformSpec{
		Name:      MemoryStorePlatform,
		Kind:      ir.DeployableMemoryStore,
		Settings:  json.RawMessage(memoryStoreSettings),
		NameOf:    workerName,
		AddressOf: func(registry.PlatformContext) any { return nil },
		Lower:     lowerMemoryStore,
	}
}

// lowerMemoryStore lowers a MemoryStore deployable to a private Worker running
// `memorystore-object.js` with a SQLite Durable Object migration for
// `MemoryStoreObject`. All three nodes live in `PhaseInfrastructure` so
// cross-script `durable_object_namespace` bindings from servers, jobs, and
// drainers resolve cleanly on first deploy.
func lowerMemoryStore(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	env := ctx.Environment
	v := targetValuesOf(env.Values)
	if err := checkWorkerName("the Worker of memory store "+d.Name, d.ResourceName, workerNameParts(env, d, "the memory store")); err != nil {
		return registry.Lowered{}, err
	}
	version := map[string]any{
		"mainModule": MemoryStoreModule,
		"modules": []any{map[string]any{
			"name":          MemoryStoreModule,
			"contentType":   "application/javascript+module",
			"contentBase64": base64.StdEncoding.EncodeToString([]byte(memoryStoreObjectScript)),
		}},
		"compatibilityDate": settingString(d.Settings, "compatibilityDate", CompatibilityDate),
		// Do NOT attach a self-binding to MemoryStoreObject in the same
		// WorkerVersion as its SQLite migration: Cloudflare's Workers Versions
		// API refuses (code 100123) any version that both declares a DO
		// migration and binds to the newly created class. Callers reach
		// MemoryStoreObject via cross-script durable_object_namespace bindings.
		"migrations": map[string]any{
			"newSqliteClasses": []any{MemoryStoreClassName},
			"newTag":           "v1",
		},
	}
	nodes := workerNodes(d, v, false, settingBool(d.Settings, "logs", true), version)
	for _, node := range nodes {
		node.Phase = ir.PhaseInfrastructure
	}
	return registry.Lowered{Resources: nodes}, nil
}

// connectMemoryStore derives the Durable Object binding a Worker reaches its
// memory store through: `durableObject: { binding, className, scriptName }`
// pointing at the memory store Worker's `name` output. The Workers platform
// writes the matching `durable_object_namespace` binding beside the derived
// variables (`resourceBinding`), and the consumer's Worker waits for the store
// Worker on destroy while its version waits for the store's deployment on
// create.
func connectMemoryStore(ctx registry.ConnectorContext) (registry.Connected, error) {
	return registry.Connected{
		Value: ir.MemoryStoreConnection{
			Store: ctx.Edge.Service.Name,
			DurableObject: &ir.DurableObjectMemoryStore{
				Binding:    ctx.Edge.Field,
				ClassName:  MemoryStoreClassName,
				ScriptName: ir.Output{Resource: workerID(ctx.To.Name), Name: "name"},
			},
		},
	}, nil
}
