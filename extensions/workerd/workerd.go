// Package workerd is the self-hosted `workerd` deployment target of the stack
// model (#1086): it runs a stack's TypeScript servers, D1 SQLite databases,
// direct-TCP Postgres databases (#1084), R2 buckets, SQLite Durable Object
// MemoryStores (`MemoryStoreObject`), Cron/Workflow jobs (`scheduled.ts`),
// Queue/Behavior drainers (`drain.ts`), and static sites (`assets` + `site.js`)
// on standalone or bucket-clustered `workerd` (https://workerd.dev/).
//
// It registers exclusively through the public registry package (D10) in a Go
// module of its own (D1). Every platform and connector is pure. When the
// environment configures `kubernetes` values, it emits pinned Pulumi
// `kubernetes` resources (Deployment with downward-API `POD_IP` cluster flags,
// HTTP and headless cluster Services, ServiceAccount, and NetworkPolicies);
// otherwise it emits closed-schema `workerd` resource nodes describing the
// self-hosted single-node or clustered bundle.
//
// Explicit non-goal: `workerd` is not a hardened multi-tenant sandbox for
// executing untrusted code without a VM/OS isolation boundary. This target
// refuses untrusted agent-run sandbox provider slots.
package workerd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/parable-work/superschematic/extensions/kubernetes"
	k8sschemas "github.com/parable-work/superschematic/extensions/kubernetes/schemas"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

// The names the extension registers.
const (
	// Name is the extension's name.
	Name = "workerd"

	// Target is the target's name.
	Target = "workerd"

	// Provider is the provider each platform of the target runs on.
	Provider = "workerd"

	// Provisioner is the provisioner used when lowering to Kubernetes.
	Provisioner = "pulumi"

	// Platforms covering the full TypeScript deployable set.
	Server      = "workerd.server"
	D1          = "workerd.d1"
	Postgres    = "workerd.postgres"
	R2          = "workerd.r2"
	MemoryStore = "workerd.memorystore"
	Cron        = "workerd.cron"
	Drainer     = "workerd.drainer"
	Site        = "workerd.site"

	// Connectors realizing intra-workerd edges.
	ServerD1Connector           = "workerd.server-d1"
	CronD1Connector             = "workerd.cron-d1"
	DrainerD1Connector          = "workerd.drainer-d1"
	ServerPostgresConnector     = "workerd.server-postgres"
	CronPostgresConnector       = "workerd.cron-postgres"
	DrainerPostgresConnector    = "workerd.drainer-postgres"
	ServerR2Connector           = "workerd.server-r2"
	CronR2Connector             = "workerd.cron-r2"
	DrainerR2Connector          = "workerd.drainer-r2"
	ServerMemoryStoreConnector  = "workerd.server-memorystore"
	CronMemoryStoreConnector    = "workerd.cron-memorystore"
	DrainerMemoryStoreConnector = "workerd.drainer-memorystore"
	ServerHTTPConnector         = "workerd.server-server"
	CronHTTPConnector           = "workerd.cron-server"
	DrainerHTTPConnector        = "workerd.drainer-server"
	SiteServerConnector         = "workerd.site-server"

	// Policy rules enforced offline during stack resolution.
	PolicyClusterOptIn        = "workerd-cluster-opt-in"
	PolicyNoKVOrCFQueues      = "workerd-no-kv-or-cf-queues"
	PolicyPublicOnlyIfExposed = "public-only-if-exposed"
	PolicyNoUntrustedSandbox  = "workerd-no-untrusted-sandbox"
	PolicyOneSite             = "workerd-one-site"
	PolicySingleReplica       = "workerd-single-replica"
)

// Deployment modes and isolate topologies.
const (
	ModeSingle  = "single"
	ModeCluster = "cluster"

	IsolateModeComposed = "composed"
	IsolateModeMulti    = "multi-isolate"

	// DefaultPort is the default HTTP port workerd serves on.
	DefaultPort = 8080

	// DefaultClusterPort is the default peer-to-peer cluster RPC port.
	DefaultClusterPort = 7000

	// DefaultImage is the official multi-arch workerd container image.
	DefaultImage = "docker.io/cloudflare/workerd:1.20261207.1"

	// MemoryStoreClass is the SQLite Durable Object class implementing MemoryStore.
	MemoryStoreClass = "MemoryStoreObject"

	// MemoryStoreScript is the script name reported on MemoryStore DO connections.
	MemoryStoreScript = "workerd-composed"
)

// Closed-schema resource types emitted by the `workerd` provider in
// non-Kubernetes (single-node / Docker / BYO host) mode.
const (
	TypeWorker      = "workerd:runtime/worker:Worker"
	TypeD1Database  = "workerd:storage/d1:Database"
	TypePostgresDB  = "workerd:storage/postgres:Database"
	TypeR2Bucket    = "workerd:storage/r2:Bucket"
	TypeMemoryStore = "workerd:storage/memorystore:MemoryStore"
	TypeSite        = "workerd:runtime/site:Site"
	TypeCluster     = "workerd:runtime/cluster:Cluster"
	TypeLoopback    = "workerd:runtime/loopback:Key"
)

// Extension is the self-hosted workerd extension.
type Extension struct {
	// Getenv overrides os.Getenv for migration runner configuration (for tests).
	Getenv func(string) string

	// HTTPClient overrides the HTTP client used for D1 admin migration hooks (for tests).
	HTTPClient *http.Client

	// MigrateExec overrides running `superschematic-migrate` (for tests).
	MigrateExec func(ctx context.Context, env []string, binary string, args ...string) ([]byte, error)
}

// Name returns the extension's name.
func (Extension) Name() string { return Name }

// Register adds the workerd target, its platforms, connectors, resource type
// schemas (including pinned pulumi-kubernetes schemas for Kubernetes lowering),
// migration runner, and policy rules.
func (e Extension) Register(r *registry.Registry) error {
	none := func(registry.PlatformContext) any { return nil }
	tsOnly := []string{registry.APILanguageTypeScript}

	for _, spec := range []registry.PlatformSpec{
		{
			Name:            Server,
			Kind:            ir.DeployableServer,
			Languages:       tsOnly,
			Artifact:        ir.ArtifactBundle,
			Settings:        json.RawMessage(serverSettings),
			IdentityConfig:  identityConfig,
			NameOf:          deployableName,
			AddressOf:       serverAddress,
			PublicAddressOf: serverPublicAddress,
			Lower:           lowerServer,
		},
		{
			Name:      D1,
			Kind:      ir.DeployableDatabase,
			Dialects:  []string{registry.SQLDialectSQLite},
			NameOf:    deployableName,
			AddressOf: none,
			Lower:     lowerD1,
		},
		{
			Name:      Postgres,
			Kind:      ir.DeployableDatabase,
			Dialects:  []string{registry.SQLDialectPostgres},
			Settings:  json.RawMessage(postgresSettings),
			NameOf:    deployableName,
			AddressOf: none,
			Lower:     lowerPostgres,
		},
		{
			Name:      R2,
			Kind:      ir.DeployableBucket,
			NameOf:    bucketDeployableName,
			AddressOf: none,
			Lower:     lowerR2,
		},
		{
			Name:      MemoryStore,
			Kind:      ir.DeployableMemoryStore,
			NameOf:    memoryStoreDeployableName,
			AddressOf: none,
			Lower:     lowerMemoryStore,
		},
		{
			Name:      Cron,
			Kind:      ir.DeployableJob,
			Languages: tsOnly,
			Artifact:  ir.ArtifactBundle,
			NameOf:    deployableName,
			AddressOf: none,
			Lower:     lowerCron,
		},
		{
			Name:         Drainer,
			Kind:         ir.DeployableWorker,
			Languages:    tsOnly,
			Artifact:     ir.ArtifactBundle,
			WakesWorkers: true,
			NameOf:       deployableName,
			AddressOf:    none,
			Lower:        lowerDrainer,
		},
		{
			Name:            Site,
			Kind:            ir.DeployableSite,
			NameOf:          deployableName,
			AddressOf:       siteAddress,
			PublicAddressOf: sitePublicAddress,
			ServesOrigin:    true,
			Lower:           lowerSite,
		},
	} {
		spec.Extension, spec.Provider = Name, Provider
		if err := r.RegisterPlatform(spec); err != nil {
			return err
		}
	}

	for _, spec := range []registry.ConnectorSpec{
		{Name: ServerD1Connector, Edge: ir.EdgeSQL, From: Server, To: D1, Connect: connectD1},
		{Name: CronD1Connector, Edge: ir.EdgeSQL, From: Cron, To: D1, Connect: connectD1},
		{Name: DrainerD1Connector, Edge: ir.EdgeSQL, From: Drainer, To: D1, Connect: connectD1},

		{Name: ServerPostgresConnector, Edge: ir.EdgeSQL, From: Server, To: Postgres, Connect: connectPostgres},
		{Name: CronPostgresConnector, Edge: ir.EdgeSQL, From: Cron, To: Postgres, Connect: connectPostgres},
		{Name: DrainerPostgresConnector, Edge: ir.EdgeSQL, From: Drainer, To: Postgres, Connect: connectPostgres},

		{Name: ServerR2Connector, Edge: ir.EdgeBucket, From: Server, To: R2, Connect: connectR2},
		{Name: CronR2Connector, Edge: ir.EdgeBucket, From: Cron, To: R2, Connect: connectR2},
		{Name: DrainerR2Connector, Edge: ir.EdgeBucket, From: Drainer, To: R2, Connect: connectR2},

		{Name: ServerMemoryStoreConnector, Edge: ir.EdgeMemoryStore, From: Server, To: MemoryStore, Connect: connectMemoryStore},
		{Name: CronMemoryStoreConnector, Edge: ir.EdgeMemoryStore, From: Cron, To: MemoryStore, Connect: connectMemoryStore},
		{Name: DrainerMemoryStoreConnector, Edge: ir.EdgeMemoryStore, From: Drainer, To: MemoryStore, Connect: connectMemoryStore},

		{Name: ServerHTTPConnector, Edge: ir.EdgeHTTP, From: Server, To: Server, Connect: connectHTTP},
		{Name: CronHTTPConnector, Edge: ir.EdgeHTTP, From: Cron, To: Server, Connect: connectHTTP},
		{Name: DrainerHTTPConnector, Edge: ir.EdgeHTTP, From: Drainer, To: Server, Connect: connectHTTP},

		{Name: SiteServerConnector, Edge: ir.EdgeSite, From: Site, To: Server, Connect: connectSite},
	} {
		spec.Extension = Name
		if err := r.RegisterConnector(spec); err != nil {
			return err
		}
	}

	// Register workerd's own closed schemas alongside pinned pulumi-kubernetes
	// schemas for environments that configure `kubernetes`.
	types := make(map[string]json.RawMessage, len(resourceTypes)+8)
	for typ, schema := range resourceTypes {
		types[typ] = json.RawMessage(schema)
	}
	k8sTypes, err := k8sschemas.ResourceTypes(kubernetes.ProviderVersion)
	if err != nil {
		return fmt.Errorf("workerd: load kubernetes schemas: %w", err)
	}
	for typ, schema := range k8sTypes {
		types[typ] = schema
	}

	return r.RegisterTarget(registry.TargetSpec{
		Name:      Target,
		Extension: Name,
		Platforms: map[ir.DeployableKind]string{
			ir.DeployableServer:      Server,
			ir.DeployableDatabase:    Postgres,
			ir.DeployableBucket:      R2,
			ir.DeployableMemoryStore: MemoryStore,
			ir.DeployableJob:         Cron,
			ir.DeployableWorker:      Drainer,
			ir.DeployableSite:        Site,
		},
		DatabasePlatforms: map[string]string{
			registry.SQLDialectSQLite:   D1,
			registry.SQLDialectPostgres: Postgres,
		},
		Unplaced: map[ir.DeployableKind]string{
			ir.DeployableDeriver: "the workerd target does not place derivers; place the deriver on kubernetes.deriver or gcp.cloudrun in a mixed-provider environment",
			ir.DeployableApp:     "the workerd target runs Workers bundles only, not custom app binaries; place the app on kubernetes.app, gcp.cloudrunapp or cloudflare.container-app",
		},
		Values:        json.RawMessage(targetValues),
		Provisioner:   Provisioner,
		State:         e.stateStore(),
		Migrations:    e.migrationRunner(),
		ResourceTypes: types,
		Policies: []registry.PolicyRule{
			{Name: PolicyClusterOptIn, Check: checkClusterOptIn},
			{Name: PolicyNoKVOrCFQueues, Check: checkNoKVOrCFQueues},
			{Name: PolicyPublicOnlyIfExposed, Check: checkPublicOnlyIfExposed},
			{Name: PolicyNoUntrustedSandbox, Check: checkNoUntrustedSandbox, Whole: true},
			{Name: PolicyOneSite, Check: checkOneSite},
			{Name: PolicySingleReplica, Check: checkSingleReplica},
		},
	})
}

// targetValues is the JSON Schema of a `workerd` environment's values.
const targetValues = `{
  "type": "object",
  "properties": {
    "mode": {"type": "string", "enum": ["single", "cluster"]},
    "isolateMode": {"type": "string", "enum": ["composed", "multi-isolate"]},
    "experimentalCluster": {"type": "boolean"},
    "port": {"type": "integer", "x-superschematic-scalar": "Network.Port", "minimum": 1, "maximum": 65535},
    "compatibilityDate": {"type": "string", "pattern": "^[0-9]{4}-[0-9]{2}-[0-9]{2}$"},
    "cluster": {
      "type": "object",
      "required": ["bucket"],
      "properties": {
        "bucket": {"type": "string", "minLength": 1},
        "port": {"type": "integer", "x-superschematic-scalar": "Network.Port", "minimum": 1, "maximum": 65535},
        "keySecret": {"type": "string", "minLength": 1}
      },
      "additionalProperties": false
    },
    "telemetry": {
      "type": "object",
      "required": ["endpoint"],
      "properties": {
        "endpoint": {"type": "string", "pattern": "^https?://[^\\s]+$"},
        "sampleRatio": {"type": "number", "minimum": 0, "maximum": 1},
        "headersSecret": {"type": "string", "minLength": 1}
      },
      "additionalProperties": false
    },
    "kubernetes": {
      "type": "object",
      "required": ["namespace", "imageRepository"],
      "properties": {
        "namespace": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$"},
        "imageRepository": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9.]*[a-z0-9])?(:[0-9]+)?(/[a-z0-9]([-a-z0-9._]*[a-z0-9])?)*$"},
        "replicas": {"type": "integer", "minimum": 1, "maximum": 1000},
        "cpu": {"type": "string", "pattern": "^([0-9]+(\\.[0-9]+)?|[0-9]+m)$"},
        "memory": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
        "clusterDomain": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"},
        "storage": {"type": "string", "pattern": "^[1-9][0-9]*(Mi|Gi|Ti)$"},
        "storageClass": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$"},
        "serviceAccountAnnotations": {"type": "object", "additionalProperties": {"type": "string"}}
      },
      "additionalProperties": false
    }
  },
  "additionalProperties": false
}`

const serverSettings = `{
  "type": "object",
  "properties": {
    "routePrefix": {"type": "string", "pattern": "^/[A-Za-z0-9/_-]*$"}
  },
  "additionalProperties": false
}`

const postgresSettings = `{
  "type": "object",
  "properties": {
    "urlSecret": {"type": "string", "minLength": 1}
  },
  "additionalProperties": false
}`

// identityConfig defaults to Secure=false when no domain/TLS is configured,
// and Secure=true is handled via environment domain when behind HTTPS ingress.
const identityConfig = `{"cookie":{"secure":false}}`

// resourceTypes are the closed schemas of the `workerd` provider's own nodes.
var resourceTypes = map[string]string{
	TypeWorker: `{
	  "type": "object",
	  "required": ["name", "kind", "mode", "compatibilityDate", "port"],
	  "properties": {
	    "name": {"type": "string", "minLength": 1},
	    "kind": {"enum": ["server", "job", "worker"]},
	    "mode": {"enum": ["single", "cluster"]},
	    "isolateMode": {"enum": ["composed", "multi-isolate"]},
	    "compatibilityDate": {"type": "string", "pattern": "^[0-9]{4}-[0-9]{2}-[0-9]{2}$"},
	    "port": {"type": "integer", "minimum": 1, "maximum": 65535},
	    "exposed": {"type": "boolean"},
	    "schedule": {"type": "string"},
	    "workflowClass": {"type": "string"},
	    "queues": {"type": "array", "items": {"type": "string", "minLength": 1}},
	    "serves": {"type": "array", "items": {"type": "string", "minLength": 1}},
	    "bindings": {"type": "array", "items": {"type": "object"}}
	  },
	  "additionalProperties": false
	}`,
	TypeD1Database: `{
	  "type": "object",
	  "required": ["name", "service", "databaseId"],
	  "properties": {
	    "name": {"type": "string", "minLength": 1},
	    "service": {"type": "string", "minLength": 1},
	    "databaseId": {"type": "string", "minLength": 1}
	  },
	  "additionalProperties": false
	}`,
	TypePostgresDB: `{
	  "type": "object",
	  "required": ["name", "service", "urlSecret"],
	  "properties": {
	    "name": {"type": "string", "minLength": 1},
	    "service": {"type": "string", "minLength": 1},
	    "urlSecret": {"type": "string", "minLength": 1}
	  },
	  "additionalProperties": false
	}`,
	TypeR2Bucket: `{
	  "type": "object",
	  "required": ["name", "service"],
	  "properties": {
	    "name": {"type": "string", "minLength": 1},
	    "service": {"type": "string", "minLength": 1}
	  },
	  "additionalProperties": false
	}`,
	TypeMemoryStore: `{
	  "type": "object",
	  "required": ["name", "service", "className", "scriptName"],
	  "properties": {
	    "name": {"type": "string", "minLength": 1},
	    "service": {"type": "string", "minLength": 1},
	    "className": {"type": "string", "minLength": 1},
	    "scriptName": {"type": "string", "minLength": 1}
	  },
	  "additionalProperties": false
	}`,
	TypeSite: `{
	  "type": "object",
	  "required": ["name", "dir", "build", "output", "port"],
	  "properties": {
	    "name": {"type": "string", "minLength": 1},
	    "dir": {"type": "string", "minLength": 1},
	    "build": {"type": "string", "minLength": 1},
	    "output": {"type": "string", "minLength": 1},
	    "fallback": {"type": "string", "minLength": 1},
	    "port": {"type": "integer", "minimum": 1, "maximum": 65535},
	    "origin": {"type": "array", "items": {"type": "object"}}
	  },
	  "additionalProperties": false
	}`,
	TypeCluster: `{
	  "type": "object",
	  "required": ["name", "bucket", "port", "keySecret"],
	  "properties": {
	    "name": {"type": "string", "minLength": 1},
	    "bucket": {"type": "string", "minLength": 1},
	    "port": {"type": "integer", "minimum": 1, "maximum": 65535},
	    "keySecret": {"type": "string", "minLength": 1}
	  },
	  "additionalProperties": false
	}`,
	TypeLoopback: `{
	  "type": "object",
	  "required": ["server", "algorithm"],
	  "properties": {
	    "server": {"type": "string", "minLength": 1},
	    "algorithm": {"enum": ["Ed25519"]}
	  },
	  "additionalProperties": false
	}`,
}

// envValues holds parsed target values for a `workerd` environment.
type envValues struct {
	mode                string
	isolateMode         string
	experimentalCluster bool
	port                int
	compatDate          string
	cluster             *clusterValues
	telemetry           *telemetryValues
	kubernetes          *kubernetesValues
}

type clusterValues struct {
	bucket    string
	port      int
	keySecret string
}

type telemetryValues struct {
	endpoint      string
	sampleRatio   *float64
	headersSecret string
}

type kubernetesValues struct {
	namespace                 string
	imageRepository           string
	replicas                  int
	cpu                       string
	memory                    string
	clusterDomain             string
	storage                   string
	storageClass              string
	serviceAccountAnnotations map[string]string
}

func valuesOf(env registry.StackEnvironment) envValues {
	return valuesFromMap(env.Values)
}

func valuesFromMap(m map[string]any) envValues {
	v := envValues{
		mode:        ModeSingle,
		isolateMode: IsolateModeComposed,
		port:        DefaultPort,
		compatDate:  workerdconfig.DefaultCompatibilityDate,
	}
	if m == nil {
		return v
	}
	if mode, ok := m["mode"].(string); ok && mode != "" {
		v.mode = mode
	}
	if im, ok := m["isolateMode"].(string); ok && im != "" {
		v.isolateMode = im
	}
	if exp, ok := m["experimentalCluster"].(bool); ok {
		v.experimentalCluster = exp
	}
	if port, ok := intVal(m["port"]); ok && port > 0 {
		v.port = port
	}
	if cd, ok := m["compatibilityDate"].(string); ok && cd != "" {
		v.compatDate = cd
	}
	if cl, ok := m["cluster"].(map[string]any); ok {
		cv := &clusterValues{
			port:      DefaultClusterPort,
			keySecret: "Workerd.CLUSTER_KEY",
		}
		if b, ok := cl["bucket"].(string); ok {
			cv.bucket = b
		}
		if p, ok := intVal(cl["port"]); ok && p > 0 {
			cv.port = p
		}
		if ks, ok := cl["keySecret"].(string); ok && ks != "" {
			cv.keySecret = ks
		}
		v.cluster = cv
	}
	if tel, ok := m["telemetry"].(map[string]any); ok {
		tv := &telemetryValues{}
		if ep, ok := tel["endpoint"].(string); ok {
			tv.endpoint = ep
		}
		if sr, ok := tel["sampleRatio"].(float64); ok {
			tv.sampleRatio = &sr
		}
		if hs, ok := tel["headersSecret"].(string); ok {
			tv.headersSecret = hs
		}
		v.telemetry = tv
	}
	if k8s, ok := m["kubernetes"].(map[string]any); ok {
		kv := &kubernetesValues{
			replicas:      1,
			cpu:           "500m",
			memory:        "512Mi",
			clusterDomain: "cluster.local",
			storage:       defaultStorage,
		}
		if ns, ok := k8s["namespace"].(string); ok {
			kv.namespace = ns
		}
		if repo, ok := k8s["imageRepository"].(string); ok {
			kv.imageRepository = strings.TrimSuffix(repo, "/")
		}
		if rep, ok := intVal(k8s["replicas"]); ok && rep > 0 {
			kv.replicas = rep
		}
		if cpu, ok := k8s["cpu"].(string); ok && cpu != "" {
			kv.cpu = cpu
		}
		if mem, ok := k8s["memory"].(string); ok && mem != "" {
			kv.memory = mem
		}
		if dom, ok := k8s["clusterDomain"].(string); ok && dom != "" {
			kv.clusterDomain = dom
		}
		if size, ok := k8s["storage"].(string); ok && size != "" {
			kv.storage = size
		}
		if class, ok := k8s["storageClass"].(string); ok {
			kv.storageClass = class
		}
		if ann, ok := k8s["serviceAccountAnnotations"].(map[string]any); ok && len(ann) > 0 {
			kv.serviceAccountAnnotations = make(map[string]string, len(ann))
			for k, val := range ann {
				if s, ok := val.(string); ok {
					kv.serviceAccountAnnotations[k] = s
				}
			}
		}
		v.kubernetes = kv
	}
	return v
}

func intVal(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if n == float64(int(n)) {
			return int(n), true
		}
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i), true
		}
	}
	return 0, false
}

// kebab lowercases a name and joins its words with hyphens, as the
// kubernetes extension names the same objects (a Secret the operator
// creates for it among them): ShopAPIServer is shop-api-server, STRIPE_KEY
// is stripe-key, a dot is a hyphen, and no hyphen leads or trails.
func kebab(name string) string {
	return strings.Trim(ir.Kebab(strings.ReplaceAll(name, ".", "_")), "-")
}

func deployableName(ctx registry.PlatformContext) any {
	return kebab(ctx.Deployable.Name)
}

func bucketDeployableName(ctx registry.PlatformContext) any {
	if len(ctx.Deployable.Services) == 1 {
		return kebab(ctx.Deployable.Services[0].Name)
	}
	return kebab(ctx.Deployable.Name)
}

func memoryStoreDeployableName(ctx registry.PlatformContext) any {
	if len(ctx.Deployable.Services) == 1 {
		return ctx.Deployable.Services[0].Name
	}
	return kebab(ctx.Deployable.Name)
}
