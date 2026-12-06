// Package kubernetes is the kubernetes target of the stack model
// (docs/stack-model.md, section 21): servers as Deployments behind
// ClusterIP Services in one namespace of a Kubernetes cluster, each with a
// ServiceAccount of its own, admitted to one another by NetworkPolicies
// derived from the stack's calls, and identified to one another by
// projected service account tokens the callee verifies against the
// cluster's own keys (D37, section 9.2). It is the platform the GKE and
// hosted Kubernetes targets of section 6.8 share; their databases and the
// rest of what they place are later registrations.
//
// It registers through the public registry package alone, as any
// extension does (D10), in a Go module of its own (D1). Every platform
// and connector here is a pure function to resource graph nodes typed by
// the Pulumi `kubernetes` provider, whose schemas the target pins and
// registers (package schemas), so resolution checks every node offline.
// The provisioner that applies them is `pulumi`, another extension, over
// the operator's kubeconfig: a distribution links both.
package kubernetes

import (
	"encoding/json"
	"fmt"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"

	"github.com/parable-work/superschematic/extensions/kubernetes/schemas"
)

// The names the extension registers.
const (
	// Name is the extension's name.
	Name = "kubernetes"

	// Target is the target's name.
	Target = "kubernetes"

	// Provider is the provider each platform of the target runs on: a
	// Kubernetes cluster. A deployable of another provider reaches a
	// server here, and a server here one of another provider, through the
	// core's generic connector (D63), at an exposed server's public
	// address, which this slice gives none (section 21.5).
	Provider = "kubernetes"

	// Package is the Pulumi package of the resource types, the key of its
	// version in the pulumi provisioner's ProviderVersions.
	Package = "kubernetes"

	// Deployment runs servers as Deployments behind Services.
	Deployment = "kubernetes.deployment"

	// HTTPConnector connects a server to one it calls.
	HTTPConnector = "kubernetes.deployment-deployment"

	// Provisioner is the provisioner the target names. The pulumi
	// extension registers it.
	Provisioner = "pulumi"

	// PolicyPublicOnlyIfExposed refuses a Service that takes traffic from
	// outside the cluster, or a NetworkPolicy that admits every peer, on
	// behalf of a deployable that is not exposed.
	PolicyPublicOnlyIfExposed = "public-only-if-exposed"
)

// ProviderVersion is the pulumi-kubernetes release the resource types are
// pinned at (schemas/pulumi-kubernetes.json). The provisioner installs the
// provider at this version, so what resolution validated is what applies.
const ProviderVersion = "4.35.1"

// The resource types the target emits, as Pulumi `kubernetes` tokens: an
// apiVersion and a kind each. Each is pinned in schemas/.
const (
	TypeDeployment     = "kubernetes:apps/v1:Deployment"
	TypeService        = "kubernetes:core/v1:Service"
	TypeServiceAccount = "kubernetes:core/v1:ServiceAccount"
	TypeSecret         = "kubernetes:core/v1:Secret"
	TypeNetworkPolicy  = "kubernetes:networking.k8s.io/v1:NetworkPolicy"
)

// The cluster's own files every pod has, which the kubelet mounts unless
// its service account opts out (section 21.4): the pod's service account
// token, whose audience is the API server, and the cluster's CA bundle,
// which signs the API server's certificate.
const (
	PodTokenFile  = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	ClusterCAFile = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
)

// DefaultJWKSURL is where a pod reaches the API server's keys: the
// in-cluster name of the API server, whose certificate the cluster's CA
// signs, and its /openid/v1/jwks, which default RBAC
// (system:service-account-issuer-discovery) lets every service account read.
const DefaultJWKSURL = "https://kubernetes.default.svc/openid/v1/jwks"

// targetValues is the schema of an environment's kubernetes values:
//
//   - namespace, the namespace every resource lands in, which the
//     cluster's operator creates (section 21.5);
//   - imageRepository, the registry path a server's image goes under,
//     `<imageRepository>/<stack>/<deployable>`, which the deploy pins to
//     a digest (section 11.2);
//   - serviceAccountIssuer, the `iss` of the cluster's service account
//     tokens, its --service-account-issuer: `https://kubernetes.default.
//     svc.cluster.local` on kubeadm and kind, the cluster's
//     container.googleapis.com URL on GKE, its oidc.eks URL on EKS
//     (`kubectl get --raw /.well-known/openid-configuration`);
//   - jwksUrl, where a callee fetches the issuer's keys, DefaultJWKSURL
//     unless set;
//   - clusterDomain, the cluster's DNS domain, `cluster.local` unless set.
const targetValues = `{
  "type": "object",
  "required": ["namespace", "imageRepository", "serviceAccountIssuer"],
  "properties": {
    "namespace": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$"},
    "imageRepository": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9.]*[a-z0-9])?(:[0-9]+)?(/[a-z0-9]([-a-z0-9._]*[a-z0-9])?)*$"},
    "serviceAccountIssuer": {"type": "string", "pattern": "^https://[^\\s,]+$"},
    "jwksUrl": {"type": "string", "pattern": "^https://[^\\s,]+$"},
    "clusterDomain": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"}
  },
  "additionalProperties": false
}`

// deploymentSettings is the schema of a server's settings on a
// Deployment: its replicas, its container's CPU request, its memory,
// requested and limited alike, and annotations on its ServiceAccount, through which a
// cloud's workload identity binds it to a cloud account (GKE's
// iam.gke.io/gcp-service-account, EKS's eks.amazonaws.com/role-arn).
const deploymentSettings = `{
  "type": "object",
  "properties": {
    "replicas": {"type": "integer", "minimum": 1, "maximum": 1000},
    "cpu": {"type": "string", "pattern": "^([0-9]+(\\.[0-9]+)?|[0-9]+m)$"},
    "memory": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
    "serviceAccountAnnotations": {"type": "object", "additionalProperties": {"type": "string"}}
  },
  "additionalProperties": false
}`

// onlyServers is why the target places no deployable of a kind but a
// server (section 21.5).
const onlyServers = "the kubernetes target places servers only so far (docs/stack-model.md, section 21.5, #634): its databases, jobs, workers, buckets, memory stores, sites and apps are later registrations"

// values are an environment's kubernetes values, defaults applied.
type values struct {
	namespace       string
	imageRepository string
	issuer          string
	jwksURL         string
	clusterDomain   string
}

// valuesOf reads an environment's values, which resolution has checked
// against targetValues.
func valuesOf(env registry.StackEnvironment) values {
	str := func(key, def string) string {
		if s, ok := env.Values[key].(string); ok && s != "" {
			return s
		}
		return def
	}
	return values{
		namespace:       str("namespace", ""),
		imageRepository: strings.TrimSuffix(str("imageRepository", ""), "/"),
		issuer:          str("serviceAccountIssuer", ""),
		jwksURL:         str("jwksUrl", DefaultJWKSURL),
		clusterDomain:   str("clusterDomain", "cluster.local"),
	}
}

// Extension is the kubernetes extension. Its zero value is the one a
// distribution links.
type Extension struct{}

// Name is the extension's name.
func (Extension) Name() string { return Name }

// Register adds the kubernetes target, its server platform and http
// connector, and the pinned schema of every resource type they emit. The
// target names no deploy seam yet, so an environment resolves and renders
// its program but `stack deploy` refuses it; the cluster's operator
// creates the namespace and the Secrets a stack's secret fields read
// (section 21.5).
func (Extension) Register(r *registry.Registry) error {
	if err := r.RegisterPlatform(registry.PlatformSpec{
		Name:      Deployment,
		Extension: Name,
		Provider:  Provider,
		Kind:      ir.DeployableServer,
		Languages: []string{registry.APILanguageGo, registry.APILanguageTypeScript, registry.APILanguageRust},
		Settings:  json.RawMessage(deploymentSettings),
		NameOf:    deploymentName,
		AddressOf: deploymentAddress,
		Lower:     lowerDeployment,
	}); err != nil {
		return err
	}
	if err := r.RegisterConnector(registry.ConnectorSpec{
		Name: HTTPConnector, Extension: Name, Edge: ir.EdgeHTTP, From: Deployment, To: Deployment, Connect: connectHTTP,
	}); err != nil {
		return err
	}
	types, err := schemas.ResourceTypes(ProviderVersion)
	if err != nil {
		return fmt.Errorf("kubernetes: %w", err)
	}
	unplaced := map[ir.DeployableKind]string{}
	for _, kind := range []ir.DeployableKind{
		ir.DeployableDatabase, ir.DeployableJob, ir.DeployableSite, ir.DeployableBucket,
		ir.DeployableWorker, ir.DeployableDeriver, ir.DeployableMemoryStore, ir.DeployableApp,
	} {
		unplaced[kind] = onlyServers
	}
	return r.RegisterTarget(registry.TargetSpec{
		Name:          Target,
		Extension:     Name,
		Platforms:     map[ir.DeployableKind]string{ir.DeployableServer: Deployment},
		Unplaced:      unplaced,
		Values:        json.RawMessage(targetValues),
		Provisioner:   Provisioner,
		ResourceTypes: types,
		Policies: []registry.PolicyRule{
			{Name: PolicyPublicOnlyIfExposed, Check: checkPublicOnlyIfExposed},
		},
	})
}
