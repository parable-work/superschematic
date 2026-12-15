package cloudflare_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"

	"github.com/parable-work/superschematic/extensions/cloudflare"
)

// Trace export on Workers (D67, D64 amended).

// telemetryStack is the web fixture with Staging's telemetry on, to a
// collector, sampling a quarter of the traces.
func telemetryStack() *ir.Stack {
	s := webStack()
	values := map[string]any{"accountId": accountID, "workersSubdomain": "acme", "telemetry": map[string]any{"endpoint": "https://otel.acme.dev", "sampleRatio": 0.25}}
	s.Environments[0].Values = values
	return s
}

// TestTelemetryBindings: with Staging's telemetry on, the server's and the
// job's versions get the OTEL_ bindings, the service named after the
// deployable, the resource naming the environment, the account and the
// bundle's digest the deploy pins, and the sampler; Production, which turns
// none on, gets none; a member of Preview names its environment with its
// parameter; every server's and job's version names WorkersCompatibilityFlags,
// and the site's Worker, which runs the extension's own script, names none.
func TestTelemetryBindings(t *testing.T) {
	reg := assemble(t)
	env, errs := resolveOver(t, reg, telemetryStack(), webServices(), "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	for _, d := range []string{"shop-storefront", sweepCartsJob} {
		version := node(t, env, d+".version")
		bindings := bindingsOf(t, version)
		for name, want := range map[string]string{
			"OTEL_EXPORTER_OTLP_ENDPOINT": `{"name":"OTEL_EXPORTER_OTLP_ENDPOINT","text":"https://otel.acme.dev","type":"plain_text"}`,
			"OTEL_SERVICE_NAME":           `{"name":"OTEL_SERVICE_NAME","text":"` + d + `","type":"plain_text"}`,
			"OTEL_RESOURCE_ATTRIBUTES": `{"name":"OTEL_RESOURCE_ATTRIBUTES","text":"deployment.environment.name=Staging,cloud.provider=cloudflare,cloud.platform=cloudflare_workers,` +
				`cloud.account.id=` + accountID + `,service.version=sha256:{bundle-digest}","type":"plain_text"}`,
			"OTEL_TRACES_SAMPLER":     `{"name":"OTEL_TRACES_SAMPLER","text":"parentbased_traceidratio","type":"plain_text"}`,
			"OTEL_TRACES_SAMPLER_ARG": `{"name":"OTEL_TRACES_SAMPLER_ARG","text":"0.25","type":"plain_text"}`,
		} {
			if bindings[name] != want {
				t.Errorf("%s's binding %s is\n%s, want\n%s", d, name, bindings[name], want)
			}
		}
		if got := jsonOf(t, version.Properties["compatibilityFlags"]); got != `["nodejs_als","global_fetch_strictly_public"]` {
			t.Errorf("%s's version names compatibility flags %s", d, got)
		}
		var names []string
		for _, b := range version.Properties["bindings"].([]any) {
			names = append(names, b.(map[string]any)["name"].(string))
		}
		if !slices.IsSorted(names) {
			t.Errorf("%s's bindings are not sorted: %v", d, names)
		}
	}
	if _, ok := node(t, env, "storefront-web.version").Properties["compatibilityFlags"]; ok {
		t.Error("the site's version names compatibility flags")
	}

	production := resolveWeb(t, reg, "Production")
	if _, ok := bindingsOf(t, node(t, production, "shop-storefront.version"))["OTEL_EXPORTER_OTLP_ENDPOINT"]; ok {
		t.Error("Production, which turns no telemetry on, exports")
	}
	if got := jsonOf(t, node(t, production, "shop-storefront.version").Properties["compatibilityFlags"]); got != `["nodejs_als","global_fetch_strictly_public"]` {
		t.Errorf("Production's version names compatibility flags %s", got)
	}

	preview, errs := resolveOver(t, reg, telemetryStack(), webServices(), "Preview")
	if errs != nil {
		t.Fatal(errs)
	}
	attributes := node(t, preview, "shop-storefront.version")
	for _, b := range attributes.Properties["bindings"].([]any) {
		if b := b.(map[string]any); b["name"] == "OTEL_RESOURCE_ATTRIBUTES" {
			if got := jsonOf(t, b["text"]); got != `{"$concat":["deployment.environment.name=Preview-pr",{"$parameter":"pr"},",cloud.provider=cloudflare,cloud.platform=cloudflare_workers,cloud.account.id=`+accountID+`,service.version=sha256:{bundle-digest}"]}` {
				t.Errorf("the member's resource attributes are %s", got)
			}
		}
	}
}

// TestTelemetryOfOneDeployable: the job's telemetry: false turns its export
// off in Staging, which turns it on; a server's telemetry: true in an
// environment with no telemetry names no endpoint and is refused; and a
// config field the target would set is refused.
func TestTelemetryOfOneDeployable(t *testing.T) {
	reg := assemble(t)
	s := telemetryStack()
	off := s.Environments[0].Settings[0]
	off.Values = map[string]any{"telemetry": false}
	env, errs := resolveOver(t, reg, s, webServices(), "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	if _, ok := bindingsOf(t, node(t, env, sweepCartsJob+".version"))["OTEL_EXPORTER_OTLP_ENDPOINT"]; ok {
		t.Error("the job whose telemetry is off exports")
	}
	if _, ok := bindingsOf(t, node(t, env, "shop-storefront.version"))["OTEL_EXPORTER_OTLP_ENDPOINT"]; !ok {
		t.Error("the server exports nothing")
	}

	s = webStack()
	s.Environments[0].Settings[0].Values = map[string]any{"telemetry": true}
	_, errs = resolveOver(t, reg, s, webServices(), "Staging")
	refusedWith(t, errs, stack.CodeLowering, "job "+sweepCartsJob+" turns telemetry on, and environment Staging names no endpoint for it")

	services := webServices()
	for i := range services {
		if services[i].Name == "shop-storefront" {
			def := "x"
			services[i].Config.Fields = append(services[i].Config.Fields, stack.ConfigField{Name: "OTEL_SERVICE_NAME", Required: true, Default: &def})
		}
	}
	_, errs = resolveOver(t, reg, telemetryStack(), services, "Staging")
	refusedWith(t, errs, stack.CodeLowering, "binding OTEL_SERVICE_NAME: the target sets OTEL_SERVICE_NAME itself")
}

// TestTelemetryValues: an endpoint that is no https URL, or one with
// userinfo or a query, or plain http but to loopback, a ratio above 1 and
// telemetry with no endpoint are refused; http to loopback is taken.
func TestTelemetryValues(t *testing.T) {
	reg := assemble(t)
	for name, telemetry := range map[string]map[string]any{
		"no URL":      {"endpoint": "otel.acme.dev"},
		"userinfo":    {"endpoint": "https://key:secret@otel.acme.dev"},
		"plain http":  {"endpoint": "http://otel.acme.dev"},
		"a query":     {"endpoint": "https://otel.acme.dev/v1?token=x"},
		"a ratio":     {"endpoint": "https://otel.acme.dev", "sampleRatio": 2.0},
		"no endpoint": {"sampleRatio": 0.5},
	} {
		t.Run(name, func(t *testing.T) {
			s := webStack()
			s.Environments[0].Values = map[string]any{"accountId": accountID, "workersSubdomain": "acme", "telemetry": telemetry}
			_, errs := resolveOver(t, reg, s, webServices(), "Staging")
			if errs == nil || len(errs.Of(stack.CodeInvalidValues)) == 0 {
				t.Errorf("telemetry %v resolved: %v", telemetry, errs)
			}
		})
	}
	for _, endpoint := range []string{"http://localhost:4318", "http://127.0.0.1:4318/otlp", "https://otel.acme.dev:4318/otlp"} {
		s := webStack()
		s.Environments[0].Values = map[string]any{"accountId": accountID, "workersSubdomain": "acme", "telemetry": map[string]any{"endpoint": endpoint}}
		if _, errs := resolveOver(t, reg, s, webServices(), "Staging"); errs != nil {
			t.Errorf("endpoint %s: %v", endpoint, errs)
		}
	}
	if got := cloudflare.WorkersCompatibilityFlags; !slices.Equal(got, []string{"nodejs_als", "global_fetch_strictly_public"}) {
		t.Errorf("WorkersCompatibilityFlags = %v", got)
	}
}

// headersStack is the telemetry fixture whose Staging, and so Preview's
// members, take the collector's headers from the stack secret
// Telemetry.OTLP_HEADERS (#644), with the Secrets Store bootstrap records.
func headersStack() *ir.Stack {
	s := telemetryStack()
	s.Name = "telemetry-stack"
	values := s.Environments[0].Values
	values["secretsStoreId"] = storeID
	values["telemetry"].(map[string]any)["headersSecret"] = "Telemetry.OTLP_HEADERS"
	return s
}

// TestTelemetryHeadersFromASecret (#644): an environment's headersSecret
// gives the server's and the job's versions OTEL_EXPORTER_OTLP_HEADERS as a
// secrets_store_secret binding naming the environment's secret in its
// Secrets Store, as a Secret<T> field's binding is, with no text of its
// own; a preview member names its environment's. The secret is one of the
// environment's, read by each deployable that exports, which `stack secrets
// set` asks for; a deployable whose export is off reads none of it.
func TestTelemetryHeadersFromASecret(t *testing.T) {
	reg := assemble(t)
	for env, secretName := range map[string]string{
		"Staging": "telemetry-stack-Staging-Telemetry-OTLP_HEADERS",
		"Preview": "telemetry-stack-Preview-Telemetry-OTLP_HEADERS",
	} {
		resolved, errs := resolveOver(t, reg, headersStack(), webServices(), env)
		if errs != nil {
			t.Fatal(errs)
		}
		for _, d := range []string{"shop-storefront", sweepCartsJob} {
			want := `{"name":"OTEL_EXPORTER_OTLP_HEADERS","secretName":"` + secretName + `","storeId":"` + storeID + `","type":"secrets_store_secret"}`
			if got := bindingsOf(t, node(t, resolved, d+".version"))["OTEL_EXPORTER_OTLP_HEADERS"]; got != want {
				t.Errorf("%s: %s's headers binding is\n%s, want\n%s", env, d, got, want)
			}
		}
		if len(resolved.Secrets) != 1 || resolved.Secrets[0].ID != "Telemetry.OTLP_HEADERS" || !slices.Equal(resolved.Secrets[0].Readers, []string{"shop-storefront", sweepCartsJob}) {
			t.Errorf("%s: the environment's secrets are %+v", env, resolved.Secrets)
		}
	}

	s := headersStack()
	s.Environments[0].Settings[0].Values = map[string]any{"telemetry": false}
	resolved, errs := resolveOver(t, reg, s, webServices(), "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	if _, ok := bindingsOf(t, node(t, resolved, sweepCartsJob+".version"))["OTEL_EXPORTER_OTLP_HEADERS"]; ok {
		t.Error("the job whose telemetry is off binds the headers")
	}
	if len(resolved.Secrets) != 1 || !slices.Equal(resolved.Secrets[0].Readers, []string{"shop-storefront"}) {
		t.Errorf("the secrets are %+v, want the headers read by shop-storefront alone", resolved.Secrets)
	}
}

// TestTelemetryHeadersRefusals (#644): a headers secret that is no
// <Type>.<FIELD> is refused with the values, and one in an environment
// with no Secrets Store says to bootstrap.
func TestTelemetryHeadersRefusals(t *testing.T) {
	reg := assemble(t)
	s := headersStack()
	s.Environments[0].Values["telemetry"].(map[string]any)["headersSecret"] = "x-api-key=k1"
	if _, errs := resolveOver(t, reg, s, webServices(), "Staging"); errs == nil || len(errs.Of(stack.CodeInvalidValues)) == 0 {
		t.Errorf("a headers secret that is no identity resolved: %v", errs)
	}

	s = headersStack()
	delete(s.Environments[0].Values, "secretsStoreId")
	_, errs := resolveOver(t, reg, s, webServices(), "Staging")
	refusedWith(t, errs, stack.CodeLowering, "reads its telemetry's headers secret Telemetry.OTLP_HEADERS from the account's Secrets Store, and environment Staging records no secretsStoreId")
}

// TestTelemetryInAContainer (#644): a Cloudflare Container's version gets
// the OTEL_ bindings, the headers from the secret among them, and lists
// each in CONTAINER_ENV_KEYS, so its proxy hands them, the secret awaited,
// to the container's process, whose runtime reads them as OpenTelemetry's
// own.
func TestTelemetryInAContainer(t *testing.T) {
	_, reg := newContainerFixture(t, nil)
	s := &ir.Stack{
		Name:   "container-stack",
		Deploy: []ir.ServiceRef{shopPricing},
		Environments: []*ir.Environment{{
			Name:   "Staging",
			Target: cloudflare.Target,
			Values: map[string]any{"accountId": accountID, "workersSubdomain": "acme", "secretsStoreId": storeID, "telemetry": map[string]any{
				"endpoint": "https://otel.acme.dev", "headersSecret": "Telemetry.OTLP_HEADERS",
			}},
			Settings: []*ir.DeployableSettings{{Of: stacktest.Of(shopPricing), Platform: cloudflare.Container}},
		}},
	}
	env, err := stack.Resolve(reg, stack.Input{Stack: s, Environment: "Staging", Services: workersServices()})
	if err != nil {
		t.Fatal(err)
	}
	version := node(t, env, "shop-pricing.version")
	bindings := bindingsOf(t, version)
	if got, want := bindings["OTEL_EXPORTER_OTLP_HEADERS"], `{"name":"OTEL_EXPORTER_OTLP_HEADERS","secretName":"container-stack-Staging-Telemetry-OTLP_HEADERS","storeId":"`+storeID+`","type":"secrets_store_secret"}`; got != want {
		t.Errorf("the container's headers binding is\n%s, want\n%s", got, want)
	}
	keys := siteBinding(version, cloudflare.ContainerEnvKeysBinding)
	var names []string
	if keys == nil || json.Unmarshal([]byte(keys["text"].(string)), &names) != nil {
		t.Fatalf("the container's env keys are %v", keys)
	}
	for _, name := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_HEADERS", "OTEL_RESOURCE_ATTRIBUTES", "OTEL_SERVICE_NAME"} {
		if !slices.Contains(names, name) {
			t.Errorf("the container's env keys %v leave out %s", names, name)
		}
	}
	var bound []string
	for _, b := range version.Properties["bindings"].([]any) {
		bound = append(bound, b.(map[string]any)["name"].(string))
	}
	if !slices.IsSorted(bound) {
		t.Errorf("the container's bindings are not sorted: %v", bound)
	}
	if len(env.Secrets) != 1 || env.Secrets[0].ID != "Telemetry.OTLP_HEADERS" || !slices.Equal(env.Secrets[0].Readers, []string{"shop-pricing"}) {
		t.Errorf("the environment's secrets are %+v", env.Secrets)
	}

	// service.version is the image, by its repository as a part of its own,
	// not the bundle's digest, which the deploy pins for a Worker alone, so
	// the deploy pins it to the image's digest as it does CONTAINER_IMAGE.
	repo := cloudflare.ContainerImageRepo(accountID, "container-stack", "shop-pricing")
	attributes := siteBinding(version, "OTEL_RESOURCE_ATTRIBUTES")
	if got, want := jsonOf(t, attributes["text"]), `{"$concat":["deployment.environment.name=Staging,cloud.provider=cloudflare,cloud.platform=cloudflare_workers,cloud.account.id=`+accountID+`,service.version=","`+repo+`"]}`; got != want {
		t.Errorf("the container's resource attributes are\n%s, want\n%s", got, want)
	}
	digest := "sha256:" + strings.Repeat("ab", 32)
	pinned, err := stack.PinImages(env, map[string]string{"shop-pricing": repo + "@" + digest})
	if err != nil {
		t.Fatal(err)
	}
	pinnedVersion := node(t, pinned, "shop-pricing.version")
	if got, want := jsonOf(t, siteBinding(pinnedVersion, "OTEL_RESOURCE_ATTRIBUTES")["text"]), `{"$concat":["deployment.environment.name=Staging,cloud.provider=cloudflare,cloud.platform=cloudflare_workers,cloud.account.id=`+accountID+`,service.version=","`+repo+"@"+digest+`"]}`; got != want {
		t.Errorf("the pinned container's resource attributes are\n%s, want\n%s", got, want)
	}
}

// TestTelemetryHeadersGolden resolves headersStack in Staging and Preview
// and checks each environment.json against its golden file: the headers
// binding names the secret, and no value is in it (#644).
func TestTelemetryHeadersGolden(t *testing.T) {
	reg := assemble(t)
	for _, name := range []string{"Staging", "Preview"} {
		t.Run(name, func(t *testing.T) {
			env, errs := resolveOver(t, reg, headersStack(), webServices(), name)
			if errs != nil {
				t.Fatal(errs)
			}
			checkEnvironmentGolden(t, reg, env)
		})
	}
}
