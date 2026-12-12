package local

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/stack/workerdconfig"
)

// workerdCompatDate is the compatibility date pinned for local workerd
// Workers, matching stack/workerdconfig.DefaultCompatibilityDate.
const workerdCompatDate = "2026-12-01"

// workerdInternalCompatDate is the compatibility date for workerd's built-in
// service modules (/workerd/d1.js, /workerd/r2.js, /workerd/workflows.js,
// /workerd/cron.js, /workerd/secrets-store.js).
const workerdInternalCompatDate = "2026-01-01"

// workerdSpec describes the complete multi-worker Cap'n Proto topology for one
// local environment running under `workerd serve --experimental`.
type workerdSpec struct {
	// WorkDir is the directory where config.capnp and helper scripts are
	// written (<stateDir>/workerd).
	WorkDir string
	// DataDir is the directory where D1, R2, Durable Objects, Workflows and
	// Cron state persist (<stateDir>/workerd/data).
	DataDir string

	ControlPort  int
	ControlToken string

	HasD1          bool
	HasR2          bool
	HasMemoryStore bool
	Secrets        []workerdSecret
	Externals      []workerdExternal
	Workers        []workerdWorker
	Sites          []workerdSite
}

type workerdSecret struct {
	ID     string // e.g. "ShopConfig.STRIPE_KEY"
	EnvVar string // e.g. "WORKERD_SECRET_SHOPCONFIG_STRIPE_KEY"
}

type workerdExternal struct {
	ServiceName string // e.g. "ext-go-api"
	Address     string // e.g. "127.0.0.1:20002"
}

type workerdModule struct {
	Name string // e.g. "main.js" or "superscalar_wasm_bg.wasm"
	Path string // path relative to WorkDir (or absolute)
	Wasm bool
}

type workerdWorkflow struct {
	Name      string // e.g. "shop-orders-ship-orders-job-run"
	ClassName string // e.g. "JobRun" or "QueueWake"
}

type workerdWorker struct {
	ServiceName string // capnp service name, e.g. "worker-shop-api"
	Deployable  string // superschematic deployable name
	Kind        string // "server", "worker", or "job"
	Port        int    // non-zero for HTTP servers

	Modules             []workerdModule
	CompatDate          string
	CompatFlags         []string
	TextBindings        map[string]string
	SecretBindings      map[string]string // binding name -> secret ID
	D1Bindings          map[string]string // binding name -> DB service name
	R2Bindings          map[string]string // binding name -> bucket name
	MemoryStoreBindings []string          // binding names
	ServiceBindings     map[string]string // binding name -> capnp service name
	WorkflowBindings    map[string]string // binding name -> workflow name
	Workflows           []workerdWorkflow
	Crons               []string
}

type workerdSite struct {
	ServiceName       string // e.g. "site-shop-web"
	AssetsServiceName string // e.g. "site-assets-shop-web"
	Deployable        string
	Port              int
	RootDir           string // built static files directory
	Fallback          string
	ConfigJSON        string
	OriginJSON        string
	RunWorkerFirst    []string
	ServiceBindings   map[string]string // binding name -> capnp service name
}

// workerdControlScript is the internal loopback control Worker that lets
// `stack dev`, the dev console, and `stack run` invoke a TypeScript job's
// `scheduled()` handler or trigger a queue worker drain inside the live
// `workerd` process.
const workerdControlScript = `export default {
  async fetch(request, env) {
    const url = new URL(request.url);
    if (request.method === 'GET' && url.pathname === '/healthz') {
      return new Response(JSON.stringify({ status: 'ok' }), {
        status: 200,
        headers: { 'content-type': 'application/json' },
      });
    }
    const auth = request.headers.get('authorization') ?? '';
    if (auth !== 'Bearer ' + env.CONTROL_TOKEN) {
      return new Response(JSON.stringify({ error: 'unauthorized' }), {
        status: 401,
        headers: { 'content-type': 'application/json' },
      });
    }
    if (request.method === 'POST' && url.pathname.startsWith('/run-job/')) {
      const name = decodeURIComponent(url.pathname.slice('/run-job/'.length));
      const jobs = JSON.parse(env.JOBS || '{}');
      const binding = jobs[name];
      if (!binding || !env[binding]) {
        return new Response(JSON.stringify({ error: 'unknown job ' + name }), {
          status: 404,
          headers: { 'content-type': 'application/json' },
        });
      }
      try {
        const res = await env[binding].scheduled({ cron: 'manual', scheduledTime: Date.now() });
        if (res && res.outcome && res.outcome !== 'ok') {
          return new Response(JSON.stringify({ outcome: res.outcome, error: 'job scheduled handler failed: ' + res.outcome }), {
            status: 500,
            headers: { 'content-type': 'application/json' },
          });
        }
        return new Response(JSON.stringify({ outcome: 'ok' }), {
          status: 200,
          headers: { 'content-type': 'application/json' },
        });
      } catch (error) {
        const message = error instanceof Error ? error.stack || error.message : String(error);
        return new Response(JSON.stringify({ outcome: 'exception', error: message }), {
          status: 500,
          headers: { 'content-type': 'application/json' },
        });
      }
    }
    if (request.method === 'POST' && url.pathname.startsWith('/drain/')) {
      const name = decodeURIComponent(url.pathname.slice('/drain/'.length));
      const workers = JSON.parse(env.WORKERS || '{}');
      const binding = workers[name];
      if (!binding || !env[binding]) {
        return new Response(JSON.stringify({ error: 'unknown worker ' + name }), {
          status: 404,
          headers: { 'content-type': 'application/json' },
        });
      }
      try {
        const res = await env[binding].scheduled({ cron: '* * * * *', scheduledTime: Date.now() });
        if (res && res.outcome && res.outcome !== 'ok') {
          return new Response(JSON.stringify({ outcome: res.outcome, error: 'worker drain failed: ' + res.outcome }), {
            status: 500,
            headers: { 'content-type': 'application/json' },
          });
        }
        return new Response(JSON.stringify({ outcome: 'ok' }), {
          status: 200,
          headers: { 'content-type': 'application/json' },
        });
      } catch (error) {
        const message = error instanceof Error ? error.stack || error.message : String(error);
        return new Response(JSON.stringify({ outcome: 'exception', error: message }), {
          status: 500,
          headers: { 'content-type': 'application/json' },
        });
      }
    }
    return new Response(JSON.stringify({ error: 'not found' }), {
      status: 404,
      headers: { 'content-type': 'application/json' },
    });
  },
};
`

// capnpQuote formats s as a Cap'n Proto text literal, which reads no \u
// escape, as JSON writes one (workerdconfig.CapnpQuote).
func capnpQuote(s string) string {
	return workerdconfig.CapnpQuote(s)
}

// capnpServiceID returns a safe Cap'n Proto service name with prefix.
func capnpServiceID(prefix, deployable string) string {
	var b strings.Builder
	b.WriteString(prefix)
	for _, r := range deployable {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	return b.String()
}

// renderWorkerdCapnp renders the Cap'n Proto configuration for spec.
// Every map iteration is sorted so the output is byte-deterministic.
func renderWorkerdCapnp(spec workerdSpec) (string, error) {
	var b strings.Builder
	b.WriteString("using Workerd = import \"/workerd/workerd.capnp\";\n\n")
	b.WriteString("const config :Workerd.Config = (\n")

	// Collect workflows and crons across all workers.
	type wfOwner struct {
		wf          workerdWorkflow
		serviceName string
	}
	var allWorkflows []wfOwner
	cronsMap := map[string][]string{}
	for _, w := range spec.Workers {
		for _, wf := range w.Workflows {
			allWorkflows = append(allWorkflows, wfOwner{wf: wf, serviceName: w.ServiceName})
		}
		if len(w.Crons) > 0 {
			cronsMap[w.ServiceName] = append([]string(nil), w.Crons...)
		}
	}

	b.WriteString("  services = [\n")
	// Outbound network allowing loopback so direct Postgres TCP and native
	// Go/Rust local processes are reachable.
	b.WriteString("    (name = \"internet\", network = (allow = [\"public\", \"private\", \"local\"], tlsOptions = (trustBrowserCas = true))),\n")

	// Built-in D1 service.
	if spec.HasD1 {
		d1Dir := filepath.ToSlash(filepath.Join(spec.DataDir, "d1"))
		fmt.Fprintf(&b, "    (name = \"d1-storage\", disk = (path = %s, writable = true)),\n", capnpQuote(d1Dir))
		b.WriteString("    (name = \"d1\", worker = (\n")
		b.WriteString("      modules = [(name = \"d1.js\", bundled = \"/workerd/d1.js\")],\n")
		fmt.Fprintf(&b, "      compatibilityDate = %s,\n", capnpQuote(workerdInternalCompatDate))
		b.WriteString("      durableObjectNamespaces = [(className = \"D1Database\", uniqueKey = \"D1Database\", enableSql = true)],\n")
		b.WriteString("      durableObjectStorage = (localDisk = \"d1-storage\"),\n")
		b.WriteString("      bindings = [(name = \"DATABASE\", durableObjectNamespace = \"D1Database\")],\n")
		b.WriteString("    )),\n")
	}

	// Built-in R2 service.
	if spec.HasR2 {
		r2Disk := filepath.ToSlash(spec.DataDir)
		fmt.Fprintf(&b, "    (name = \"r2-storage\", disk = (path = %s, writable = true)),\n", capnpQuote(r2Disk))
		b.WriteString("    (name = \"r2-blobs\", bucket = (path = \"r2\", localDisk = \"r2-storage\")),\n")
		b.WriteString("    (name = \"r2\", worker = (\n")
		b.WriteString("      modules = [(name = \"r2.js\", bundled = \"/workerd/r2.js\")],\n")
		fmt.Fprintf(&b, "      compatibilityDate = %s,\n", capnpQuote(workerdInternalCompatDate))
		b.WriteString("      bindings = [(name = \"BLOBS\", service = \"r2-blobs\")],\n")
		b.WriteString("    )),\n")
	}

	// Embedded MemoryStoreObject SQLite Durable Object service.
	if spec.HasMemoryStore {
		doDir := filepath.ToSlash(filepath.Join(spec.DataDir, "do"))
		fmt.Fprintf(&b, "    (name = \"do-storage\", disk = (path = %s, writable = true)),\n", capnpQuote(doDir))
		b.WriteString("    (name = \"memorystore\", worker = (\n")
		b.WriteString("      modules = [(name = \"memorystore-object.js\", esModule = embed \"memorystore-object.js\")],\n")
		fmt.Fprintf(&b, "      compatibilityDate = %s,\n", capnpQuote(workerdInternalCompatDate))
		b.WriteString("      durableObjectNamespaces = [(className = \"MemoryStoreObject\", uniqueKey = \"MemoryStoreObject\", enableSql = true)],\n")
		b.WriteString("      durableObjectStorage = (localDisk = \"do-storage\"),\n")
		b.WriteString("    )),\n")
	}

	// Built-in Secrets Store service (reads WORKERD_SECRET_* from env; never
	// writes secret values into config.capnp).
	if len(spec.Secrets) > 0 {
		b.WriteString("    (name = \"secrets\", worker = (\n")
		b.WriteString("      modules = [(name = \"secrets-store.js\", bundled = \"/workerd/secrets-store.js\")],\n")
		fmt.Fprintf(&b, "      compatibilityDate = %s,\n", capnpQuote(workerdInternalCompatDate))
		b.WriteString("      bindings = [\n")
		for _, s := range spec.Secrets {
			fmt.Fprintf(&b, "        (name = %s, fromEnvironment = %s),\n", capnpQuote("env:"+s.ID), capnpQuote(s.EnvVar))
		}
		b.WriteString("      ],\n")
		b.WriteString("    )),\n")
	}

	// Built-in Workflows engine service.
	if len(allWorkflows) > 0 {
		wfDir := filepath.ToSlash(filepath.Join(spec.DataDir, "workflows"))
		fmt.Fprintf(&b, "    (name = \"workflows-storage\", disk = (path = %s, writable = true)),\n", capnpQuote(wfDir))
		wfConfig := map[string]map[string]any{}
		for _, item := range allWorkflows {
			wfConfig[item.wf.Name] = map[string]any{}
		}
		wfJSON, err := json.Marshal(wfConfig)
		if err != nil {
			return "", err
		}
		b.WriteString("    (name = \"workflows\", worker = (\n")
		b.WriteString("      modules = [(name = \"workflows.js\", bundled = \"/workerd/workflows.js\")],\n")
		fmt.Fprintf(&b, "      compatibilityDate = %s,\n", capnpQuote(workerdInternalCompatDate))
		b.WriteString("      compatibilityFlags = [\"workflows_preserve_non_retryable_error_message\"],\n")
		b.WriteString("      durableObjectStorage = (localDisk = \"workflows-storage\"),\n")
		b.WriteString("      bindings = [\n")
		for _, item := range allWorkflows {
			fmt.Fprintf(&b, "        (name = %s, durableObjectNamespace = (className = %s, serviceName = %s)),\n",
				capnpQuote("workflow:"+item.wf.Name),
				capnpQuote("miniflare-workflows-"+item.wf.Name),
				capnpQuote(item.serviceName))
		}
		fmt.Fprintf(&b, "        (name = \"WORKFLOWS\", json = %s),\n", capnpQuote(string(wfJSON)))
		b.WriteString("      ],\n")
		b.WriteString("    )),\n")
	}

	// Built-in Cron scheduler service for queue/behavior drainers.
	if len(cronsMap) > 0 {
		cronDir := filepath.ToSlash(filepath.Join(spec.DataDir, "cron"))
		fmt.Fprintf(&b, "    (name = \"cron-storage\", disk = (path = %s, writable = true)),\n", capnpQuote(cronDir))
		cronsJSON, err := json.Marshal(cronsMap)
		if err != nil {
			return "", err
		}
		b.WriteString("    (name = \"cron\", worker = (\n")
		b.WriteString("      modules = [(name = \"cron.js\", bundled = \"/workerd/cron.js\")],\n")
		fmt.Fprintf(&b, "      compatibilityDate = %s,\n", capnpQuote(workerdInternalCompatDate))
		b.WriteString("      compatibilityFlags = [\"service_binding_extra_handlers\"],\n")
		b.WriteString("      durableObjectNamespaces = [(className = \"Schedule\", uniqueKey = \"Schedule\", enableSql = true)],\n")
		b.WriteString("      durableObjectStorage = (localDisk = \"cron-storage\"),\n")
		b.WriteString("      bindings = [\n")
		b.WriteString("        (name = \"SCHEDULE\", durableObjectNamespace = \"Schedule\"),\n")
		fmt.Fprintf(&b, "        (name = \"CRONS\", json = %s),\n", capnpQuote(string(cronsJSON)))
		for _, svc := range slices.Sorted(maps.Keys(cronsMap)) {
			fmt.Fprintf(&b, "        (name = %s, service = %s),\n", capnpQuote(svc), capnpQuote(svc))
		}
		b.WriteString("      ],\n")
		b.WriteString("    )),\n")
	}

	// External services for Go/Rust/App local processes called by TS workers.
	for _, ext := range spec.Externals {
		fmt.Fprintf(&b, "    (name = %s, external = (address = %s, http = ())),\n", capnpQuote(ext.ServiceName), capnpQuote(ext.Address))
	}

	// TypeScript deployable workers (servers, queue/behavior workers, jobs).
	for _, w := range spec.Workers {
		compatDate := w.CompatDate
		if compatDate == "" {
			compatDate = workerdCompatDate
		}
		fmt.Fprintf(&b, "    (name = %s, worker = (\n", capnpQuote(w.ServiceName))
		b.WriteString("      modules = [\n")
		for _, mod := range w.Modules {
			relPath := filepath.ToSlash(mod.Path)
			if mod.Wasm {
				fmt.Fprintf(&b, "        (name = %s, wasm = embed %s),\n", capnpQuote(mod.Name), capnpQuote(relPath))
			} else {
				fmt.Fprintf(&b, "        (name = %s, esModule = embed %s),\n", capnpQuote(mod.Name), capnpQuote(relPath))
			}
		}
		b.WriteString("      ],\n")
		fmt.Fprintf(&b, "      compatibilityDate = %s,\n", capnpQuote(compatDate))
		if len(w.CompatFlags) > 0 {
			flags := make([]string, len(w.CompatFlags))
			for i, f := range w.CompatFlags {
				flags[i] = capnpQuote(f)
			}
			fmt.Fprintf(&b, "      compatibilityFlags = [%s],\n", strings.Join(flags, ", "))
		}
		if len(w.Workflows) > 0 {
			b.WriteString("      workflowsEngine = (\n")
			b.WriteString("        actorClass = (name = \"workflows\", entrypoint = \"Engine\"),\n")
			b.WriteString("        workflows = [\n")
			for _, wf := range w.Workflows {
				propsJSON, _ := json.Marshal(map[string]string{"workflow": wf.Name})
				fmt.Fprintf(&b, "          (className = %s, name = %s, bindingService = (name = \"workflows\", entrypoint = \"WorkflowBinding\", props = (json = %s))),\n",
					capnpQuote(wf.ClassName), capnpQuote(wf.Name), capnpQuote(string(propsJSON)))
			}
			b.WriteString("        ],\n")
			b.WriteString("      ),\n")
		}
		b.WriteString("      bindings = [\n")
		for _, name := range slices.Sorted(maps.Keys(w.TextBindings)) {
			fmt.Fprintf(&b, "        (name = %s, text = %s),\n", capnpQuote(name), capnpQuote(w.TextBindings[name]))
		}
		for _, name := range slices.Sorted(maps.Keys(w.SecretBindings)) {
			propsJSON, _ := json.Marshal(map[string]string{"secret_name": w.SecretBindings[name]})
			fmt.Fprintf(&b, "        (name = %s, service = (name = \"secrets\", entrypoint = \"SecretsStoreSecret\", props = (json = %s))),\n",
				capnpQuote(name), capnpQuote(string(propsJSON)))
		}
		for _, name := range slices.Sorted(maps.Keys(w.D1Bindings)) {
			propsJSON, _ := json.Marshal(map[string]string{"database": w.D1Bindings[name]})
			fmt.Fprintf(&b, "        (name = %s, wrapped = (moduleName = \"cloudflare-internal:d1-api\", innerBindings = [(name = \"fetcher\", service = (name = \"d1\", props = (json = %s)))])),\n",
				capnpQuote(name), capnpQuote(string(propsJSON)))
		}
		for _, name := range slices.Sorted(maps.Keys(w.R2Bindings)) {
			propsJSON, _ := json.Marshal(map[string]string{"bucket": w.R2Bindings[name]})
			fmt.Fprintf(&b, "        (name = %s, r2Bucket = (name = \"r2\", props = (json = %s))),\n",
				capnpQuote(name), capnpQuote(string(propsJSON)))
		}
		for _, name := range w.MemoryStoreBindings {
			fmt.Fprintf(&b, "        (name = %s, durableObjectNamespace = (serviceName = \"memorystore\", className = \"MemoryStoreObject\")),\n",
				capnpQuote(name))
		}
		for _, name := range slices.Sorted(maps.Keys(w.ServiceBindings)) {
			fmt.Fprintf(&b, "        (name = %s, service = %s),\n", capnpQuote(name), capnpQuote(w.ServiceBindings[name]))
		}
		for _, name := range slices.Sorted(maps.Keys(w.WorkflowBindings)) {
			propsJSON, _ := json.Marshal(map[string]string{"workflow": w.WorkflowBindings[name]})
			fmt.Fprintf(&b, "        (name = %s, wrapped = (moduleName = \"cloudflare-internal:workflows-api\", innerBindings = [(name = \"fetcher\", service = (name = \"workflows\", entrypoint = \"WorkflowBinding\", props = (json = %s)))])),\n",
				capnpQuote(name), capnpQuote(string(propsJSON)))
		}
		b.WriteString("      ],\n")
		b.WriteString("    )),\n")
	}

	// Built static sites served via workerd AssetsService + embedded site.js.
	for _, s := range spec.Sites {
		assetsCfg := map[string]any{
			"html_handling": "none",
		}
		if len(s.RunWorkerFirst) > 0 {
			assetsCfg["run_worker_first"] = s.RunWorkerFirst
		}
		assetsCfgJSON, err := json.Marshal(assetsCfg)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "    (name = %s, worker = (\n", capnpQuote(s.ServiceName))
		b.WriteString("      modules = [(name = \"site.js\", esModule = embed \"site.js\")],\n")
		fmt.Fprintf(&b, "      compatibilityDate = %s,\n", capnpQuote(workerdCompatDate))
		b.WriteString("      bindings = [\n")
		fmt.Fprintf(&b, "        (name = \"ASSETS\", service = (name = %s, entrypoint = \"AssetWorker\")),\n", capnpQuote(s.AssetsServiceName))
		fmt.Fprintf(&b, "        (name = \"SITE_CONFIG\", text = %s),\n", capnpQuote(s.ConfigJSON))
		if s.Fallback != "" {
			fmt.Fprintf(&b, "        (name = \"SITE_FALLBACK\", text = %s),\n", capnpQuote(s.Fallback))
		}
		if s.OriginJSON != "" {
			fmt.Fprintf(&b, "        (name = \"SITE_ORIGIN\", text = %s),\n", capnpQuote(s.OriginJSON))
		}
		for _, name := range slices.Sorted(maps.Keys(s.ServiceBindings)) {
			fmt.Fprintf(&b, "        (name = %s, service = %s),\n", capnpQuote(name), capnpQuote(s.ServiceBindings[name]))
		}
		b.WriteString("      ],\n")
		b.WriteString("    )),\n")
		fmt.Fprintf(&b, "    (name = %s, assets = (\n", capnpQuote(s.AssetsServiceName))
		fmt.Fprintf(&b, "      path = %s,\n", capnpQuote(filepath.ToSlash(s.RootDir)))
		fmt.Fprintf(&b, "      config = %s,\n", capnpQuote(string(assetsCfgJSON)))
		fmt.Fprintf(&b, "      userWorker = %s,\n", capnpQuote(s.ServiceName))
		b.WriteString("    )),\n")
	}

	// Internal control worker for on-demand job runs and health checks.
	if spec.ControlPort > 0 {
		jobsMap := map[string]string{}
		workersMap := map[string]string{}
		type ctrlBinding struct {
			name    string
			service string
		}
		var ctrlBindings []ctrlBinding
		for i, w := range spec.Workers {
			switch w.Kind {
			case "job":
				bn := fmt.Sprintf("JOB_%d", i)
				jobsMap[w.Deployable] = bn
				ctrlBindings = append(ctrlBindings, ctrlBinding{name: bn, service: w.ServiceName})
			case "worker":
				bn := fmt.Sprintf("WORKER_%d", i)
				workersMap[w.Deployable] = bn
				ctrlBindings = append(ctrlBindings, ctrlBinding{name: bn, service: w.ServiceName})
			}
		}
		jobsJSON, err := json.Marshal(jobsMap)
		if err != nil {
			return "", err
		}
		workersJSON, err := json.Marshal(workersMap)
		if err != nil {
			return "", err
		}
		b.WriteString("    (name = \"control\", worker = (\n")
		b.WriteString("      modules = [(name = \"control.js\", esModule = embed \"control.js\")],\n")
		fmt.Fprintf(&b, "      compatibilityDate = %s,\n", capnpQuote(workerdCompatDate))
		b.WriteString("      compatibilityFlags = [\"service_binding_extra_handlers\"],\n")
		b.WriteString("      bindings = [\n")
		fmt.Fprintf(&b, "        (name = \"CONTROL_TOKEN\", text = %s),\n", capnpQuote(spec.ControlToken))
		fmt.Fprintf(&b, "        (name = \"JOBS\", text = %s),\n", capnpQuote(string(jobsJSON)))
		fmt.Fprintf(&b, "        (name = \"WORKERS\", text = %s),\n", capnpQuote(string(workersJSON)))
		for _, cb := range ctrlBindings {
			fmt.Fprintf(&b, "        (name = %s, service = %s),\n", capnpQuote(cb.name), capnpQuote(cb.service))
		}
		b.WriteString("      ],\n")
		b.WriteString("    )),\n")
	}
	b.WriteString("  ],\n")

	// Sockets: one loopback socket per HTTP server, built site, and control.
	b.WriteString("  sockets = [\n")
	for _, w := range spec.Workers {
		if w.Port > 0 {
			fmt.Fprintf(&b, "    (name = %s, address = %s, http = (), service = %s),\n",
				capnpQuote("sock-"+w.ServiceName),
				capnpQuote(fmt.Sprintf("%s:%d", Loopback, w.Port)),
				capnpQuote(w.ServiceName))
		}
	}
	for _, s := range spec.Sites {
		if s.Port > 0 {
			fmt.Fprintf(&b, "    (name = %s, address = %s, http = (), service = %s),\n",
				capnpQuote("sock-"+s.ServiceName),
				capnpQuote(fmt.Sprintf("%s:%d", Loopback, s.Port)),
				capnpQuote(s.AssetsServiceName))
		}
	}
	if spec.ControlPort > 0 {
		fmt.Fprintf(&b, "    (name = \"control\", address = %s, http = (), service = \"control\"),\n",
			capnpQuote(fmt.Sprintf("%s:%d", Loopback, spec.ControlPort)))
	}
	b.WriteString("  ],\n")
	b.WriteString(");\n")
	return b.String(), nil
}
