package gke_test

import (
	"reflect"
	"testing"

	"github.com/parable-work/superschematic/extensions/gke"
	"github.com/parable-work/superschematic/extensions/kubernetes"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
)

func TestGKEProbesAffinitySchedulingAndSecuritySettings(t *testing.T) {
	reg := assembleGKE(t)
	querySvc := ir.ServiceRef{Name: "query-engine", Kind: ir.SchemaKindAPI}
	workerSvc := ir.ServiceRef{Name: "render-worker", Kind: ir.SchemaKindAPI}

	env, err := stack.Resolve(reg, stack.Input{
		Stack: &ir.Stack{
			Name:   "compute-stack",
			Deploy: []ir.ServiceRef{querySvc, workerSvc},
			Environments: []*ir.Environment{{
				Name:   "Staging",
				Target: gke.Target,
				Values: map[string]any{
					"project":     "acme-staging",
					"region":      "us-east1",
					"cluster":     "acme-staging-gke",
					"namespace":   "apps",
					"secretsMode": "kubernetes",
				},
				Settings: []*ir.DeployableSettings{
					{
						Of: ir.DeployableRef{Service: &querySvc},
						Values: map[string]any{
							"resourceName":                 "apps-query-engine",
							"appName":                      "query-engine",
							"port":                         8096,
							"portName":                     "grpc",
							"servicePort":                  8096,
							"extraPorts":                   []any{map[string]any{"name": "health", "containerPort": 8090, "servicePort": 8090}},
							"readinessProbe":               map[string]any{"grpc": map[string]any{"port": 8096, "service": ""}, "initialDelaySeconds": 5, "periodSeconds": 5, "timeoutSeconds": 3, "failureThreshold": 2},
							"livenessPort":                 "health",
							"startupProbe":                 map[string]any{"httpGet": map[string]any{"path": "/readyz", "port": "health"}, "initialDelaySeconds": 5, "periodSeconds": 5, "failureThreshold": 24},
							"selectorLabels":               map[string]any{"pool": "primary"},
							"podLabels":                    map[string]any{"team": "data"},
							"nodeAffinity":                 map[string]any{"workload-class": []any{"compute-xl"}},
							"podAntiAffinity":              "preferred",
							"fsGroup":                      65532,
							"automountServiceAccountToken": true,
							"fieldRefEnv": map[string]any{
								"PGAPPNAME": "metadata.labels['team']",
								"POD_NAME":  "metadata.name",
							},
						},
					},
					{
						Of: ir.DeployableRef{Service: &workerSvc},
						Values: map[string]any{
							"port":            9222,
							"portName":        "cdp",
							"servicePort":     9222,
							"seccompProfile":  "Unconfined",
							"podAntiAffinity": "required",
							"emptyDirVolumes": []any{
								map[string]any{"name": "shm", "mountPath": "/dev/shm", "sizeLimit": "1Gi", "medium": "Memory"},
							},
							"readinessProbe": map[string]any{
								"exec":             map[string]any{"command": []any{"wget", "-q", "-O", "/dev/null", "http://127.0.0.1:9223/healthz"}},
								"periodSeconds":    10,
								"timeoutSeconds":   5,
								"failureThreshold": 3,
							},
							"livenessProbe": map[string]any{
								"exec":                map[string]any{"command": []any{"wget", "-q", "-O", "/dev/null", "http://127.0.0.1:9223/healthz"}},
								"initialDelaySeconds": 30,
								"periodSeconds":       20,
							},
						},
					},
				},
			}},
		},
		Services: []stack.Service{
			{Name: "query-engine", Kind: ir.SchemaKindAPI, Language: registry.APILanguageRust, Operations: []stack.Operation{{Name: "Query.run"}}},
			{Name: "render-worker", Kind: ir.SchemaKindAPI, Language: registry.APILanguageTypeScript, Operations: []stack.Operation{{Name: "Render.run"}}},
		},
		Environment: "Staging",
	})
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}

	// Verify query-engine Deployment: probes, selectorLabels, affinity, fsGroup, automount, fieldRefEnv.
	qDep := env.Resources.Resource("query-engine.deployment")
	if qDep == nil {
		t.Fatal("missing query-engine.deployment")
	}
	qSpec := qDep.Properties["spec"].(map[string]any)
	qSel := qSpec["selector"].(map[string]any)["matchLabels"].(map[string]any)
	if qSel["app.kubernetes.io/name"] != "query-engine" || qSel["pool"] != "primary" {
		t.Fatalf("unexpected query-engine selector: %#v", qSel)
	}
	qTpl := qSpec["template"].(map[string]any)
	qPodLabels := qTpl["metadata"].(map[string]any)["labels"].(map[string]any)
	if qPodLabels["pool"] != "primary" || qPodLabels["team"] != "data" {
		t.Fatalf("unexpected query-engine podLabels: %#v", qPodLabels)
	}
	qPodSpec := qTpl["spec"].(map[string]any)
	if qPodSpec["automountServiceAccountToken"] != true {
		t.Fatalf("expected automountServiceAccountToken=true, got %v", qPodSpec["automountServiceAccountToken"])
	}
	if qPodSpec["securityContext"].(map[string]any)["fsGroup"] != float64(65532) {
		t.Fatalf("expected fsGroup=65532, got %#v", qPodSpec["securityContext"])
	}
	aff := qPodSpec["affinity"].(map[string]any)
	naTerms := aff["nodeAffinity"].(map[string]any)["requiredDuringSchedulingIgnoredDuringExecution"].(map[string]any)["nodeSelectorTerms"].([]any)
	expr := naTerms[0].(map[string]any)["matchExpressions"].([]any)[0].(map[string]any)
	if expr["key"] != "workload-class" || !reflect.DeepEqual(expr["values"], []any{"compute-xl"}) {
		t.Fatalf("unexpected nodeAffinity expr: %#v", expr)
	}
	prefAnti := aff["podAntiAffinity"].(map[string]any)["preferredDuringSchedulingIgnoredDuringExecution"].([]any)[0].(map[string]any)
	if prefAnti["weight"] != float64(100) {
		t.Fatalf("expected preferred anti-affinity weight 100, got %#v", prefAnti)
	}

	qContainer := qPodSpec["containers"].([]any)[0].(map[string]any)
	qReady := qContainer["readinessProbe"].(map[string]any)
	if qReady["grpc"].(map[string]any)["port"] != float64(8096) {
		t.Fatalf("expected gRPC readiness probe on 8096, got %#v", qReady)
	}
	qLive := qContainer["livenessProbe"].(map[string]any)
	if qLive["httpGet"].(map[string]any)["port"] != "health" {
		t.Fatalf("expected liveness probe on port health, got %#v", qLive)
	}
	qStart := qContainer["startupProbe"].(map[string]any)
	if qStart["failureThreshold"] != float64(24) || qStart["httpGet"].(map[string]any)["port"] != "health" {
		t.Fatalf("unexpected startupProbe: %#v", qStart)
	}
	fieldRefs := map[string]string{}
	for _, raw := range qContainer["env"].([]any) {
		em := raw.(map[string]any)
		if vf, ok := em["valueFrom"].(map[string]any); ok {
			if fr, ok := vf["fieldRef"].(map[string]any); ok {
				fieldRefs[em["name"].(string)] = fr["fieldPath"].(string)
			}
		}
	}
	if fieldRefs["PGAPPNAME"] != "metadata.labels['team']" || fieldRefs["POD_NAME"] != "metadata.name" {
		t.Fatalf("unexpected fieldRefEnv: %#v", fieldRefs)
	}

	// Verify query-engine Service has both grpc and health ports and selectorLabels.
	qSvc := env.Resources.Resource("query-engine.service")
	qSvcSpec := qSvc.Properties["spec"].(map[string]any)
	if qSvcSpec["selector"].(map[string]any)["pool"] != "primary" {
		t.Fatalf("service missing selectorLabels: %#v", qSvcSpec["selector"])
	}
	qSvcPorts := qSvcSpec["ports"].([]any)
	if len(qSvcPorts) != 2 || qSvcPorts[0].(map[string]any)["name"] != "grpc" || qSvcPorts[1].(map[string]any)["name"] != "health" {
		t.Fatalf("unexpected service ports: %#v", qSvcPorts)
	}

	// Verify render-worker: Unconfined seccomp, Memory emptyDir, exec probes, required anti-affinity.
	wDep := env.Resources.Resource("render-worker.deployment")
	wPodSpec := wDep.Properties["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	wContainer := wPodSpec["containers"].([]any)[0].(map[string]any)
	secCtx := wContainer["securityContext"].(map[string]any)
	if secCtx["seccompProfile"].(map[string]any)["type"] != "Unconfined" {
		t.Fatalf("expected Unconfined seccompProfile, got %#v", secCtx)
	}
	if wContainer["readinessProbe"].(map[string]any)["exec"] == nil || wContainer["livenessProbe"].(map[string]any)["exec"] == nil {
		t.Fatalf("expected exec probes on render-worker")
	}
	shmVol := wPodSpec["volumes"].([]any)[0].(map[string]any)
	if shmVol["emptyDir"].(map[string]any)["medium"] != "Memory" {
		t.Fatalf("expected emptyDir medium=Memory, got %#v", shmVol)
	}
	if wPodSpec["affinity"].(map[string]any)["podAntiAffinity"].(map[string]any)["requiredDuringSchedulingIgnoredDuringExecution"] == nil {
		t.Fatalf("expected required podAntiAffinity on render-worker")
	}
}

func TestGKEExternalHPAMetricsAndBehavior(t *testing.T) {
	reg := assembleGKE(t)
	runnerSvc := ir.ServiceRef{Name: "batch-runner", Kind: ir.SchemaKindAPI}

	env, err := stack.Resolve(reg, stack.Input{
		Stack: &ir.Stack{
			Name:   "batch-stack",
			Deploy: []ir.ServiceRef{runnerSvc},
			Environments: []*ir.Environment{{
				Name:   "Staging",
				Target: gke.Target,
				Values: map[string]any{
					"project":     "acme-staging",
					"region":      "us-east1",
					"cluster":     "acme-staging-gke",
					"namespace":   "apps",
					"secretsMode": "kubernetes",
				},
				Settings: []*ir.DeployableSettings{{
					Of: ir.DeployableRef{Service: &runnerSvc},
					Values: map[string]any{
						"minReplicas": 1,
						"maxReplicas": 6,
						"hpaMetrics": []any{
							map[string]any{"type": "Resource", "resource": map[string]any{"name": "cpu", "averageUtilization": 70}},
							map[string]any{"type": "Resource", "resource": map[string]any{"name": "memory", "averageUtilization": 80}},
							map[string]any{"type": "External", "external": map[string]any{"name": "queue_depth", "averageValue": "4", "matchLabels": map[string]any{"pool": "standard"}}},
						},
						"hpaBehavior": map[string]any{
							"scaleUp": map[string]any{
								"stabilizationWindowSeconds": 0,
								"selectPolicy":               "Max",
								"policies": []any{
									map[string]any{"type": "Pods", "value": 4, "periodSeconds": 15},
									map[string]any{"type": "Percent", "value": 100, "periodSeconds": 15},
								},
							},
							"scaleDown": map[string]any{
								"stabilizationWindowSeconds": 900,
								"selectPolicy":               "Max",
								"policies":                   []any{map[string]any{"type": "Pods", "value": 1, "periodSeconds": 300}},
							},
						},
					},
				}},
			}},
		},
		Services:    []stack.Service{{Name: "batch-runner", Kind: ir.SchemaKindAPI, Language: registry.APILanguageRust, Operations: []stack.Operation{{Name: "Job.run"}}}},
		Environment: "Staging",
	})
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}

	hpa := env.Resources.Resource("batch-runner.hpa")
	if hpa == nil {
		t.Fatal("missing batch-runner.hpa")
	}
	spec := hpa.Properties["spec"].(map[string]any)
	metrics := spec["metrics"].([]any)
	if len(metrics) != 3 {
		t.Fatalf("expected 3 HPA metrics, got %d", len(metrics))
	}
	ext := metrics[2].(map[string]any)["external"].(map[string]any)
	if ext["metric"].(map[string]any)["name"] != "queue_depth" {
		t.Fatalf("unexpected external metric: %#v", ext)
	}
	if ext["target"].(map[string]any)["type"] != "AverageValue" || ext["target"].(map[string]any)["averageValue"] != "4" {
		t.Fatalf("unexpected external target: %#v", ext["target"])
	}
	beh := spec["behavior"].(map[string]any)
	if beh["scaleDown"].(map[string]any)["stabilizationWindowSeconds"] != float64(900) {
		t.Fatalf("unexpected scaleDown behavior: %#v", beh["scaleDown"])
	}
}

func TestGKEMultiHostGatewayExtraRoutesAndTLSSidecarOnlyService(t *testing.T) {
	reg := assembleGKE(t)
	apiSvc := ir.ServiceRef{Name: "web-api", Kind: ir.SchemaKindAPI}
	appSvc := ir.ServiceRef{Name: "web-app", Kind: ir.SchemaKindAPI}
	internalSvc := ir.ServiceRef{Name: "tls-api", Kind: ir.SchemaKindAPI}

	env, err := stack.Resolve(reg, stack.Input{
		Stack: &ir.Stack{
			Name:   "edge-stack",
			Deploy: []ir.ServiceRef{apiSvc, appSvc, internalSvc},
			Expose: []ir.DeployableRef{{Service: &apiSvc}, {Service: &appSvc}},
			Environments: []*ir.Environment{{
				Name:   "Staging",
				Target: gke.Target,
				Values: map[string]any{
					"project":     "acme-staging",
					"region":      "us-east1",
					"cluster":     "acme-staging-gke",
					"namespace":   "apps",
					"secretsMode": "kubernetes",
					"gateway": map[string]any{
						"name":        "apps-gateway",
						"namespace":   "apps",
						"sectionName": "https",
					},
				},
				Settings: []*ir.DeployableSettings{
					{
						Of: ir.DeployableRef{Service: &apiSvc},
						Values: map[string]any{
							"resourceName":                 "apps-web-api",
							"port":                         8080,
							"servicePort":                  8080,
							"hostnames":                    []any{"staging.example.com", "*.staging.example.com"},
							"exactPaths":                   []any{"/api/realtime"},
							"securityPolicy":               "staging-ingress-policy",
							"backendConnectionDrainingSec": 60,
							"backendLogging":               map[string]any{"enabled": true, "sampleRate": 1000000},
							"healthCheckPortSpecification": "USE_SERVING_PORT",
							"extraRoutes": []any{
								map[string]any{
									"name":                         "model-route",
									"hostnames":                    []any{"staging.example.com", "*.staging.example.com"},
									"serviceName":                  "apps-web-api-model",
									"servicePort":                  8080,
									"pathPrefixes":                 []any{"/api/proxy"},
									"securityPolicy":               "staging-ingress-policy",
									"backendTimeoutSec":            3600,
									"backendConnectionDrainingSec": 3600,
									"backendLogging":               map[string]any{"enabled": true},
									"healthCheckPath":              "/readyz",
									"healthCheckPortSpecification": "USE_SERVING_PORT",
								},
								map[string]any{
									"name":      "public-api-route",
									"hostnames": []any{"api.staging.example.com"},
									"rules": []any{
										map[string]any{
											"exactPaths": []any{"/api/v1/link"},
											"backends":   []any{map[string]any{"serviceName": "apps-web-api-model", "port": 8080}},
										},
										map[string]any{
											"pathPrefixes": []any{"/api"},
											"urlRewrite":   map[string]any{"type": "ReplacePrefixMatch", "replacePrefixMatch": "/api/sdk/web/api"},
											"backends":     []any{map[string]any{"serviceName": "apps-web-app", "port": 3000}},
										},
									},
								},
								map[string]any{
									"name":        "http-to-https-redirect",
									"sectionName": "http",
									"hostnames":   []any{"staging.example.com", "*.staging.example.com"},
									"rules": []any{
										map[string]any{
											"pathPrefixes":    []any{"/"},
											"requestRedirect": map[string]any{"scheme": "https", "statusCode": 301},
										},
									},
								},
							},
						},
					},
					{
						Of: ir.DeployableRef{Service: &appSvc},
						Values: map[string]any{
							"resourceName":    "apps-web-app",
							"port":            3000,
							"servicePort":     3000,
							"readinessPath":   "/health/ready",
							"livenessPath":    "/health",
							"healthCheckPath": "/health",
							"hostnames":       []any{"staging.example.com", "*.staging.example.com"},
						},
					},
					{
						Of: ir.DeployableRef{Service: &internalSvc},
						Values: map[string]any{
							"resourceName":      "tls-api",
							"port":              8080,
							"exposePrimaryPort": false,
							"extraContainers": []any{map[string]any{
								"name":            "tls",
								"image":           "nginx:alpine",
								"ports":           []any{map[string]any{"name": "https", "containerPort": 8443, "servicePort": 443}},
								"readinessPath":   "/readyz",
								"readinessPort":   "https",
								"readinessScheme": "HTTPS",
							}},
						},
					},
				},
			}},
		},
		Services: []stack.Service{
			{Name: "web-api", Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo, Operations: []stack.Operation{{Name: "Health.get"}}},
			{Name: "web-app", Kind: ir.SchemaKindAPI, Language: registry.APILanguageTypeScript, Operations: []stack.Operation{{Name: "App.get"}}},
			{Name: "tls-api", Kind: ir.SchemaKindAPI, Language: registry.APILanguageRust, Operations: []stack.Operation{{Name: "Tls.get"}}},
		},
		Environment: "Staging",
	})
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}

	// Primary HTTPRoute has multiple hostnames.
	primaryRoute := env.Resources.Resource("web-api.httproute").Properties["objs"].([]any)[0].(map[string]any)
	hosts := primaryRoute["spec"].(map[string]any)["hostnames"].([]any)
	if !reflect.DeepEqual(hosts, []any{"staging.example.com", "*.staging.example.com"}) {
		t.Fatalf("unexpected primary hostnames: %#v", hosts)
	}
	// Primary HealthCheckPolicy uses USE_SERVING_PORT without port.
	primaryHC := env.Resources.Resource("web-api.healthcheck").Properties["objs"].([]any)[0].(map[string]any)
	hcCfg := primaryHC["spec"].(map[string]any)["default"].(map[string]any)["config"].(map[string]any)["httpHealthCheck"].(map[string]any)
	if hcCfg["portSpecification"] != "USE_SERVING_PORT" || hcCfg["port"] != nil {
		t.Fatalf("unexpected primary health check config: %#v", hcCfg)
	}
	// Primary GCPBackendPolicy has connectionDraining and logging.
	primaryBP := env.Resources.Resource("web-api.backendpolicy").Properties["objs"].([]any)[0].(map[string]any)
	bpDef := primaryBP["spec"].(map[string]any)["default"].(map[string]any)
	if bpDef["connectionDraining"].(map[string]any)["drainingTimeoutSec"] != float64(60) {
		t.Fatalf("unexpected connectionDraining: %#v", bpDef)
	}
	if bpDef["logging"].(map[string]any)["sampleRate"] != float64(1000000) {
		t.Fatalf("unexpected logging: %#v", bpDef["logging"])
	}

	// Extra dedicated Service, HealthCheckPolicy, GCPBackendPolicy, and HTTPRoutes.
	extraSvc := env.Resources.Resource("web-api.extra-service.apps-web-api-model")
	if extraSvc == nil || extraSvc.Type != kubernetes.TypeService {
		t.Fatalf("missing dedicated extra Service: %+v", extraSvc)
	}
	if env.Resources.Resource("web-api.extra-hc.model-route") == nil || env.Resources.Resource("web-api.extra-bp.model-route") == nil {
		t.Fatal("missing extra HealthCheckPolicy or GCPBackendPolicy for model-route")
	}

	// public-api-route has URLRewrite and cross-service backendRefs.
	pubRoute := env.Resources.Resource("web-api.extra-route.public-api-route").Properties["objs"].([]any)[0].(map[string]any)
	pubRules := pubRoute["spec"].(map[string]any)["rules"].([]any)
	if len(pubRules) != 2 {
		t.Fatalf("expected 2 rules on public-api-route, got %d", len(pubRules))
	}
	r2 := pubRules[1].(map[string]any)
	rw := r2["filters"].([]any)[0].(map[string]any)["urlRewrite"].(map[string]any)["path"].(map[string]any)
	if rw["replacePrefixMatch"] != "/api/sdk/web/api" {
		t.Fatalf("unexpected URLRewrite: %#v", rw)
	}
	if r2["backendRefs"].([]any)[0].(map[string]any)["name"] != "apps-web-app" {
		t.Fatalf("unexpected cross-service backend: %#v", r2["backendRefs"])
	}

	// Redirect route uses sectionName=http and has no backendRefs.
	redirRoute := env.Resources.Resource("web-api.extra-route.http-to-https-redirect").Properties["objs"].([]any)[0].(map[string]any)
	redirSpec := redirRoute["spec"].(map[string]any)
	if redirSpec["parentRefs"].([]any)[0].(map[string]any)["sectionName"] != "http" {
		t.Fatalf("expected sectionName=http on redirect route, got %#v", redirSpec["parentRefs"])
	}
	redirRule := redirSpec["rules"].([]any)[0].(map[string]any)
	if _, hasBackends := redirRule["backendRefs"]; hasBackends {
		t.Fatalf("redirect rule must not emit backendRefs: %#v", redirRule)
	}

	// web-app HealthCheckPolicy uses healthCheckPath=/health while container readiness uses /health/ready.
	appHC := env.Resources.Resource("web-app.healthcheck").Properties["objs"].([]any)[0].(map[string]any)
	appHCCfg := appHC["spec"].(map[string]any)["default"].(map[string]any)["config"].(map[string]any)["httpHealthCheck"].(map[string]any)
	if appHCCfg["requestPath"] != "/health" {
		t.Fatalf("expected web-app HealthCheckPolicy path /health, got %#v", appHCCfg)
	}

	// tls-api Service exposes ONLY sidecar port 443 -> https, and sidecar probe has scheme HTTPS.
	tlsSvc := env.Resources.Resource("tls-api.service")
	tlsPorts := tlsSvc.Properties["spec"].(map[string]any)["ports"].([]any)
	if len(tlsPorts) != 1 || tlsPorts[0].(map[string]any)["port"] != float64(443) || tlsPorts[0].(map[string]any)["name"] != "https" {
		t.Fatalf("expected tls-api Service to expose only port 443, got %#v", tlsPorts)
	}
	tlsDep := env.Resources.Resource("tls-api.deployment")
	sidecar := tlsDep.Properties["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[1].(map[string]any)
	if sidecar["readinessProbe"].(map[string]any)["httpGet"].(map[string]any)["scheme"] != "HTTPS" {
		t.Fatalf("expected sidecar readinessProbe scheme HTTPS, got %#v", sidecar["readinessProbe"])
	}
}

func TestGKEExtraRoutesSuffixedInParameterizedMember(t *testing.T) {
	reg := assembleGKE(t)
	apiSvc := ir.ServiceRef{Name: "web-api", Kind: ir.SchemaKindAPI}
	env, err := stack.Resolve(reg, stack.Input{
		Stack: &ir.Stack{
			Name:   "edge-stack",
			Deploy: []ir.ServiceRef{apiSvc},
			Expose: []ir.DeployableRef{{Service: &apiSvc}},
			Environments: []*ir.Environment{
				{
					Name:   "Staging",
					Target: gke.Target,
					Values: map[string]any{
						"project":     "acme-staging",
						"region":      "us-east1",
						"cluster":     "acme-staging-gke",
						"namespace":   "apps",
						"secretsMode": "kubernetes",
						"gateway":     map[string]any{"name": "apps-gateway", "sectionName": "https"},
					},
					Settings: []*ir.DeployableSettings{{
						Of: ir.DeployableRef{Service: &apiSvc},
						Values: map[string]any{
							"extraRoutes": []any{map[string]any{
								"name":        "alt-route",
								"serviceName": "web-api-alt",
								"hostnames":   []any{"alt.example.com"},
							}},
						},
					}},
				},
				{
					Name:       "Preview",
					Extends:    "Staging",
					Parameters: []string{"pr"},
					Settings: []*ir.DeployableSettings{{
						Of: ir.DeployableRef{Service: &apiSvc},
						Values: map[string]any{
							"extraRoutes": []any{map[string]any{
								"name":        "alt-route",
								"serviceName": "web-api-alt",
								"hostnames":   []any{"alt.preview.example.com"},
							}},
						},
					}},
				},
			},
		},
		Services:    []stack.Service{{Name: "web-api", Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo, Operations: []stack.Operation{{Name: "Health.get"}}}},
		Environment: "Preview",
	})
	if err != nil {
		t.Fatalf("Resolve(Preview) failed: %v", err)
	}
	svcMeta := env.Resources.Resource("web-api.extra-service.web-api-alt").Properties["metadata"].(map[string]any)
	if _, isConcat := svcMeta["name"].(ir.Concat); !isConcat {
		t.Fatalf("expected parameterized concat for extra service name, got %T (%#v)", svcMeta["name"], svcMeta["name"])
	}
	routeObj := env.Resources.Resource("web-api.extra-route.alt-route").Properties["objs"].([]any)[0].(map[string]any)
	routeMeta := routeObj["metadata"].(map[string]any)
	if _, isConcat := routeMeta["name"].(ir.Concat); !isConcat {
		t.Fatalf("expected parameterized concat for extra route name, got %T (%#v)", routeMeta["name"], routeMeta["name"])
	}
}

func TestGKEWorkloadIdentityOffAppProtocolSecretItemsAndNamespaceSelectors(t *testing.T) {
	reg := assembleGKE(t)
	apiSvc := ir.ServiceRef{Name: "grpc-api", Kind: ir.SchemaKindAPI}
	sandboxSvc := ir.ServiceRef{Name: "sandbox-app", Kind: ir.SchemaKindAPI}

	env, err := stack.Resolve(reg, stack.Input{
		Stack: &ir.Stack{
			Name:   "parity-stack",
			Deploy: []ir.ServiceRef{apiSvc, sandboxSvc},
			Expose: []ir.DeployableRef{{Service: &apiSvc}},
			Environments: []*ir.Environment{{
				Name:   "Staging",
				Target: gke.Target,
				Values: map[string]any{
					"project":     "acme-staging",
					"region":      "us-east1",
					"cluster":     "acme-staging-gke",
					"namespace":   "apps",
					"secretsMode": "kubernetes",
					"gateway": map[string]any{
						"name":        "apps-gateway",
						"namespace":   "apps",
						"sectionName": "https",
					},
				},
				Settings: []*ir.DeployableSettings{
					{
						Of: ir.DeployableRef{Service: &apiSvc},
						Values: map[string]any{
							"port":                     8090,
							"portName":                 "grpc",
							"portAppProtocol":          "h2c",
							"servicePort":              8090,
							"existingGsaEmail":         "sa-grpc@acme-staging.iam.gserviceaccount.com",
							"existingWorkloadIdentity": true,
							"extraPorts": []any{
								map[string]any{"name": "h2c-alt", "containerPort": 8091, "servicePort": 8091, "appProtocol": "kubernetes.io/h2c"},
							},
							"secretVolumes": []any{
								map[string]any{
									"name":       "tls",
									"secretName": "worker-tls",
									"mountPath":  "/etc/tls",
									"optional":   true,
									"items":      []any{map[string]any{"key": "ca.crt", "path": "ca.crt"}},
								},
							},
							"extraRoutes": []any{
								map[string]any{
									"name":               "flight-route",
									"hostnames":          []any{"sql.staging.example.com"},
									"serviceName":        "grpc-api-flight",
									"servicePort":        8090,
									"servicePortName":    "grpc",
									"serviceAppProtocol": "kubernetes.io/h2c",
									"pathPrefixes":       []any{"/arrow.flight.protocol.FlightService"},
								},
							},
							"ingressRules": []any{
								map[string]any{
									"from": []any{
										map[string]any{"namespaceLabels": map[string]any{"purpose": "tenant-workloads"}},
									},
									"ports": []any{8090},
								},
							},
							"egressRules": []any{
								map[string]any{
									"to": []any{
										map[string]any{
											"excludeNamespaces": []any{"isolated-ns"},
											"podLabels":         map[string]any{"app.kubernetes.io/name": "metrics-store"},
										},
									},
									"ports": []any{map[string]any{"port": 8123, "protocol": "TCP"}},
								},
							},
						},
					},
					{
						Of: ir.DeployableRef{Service: &sandboxSvc},
						Values: map[string]any{
							"port":             9222,
							"workloadIdentity": false,
						},
					},
				},
			}},
		},
		Services: []stack.Service{
			{Name: "grpc-api", Kind: ir.SchemaKindAPI, Language: registry.APILanguageRust, Operations: []stack.Operation{{Name: "Health.get"}}},
			{Name: "sandbox-app", Kind: ir.SchemaKindAPI, Language: registry.APILanguageTypeScript, Operations: []stack.Operation{{Name: "Health.get"}}},
		},
		Environment: "Staging",
	})
	if err != nil {
		t.Fatalf("Resolve(Staging) failed: %v", err)
	}

	// Primary and extra service port appProtocol.
	svcPorts := env.Resources.Resource("grpc-api.service").Properties["spec"].(map[string]any)["ports"].([]any)
	if svcPorts[0].(map[string]any)["appProtocol"] != "h2c" {
		t.Fatalf("expected primary service appProtocol=h2c, got %#v", svcPorts[0])
	}
	if svcPorts[1].(map[string]any)["appProtocol"] != "kubernetes.io/h2c" {
		t.Fatalf("expected extra service appProtocol=kubernetes.io/h2c, got %#v", svcPorts[1])
	}
	extraSvcPorts := env.Resources.Resource("grpc-api.extra-service.grpc-api-flight").Properties["spec"].(map[string]any)["ports"].([]any)
	if extraSvcPorts[0].(map[string]any)["name"] != "grpc" || extraSvcPorts[0].(map[string]any)["appProtocol"] != "kubernetes.io/h2c" {
		t.Fatalf("expected extra route service grpc + kubernetes.io/h2c, got %#v", extraSvcPorts[0])
	}

	// Secret volume items projection (least-privilege mount).
	podSpec := env.Resources.Resource("grpc-api.deployment").Properties["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	vols := podSpec["volumes"].([]any)
	tlsSec := vols[0].(map[string]any)["secret"].(map[string]any)
	items := tlsSec["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["key"] != "ca.crt" || items[0].(map[string]any)["path"] != "ca.crt" {
		t.Fatalf("expected secret volume items ca.crt->ca.crt, got %#v", tlsSec)
	}

	// NetworkPolicy namespaceLabels and excludeNamespaces.
	npSpec := env.Resources.Resource("grpc-api.ingress").Properties["spec"].(map[string]any)
	ingNs := npSpec["ingress"].([]any)[0].(map[string]any)["from"].([]any)[0].(map[string]any)["namespaceSelector"].(map[string]any)
	if ingNs["matchLabels"].(map[string]any)["purpose"] != "tenant-workloads" {
		t.Fatalf("expected ingress namespaceLabels purpose=tenant-workloads, got %#v", ingNs)
	}
	egNs := npSpec["egress"].([]any)[0].(map[string]any)["to"].([]any)[0].(map[string]any)["namespaceSelector"].(map[string]any)
	exprs := egNs["matchExpressions"].([]any)
	if len(exprs) != 1 || exprs[0].(map[string]any)["operator"] != "NotIn" {
		t.Fatalf("expected egress namespaceSelector NotIn expression, got %#v", egNs)
	}

	// workloadIdentity: false creates KSA without GSA, IAM binding, or WI annotation.
	if env.Resources.Resource("sandbox-app.gsa") != nil {
		t.Fatalf("expected no GSA when workloadIdentity=false")
	}
	if env.Resources.Resource("sandbox-app.workload-identity") != nil {
		t.Fatalf("expected no workload-identity IAM binding when workloadIdentity=false")
	}
	ksa := env.Resources.Resource("sandbox-app.account")
	if ksa == nil {
		t.Fatalf("expected plain KSA when workloadIdentity=false")
	}
	ksaMeta := ksa.Properties["metadata"].(map[string]any)
	if _, hasAnn := ksaMeta["annotations"]; hasAnn {
		t.Fatalf("expected no annotations on KSA when workloadIdentity=false, got %#v", ksaMeta["annotations"])
	}
}

func TestGKEServiceTypeClusterIPOverrideAndExplicitDatabaseURLSuppressesCloudSQLVars(t *testing.T) {
	reg := assembleGKE(t)
	dbSvc := ir.ServiceRef{Name: "app-db", Kind: ir.SchemaKindDB}
	apiSvc := ir.ServiceRef{Name: "internal-api", Kind: ir.SchemaKindAPI}

	env, err := stack.Resolve(reg, stack.Input{
		Stack: &ir.Stack{
			Name:   "internal-stack",
			Deploy: []ir.ServiceRef{apiSvc},
			Expose: []ir.DeployableRef{{Service: &apiSvc}},
			Environments: []*ir.Environment{{
				Name:   "Staging",
				Target: gke.Target,
				Values: map[string]any{
					"project":      "acme-staging",
					"region":       "us-east1",
					"cluster":      "acme-staging-gke",
					"namespace":    "apps",
					"cloudSqlMode": "private-ip",
					"secretsMode":  "kubernetes",
				},
				Settings: []*ir.DeployableSettings{
					{
						Of: ir.DeployableRef{Service: &dbSvc},
						Values: map[string]any{
							"existingInstance": "acme-staging:us-east1:acme-staging-db",
							"existingDatabase": "app",
						},
					},
					{
						Of: ir.DeployableRef{Service: &apiSvc},
						Values: map[string]any{
							"port":                     8080,
							"serviceType":              "ClusterIP",
							"existingGsaEmail":         "sa-api@acme-staging.iam.gserviceaccount.com",
							"existingWorkloadIdentity": true,
							"existingServiceAccount":   true,
							"serviceAccountName":       "api-sa",
							"ingressRules": []any{
								map[string]any{
									"from":  []any{map[string]any{"namespace": "caller-ns"}},
									"ports": []any{8080},
								},
							},
							"existingSecrets": []any{
								map[string]any{"env": "APP_DB_DATABASE_URL", "name": "api-secrets", "key": "APP_DB_DATABASE_URL"},
							},
						},
					},
				},
			}},
		},
		Services: []stack.Service{
			{Name: "app-db", Kind: ir.SchemaKindDB},
			{
				Name:       "internal-api",
				Kind:       ir.SchemaKindAPI,
				Language:   registry.APILanguageRust,
				AuthDB:     &dbSvc,
				Operations: []stack.Operation{{Name: "Health.get"}},
			},
		},
		Environment: "Staging",
	})
	if err != nil {
		t.Fatalf("Resolve(Staging) failed: %v", err)
	}

	// serviceType: ClusterIP overrides LoadBalancer for an exposed service with no Gateway.
	svcSpec := env.Resources.Resource("internal-api.service").Properties["spec"].(map[string]any)
	if svcSpec["type"] != "ClusterIP" {
		t.Fatalf("expected Service.spec.type=ClusterIP, got %#v", svcSpec["type"])
	}
	if env.Resources.Resource("internal-api.httproute") != nil {
		t.Fatalf("expected no HTTPRoute when gateway is unset")
	}

	// Explicit APP_DB_DATABASE_URL suppresses derived APP_DB_DATABASE_CLOUD_SQL_* env vars.
	podSpec := env.Resources.Resource("internal-api.deployment").Properties["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	c := podSpec["containers"].([]any)[0].(map[string]any)
	seen := map[string]bool{}
	for _, rawEnv := range c["env"].([]any) {
		em := rawEnv.(map[string]any)
		seen[em["name"].(string)] = true
	}
	if !seen["APP_DB_DATABASE_URL"] {
		t.Fatalf("expected APP_DB_DATABASE_URL in container env, got %#v", seen)
	}
	for _, forbidden := range []string{
		"APP_DB_DATABASE_CLOUD_SQL_INSTANCE",
		"APP_DB_DATABASE_CLOUD_SQL_DATABASE",
		"APP_DB_DATABASE_CLOUD_SQL_USER",
	} {
		if seen[forbidden] {
			t.Fatalf("expected %s to be omitted when APP_DB_DATABASE_URL is explicitly set, got %#v", forbidden, seen)
		}
	}
}

func TestHeadlessServiceNameAndFieldRefEnvOrder(t *testing.T) {
	reg := assembleGKE(t)
	workerSvc := ir.ServiceRef{Name: "worker-pool", Kind: ir.SchemaKindAPI}
	headlessSvc := ir.ServiceRef{Name: "worker-grpc", Kind: ir.SchemaKindAPI}
	env, err := stack.Resolve(reg, stack.Input{
		Services: []stack.Service{
			{Name: "worker-pool", Kind: ir.SchemaKindAPI, Language: registry.APILanguageRust},
			{Name: "worker-grpc", Kind: ir.SchemaKindAPI, Language: registry.APILanguageRust},
		},
		Stack: &ir.Stack{
			Name:   "data-stack",
			Deploy: []ir.ServiceRef{workerSvc, headlessSvc},
			Environments: []*ir.Environment{{
				Name:   "Staging",
				Target: gke.Target,
				Values: map[string]any{
					"project":   "acme-staging",
					"region":    "us-east1",
					"cluster":   "acme-staging-cluster",
					"namespace": "apps",
				},
				Settings: []*ir.DeployableSettings{
					{
						Of: ir.DeployableRef{Service: &workerSvc},
						Values: map[string]any{
							"resourceName":             "apps-worker-pool",
							"serviceName":              "apps-worker-pool-fresh",
							"port":                     8092,
							"servicePort":              8092,
							"existingGsaEmail":         "sa-worker@acme-staging.iam.gserviceaccount.com",
							"existingWorkloadIdentity": true,
							"existingServiceAccount":   true,
							"serviceAccountName":       "worker-pool",
							"fieldRefEnv":              map[string]any{"POD_NAME": "metadata.name"},
							"extraEnv": map[string]any{
								"POOL_NAME": "fresh",
								"WORKER_ID": "$(POOL_NAME)-$(POD_NAME)",
							},
						},
					},
					{
						Of: ir.DeployableRef{Service: &headlessSvc},
						Values: map[string]any{
							"resourceName":             "apps-worker-grpc",
							"port":                     8096,
							"portName":                 "grpc",
							"portAppProtocol":          "h2c",
							"servicePort":              8096,
							"headless":                 true,
							"existingGsaEmail":         "sa-grpc@acme-staging.iam.gserviceaccount.com",
							"existingWorkloadIdentity": true,
							"existingServiceAccount":   true,
							"serviceAccountName":       "worker-grpc",
						},
					},
				},
			}},
		},
		Environment: "Staging",
	})
	if err != nil {
		t.Fatalf("Resolve(Staging) failed: %v", err)
	}

	// 1. serviceName overrides the primary Service metadata.name while Deployment stays resourceName.
	depMeta := env.Resources.Resource("worker-pool.deployment").Properties["metadata"].(map[string]any)
	if depMeta["name"] != "apps-worker-pool" {
		t.Fatalf("Deployment name = %#v, want apps-worker-pool", depMeta["name"])
	}
	svcMeta := env.Resources.Resource("worker-pool.service").Properties["metadata"].(map[string]any)
	if svcMeta["name"] != "apps-worker-pool-fresh" {
		t.Fatalf("Service name = %#v, want apps-worker-pool-fresh", svcMeta["name"])
	}

	// 2. fieldRefEnv (POD_NAME) appears before extraEnv (WORKER_ID) so $(POD_NAME) expands in Kubernetes.
	podSpec := env.Resources.Resource("worker-pool.deployment").Properties["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	c := podSpec["containers"].([]any)[0].(map[string]any)
	envIndex := map[string]int{}
	for i, raw := range c["env"].([]any) {
		em := raw.(map[string]any)
		envIndex[em["name"].(string)] = i
	}
	podNameIdx, ok1 := envIndex["POD_NAME"]
	workerIDIdx, ok2 := envIndex["WORKER_ID"]
	if !ok1 || !ok2 || podNameIdx >= workerIDIdx {
		t.Fatalf("expected POD_NAME (idx=%d, ok=%v) before WORKER_ID (idx=%d, ok=%v)", podNameIdx, ok1, workerIDIdx, ok2)
	}

	// 3. headless: true sets spec.clusterIP: "None" and spec.type: "ClusterIP".
	headlessSpec := env.Resources.Resource("worker-grpc.service").Properties["spec"].(map[string]any)
	if headlessSpec["clusterIP"] != "None" {
		t.Fatalf("expected clusterIP=None, got %#v", headlessSpec["clusterIP"])
	}
	if headlessSpec["type"] != "ClusterIP" {
		t.Fatalf("expected type=ClusterIP, got %#v", headlessSpec["type"])
	}
}
