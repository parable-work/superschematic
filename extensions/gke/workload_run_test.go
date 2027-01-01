package gke_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/gke"
	"github.com/parable-work/superschematic/extensions/kubernetes"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Lower the same resolved run on each target, independently of the
// stack's defaults and validation. An unknown binding source, for
// example, is only possible at this boundary.
func lowerRun(t *testing.T, reg *registry.Registry, platform string, d ir.ResolvedDeployable) (registry.Lowered, error) {
	t.Helper()
	spec, ok := reg.Platform(platform)
	if !ok {
		t.Fatalf("platform %s not registered", platform)
	}
	d.Platform, d.Kind = platform, spec.Kind
	ctx := registry.PlatformContext{
		Deployable: d,
		Environment: registry.StackEnvironment{
			Stack: "Shop", Name: "Staging",
			Values: map[string]any{"namespace": "shop", "project": "example-shop", "region": "us-east1", "cluster": "example", "imageRepository": "registry.example/shop"},
		},
	}
	ctx.Deployable.ResourceName = spec.NameOf(ctx)
	return spec.Lower(ctx)
}

func lowerResources(t *testing.T, reg *registry.Registry, platform string, d ir.ResolvedDeployable) map[string]*ir.Resource {
	t.Helper()
	result, err := lowerRun(t, reg, platform, d)
	if err != nil {
		t.Fatalf("%s: %v", platform, err)
	}
	resources := map[string]*ir.Resource{}
	for _, r := range result.Resources {
		resources[r.ID] = r
	}
	return resources
}

func TestResolvedCronJob(t *testing.T) {
	reg := assembleGKE(t)
	for _, platform := range []string{kubernetes.CronJob, gke.CronJob} {
		t.Run(platform, func(t *testing.T) {
			for _, run := range []*ir.ResolvedJob{
				{Schedule: "15 8 * * *", TimeZone: "Europe/Paris", TimeoutSeconds: 75, Retries: 2},
				{},
			} {
				nodes := lowerResources(t, reg, platform, ir.ResolvedDeployable{Name: "daily", Job: run})
				cron := nodes["daily.cronjob"].Properties["spec"].(map[string]any)
				job := cron["jobTemplate"].(map[string]any)["spec"].(map[string]any)
				pod := job["template"].(map[string]any)["spec"].(map[string]any)
				timeout := run.TimeoutSeconds
				if timeout == 0 {
					timeout = ir.DefaultJobTimeoutSeconds
				}
				if job["backoffLimit"] != run.Retries || pod["restartPolicy"] != "Never" || pod["activeDeadlineSeconds"] != timeout {
					t.Fatalf("job and pod for %+v: %v", run, job)
				}
				if run.Schedule == "" {
					if cron["suspend"] != true || cron["schedule"] != "0 0 31 2 *" {
						t.Errorf("on-demand template may run: %v", cron)
					}
				} else if cron["schedule"] != run.Schedule || cron["timeZone"] != run.TimeZone || cron["suspend"] != false {
					t.Errorf("scheduled job: %v", cron)
				}
			}
		})
	}
}

func TestResolvedBackgroundDeployments(t *testing.T) {
	reg := assembleGKE(t)
	for _, tc := range []struct {
		platforms []string
		run       ir.ResolvedDeployable
		replicas  int
		grace     any
		variables map[string]string
	}{
		{
			platforms: []string{kubernetes.Worker, gke.Worker},
			run:       ir.ResolvedDeployable{Worker: &ir.ResolvedWorker{Instances: 2, Concurrency: 7, GraceSeconds: 45}},
			replicas:  2, grace: 55,
			variables: map[string]string{ir.WorkerConcurrencyVariable: "7"},
		},
		{
			platforms: []string{kubernetes.Worker, gke.Worker},
			run:       ir.ResolvedDeployable{Worker: &ir.ResolvedWorker{Instances: 0, Concurrency: 2, GraceSeconds: 5}},
			replicas:  0, grace: 15,
			variables: map[string]string{ir.WorkerConcurrencyVariable: "2"},
		},
		{
			platforms: []string{gke.Worker},
			run: ir.ResolvedDeployable{
				Worker:   &ir.ResolvedWorker{Instances: 1, Concurrency: 4, GraceSeconds: 15},
				Settings: map[string]any{"replicas": 3, "terminationGracePeriodSeconds": 70},
			},
			replicas: 3, grace: 70,
			variables: map[string]string{ir.WorkerConcurrencyVariable: "4"},
		},
		{
			platforms: []string{kubernetes.Deriver, gke.Deriver},
			run: ir.ResolvedDeployable{Deriver: &ir.ResolvedDeriver{
				Instances: 1, Concurrency: 3, Models: map[string]string{"label": "model"}, DailyCostCapMicros: 12345,
			}},
			replicas: 1, variables: map[string]string{
				ir.WorkerConcurrencyVariable:   "3",
				ir.DeriverModelsVariable:       `{"label":"model"}`,
				ir.DeriverDailyCostCapVariable: "12345",
			},
		},
	} {
		tc.run.Name = "process"
		for _, platform := range tc.platforms {
			t.Run(platform, func(t *testing.T) {
				nodes := lowerResources(t, reg, platform, tc.run)
				spec := nodes["process.deployment"].Properties["spec"].(map[string]any)
				pod := spec["template"].(map[string]any)["spec"].(map[string]any)
				if spec["replicas"] != tc.replicas || pod["terminationGracePeriodSeconds"] != tc.grace {
					t.Errorf("replicas/grace = %v/%v, want %v/%v", spec["replicas"], pod["terminationGracePeriodSeconds"], tc.replicas, tc.grace)
				}
				vars := map[string]any{}
				container := pod["containers"].([]any)[0].(map[string]any)
				for _, raw := range container["env"].([]any) {
					item := raw.(map[string]any)
					vars[item["name"].(string)] = item["value"]
				}
				for name, want := range tc.variables {
					if vars[name] != want {
						t.Errorf("%s = %v, want %s", name, vars[name], want)
					}
				}
			})
		}
	}
}

func TestWorkerRefusals(t *testing.T) {
	reg := assembleGKE(t)
	for _, platform := range []string{kubernetes.Worker, gke.Worker} {
		for _, tc := range []struct {
			run  ir.ResolvedWorker
			want string
		}{
			{ir.ResolvedWorker{Instances: 1, Mode: ir.WorkerModeDrain}, "drain mode"},
			{ir.ResolvedWorker{Instances: 1, TickSeconds: 30}, "tick"},
			{ir.ResolvedWorker{Instances: 1, MaxInstances: 4}, "from 1 to 4 instances"},
		} {
			_, err := lowerRun(t, reg, platform, ir.ResolvedDeployable{Name: "worker", Worker: &tc.run})
			if _, ok := errors.AsType[*registry.UnrealizableError](err); !ok || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: got %v, want refusal containing %q", platform, err, tc.want)
			}
		}
	}
}

func TestGKEPodBindings(t *testing.T) {
	reg := assembleGKE(t)
	const file = kubernetes.CallsTokenDir + "/inventory/token"
	endpoint := map[string]any{"url": "http://inventory", "credential": map[string]any{"source": "token-file", "tokenFile": file}}
	key := ir.Output{Resource: "signing-key", Name: "privateKey"}
	d := ir.ResolvedDeployable{
		Name: "ShopAPIServer",
		Bindings: []*ir.Binding{
			{Field: "FIRST", Source: ir.BindingDerived, Edge: "one", Value: endpoint},
			{Field: "SECOND", Source: ir.BindingDerived, Edge: "two", Value: endpoint},
			{Field: "CALLEE", Source: ir.BindingDerived, Edge: "external", Value: map[string]any{"credential": map[string]any{"source": "signed-token", "key": key}}},
			{Field: "PAYMENT_KEY", Source: ir.BindingSecret, Secret: "PaymentsSecrets.API_KEY"},
		},
		Settings: map[string]any{"podAnnotations": map[string]any{"example.org/annotation": "kept"}},
	}
	nodes := lowerResources(t, reg, gke.Deployment, d)
	deploy := nodes[d.Name+".deployment"].Properties
	template := deploy["spec"].(map[string]any)["template"].(map[string]any)
	pod := template["spec"].(map[string]any)
	container := pod["containers"].([]any)[0].(map[string]any)
	if deploy["metadata"].(map[string]any)["name"] != "shopapiserver" || container["name"] != "shopapiserver" {
		t.Errorf("GKE spelling changed: %v", deploy["metadata"])
	}
	volumes := pod["volumes"].([]any)
	mounts := container["volumeMounts"].([]any)
	if len(volumes) != 1 || len(mounts) != 1 || volumes[0].(map[string]any)["name"] != "call-token-inventory" || mounts[0].(map[string]any)["mountPath"] != kubernetes.CallsTokenDir+"/inventory" {
		t.Errorf("token volumes/mounts = %v/%v", volumes, mounts)
	}
	secretID := d.Name + ".secret.callee_credential_key"
	secret := nodes[secretID]
	if secret == nil || secret.Provider == "" || secret.Properties["stringData"].(map[string]any)["value"] != key || secret.Properties["metadata"].(map[string]any)["name"] != "shopapiserver-callee-credential-key" {
		t.Fatalf("derived Secret = %+v", secret)
	}
	annotations := template["metadata"].(map[string]any)["annotations"].(map[string]any)
	if annotations["superschematic.dev/secret.callee_credential_key"] != (ir.Output{Resource: secretID, Name: "metadata.resourceVersion"}) || annotations["example.org/annotation"] != "kept" {
		t.Errorf("pod annotations: %v", annotations)
	}
	vars := mustJSON(t, container["env"])
	if strings.Contains(vars, "privateKey") || !strings.Contains(vars, secretID) || !strings.Contains(vars, "shop-paymentssecrets-api-key") {
		t.Errorf("secret references: %s", vars)
	}
	d.Bindings = []*ir.Binding{{Field: "UNKNOWN", Source: "unrecognized"}}
	if _, err := lowerRun(t, reg, gke.Deployment, d); err == nil || !strings.Contains(err.Error(), "binding UNKNOWN has source") {
		t.Errorf("unknown binding source: %v", err)
	}
}
