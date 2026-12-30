package cloudflare

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/resname"
)

// The Workers platform (section 18.2, D64): a TypeScript server is a
// Cloudflare Worker named after its stack, its environment and the
// deployable (names.go), which runs the bundle its
// package's bundle.ts writes (section 18.5). A Worker is three nodes:
//
//   - the `worker`, in infrastructure, so a callee exists before any
//     caller's version binds to it, with Workers Logs on unless the
//     settings turn them off, workers.dev on only for an exposed server
//     without a domain, and previews off;
//   - a `workerVersion` per rollout, which holds the bundle's files, each a
//     contentFile the deploy places beside the program
//     (ir.BundlePath) with its pinned hash (ir.BundleFileToken), the
//     compatibility date, the CPU limit and placement the settings give,
//     and the server's config as bindings;
//   - a `workersDeployment` sending all traffic to that version.
//
// An exposed server under a domain gets a `workersCustomDomain` for
// `<label>.<domain>` in the exposure step, whose record and certificate
// Cloudflare writes: the platform returns no DNS records (section 18.11).

// Workers runs TypeScript servers as Cloudflare Workers.
const Workers = "cloudflare.workers"

// The resource types of a Worker, pinned in schemas/ at ProviderVersion
// but TypeWorkersRoute, which no platform emits and the policy
// nothing-public-unless-exposed names.
const (
	TypeWorker              = "cloudflare:index/worker:Worker"
	TypeWorkerVersion       = "cloudflare:index/workerVersion:WorkerVersion"
	TypeWorkersDeployment   = "cloudflare:index/workersDeployment:WorkersDeployment"
	TypeWorkersCustomDomain = "cloudflare:index/workersCustomDomain:WorkersCustomDomain"
	TypeWorkersRoute        = "cloudflare:index/workersRoute:WorkersRoute"
)

// The files of a server's bundle, the names its bundle.ts writes and the
// version's modules carry (section 18.5): the main module, its source map,
// superscalar's WebAssembly module, which the main module imports as
// `./superscalar_wasm_bg.wasm`, when the deployable runs table behaviors
// (D103, #600), the behaviors' core's WebAssembly module, imported as
// `./superschematic_rules_wasm.wasm`, when the deployable serves a
// version graph (D138, #592), the version graph core's WebAssembly module,
// imported as `./superschematic_versiongraph.wasm`, and when the
// deployable settles a formula's source (#1314), the formula evaluator's
// engine, QuickJS built to WebAssembly, imported as
// `./superschematic_formulas_quickjs.wasm`.
const (
	MainModule             = "main.js"
	SourceMap              = "main.js.map"
	WasmModule             = "superscalar_wasm_bg.wasm"
	RulesWasmModule        = "superschematic_rules_wasm.wasm"
	VersionGraphWasmModule = "superschematic_versiongraph.wasm"
	FormulasWasmModule     = "superschematic_formulas_quickjs.wasm"
)

// BundleModules are the files of a server's bundle, the main module first,
// with the content type each is uploaded as.
var BundleModules = []struct{ Name, ContentType string }{
	{MainModule, "application/javascript+module"},
	{SourceMap, "application/source-map"},
	{WasmModule, "application/wasm"},
}

// CompatibilityDate is the Workers runtime's compatibility date a Worker's
// version names unless its settings name another: the date the runtime
// behaves as of, which the extension moves with its tests.
const CompatibilityDate = "2026-09-15"

// noIdentity is why a server on Workers serves an API over the user model
// only when its authDb is on Hyperdrive or D1 (D50, D92).
const noIdentity = "a Worker's identity store runs on Postgres through Hyperdrive (" + HyperdrivePlatform + ") or on D1 (" + D1Platform + ") (D50, D92)"

// workersSettings is the schema of a server's settings on Workers (section
// 18.1):
//
//   - logs, Workers Logs, on by default;
//   - compatibilityDate, which CompatibilityDate is by default;
//   - cpuMs, the CPU time a request may take, Cloudflare's default when
//     unset;
//   - placement, `smart` for Smart Placement, which runs the Worker near
//     the backends it calls;
//   - telemetry, which turns its trace export on or off against the
//     environment's (telemetry.go);
//   - subdomain, optional label(s) under the environment's domain in place
//     of the server's name (`api` gives `api.<domain>`, `""` serves at
//     `<domain>`).
const workersSettings = `{
  "type": "object",
  "properties": {
    "logs": {"type": "boolean"},
    "compatibilityDate": {"type": "string", "pattern": "^[0-9]{4}-[0-9]{2}-[0-9]{2}$"},
    "cpuMs": {"type": "integer", "minimum": 1, "maximum": 300000},
    "placement": {"enum": ["smart"]},
    "telemetry": {"type": "boolean"},
    "subdomain": {"type": "string", "pattern": "` + subdomainPattern + `"}
  },
  "additionalProperties": false
}`

// workersPlatform is the Workers platform's registration.
func workersPlatform() registry.PlatformSpec {
	return registry.PlatformSpec{
		Name:            Workers,
		Kind:            ir.DeployableServer,
		Languages:       []string{registry.APILanguageTypeScript},
		Artifact:        ir.ArtifactBundle,
		Settings:        json.RawMessage(workersSettings),
		NoIdentity:      noIdentity,
		NameOf:          workerName,
		AddressOf:       workerAddress,
		PublicAddressOf: workerPublicAddress,
		Lower:           lowerServer,

		// The identity runtime runs on Workers over Postgres through
		// Hyperdrive or over D1, hashing with its portable argon2id (D92).
		IdentityDatabases: []string{HyperdrivePlatform, D1Platform},
	}
}

// workerName names a deployable's Worker after its stack, its environment
// and itself, `acme-shop-staging-shop-api`, or
// `acme-shop-preview-shop-api-pr123` under a parameter (names.go): one
// account may hold several stacks and environments.
func workerName(ctx registry.PlatformContext) any {
	return accountName(ctx.Environment, ctx.Deployable.Name)
}

// workerNameParts are what a Worker's name joins, which a refusal of a
// long one names.
func workerNameParts(env registry.StackEnvironment, d ir.ResolvedDeployable, what string) []namePart {
	return partsOf(env, what, d.Name)
}

// workerAddress is how an edge reaches a Worker: through a service
// binding to it, whose requests carry a URL whose host is the Worker's name
// and goes nowhere else (section 18.2).
func workerAddress(ctx registry.PlatformContext) any {
	return resname.Join("https://", ctx.Deployable.ResourceName)
}

// workerPublicAddress is where a browser reaches an exposed Worker: under
// a domain, `https://<hostname>`, its custom domain (customHostname, which
// defaults to `<label>.<domain>` and honors the `subdomain` setting);
// without one, `https://<name>.<workersSubdomain>.workers.dev`, the
// Worker's name. An environment whose values record no workersSubdomain
// gives it none, and lowerServer refuses it. A Worker that is not exposed
// has none.
func workerPublicAddress(ctx registry.PlatformContext) any {
	d := ctx.Deployable
	if !d.Exposed {
		return nil
	}
	if domain := ctx.Environment.Domain; domain != "" {
		return resname.Join("https://", customHostname(ctx.Environment, d))
	}
	v := targetValuesOf(ctx.Environment.Values)
	if v.workersSubdomain == "" {
		return nil
	}
	return resname.Join("https://", d.ResourceName, ".", v.workersSubdomain, ".workers.dev")
}

// lowerServer lowers a server to its Worker's three nodes (workerNodes),
// whose version runs its bundle (bundleVersion), and, when it is exposed
// under a domain, its custom domain. An exposed server without a domain is
// reached at workers.dev, which needs the account's workers.dev subdomain
// that bootstrap records.
func lowerServer(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	if d.Subscribable {
		return registry.Lowered{}, registry.Unrealizable(
			"server %s serves @subscribable operations (#696), which platform %s cannot realize yet because Cloudflare Workers lacks a persistent subscription carrier (tracked in #652); deploy this server on a container platform such as Cloud Run",
			d.Name, Workers,
		)
	}
	env := ctx.Environment
	v := targetValuesOf(env.Values)
	if err := checkWorkerName("the Worker of server "+d.Name, d.ResourceName, workerNameParts(env, d, "the deployable")); err != nil {
		return registry.Lowered{}, err
	}
	if err := checkSubdomainSetting("server", d, env); err != nil {
		return registry.Lowered{}, err
	}
	workersDev := d.Exposed && env.Domain == ""
	if workersDev && v.workersSubdomain == "" {
		return registry.Lowered{}, fmt.Errorf("server %s is exposed without a domain, at workers.dev, and environment %s records no workersSubdomain; run stack bootstrap %s, which records the account's workers.dev subdomain beside accountId, or set a domain", d.Name, env.Name, env.Name)
	}
	version, err := bundleVersion(ctx, v)
	if err != nil {
		return registry.Lowered{}, err
	}
	waits, err := addWakes(d, v, version, false)
	if err != nil {
		return registry.Lowered{}, err
	}
	out := registry.Lowered{Resources: workerNodes(d, v, workersDev, settingBool(d.Settings, "logs", true), version)}
	// The Worker waits for each Worker its service bindings name, so a
	// destroy removes it, with its bindings, first (calls.go).
	out.Resources[0].DependsOn = bindingDependencies(d)
	// Its version waits for each Workflow that wakes a worker (wakes.go) and
	// each memory store's deployment whose Durable Object class it binds.
	waitForWakes(out.Resources, waits)
	waitForMemoryStores(out.Resources, d)
	if d.Exposed && env.Domain != "" {
		out.Resources = append(out.Resources, customDomain(d, v, env))
	}
	out.Secrets = telemetrySecrets(env, d)
	return out, nil
}

// workerID, versionID, deploymentID and domainID are the IDs of a
// deployable's Worker nodes.
func workerID(deployable string) string     { return deployable + ".worker" }
func versionID(deployable string) string    { return deployable + ".version" }
func deploymentID(deployable string) string { return deployable + ".deployment" }
func domainID(deployable string) string     { return deployable + ".domain" }

// workerNodes returns a deployable's Worker (section 18.2): the worker in
// infrastructure, with Workers Logs as logs says, workers.dev as
// workersDev says, and previews off; a version holding version, the
// properties of what it runs; and a deployment sending all traffic to the
// version. A server's, a job's or a site's Worker is these three nodes.
func workerNodes(d ir.ResolvedDeployable, v accountValues, workersDev, logs bool, version map[string]any) []*ir.Resource {
	worker := workerID(d.Name)
	version["accountId"] = v.accountID
	version["workerId"] = ir.Output{Resource: worker, Name: "id"}
	return []*ir.Resource{
		{ID: worker, Type: TypeWorker, Phase: ir.PhaseInfrastructure, Properties: map[string]any{
			"accountId": v.accountID,
			"name":      d.ResourceName,
			"observability": map[string]any{
				"enabled": logs,
				"logs":    map[string]any{"enabled": logs, "invocationLogs": logs},
			},
			"subdomain": map[string]any{"enabled": workersDev, "previewsEnabled": false},
		}},
		{ID: versionID(d.Name), Type: TypeWorkerVersion, Properties: version},
		{ID: deploymentID(d.Name), Type: TypeWorkersDeployment, Properties: map[string]any{
			"accountId":  v.accountID,
			"scriptName": ir.Output{Resource: worker, Name: "name"},
			"strategy":   "percentage",
			"versions": []any{map[string]any{
				"percentage": 100,
				"versionId":  ir.Output{Resource: versionID(d.Name), Name: "id"},
			}},
		}},
	}
}

// customDomain is an exposed Worker's custom domain under the
// environment's domain (customHostname), in the exposure step (section
// 18.11). Cloudflare finds the zone by the hostname within the account,
// writes its record and issues its certificate.
func customDomain(d ir.ResolvedDeployable, v accountValues, env registry.StackEnvironment) *ir.Resource {
	return &ir.Resource{ID: domainID(d.Name), Type: TypeWorkersCustomDomain, Phase: ir.PhaseExposure, Properties: map[string]any{
		"accountId": v.accountID,
		"hostname":  customHostname(env, d),
		"service":   ir.Output{Resource: workerID(d.Name), Name: "name"},
	}}
}

// bundleVersion returns the version properties of a deployable that runs
// its bundle (section 18.5): the bundle's files as modules, each a
// contentFile under the program's artifacts with its pinned hash, main.js
// the main module; the compatibility date and WorkersCompatibilityFlags;
// the CPU limit and placement its settings give; its config as bindings
// (configBindings); and the bindings of its trace export, when it exports
// (addTelemetry).
func bundleVersion(ctx registry.PlatformContext, v accountValues) (map[string]any, error) {
	d := ctx.Deployable
	bindings, err := configBindings(ctx, v)
	if err != nil {
		return nil, err
	}
	modules := make([]any, 0, len(BundleModules)+3)
	for _, m := range BundleModules {
		modules = append(modules, map[string]any{
			"name":        m.Name,
			"contentType": m.ContentType,
			"contentFile": ir.BundlePath(d.Name, m.Name),
		})
	}
	if d.Rules {
		modules = append(modules, map[string]any{
			"name":        RulesWasmModule,
			"contentType": "application/wasm",
			"contentFile": ir.BundlePath(d.Name, RulesWasmModule),
		})
	}
	if d.VersionGraph {
		modules = append(modules, map[string]any{
			"name":        VersionGraphWasmModule,
			"contentType": "application/wasm",
			"contentFile": ir.BundlePath(d.Name, VersionGraphWasmModule),
		})
	}
	if d.Formulas {
		modules = append(modules, map[string]any{
			"name":        FormulasWasmModule,
			"contentType": "application/wasm",
			"contentFile": ir.BundlePath(d.Name, FormulasWasmModule),
		})
	}
	date := settingString(d.Settings, "compatibilityDate", CompatibilityDate)
	flags := slices.Clone(WorkersCompatibilityFlags)
	if date < NodeModulesDate && (bindsHyperdrive(bindings) || ctx.Identity) {
		// node-postgres and the identity runtime import Node's modules,
		// which an earlier date gives a Worker only under nodejs_compat (D92).
		flags = append(flags, nodeCompatFlag)
	}
	version := map[string]any{
		"mainModule":         MainModule,
		"modules":            modules,
		"compatibilityDate":  date,
		"compatibilityFlags": flags,
	}
	if len(bindings) > 0 {
		version["bindings"] = bindings
	}
	if err := addTelemetry(ctx.Environment, v, d, version); err != nil {
		return nil, err
	}
	if n, ok := d.Settings["cpuMs"]; ok {
		version["limits"] = map[string]any{"cpuMs": n}
	}
	if mode, ok := d.Settings["placement"].(string); ok {
		version["placement"] = map[string]any{"mode": mode}
	}
	return version, nil
}

// The binding types a version's config takes (section 18.2).
const (
	bindingPlainText    = "plain_text"
	bindingSecretText   = "secret_text"
	bindingSecretsStore = "secrets_store_secret"
	bindingD1           = "d1"
	bindingHyperdrive   = "hyperdrive"
	bindingService      = "service"
	bindingR2           = "r2_bucket"
)

// nodeCompatFlag is the compatibility flag that gives a Worker Node's
// modules under a compatibility date before NodeModulesDate.
const nodeCompatFlag = "nodejs_compat"

// bindsHyperdrive reports whether a version's bindings hold a Hyperdrive
// config's, whose Worker runs node-postgres (D92).
func bindsHyperdrive(bindings []any) bool {
	return slices.ContainsFunc(bindings, func(b any) bool { return b.(map[string]any)["type"] == bindingHyperdrive })
}

// configBindings returns a Worker's config as its version's bindings,
// sorted by name (section 18.2):
//
//   - a literal, a parameter, and each variable of a derived field
//     (ir.DerivedVariables) is a plain_text binding named as the variable,
//     which the runtime's stackEnvOf reads as a string;
//   - the variable of a secret member, such as an edge's signing key, is a
//     secret_text binding whose text references the output that holds it,
//     so its value lives in the provisioner's encrypted state and never in
//     the program;
//   - a `Secret<T>` field is a secrets_store_secret binding named after the
//     field, naming the environment's Secrets Store and the secret of the
//     environment (SecretName), which the entrypoint awaits once per
//     isolate;
//   - a derived value that names a binding (resourceBinding) adds it: a D1
//     database, a Hyperdrive config, a callee's Worker, an R2 bucket.
//
// A secret binding needs the store bootstrap records as secretsStoreId.
func configBindings(ctx registry.PlatformContext, v accountValues) ([]any, error) {
	d := ctx.Deployable
	env := ctx.Environment
	var out []any
	text := func(typ, name string, value any) {
		out = append(out, map[string]any{"type": typ, "name": name, "text": value})
	}
	for _, b := range d.Bindings {
		switch b.Source {
		case ir.BindingLiteral, ir.BindingPeer:
			value, err := literalValue(b.Value)
			if err != nil {
				return nil, fmt.Errorf("binding %s: %w", b.Field, err)
			}
			text(bindingPlainText, b.Field, value)
		case ir.BindingParameter:
			text(bindingPlainText, b.Field, ir.Parameter(b.Parameter))
		case ir.BindingSecret:
			if v.secretsStoreID == "" {
				return nil, fmt.Errorf("%s %s reads secret %s from the account's Secrets Store, and environment %s records no secretsStoreId; run stack bootstrap %s, which finds or creates the store and records its id beside accountId", d.Kind, d.Name, b.Secret, env.Name, env.Name)
			}
			out = append(out, map[string]any{
				"type":       bindingSecretsStore,
				"name":       b.Field,
				"storeId":    v.secretsStoreID,
				"secretName": SecretName(env.Stack, env.Name, b.Secret),
			})
		case ir.BindingDerived:
			vars, err := ir.DerivedVariables(b.Field, b.Value)
			if err != nil {
				return nil, fmt.Errorf("binding %s: %w", b.Field, err)
			}
			for _, variable := range vars {
				typ := bindingPlainText
				if variable.Secret {
					typ = bindingSecretText
				}
				text(typ, variable.Name, variable.Value)
			}
			res, err := resourceBinding(b.Field, b.Value)
			if err != nil {
				return nil, err
			}
			if res != nil {
				out = append(out, res)
			}
		default:
			return nil, fmt.Errorf("binding %s has source %q", b.Field, b.Source)
		}
	}
	slices.SortStableFunc(out, func(a, b any) int {
		return strings.Compare(a.(map[string]any)["name"].(string), b.(map[string]any)["name"].(string))
	})
	for i := 1; i < len(out); i++ {
		if name := out[i].(map[string]any)["name"]; name == out[i-1].(map[string]any)["name"] {
			return nil, fmt.Errorf("%s %s has two bindings named %s", d.Kind, d.Name, name)
		}
	}
	return out, nil
}

// resourceBinding returns the binding a derived value names, or nil for a
// value that names none (section 18.2):
//
//   - a database connection on D1, `d1: {binding, database}`, is a d1
//     binding named binding of the database's id;
//   - a database connection through Hyperdrive, `hyperdrive: {binding,
//     config}`, is a hyperdrive binding named binding of the config's id
//     (D92);
//   - a service endpoint whose `binding` is `{name, worker}` is a service
//     binding named name to the callee's Worker;
//   - a bucket connection whose `binding` is a name is an r2_bucket binding
//     of that name to the bucket its `name` names.
//
// The connectors of D1 databases, of databases on Hyperdrive, of calls
// between Workers and of R2 buckets derive them.
func resourceBinding(field string, value any) (map[string]any, error) {
	m, _ := value.(map[string]any)
	if m == nil {
		return nil, nil
	}
	bad := func(what string) error {
		return fmt.Errorf("binding %s: %s", field, what)
	}
	if d1, ok := m["d1"].(map[string]any); ok {
		name, _ := d1["binding"].(string)
		if name == "" || d1["database"] == nil {
			return nil, bad("a D1 connection names its binding and its database")
		}
		return map[string]any{"type": bindingD1, "name": name, "id": d1["database"]}, nil
	}
	if hyperdrive, ok := m["hyperdrive"].(map[string]any); ok {
		name, _ := hyperdrive["binding"].(string)
		if name == "" || hyperdrive["config"] == nil {
			return nil, bad("a Hyperdrive connection names its binding and its config")
		}
		return map[string]any{"type": bindingHyperdrive, "name": name, "id": hyperdrive["config"]}, nil
	}
	if do, ok := m["durableObject"].(map[string]any); ok {
		name, _ := do["binding"].(string)
		className, _ := do["className"].(string)
		if name == "" || className == "" || do["scriptName"] == nil {
			return nil, bad("a Durable Object memory store connection names its binding, className and scriptName")
		}
		return map[string]any{
			"type":       bindingDurableObject,
			"name":       name,
			"className":  className,
			"scriptName": do["scriptName"],
		}, nil
	}
	switch binding := m["binding"].(type) {
	case nil:
		return nil, nil
	case map[string]any:
		name, _ := binding["name"].(string)
		if name == "" || binding["worker"] == nil {
			return nil, bad("a service binding names itself and the callee's Worker")
		}
		return map[string]any{"type": bindingService, "name": name, "service": binding["worker"]}, nil
	case string:
		if binding == "" || m["name"] == nil {
			return nil, bad("an R2 binding names itself and the bucket")
		}
		return map[string]any{"type": bindingR2, "name": binding, "bucketName": m["name"]}, nil
	}
	return nil, bad(fmt.Sprintf("binding is %T, neither a service binding nor an R2 binding's name", m["binding"]))
}

// literalValue is a literal binding's value as a plain_text binding's
// text: a string or reference expression as it is, a number or a boolean
// in its JSON form.
func literalValue(v any) (any, error) {
	switch v := v.(type) {
	case string, ir.Parameter, ir.Output, ir.Concat:
		return v, nil
	default:
		data, err := json.Marshal(v)
		return string(data), err
	}
}

func settingString(settings map[string]any, key, def string) string {
	if s, ok := settings[key].(string); ok {
		return s
	}
	return def
}

func settingBool(settings map[string]any, key string, def bool) bool {
	if b, ok := settings[key].(bool); ok {
		return b
	}
	return def
}
