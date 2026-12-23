package gcp

import "github.com/parable-work/superschematic/registry"

// The resource types the target emits, as Pulumi `gcp` tokens. Each is
// pinned in schemas/.
const (
	TypeAccount             = "gcp:serviceaccount/account:Account"
	TypeProjectIAMMember    = "gcp:projects/iAMMember:IAMMember"
	TypeProjectCustomRole   = "gcp:projects/iAMCustomRole:IAMCustomRole"
	TypeService             = "gcp:cloudrunv2/service:Service"
	TypeServiceIAMMember    = "gcp:cloudrunv2/serviceIamMember:ServiceIamMember"
	TypeJob                 = "gcp:cloudrunv2/job:Job"
	TypeJobIAMMember        = "gcp:cloudrunv2/jobIamMember:JobIamMember"
	TypeWorkerPool          = "gcp:cloudrunv2/workerPool:WorkerPool"
	TypeWorkerPoolIAMMember = "gcp:cloudrunv2/workerPoolIamMember:WorkerPoolIamMember"
	TypeSchedulerJob        = "gcp:cloudscheduler/job:Job"
	TypeSecret              = "gcp:secretmanager/secret:Secret"
	TypeSecretIAMMember     = "gcp:secretmanager/secretIamMember:SecretIamMember"
	TypeSecretVersion       = "gcp:secretmanager/secretVersion:SecretVersion"
	TypeInstance            = "gcp:sql/databaseInstance:DatabaseInstance"
	TypeDatabase            = "gcp:sql/database:Database"
	TypeUser                = "gcp:sql/user:User"
	TypeNetwork             = "gcp:compute/network:Network"
	TypeSubnetwork          = "gcp:compute/subnetwork:Subnetwork"
	TypeRouter              = "gcp:compute/router:Router"
	TypeRouterNAT           = "gcp:compute/routerNat:RouterNat"
	TypeEndpointGroup       = "gcp:compute/regionNetworkEndpointGroup:RegionNetworkEndpointGroup"
	TypeBackendService      = "gcp:compute/backendService:BackendService"
	TypeURLMap              = "gcp:compute/uRLMap:URLMap"
	TypeHTTPSProxy          = "gcp:compute/targetHttpsProxy:TargetHttpsProxy"
	TypeForwardingRule      = "gcp:compute/globalForwardingRule:GlobalForwardingRule"
	TypeGlobalAddress       = "gcp:compute/globalAddress:GlobalAddress"
	TypeDNSAuthorization    = "gcp:certificatemanager/dnsAuthorization:DnsAuthorization"
	TypeCertificate         = "gcp:certificatemanager/certificate:Certificate"
	TypeCertificateMap      = "gcp:certificatemanager/certificateMap:CertificateMap"
	TypeCertificateMapEntry = "gcp:certificatemanager/certificateMapEntry:CertificateMapEntry"
	TypeRecordSet           = "gcp:dns/recordSet:RecordSet"
	TypeBucket              = "gcp:storage/bucket:Bucket"

	// The types of a memory store (D75): its Memorystore for Valkey
	// instance, and the service connection policy that lets it create its
	// Private Service Connect endpoints on the environment's network. A
	// memoryStore edge's grant is a TypeProjectIAMMember held to the
	// instance by a condition, since an instance has no IAM policy.
	TypeMemoryStoreInstance     = "gcp:memorystore/instance:Instance"
	TypeServiceConnectionPolicy = "gcp:networkconnectivity/serviceConnectionPolicy:ServiceConnectionPolicy"

	// The types of a site (D55): the bucket that holds its files
	// (TypeBucket), the load balancer's backend for it, the HTTP proxy
	// of a site with no domain, and the global internet network endpoint
	// group and endpoint for an API of its origin on another provider (D91).
	TypeBackendBucket       = "gcp:compute/backendBucket:BackendBucket"
	TypeHTTPProxy           = "gcp:compute/targetHttpProxy:TargetHttpProxy"
	TypeGlobalEndpointGroup = "gcp:compute/globalNetworkEndpointGroup:GlobalNetworkEndpointGroup"
	TypeGlobalEndpoint      = "gcp:compute/globalNetworkEndpoint:GlobalNetworkEndpoint"

	// The types of the bootstrap graph (BootstrapEnvironment). A bucket
	// edge's grants (connectBucket) are of the last two too (D54).
	TypeRepository               = "gcp:artifactregistry/repository:Repository"
	TypeRepositoryIAMMember      = "gcp:artifactregistry/repositoryIamMember:RepositoryIamMember"
	TypeServiceAccountIAMMember  = "gcp:serviceaccount/iAMMember:IAMMember"
	TypeBucketIAMMember          = "gcp:storage/bucketIAMMember:BucketIAMMember"
	TypeCryptoKeyIAMMember       = "gcp:kms/cryptoKeyIAMMember:CryptoKeyIAMMember"
	TypeWorkloadIdentityPool     = "gcp:iam/workloadIdentityPool:WorkloadIdentityPool"
	TypeWorkloadIdentityProvider = "gcp:iam/workloadIdentityPoolProvider:WorkloadIdentityPoolProvider"
)

// targetValues is the schema of an environment's gcp values: the project
// and region every resource lands in, the project's number, which
// bootstrap records and the generated CI's identity names (D47), whether
// the environment is production, which the defaults and the policy rules
// read (section 7.5), and its telemetry, which turns each server's, job's
// and worker's trace export on (telemetry.go, D67, amended): to an OTLP/HTTP
// endpoint, Cloud Trace's unless it names a collector's, sampling a share
// of the traces when it says, with the collector's headers from a stack
// secret when it names one (#644). resourceNames says what names the
// environment's resources: stack, the default, the stack and its
// deployables alone, or environment, the environment too (resourceScope).
const targetValues = `{
  "type": "object",
  "required": ["project", "region"],
  "properties": {
    "project": {"type": "string", "pattern": "^[a-z][a-z0-9-]{4,28}[a-z0-9]$"},
    "projectNumber": {"type": "string", "pattern": "^[1-9][0-9]{5,19}$"},
    "region": {"type": "string", "pattern": "^[a-z]+-[a-z]+[0-9]+$"},
    "production": {"type": "boolean"},
    "resourceNames": {"enum": ["stack", "environment"]},
    "telemetry": {
      "type": "object",
      "properties": {
        "endpoint": {"type": "string", "pattern": "^https?://[^/?#\\s,]+(/[^?#\\s,]*)?$"},
        "sampleRatio": {"type": "number", "minimum": 0, "maximum": 1},
        "headersSecret": {"type": "string", "pattern": "^[A-Za-z_][A-Za-z0-9_]*\\.[A-Za-z_][A-Za-z0-9_]*$"}
      },
      "additionalProperties": false
    }
  },
  "additionalProperties": false
}`

// cloudRunSettings is the schema of a server's settings on Cloud Run.
// cpuAlwaysAllocated keeps an instance's CPU between requests, for a
// server that works between them, and bills the instance for its whole
// life (lowerService). telemetry turns the server's trace export on or
// off over its environment's (D67, amended).
const cloudRunSettings = `{
  "type": "object",
  "properties": {
    "minInstances": {"type": "integer", "minimum": 0},
    "maxInstances": {"type": "integer", "minimum": 1},
    "concurrency": {"type": "integer", "minimum": 1, "maximum": 1000},
    "cpu": {"type": "string", "pattern": "^([0-9]+(\\.[0-9]+)?|[0-9]+m)$"},
    "cpuAlwaysAllocated": {"type": "boolean"},
    "memory": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
    "telemetry": {"type": "boolean"}
  },
  "additionalProperties": false
}`

// cloudRunJobSettings is the schema of a job's settings on Cloud Run
// (D52): the resources of its one task, as a server's container takes,
// and whether it exports its traces, over its environment's telemetry
// (D67, amended).
const cloudRunJobSettings = `{
  "type": "object",
  "properties": {
    "cpu": {"type": "string", "pattern": "^([0-9]+(\\.[0-9]+)?|[0-9]+m)$"},
    "memory": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
    "telemetry": {"type": "boolean"}
  },
  "additionalProperties": false
}`

// siteSettings is the schema of a site's settings on the gcp site
// platform (D55): it takes none.
const siteSettings = `{
  "type": "object",
  "properties": {},
  "additionalProperties": false
}`

// cloudRunPoolSettings is the schema of the settings of what runs as a
// Cloud Run worker pool (D53): the resources of each instance's container.
// A worker pool's CPU is always allocated, which Cloud Run gives as one CPU
// or more, so a fraction of one is refused here rather than by the deploy.
// How many instances run, and how many messages each handles, are the
// core's settings (ir.ResolvedWorker). telemetry turns the trace export on
// or off over its environment's (D67, amended). A deriver takes these.
const cloudRunPoolSettings = `{
  "type": "object",
  "properties": {
    "cpu": {"type": "string", "pattern": "^([1-9][0-9]*(\\.[0-9]+)?|[1-9][0-9]{3,}m)$"},
    "memory": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
    "telemetry": {"type": "boolean"}
  },
  "additionalProperties": false
}`

// cloudRunWorkerSettings is the schema of a worker's settings on Cloud
// Run: a pool's (cloudRunPoolSettings). Its mode, idle time, fallback
// tick (D145) and instance counts are the core's settings
// (ir.ResolvedWorker).
const cloudRunWorkerSettings = `{
  "type": "object",
  "properties": {
    "cpu": {"type": "string", "pattern": "^([1-9][0-9]*(\\.[0-9]+)?|[1-9][0-9]{3,}m)$"},
    "memory": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
    "telemetry": {"type": "boolean"}
  },
  "additionalProperties": false
}`

// cloudSQLSettings is the schema of a database's settings on Cloud SQL.
const cloudSQLSettings = `{
  "type": "object",
  "properties": {
    "tier": {"type": "string", "pattern": "^db-[a-z0-9-]+$"},
    "highAvailability": {"type": "boolean"},
    "version": {"enum": ["POSTGRES_15", "POSTGRES_16", "POSTGRES_17"]},
    "deletionProtection": {"type": "boolean"},
    "diskSize": {"type": "integer", "minimum": 10}
  },
  "additionalProperties": false
}`

// storageSettings is the schema of a bucket's settings on Cloud Storage
// (D54): object versioning, off unless set, the age in days at which
// a lifecycle rule deletes an object, and the CORS rules the bucket
// answers a browser with (D148), in the shape every bucket platform takes
// (registry.BucketCORSSchema).
const storageSettings = `{
  "type": "object",
  "properties": {
    "versioning": {"type": "boolean"},
    "deleteAfterDays": {"type": "integer", "minimum": 1},
    "cors": ` + registry.BucketCORSSchema + `
  },
  "additionalProperties": false
}`

// cloudDNSValues is the schema of an environment's Cloud DNS values: the
// managed zone that holds the domain and the project it lives in.
const cloudDNSValues = `{
  "type": "object",
  "properties": {
    "zone": {"type": "string", "pattern": "^[a-z]([-a-z0-9]*[a-z0-9])?$"},
    "project": {"type": "string", "pattern": "^[a-z][a-z0-9-]{4,28}[a-z0-9]$"}
  },
  "additionalProperties": false
}`

// values are an environment's gcp values.
type values struct {
	project       string
	projectNumber string
	region        string
	production    bool
}

// valuesOf reads the values resolution checked against targetValues.
func valuesOf(env registry.StackEnvironment) values {
	project, _ := env.Values["project"].(string)
	projectNumber, _ := env.Values["projectNumber"].(string)
	region, _ := env.Values["region"].(string)
	production, _ := env.Values["production"].(bool)
	return values{project: project, projectNumber: projectNumber, region: region, production: production}
}

// The defaults section 7.5 and the platforms' settings fall back to.
const (
	// containerPort is the port every server listens on: Cloud Run's
	// default, which it also passes in PORT.
	containerPort = 8080

	// The paths of the entrypoint's health checks (section 8.1):
	// readinessPath answers 200 while every database the server connects
	// to answers, and 503 while it drains; livenessPath answers 200 while
	// the process runs.
	readinessPath = "/readyz"
	livenessPath  = "/healthz"

	// The startup probe asks readinessPath every startupPeriod seconds, each
	// time for at most startupTimeout, and fails the instance after
	// startupFailures misses: two minutes for its databases to answer.
	startupPeriod   = 5
	startupTimeout  = 4
	startupFailures = 24

	// The liveness probe asks livenessPath every livenessPeriod seconds, each
	// time for at most livenessTimeout, and restarts the instance after
	// livenessFailures misses in a row.
	livenessPeriod   = 15
	livenessTimeout  = 5
	livenessFailures = 3

	// maxJobRetries is the most retries Cloud Run gives a job's task
	// (D52).
	maxJobRetries = 10

	defaultCPU      = "1"
	defaultMemory   = "512Mi"
	defaultTier     = "db-custom-1-3840"
	defaultPostgres = "POSTGRES_16"

	// egressRange is the subnet Direct VPC egress takes its addresses from:
	// two per instance, so a /20 serves about two thousand.
	egressRange = "10.8.0.0/20"

	// memoryStoreRange is the subnet the Private Service Connect endpoints
	// of the environment's memory stores take their addresses from (D75):
	// two per instance, a primary's and a reader's, beside egressRange.
	memoryStoreRange = "10.8.16.0/24"

	// recordTTL is the TTL of every record Cloud DNS writes.
	recordTTL = 300
)
