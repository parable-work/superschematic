package workerdconfig

import _ "embed"

// Embedded Worker runtime scripts shared between local workerd development
// (`internal/stack/local`), Cloudflare deployment (`extensions/cloudflare`),
// and self-hosted workerd targets.
var (
	// MemoryStoreObjectScript is the SQLite Durable Object module implementing
	// `MemoryStoreObject` for Workers-backed MemoryStore services.
	//go:embed memorystore-object.js
	MemoryStoreObjectScript string

	// SiteScript is the Worker script that serves static sites with
	// `/__superschematic/config.json`, SPA fallbacks, and same-origin API
	// forwarding over service bindings or upstream URLs.
	//go:embed site.js
	SiteScript string

	// WakeRelayScript is the WorkerEntrypoint relay used when a queue drainer
	// wakes another drainer's QueueWake Workflow.
	//go:embed wake-relay.js
	WakeRelayScript string

	// ServiceKeysScript is the module that makes and holds the service
	// keys of a self-hosted bundle, and signs with them.
	//go:embed service-keys.js
	ServiceKeysScript string
)
