package cloudflare

import (
	"fmt"
	"slices"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/resname"
)

// A server's or a job's trace export on Workers (D67, D64 amended;
// docs/stack-model.md, section 18.5). The runtime's ./workers-telemetry
// exports when OpenTelemetry's own variables, which a Worker reads as its
// string bindings, name an endpoint, and nothing else sets them, so the
// target sets them from a setting, as gcp's does:
//
//   - the environment's values take `telemetry`, `{ "endpoint": "<url>" }`,
//     which turns export on for each server and job, to that OTLP/HTTP
//     collector, and `sampleRatio`, which samples that share of the traces
//     that start in the Worker. Cloudflare has no OTLP endpoint of its own
//     for traces a Worker sends, so the endpoint is required;
//   - a server's or a job's settings take `telemetry: false`, which turns
//     its export off in an environment that turns it on, or `true`;
//   - the environment's `telemetry` takes `headersSecret` too, a stack
//     secret, `<Type>.<FIELD>` as a `Secret<T>` field's identity is
//     (section 4.2), whose value is the headers the collector takes, in
//     OTEL_EXPORTER_OTLP_HEADERS' form (`key=value,...`), such as its
//     token (#644).
//
// A Worker that exports gets plain_text bindings: OTEL_EXPORTER_OTLP_ENDPOINT,
// OTEL_SERVICE_NAME, its deployable's name, as the entrypoint's default is,
// and OTEL_RESOURCE_ATTRIBUTES: the environment (a preview member's name
// with its parameters), the provider, the account, and the bundle's digest
// as service.version, which the deploy pins; a Cloudflare Container's
// service.version is its image instead, by its repository as a part of its
// own, which the deploy pins to the image's digest as it does
// CONTAINER_IMAGE (stackdeploy.PinImages), as gcp writes its containers'
// (#644); with a sample ratio,
// OTEL_TRACES_SAMPLER and its argument too. With a headers secret it gets
// OTEL_EXPORTER_OTLP_HEADERS as a secrets_store_secret binding, which
// names the secret of the environment in its Secrets Store (SecretName) as
// a `Secret<T>` field's binding does, so the value lives in the store
// alone, never in the graph, the program or a binding's text. The
// deployable reads the secret (registry.Lowered.Secrets, telemetrySecrets),
// so `stack secrets set` asks for it and the deploy needs its value before
// the rollout, as it does a field's. The runtime's ./workers-telemetry
// awaits a headers variable that is a Secrets Store binding at the first
// flush, once per isolate, since a Worker runs no I/O at module scope; a
// Cloudflare Container's proxy awaits it with the rest of the container's
// variables (CONTAINER_ENV_KEYS, which list the OTEL_ bindings), for the
// Go or Rust process, which reads it as OpenTelemetry's own.
//
// Every Worker version of a server, job or drainer names
// WorkersCompatibilityFlags:
//
//   - nodejs_als: the runtime carries a span's context through
//     AsyncLocalStorage, which workerd gives under nodejs_als without the
//     rest of Node, whether or not the environment exports, since the
//     bundle is the same in every environment.
//   - global_fetch_strictly_public: global fetch() routes as a public
//     Internet request instead of failing with Cloudflare Error 1042
//     (HTTP 404) when a Worker fetches another Worker on the same zone or
//     workers.dev subdomain.

// WorkersCompatibilityFlags are the compatibility flags every Worker
// version of a server, job or drainer names:
//
//   - nodejs_als: workerd's AsyncLocalStorage alone, which the runtime's
//     ./workers-telemetry imports as node:async_hooks. workerd gives node:
//     modules with no flag from compatibility date 2026-08-04,
//     CompatibilityDate among them; the flag keeps a server whose settings
//     name an earlier date running.
//   - global_fetch_strictly_public: ensures global fetch() routes through
//     Cloudflare's public front door so Workers can call sibling Workers on
//     the same account's workers.dev subdomain or zone without Error 1042.
var WorkersCompatibilityFlags = []string{"nodejs_als", "global_fetch_strictly_public"}

// The variables the target sets on a Worker that exports.
var telemetryVariables = []string{
	"OTEL_EXPORTER_OTLP_ENDPOINT",
	"OTEL_SERVICE_NAME",
	"OTEL_RESOURCE_ATTRIBUTES",
	"OTEL_TRACES_SAMPLER",
	"OTEL_TRACES_SAMPLER_ARG",
}

// telemetryValues is the schema of an environment's `telemetry` value. The
// endpoint is an https URL with no userinfo, query or fragment: the
// bindings are plain text, which the dashboard and Workers Logs show, and a
// span leaves the account in clear over http. http is taken for a
// collector on loopback alone, as under a local workerd.
const telemetryValues = `{
      "type": "object",
      "required": ["endpoint"],
      "properties": {
        "endpoint": {"type": "string", "pattern": "^(https://[^/?#@\\s,]+|http://(localhost|127\\.0\\.0\\.1|\\[::1\\])(:[0-9]+)?)(/[^?#\\s,]*)?$"},
        "sampleRatio": {"type": "number", "minimum": 0, "maximum": 1},
        "headersSecret": {"type": "string", "pattern": "^[A-Za-z_][A-Za-z0-9_]*\\.[A-Za-z_][A-Za-z0-9_]*$"}
      },
      "additionalProperties": false
    }`

// headersVariable is the binding a collector's headers reach the runtime
// in, from the environment's headers secret.
const headersVariable = "OTEL_EXPORTER_OTLP_HEADERS"

// telemetrySettings is how a Worker exports its traces, when it does.
type telemetrySettings struct {
	endpoint    string
	sampleRatio float64
	sampled     bool

	// headersSecret is the ID of the stack secret whose value is the
	// collector's headers, or empty for none.
	headersSecret string
}

// telemetryOf returns how deployable d of env exports its traces, or nil
// when it does not. It refuses a deployable that turns export on in an
// environment whose telemetry names no endpoint.
func telemetryOf(env registry.StackEnvironment, d ir.ResolvedDeployable) (*telemetrySettings, error) {
	envTelemetry, envOn := env.Values["telemetry"].(map[string]any)
	on := envOn
	if setting, ok := d.Settings["telemetry"].(bool); ok {
		on = setting
	}
	if !on {
		return nil, nil
	}
	endpoint, _ := envTelemetry["endpoint"].(string)
	if endpoint == "" {
		return nil, fmt.Errorf("%s %s turns telemetry on, and environment %s names no endpoint for it; set telemetry: { endpoint } beside accountId, the OTLP/HTTP collector Workers export to", d.Kind, d.Name, env.Name)
	}
	t := &telemetrySettings{endpoint: endpoint}
	if ratio, ok := envTelemetry["sampleRatio"].(float64); ok {
		t.sampleRatio, t.sampled = ratio, true
	}
	t.headersSecret, _ = envTelemetry["headersSecret"].(string)
	return t, nil
}

// telemetrySecrets returns the stack secrets deployable d of env reads for
// its trace export, its headers secret, which a platform's Lowered names.
// telemetryOf's error is the version's to report.
func telemetrySecrets(env registry.StackEnvironment, d ir.ResolvedDeployable) []string {
	if t, err := telemetryOf(env, d); err == nil && t != nil && t.headersSecret != "" {
		return []string{t.headersSecret}
	}
	return nil
}

// addTelemetry adds to version the bindings of the trace export of
// deployable d, when it exports, and refuses a binding of d's config that
// names one of them.
func addTelemetry(env registry.StackEnvironment, v accountValues, d ir.ResolvedDeployable, version map[string]any) error {
	bindings, err := telemetryBindings(env, v, d, "")
	if err != nil {
		return err
	}
	for _, b := range bindings {
		if err := addBinding(version, b); err != nil {
			return fmt.Errorf("%s %s: %w", d.Kind, d.Name, err)
		}
	}
	return nil
}

// telemetryBindings returns the bindings of the trace export of deployable
// d, none when it does not export, and refuses a binding of d's config
// that names one of them. image is the repository of a Cloudflare
// Container's image, its service.version, or empty for a Worker's bundle,
// whose digest is.
func telemetryBindings(env registry.StackEnvironment, v accountValues, d ir.ResolvedDeployable, image string) ([]map[string]any, error) {
	t, err := telemetryOf(env, d)
	if err != nil || t == nil {
		return nil, err
	}
	names := telemetryVariables
	if t.headersSecret != "" {
		names = append(slices.Clone(names), headersVariable)
	}
	for _, b := range d.Bindings {
		if slices.Contains(names, b.Field) {
			return nil, fmt.Errorf("binding %s: the target sets %s itself, since the environment's telemetry turns export on (D67, D64 amended)", b.Field, b.Field)
		}
	}
	attributes := resname.Join("deployment.environment.name=", resname.Suffixed(env, env.Name, "-"),
		",cloud.provider=cloudflare,cloud.platform=cloudflare_workers,cloud.account.id=", v.accountID,
		",service.version=")
	if image == "" {
		// The bundle's digest, which the deploy pins.
		attributes = resname.Join(attributes, "sha256:", ir.BundleDigestToken)
	} else {
		// The image as a part of its own, which join would fold into the
		// text before it, so the deploy pins it to its digest here as it
		// does CONTAINER_IMAGE (stackdeploy.PinImages).
		var parts ir.Concat
		if c, ok := attributes.(ir.Concat); ok {
			parts = append(parts, c...)
		} else {
			parts = append(parts, attributes)
		}
		attributes = append(parts, image)
	}
	bindings := []map[string]any{
		{"type": bindingPlainText, "name": "OTEL_EXPORTER_OTLP_ENDPOINT", "text": t.endpoint},
		{"type": bindingPlainText, "name": "OTEL_SERVICE_NAME", "text": d.Name},
		{"type": bindingPlainText, "name": "OTEL_RESOURCE_ATTRIBUTES", "text": attributes},
	}
	if t.sampled {
		bindings = append(bindings,
			map[string]any{"type": bindingPlainText, "name": "OTEL_TRACES_SAMPLER", "text": "parentbased_traceidratio"},
			map[string]any{"type": bindingPlainText, "name": "OTEL_TRACES_SAMPLER_ARG", "text": fmt.Sprint(t.sampleRatio)},
		)
	}
	if t.headersSecret != "" {
		if v.secretsStoreID == "" {
			return nil, fmt.Errorf("%s %s reads its telemetry's headers secret %s from the account's Secrets Store, and environment %s records no secretsStoreId; run stack bootstrap %s, which finds or creates the store and records its id beside accountId", d.Kind, d.Name, t.headersSecret, env.Name, env.Name)
		}
		bindings = append(bindings, map[string]any{
			"type":       bindingSecretsStore,
			"name":       headersVariable,
			"storeId":    v.secretsStoreID,
			"secretName": SecretName(env.Stack, env.Name, t.headersSecret),
		})
	}
	return bindings, nil
}
