package gcp

import (
	"fmt"
	"net/url"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/resname"
)

// A deployable's trace export on gcp (D67, amended; docs/stack-model.md,
// section 7.5). The runtimes export when OpenTelemetry's own variables
// name an endpoint (D67), and nothing else on Cloud Run sets them, so the
// target sets them from a setting:
//
//   - the environment's values take `telemetry`, which turns export on for
//     each server, job and worker: `{}` sends to Cloud Trace's OTLP
//     endpoint, https://telemetry.googleapis.com, with the access token of
//     the deployable's own account, which each runtime gets from the
//     metadata server; `{ "endpoint": "<url>" }` sends to an OTLP/HTTP
//     collector there instead, with no token; `sampleRatio` samples that
//     share of the traces that start in the deployable; `headersSecret`,
//     beside an endpoint, names a stack secret, `<Type>.<FIELD>` as a
//     `Secret<T>` field's identity is (section 4.2), whose value is the
//     headers the collector takes, in OTEL_EXPORTER_OTLP_HEADERS' form
//     (`key=value,...`), such as its token (#644);
//   - a deployable's settings take `telemetry: false`, which turns export
//     off for it in an environment that turns it on, or `telemetry: true`,
//     which turns it on, to the environment's endpoint or Cloud Trace's,
//     in one that does not.
//
// A deployable that exports gets OTEL_EXPORTER_OTLP_ENDPOINT,
// OTEL_SERVICE_NAME, its name, as the entrypoint's default is, and
// OTEL_RESOURCE_ATTRIBUTES: the environment (a preview member's name with
// its parameters), the project, which Cloud Trace's endpoint reads the
// spans' project from, the provider and region, and the image, as the
// deploy pins it to its digest, as service.version; with a sample ratio,
// OTEL_TRACES_SAMPLER and its argument too; with a headers secret,
// OTEL_EXPORTER_OTLP_HEADERS from that secret in Secret Manager, as a
// `Secret<T>` field's variable is (secretNodes): the secret node, which a
// field of the same identity shares, an accessor grant for the
// deployable's account, and the variable's reference to its latest
// version, so no value reaches the graph, the program or a file. The
// deployable reads the secret (registry.Lowered.Secrets), so `stack secrets
// set` asks for it and the deploy needs its value before the rollout, as it
// does a field's. Go's, TypeScript's and Rust's runtimes read the variable
// as OpenTelemetry's own, so none changes; a headers secret that names an
// authorization header keeps a runtime from sending the account's token
// (D67, amended). One that exports to Cloud
// Trace gets the trace agent role on the project for its account, which
// holds telemetry.traces.write, and only then; and the bootstrap enables
// the Telemetry and Cloud Trace APIs for an environment with such a grant.

// CloudTraceEndpoint is Cloud Trace's OTLP endpoint, where a deployable
// exports when its environment's telemetry names no endpoint.
const CloudTraceEndpoint = "https://telemetry.googleapis.com"

// traceAgentRole is the role a deployable that exports to Cloud Trace
// holds on the project: it holds telemetry.traces.write, which the OTLP
// endpoint checks.
const traceAgentRole = "roles/cloudtrace.agent"

// The variables the target sets on a deployable that exports.
var telemetryVariables = []string{
	"OTEL_EXPORTER_OTLP_ENDPOINT",
	"OTEL_SERVICE_NAME",
	"OTEL_RESOURCE_ATTRIBUTES",
	"OTEL_TRACES_SAMPLER",
	"OTEL_TRACES_SAMPLER_ARG",
}

// headersVariable is the variable a collector's headers reach each runtime
// in, from the environment's headers secret.
const headersVariable = "OTEL_EXPORTER_OTLP_HEADERS"

// telemetrySettings is how a deployable exports its traces, when it does.
type telemetrySettings struct {
	// endpoint is the OTLP/HTTP endpoint it exports to.
	endpoint string

	// sampleRatio is the share of the traces that start in it it samples;
	// sampled is false for every trace.
	sampleRatio float64
	sampled     bool

	// headersSecret is the ID of the stack secret whose value is the
	// collector's headers, or empty for none.
	headersSecret string
}

// cloudTrace reports whether the endpoint is Google's, an https URL under
// googleapis.com, to which the runtimes send the account's access token,
// and so needs the trace agent role.
func (t telemetrySettings) cloudTrace() bool {
	u, err := url.Parse(t.endpoint)
	return err == nil && u.Scheme == "https" && googleHost(u.Hostname())
}

// googleHost reports whether host is googleapis.com or under it, the hosts
// the runtimes send the account's access token to.
func googleHost(host string) bool {
	host = strings.ToLower(host)
	return host == "googleapis.com" || strings.HasSuffix(host, ".googleapis.com")
}

// telemetryOf returns how the deployable d of env exports its traces, or
// nil when it does not. It refuses an http endpoint under googleapis.com,
// where the runtimes, which send the account's token over https alone,
// would send none and Google would refuse the spans.
func telemetryOf(env registry.StackEnvironment, d ir.ResolvedDeployable) (*telemetrySettings, error) {
	envTelemetry, envOn := env.Values["telemetry"].(map[string]any)
	on := envOn
	if setting, ok := d.Settings["telemetry"].(bool); ok {
		on = setting
	}
	if !on {
		return nil, nil
	}
	t := &telemetrySettings{endpoint: CloudTraceEndpoint}
	endpoint, _ := envTelemetry["endpoint"].(string)
	if endpoint != "" {
		t.endpoint = endpoint
	}
	if ratio, ok := envTelemetry["sampleRatio"].(float64); ok {
		t.sampleRatio, t.sampled = ratio, true
	}
	if secret, ok := envTelemetry["headersSecret"].(string); ok && secret != "" {
		if endpoint == "" {
			return nil, fmt.Errorf("environment %s's telemetry names headersSecret %s and no endpoint: the headers are a collector's, so name it in telemetry.endpoint; Cloud Trace takes the account's own token", env.Name, secret)
		}
		t.headersSecret = secret
	}
	if u, err := url.Parse(t.endpoint); err == nil && u.Scheme != "https" && googleHost(u.Hostname()) {
		return nil, fmt.Errorf("telemetry endpoint %s: Google's OTLP endpoint takes https alone, over which each runtime sends the account's access token; use https://%s", t.endpoint, u.Host)
	}
	return t, nil
}

// telemetryEnv returns the container's environment variables for t, and
// the nodes its headers secret needs, read by the account member, and
// refuses a binding of d that names one of the variables.
func telemetryEnv(env registry.StackEnvironment, v values, d ir.ResolvedDeployable, t *telemetrySettings, member ir.Output) ([]any, []*ir.Resource, error) {
	names := telemetryVariables
	if t.headersSecret != "" {
		names = append(slices.Clone(names), headersVariable)
	}
	for _, b := range d.Bindings {
		for _, name := range names {
			if b.Field == name {
				return nil, nil, fmt.Errorf("binding %s: the target sets %s itself, since the environment's telemetry turns export on (D67, amended)", b.Field, name)
			}
		}
	}
	var attributes ir.Concat
	switch prefix := resname.Join("deployment.environment.name=", resname.Suffixed(env, env.Name, "-"),
		",gcp.project_id=", v.project, ",cloud.provider=gcp,cloud.region=", v.region, ",service.version=").(type) {
	case ir.Concat:
		attributes = append(attributes, prefix...)
	default:
		attributes = append(attributes, prefix)
	}
	// The image as a part of its own, so the deploy pins it to its digest
	// here as it does the container's (stackdeploy.PinImages).
	attributes = append(attributes, imageRepository(v, env.Stack, d.Name))
	vars := []any{
		map[string]any{"name": "OTEL_EXPORTER_OTLP_ENDPOINT", "value": t.endpoint},
		map[string]any{"name": "OTEL_SERVICE_NAME", "value": d.Name},
		map[string]any{"name": "OTEL_RESOURCE_ATTRIBUTES", "value": attributes},
	}
	if t.sampled {
		vars = append(vars,
			map[string]any{"name": "OTEL_TRACES_SAMPLER", "value": "parentbased_traceidratio"},
			map[string]any{"name": "OTEL_TRACES_SAMPLER_ARG", "value": fmt.Sprint(t.sampleRatio)},
		)
	}
	var nodes []*ir.Resource
	if t.headersSecret != "" {
		var ref ir.Output
		nodes, ref = secretNodes(env, v, d.Name, t.headersSecret, member)
		vars = append(vars, map[string]any{"name": headersVariable, "valueSource": map[string]any{
			"secretKeyRef": map[string]any{"secret": ref, "version": "latest"},
		}})
	}
	return vars, nodes, nil
}
