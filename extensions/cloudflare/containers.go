package cloudflare

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Cloudflare Containers platforms (`cloudflare.container` for HTTP servers,
// `cloudflare.container-worker` for background workers, and
// `cloudflare.container-app` for `@app` HTTP programs): unlike
// `cloudflare.workers`, which runs V8 isolates with no socket or companion
// process support, a Cloudflare Container runs a full Linux OCI image backed
// by a Worker + Durable Object shim (`container-proxy.js`).
//
// All container platforms support Go, TypeScript, and Rust images
// (`ir.ArtifactImage`) and private overlay network attachments in
// `in-container` mode (PID 1 wrapper via `superschematic-net-tailscale --exec`).
// `cloudflare.workers`, `cloudflare.cron`, `cloudflare.drainer`, and
// `cloudflare.sites` intentionally declare no NetworkModes so attaching a
// plain Worker to a private overlay network fails offline during resolution
// with an actionable suggestion to switch to `cloudflare.container`.

// Container, ContainerWorker, and ContainerApp are the Cloudflare Containers
// platform names.
const (
	Container       = "cloudflare.container"
	ContainerWorker = "cloudflare.container-worker"
	ContainerApp    = "cloudflare.container-app"
)

// Connectors for Cloudflare Containers.
const (
	ContainerHTTPConnector             = "cloudflare.container-container"
	ContainerToWorkersConnector        = "cloudflare.container-workers"
	WorkersToContainerConnector        = "cloudflare.workers-container"
	CronToContainerConnector           = "cloudflare.cron-container"
	DrainerToContainerConnector        = "cloudflare.drainer-container"
	SiteContainerConnector             = "cloudflare.site-container"
	ContainerR2Connector               = "cloudflare.container-r2"
	ContainerHyperdriveConnector       = "cloudflare.container-hyperdrive"
	ContainerWorkerHTTPConnector       = "cloudflare.container-worker-container"
	ContainerWorkerToWorkersConnector  = "cloudflare.container-worker-workers"
	ContainerWorkerR2Connector         = "cloudflare.container-worker-r2"
	ContainerWorkerHyperdriveConnector = "cloudflare.container-worker-hyperdrive"
	ContainerAppHTTPConnector          = "cloudflare.container-app-container"
	ContainerAppToWorkersConnector     = "cloudflare.container-app-workers"
	ContainerAppR2Connector            = "cloudflare.container-app-r2"
	ContainerAppHyperdriveConnector    = "cloudflare.container-app-hyperdrive"
)

// Embedded Worker shim and Durable Object configuration constants.
const (
	ContainerModule         = "container-proxy.js"
	ContainerClassName      = "AppContainer"
	ContainerBindingName    = "APP_CONTAINER"
	ContainerImageBinding   = "CONTAINER_IMAGE"
	ContainerPortBinding    = "CONTAINER_PORT"
	ContainerTypeBinding    = "CONTAINER_INSTANCE_TYPE"
	ContainerMaxBinding     = "CONTAINER_MAX_INSTANCES"
	ContainerSleepBinding   = "CONTAINER_SLEEP_AFTER"
	ContainerKeepAliveBind  = "CONTAINER_KEEP_ALIVE"
	ContainerModeBinding    = "CONTAINER_MODE"
	ContainerEnvKeysBinding = "CONTAINER_ENV_KEYS"
	// ContainerReadinessBinding is the readiness path an app's `@app`
	// declares (ir.ResolvedApp.Readiness), which the proxy waits to answer
	// 200 before it forwards a request; a container without it is ready
	// once /healthz answers below 500 (#654).
	ContainerReadinessBinding = "CONTAINER_READINESS"

	bindingDurableObject = "durable_object_namespace"

	defaultContainerPort         = 8080
	defaultContainerInstanceType = "standard-1"
	defaultContainerMaxInstances = 1
	defaultContainerSleepAfter   = "10m"
)

//go:embed container-proxy.js
var containerProxyScript string

// ContainerProxyScript returns the embedded Worker + Durable Object proxy
// script run by every Cloudflare Container deployable.
func ContainerProxyScript() string { return containerProxyScript }

// containerSettings is the JSON Schema of a server's settings on
// `cloudflare.container`.
const containerSettings = `{
  "type": "object",
  "properties": {
    "instanceType": {"enum": ["lite", "basic", "standard-1", "standard-2", "standard-3", "standard-4"]},
    "minInstances": {"type": "integer", "minimum": 0, "maximum": 100},
    "maxInstances": {"type": "integer", "minimum": 1, "maximum": 100},
    "sleepAfter": {"type": "string", "pattern": "^[0-9]+(ms|s|m|h)$"},
    "port": {"type": "integer", "minimum": 1, "maximum": 65535},
    "logs": {"type": "boolean"},
    "compatibilityDate": {"type": "string", "pattern": "^[0-9]{4}-[0-9]{2}-[0-9]{2}$"},
    "telemetry": {"type": "boolean"},
    "subdomain": {"type": "string", "pattern": "` + subdomainPattern + `"}
  },
  "additionalProperties": false
}`

// containerWorkerSettings is the JSON Schema of a worker's settings on
// `cloudflare.container-worker`.
const containerWorkerSettings = `{
  "type": "object",
  "properties": {
    "instanceType": {"enum": ["lite", "basic", "standard-1", "standard-2", "standard-3", "standard-4"]},
    "sleepAfter": {"type": "string", "pattern": "^[0-9]+(ms|s|m|h)$"},
    "logs": {"type": "boolean"},
    "compatibilityDate": {"type": "string", "pattern": "^[0-9]{4}-[0-9]{2}-[0-9]{2}$"},
    "telemetry": {"type": "boolean"}
  },
  "additionalProperties": false
}`

// noContainerIdentity is why a server on cloudflare.container serves an API
// over the user model only when its authDb is on Hyperdrive: containers
// connect to Postgres through Hyperdrive and have no D1 connector.
const noContainerIdentity = "a Container's identity store runs on Postgres through Hyperdrive (" + HyperdrivePlatform + "), and containers do not bind D1; list postgres first in the authDb's DB service, which puts it on " + HyperdrivePlatform

func containerPlatform() registry.PlatformSpec {
	return registry.PlatformSpec{
		Name:              Container,
		Kind:              ir.DeployableServer,
		Languages:         []string{registry.APILanguageGo, registry.APILanguageTypeScript, registry.APILanguageRust},
		Artifact:          ir.ArtifactImage,
		NetworkModes:      []registry.NetworkMode{registry.NetworkModeInContainer},
		Settings:          json.RawMessage(containerSettings),
		NoIdentity:        noContainerIdentity,
		NameOf:            workerName,
		AddressOf:         workerAddress,
		PublicAddressOf:   workerPublicAddress,
		Lower:             lowerContainerServer,
		IdentityDatabases: []string{HyperdrivePlatform},
	}
}

func containerWorkerPlatform() registry.PlatformSpec {
	return registry.PlatformSpec{
		Name:         ContainerWorker,
		Kind:         ir.DeployableWorker,
		Languages:    []string{registry.APILanguageGo, registry.APILanguageTypeScript, registry.APILanguageRust},
		Artifact:     ir.ArtifactImage,
		NetworkModes: []registry.NetworkMode{registry.NetworkModeInContainer},
		Settings:     json.RawMessage(containerWorkerSettings),
		NameOf:       workerName,
		AddressOf:    func(registry.PlatformContext) any { return nil },
		Lower:        lowerContainerWorker,
	}
}

func containerAppPlatform() registry.PlatformSpec {
	return registry.PlatformSpec{
		Name:              ContainerApp,
		Kind:              ir.DeployableApp,
		Languages:         []string{registry.APILanguageGo, registry.APILanguageTypeScript, registry.APILanguageRust},
		Artifact:          ir.ArtifactImage,
		NetworkModes:      []registry.NetworkMode{registry.NetworkModeInContainer},
		Settings:          json.RawMessage(containerSettings),
		NoIdentity:        noContainerIdentity,
		NameOf:            workerName,
		AddressOf:         containerAppAddress,
		PublicAddressOf:   containerAppPublicAddress,
		Lower:             lowerContainerApp,
		IdentityDatabases: []string{HyperdrivePlatform},
	}
}

func containerAppAddress(ctx registry.PlatformContext) any {
	if app := ctx.Deployable.App; app == nil || !app.Enabled {
		return nil
	}
	return workerAddress(ctx)
}

func containerAppPublicAddress(ctx registry.PlatformContext) any {
	if app := ctx.Deployable.App; app == nil || !app.Enabled {
		return nil
	}
	return workerPublicAddress(ctx)
}

// ContainerImageRepo returns the Cloudflare Container Registry repository path
// for a container deployable (`registry.cloudflare.com/<account>/<stack>-<deployable>`).
// Written into CONTAINER_IMAGE so `stack.PinImages` pins it to `@sha256:<digest>`.
func ContainerImageRepo(accountID, stack, deployable string) string {
	return "registry.cloudflare.com/" + accountID + "/" + kebab(stack) + "-" + kebab(deployable)
}

func lowerContainerServer(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	env := ctx.Environment
	v := targetValuesOf(env.Values)
	if err := checkWorkerName("the Container Worker of server "+d.Name, d.ResourceName, workerNameParts(env, d, "the deployable")); err != nil {
		return registry.Lowered{}, err
	}
	if err := checkSubdomainSetting("server", d, env); err != nil {
		return registry.Lowered{}, err
	}
	workersDev := d.Exposed && env.Domain == ""
	if workersDev && v.workersSubdomain == "" {
		return registry.Lowered{}, fmt.Errorf("server %s is exposed without a domain, at workers.dev, and environment %s records no workersSubdomain; run stack bootstrap %s, which records the account's workers.dev subdomain beside accountId, or set a domain", d.Name, env.Name, env.Name)
	}
	version, err := containerVersion(ctx, v, "server")
	if err != nil {
		return registry.Lowered{}, err
	}
	waits, err := addWakes(d, v, version, false)
	if err != nil {
		return registry.Lowered{}, err
	}
	out := registry.Lowered{Resources: workerNodes(d, v, workersDev, settingBool(d.Settings, "logs", true), version)}
	out.Resources[0].DependsOn = bindingDependencies(d)
	waitForWakes(out.Resources, waits)
	if d.Exposed && env.Domain != "" {
		out.Resources = append(out.Resources, customDomain(d, v, env))
	}
	out.Secrets = telemetrySecrets(env, d)
	return out, nil
}

func lowerContainerWorker(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	env := ctx.Environment
	v := targetValuesOf(env.Values)
	run := d.Worker
	if run == nil {
		return registry.Lowered{}, fmt.Errorf("worker %s has no run", d.Name)
	}
	if run.TickSeconds > 0 {
		return registry.Lowered{}, registry.Unrealizable("worker %s sets tick in environment %s, and %s runs a continuous container process rather than a scheduled drainer; leave tick out or place the worker on %s", d.Name, env.Name, ContainerWorker, Drainer)
	}
	if err := checkWorkerName("the Container Worker of worker "+d.Name, d.ResourceName, workerNameParts(env, d, "the worker")); err != nil {
		return registry.Lowered{}, err
	}
	version, err := containerVersion(ctx, v, "worker")
	if err != nil {
		return registry.Lowered{}, err
	}
	if err := addBinding(version, map[string]any{
		"type": bindingPlainText,
		"name": ir.WorkerConcurrencyVariable,
		"text": strconv.Itoa(run.Concurrency),
	}); err != nil {
		return registry.Lowered{}, fmt.Errorf("worker %s: %w", d.Name, err)
	}
	waits, err := addWakes(d, v, version, true)
	if err != nil {
		return registry.Lowered{}, err
	}
	out := registry.Lowered{Resources: workerNodes(d, v, false, settingBool(d.Settings, "logs", true), version)}
	out.Resources[0].DependsOn = bindingDependencies(d)
	waitForWakes(out.Resources, waits)
	out.Secrets = telemetrySecrets(env, d)
	return out, nil
}

func lowerContainerApp(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	if d.App == nil {
		return registry.Lowered{}, fmt.Errorf("app %s has no run", d.Name)
	}
	if !d.App.Enabled {
		return registry.Lowered{}, nil
	}
	env := ctx.Environment
	v := targetValuesOf(env.Values)
	if err := checkWorkerName("the Container Worker of app "+d.Name, d.ResourceName, workerNameParts(env, d, "the app")); err != nil {
		return registry.Lowered{}, err
	}
	if err := checkSubdomainSetting("app", d, env); err != nil {
		return registry.Lowered{}, err
	}
	workersDev := d.Exposed && env.Domain == ""
	if workersDev && v.workersSubdomain == "" {
		return registry.Lowered{}, fmt.Errorf("app %s is exposed without a domain, at workers.dev, and environment %s records no workersSubdomain; run stack bootstrap %s, which records the account's workers.dev subdomain beside accountId, or set a domain", d.Name, env.Name, env.Name)
	}
	version, err := containerVersion(ctx, v, "app")
	if err != nil {
		return registry.Lowered{}, err
	}
	waits, err := addWakes(d, v, version, false)
	if err != nil {
		return registry.Lowered{}, err
	}
	out := registry.Lowered{Resources: workerNodes(d, v, workersDev, settingBool(d.Settings, "logs", true), version)}
	out.Resources[0].DependsOn = bindingDependencies(d)
	waitForWakes(out.Resources, waits)
	if d.Exposed && env.Domain != "" {
		out.Resources = append(out.Resources, customDomain(d, v, env))
	}
	out.Secrets = telemetrySecrets(env, d)
	return out, nil
}

// containerVersion builds the WorkerVersion properties for a Cloudflare
// Container deployable: embedded container-proxy.js, Durable Object container
// class declaration + SQLite migration, CONTAINER_* metadata bindings, all
// resolved app bindings, and in-container private network bindings.
func containerVersion(ctx registry.PlatformContext, v accountValues, mode string) (map[string]any, error) {
	d := ctx.Deployable
	env := ctx.Environment

	if len(d.Networks) > 1 {
		var names []string
		for _, att := range d.Networks {
			names = append(names, att.Network)
		}
		return nil, registry.Unrealizable("%s %s attaches to %d private networks (%s) on %s, which runs one in-container network companion as PID 1; split the deployable across networks or deploy it on a sidecar-capable platform such as gcp.cloudrun",
			d.Kind, d.Name, len(d.Networks), strings.Join(names, ", "), d.Platform)
	}

	bindings, err := configBindings(ctx, v)
	if err != nil {
		return nil, err
	}
	// The trace export's bindings, when it exports, reach the container's
	// process as its config's do, a headers secret among them, and name
	// the image as service.version, which the deploy pins (#644).
	telemetry, err := telemetryBindings(env, v, d, ContainerImageRepo(v.accountID, env.Stack, d.Name))
	if err != nil {
		return nil, err
	}
	for _, b := range telemetry {
		bindings = append(bindings, b)
	}

	// Track which binding names must be forwarded as container process env vars.
	var envKeys []string
	for _, b := range bindings {
		m := b.(map[string]any)
		switch m["type"] {
		case bindingPlainText, bindingSecretText, bindingSecretsStore:
			envKeys = append(envKeys, m["name"].(string))
		}
	}

	keepAlive := mode == "worker"
	if minInst, ok := wholeNumber(d.Settings["minInstances"]); ok && minInst >= 1 {
		keepAlive = true
	}

	for _, att := range d.Networks {
		if att.Mode != ir.NetworkModeInContainer {
			return nil, fmt.Errorf("%s %s: %s supports only %q network mode, got %q for network %s", d.Kind, d.Name, d.Platform, ir.NetworkModeInContainer, att.Mode, att.Network)
		}
		if att.Runtime == nil || att.Runtime.Image == "" {
			return nil, fmt.Errorf("%s %s: network %s attachment is missing companion runtime image", d.Kind, d.Name, att.Network)
		}
		if att.Inbound != nil {
			keepAlive = true
		}
		for _, k := range slices.Sorted(maps.Keys(att.Runtime.Env)) {
			val, err := containerEnvValue(att.Runtime.Env[k])
			if err != nil {
				return nil, fmt.Errorf("%s %s: network %s env %s: %w", d.Kind, d.Name, att.Network, k, err)
			}
			bindings = append(bindings, map[string]any{
				"type": bindingPlainText,
				"name": k,
				"text": val,
			})
			envKeys = append(envKeys, k)
		}
		for _, ref := range att.Runtime.Secrets {
			if ref.Env == "" || ref.Value == nil {
				return nil, fmt.Errorf("%s %s: network %s secret ref is missing env name or value", d.Kind, d.Name, att.Network)
			}
			bindings = append(bindings, map[string]any{
				"type": bindingSecretText,
				"name": ref.Env,
				"text": ref.Value,
			})
			envKeys = append(envKeys, ref.Env)
		}
	}

	if mode == "worker" {
		envKeys = append(envKeys, ir.WorkerConcurrencyVariable)
	}
	slices.Sort(envKeys)
	envKeys = slices.Compact(envKeys)
	envKeysJSON, err := json.Marshal(envKeys)
	if err != nil {
		return nil, err
	}

	port := defaultContainerPort
	if p, ok := wholeNumber(d.Settings["port"]); ok && p > 0 {
		port = int(p)
	}
	maxInstances := defaultContainerMaxInstances
	if m, ok := wholeNumber(d.Settings["maxInstances"]); ok && m > 0 {
		maxInstances = int(m)
	}
	if minInst, ok := wholeNumber(d.Settings["minInstances"]); ok && int(minInst) > maxInstances {
		maxInstances = int(minInst)
	}
	instanceType := settingString(d.Settings, "instanceType", defaultContainerInstanceType)
	sleepAfter := settingString(d.Settings, "sleepAfter", defaultContainerSleepAfter)
	if keepAlive {
		sleepAfter = "0s"
	}

	metaBindings := []any{
		map[string]any{"type": bindingDurableObject, "name": ContainerBindingName, "className": ContainerClassName},
		map[string]any{"type": bindingPlainText, "name": ContainerImageBinding, "text": ContainerImageRepo(v.accountID, env.Stack, d.Name)},
		map[string]any{"type": bindingPlainText, "name": ContainerPortBinding, "text": strconv.Itoa(port)},
		map[string]any{"type": bindingPlainText, "name": ContainerTypeBinding, "text": instanceType},
		map[string]any{"type": bindingPlainText, "name": ContainerMaxBinding, "text": strconv.Itoa(maxInstances)},
		map[string]any{"type": bindingPlainText, "name": ContainerSleepBinding, "text": sleepAfter},
		map[string]any{"type": bindingPlainText, "name": ContainerKeepAliveBind, "text": strconv.FormatBool(keepAlive)},
		map[string]any{"type": bindingPlainText, "name": ContainerModeBinding, "text": mode},
		map[string]any{"type": bindingPlainText, "name": ContainerEnvKeysBinding, "text": string(envKeysJSON)},
	}
	if d.App != nil && d.App.Readiness != "" {
		metaBindings = append(metaBindings, map[string]any{"type": bindingPlainText, "name": ContainerReadinessBinding, "text": d.App.Readiness})
	}
	bindings = append(bindings, metaBindings...)
	slices.SortStableFunc(bindings, func(a, b any) int {
		return strings.Compare(a.(map[string]any)["name"].(string), b.(map[string]any)["name"].(string))
	})
	for i := 1; i < len(bindings); i++ {
		if name := bindings[i].(map[string]any)["name"]; name == bindings[i-1].(map[string]any)["name"] {
			return nil, fmt.Errorf("%s %s has two bindings named %s", d.Kind, d.Name, name)
		}
	}

	version := map[string]any{
		"mainModule": ContainerModule,
		"modules": []any{map[string]any{
			"name":          ContainerModule,
			"contentType":   "application/javascript+module",
			"contentBase64": base64.StdEncoding.EncodeToString([]byte(containerProxyScript)),
		}},
		"compatibilityDate": settingString(d.Settings, "compatibilityDate", CompatibilityDate),
		"containers": []any{map[string]any{
			"className": ContainerClassName,
		}},
		"exports": map[string]any{
			ContainerClassName: map[string]any{
				"type":    "durable-object",
				"storage": "sqlite",
			},
		},
		"bindings": bindings,
	}
	return version, nil
}

func containerEnvValue(v any) (any, error) {
	switch v.(type) {
	case string, ir.Output, ir.Concat, ir.Parameter, ir.Config:
		return v, nil
	default:
		return literalValue(v)
	}
}

// hasContainers reports whether any active deployable in env runs on a
// Cloudflare Containers platform.
func hasContainers(env *ir.ResolvedEnvironment) bool {
	if env == nil {
		return false
	}
	for _, d := range env.Deployables {
		switch d.Platform {
		case Container, ContainerWorker:
			return true
		case ContainerApp:
			if d.App == nil || d.App.Enabled {
				return true
			}
		}
	}
	return false
}
