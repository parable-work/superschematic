package gcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	artifactregistry "cloud.google.com/go/artifactregistry/apiv1"
	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	cloudbuild "cloud.google.com/go/cloudbuild/apiv1/v2"
	"cloud.google.com/go/cloudbuild/apiv1/v2/cloudbuildpb"
	"cloud.google.com/go/iam/apiv1/iampb"
	kms "cloud.google.com/go/kms/apiv1"
	"cloud.google.com/go/kms/apiv1/kmspb"
	logging "cloud.google.com/go/logging/apiv2"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	resourcemanager "cloud.google.com/go/resourcemanager/apiv3"
	"cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	run "cloud.google.com/go/run/apiv2"
	"cloud.google.com/go/run/apiv2/runpb"
	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	serviceusage "cloud.google.com/go/serviceusage/apiv1"
	"cloud.google.com/go/serviceusage/apiv1/serviceusagepb"
	"cloud.google.com/go/storage"
	"github.com/googleapis/gax-go/v2"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/parable-work/superschematic/registry"
)

// Cloud is what the gcp target calls on Google Cloud directly, outside the
// provisioner: what bootstrap makes before Pulumi can run (section 7.3),
// the secret values `stack secrets set` and bootstrap write, and the deploy
// manifests. NewCloud returns the one over Google Cloud's client
// libraries, which authenticate with application default credentials;
// tests pass a fake. Every call is idempotent but CreateObject, which
// refuses an object that it wrote before.
type Cloud interface {
	// EnableServices enables APIs (`run.googleapis.com`) on a project.
	EnableServices(ctx context.Context, project string, services []string) error

	// ProjectNumber returns a project's number, from the name Resource
	// Manager gives the project, `projects/<number>`. The provider of the
	// generated CI's Workload Identity Federation is named by it (D47).
	ProjectNumber(ctx context.Context, project string) (string, error)

	// EnsureBucket creates a bucket with uniform access, public access
	// prevention and object versioning, unless it exists.
	EnsureBucket(ctx context.Context, project, bucket, location string) (created bool, err error)

	// EnsureLifecycleRule gives a bucket rule unless it has it already: it
	// puts rule in place of the bucket's rules that delete objects under
	// the same prefixes, or after its rules when none does, and keeps the
	// bucket's other rules. It reports whether it changed the bucket. It
	// returns an error that wraps ErrBucketChanged, and changes nothing,
	// when another writer changed the bucket after it read the rules.
	EnsureLifecycleRule(ctx context.Context, bucket string, rule LifecycleRule) (changed bool, err error)

	// EnsureKey creates a key ring and a symmetric encryption key in it,
	// unless they exist.
	EnsureKey(ctx context.Context, project, location, keyRing, key string) (created bool, err error)

	// ReadObject returns an object's content, or an error that wraps
	// fs.ErrNotExist.
	ReadObject(ctx context.Context, bucket, object string) ([]byte, error)

	// WriteObject replaces an object.
	WriteObject(ctx context.Context, bucket, object string, data []byte) error

	// DeleteObject deletes an object; a missing one is not an error.
	DeleteObject(ctx context.Context, bucket, object string) error

	// CreateObject writes an object only where none is live, with the
	// precondition ifGenerationMatch=0, which Cloud Storage checks in the
	// write itself: of two writers, one creates it. It returns an error
	// that wraps fs.ErrExist, and writes nothing, when one is live. The
	// deploy lock is such an object (D46, amended).
	CreateObject(ctx context.Context, bucket, object string, data []byte) error

	// ReadObjectGeneration returns an object's content and the generation
	// of its live version, or an error that wraps fs.ErrNotExist.
	ReadObjectGeneration(ctx context.Context, bucket, object string) (data []byte, generation int64, err error)

	// DeleteObjectGeneration deletes an object while generation is its
	// live version, with the precondition ifGenerationMatch, and reports
	// whether it did: false when the object is gone, or another
	// generation is live.
	DeleteObjectGeneration(ctx context.Context, bucket, object string, generation int64) (deleted bool, err error)

	// DeleteObjectVersion deletes one version of an object, the
	// generation given, for good: in a bucket that keeps versions, as the
	// state bucket does, a delete of the live object alone would keep it
	// as a noncurrent version. A missing one is not an error. A queue
	// operation's result is deleted so (D68, amended).
	DeleteObjectVersion(ctx context.Context, bucket, object string, generation int64) error

	// WriteSiteObject replaces an object of a site's bucket, which the
	// site's load balancer serves with contentType and cacheControl
	// (D55). It returns an error that wraps fs.ErrNotExist when the
	// bucket does not exist.
	WriteSiteObject(ctx context.Context, bucket, object string, data []byte, contentType, cacheControl string) error

	// EnsureSecret creates a Secret Manager secret with automatic
	// replication, unless it exists.
	EnsureSecret(ctx context.Context, project, secret string) (created bool, err error)

	// GrantSecretAccess adds members to the accessor role of a secret,
	// leaving its other members as they are.
	GrantSecretAccess(ctx context.Context, project, secret string, members []string) error

	// SecretHasValue reports whether a secret exists with an enabled
	// latest version.
	SecretHasValue(ctx context.Context, project, secret string) (bool, error)

	// AddSecretVersion adds a version holding value. It returns an error
	// that wraps registry.ErrSecretNotCreated when the secret does not
	// exist.
	AddSecretVersion(ctx context.Context, project, secret string, value []byte) error

	// AccessSecret returns the value of a secret's latest version.
	AccessSecret(ctx context.Context, project, secret string) ([]byte, error)

	// ImageDigest returns the digest, `sha256:<hex>`, of the image an
	// Artifact Registry tag names (`<repository>:<tag>`), or of an image
	// given by digest (`<repository>@sha256:<hex>`), or an error that wraps
	// fs.ErrNotExist when the tag, or the image, does not exist.
	ImageDigest(ctx context.Context, image string) (string, error)

	// RunBuild runs a Cloud Build build of a Docker image in the
	// project's region, and returns once it finished: with the digest of
	// the image it pushed, or an error that names the build's logs.
	RunBuild(ctx context.Context, project, region string, spec BuildSpec) (*BuildResult, error)

	// EnsureJob creates a Cloud Run job, or updates it when it differs
	// from spec, and reports whether it changed anything.
	EnsureJob(ctx context.Context, project, region string, spec JobSpec) (changed bool, err error)

	// JobImage returns the image of a job's one container, or an error
	// that wraps fs.ErrNotExist when the job does not exist.
	JobImage(ctx context.Context, project, region, job string) (string, error)

	// RunJob runs a job once, with args in place of its container's, or
	// as the job is when args is nil, and returns once the execution
	// finished, whether it succeeded or not, after the retries the job
	// gives its task. An error means it could not start the execution or
	// wait for it to finish, which may still be running.
	RunJob(ctx context.Context, project, region, job string, args []string) (*JobRun, error)

	// ExecutionStderr returns the lines the task of run, an execution
	// RunJob finished, wrote to stderr, oldest first, from Cloud Logging:
	// those match selects, a Cloud Logging filter, or all of them when it
	// is empty. Cloud Logging receives them seconds after the execution
	// ends, so it reads again until it finds some or wait has passed, and
	// then returns none.
	ExecutionStderr(ctx context.Context, run *JobRun, match string, wait time.Duration) ([]string, error)
}

// LifecycleRule is a bucket's lifecycle rule that deletes each object
// whose name begins with one of Prefixes once it is AgeDays old. In a
// bucket that keeps versions, as the state bucket does, the rule makes a
// live object noncurrent, and a later pass of Cloud Storage's lifecycle
// deletes that version, which is as old.
type LifecycleRule struct {
	Prefixes []string
	AgeDays  int
}

// BuildSpec is a Cloud Build build of a Docker image.
type BuildSpec struct {
	// Bucket and Object hold the build context: a gzipped tarball.
	Bucket string
	Object string

	// Dockerfile is the Dockerfile's path in the context.
	Dockerfile string

	// Extend is the path in the context of a Dockerfile that extends the
	// image Dockerfile builds (D144), or empty. The build then makes
	// Dockerfile's image under BuildBaseTag, which it does not push, and
	// Image from Extend with the build argument BASE naming it.
	Extend string

	// Image is the repository and tag the build pushes,
	// `<repository>:<tag>`.
	Image string

	// ServiceAccount is the email of the account the build runs as.
	ServiceAccount string

	// Timeout bounds the build.
	Timeout time.Duration
}

// BuildResult is a finished build.
type BuildResult struct {
	// ID names the build, and LogURL is where its logs are.
	ID     string
	LogURL string

	// Digest is the digest of the image it pushed, `sha256:<hex>`.
	Digest string
}

// JobSpec is a Cloud Run job that runs one container to its end, once,
// with no retry.
type JobSpec struct {
	// Name is the job's name in its project and region.
	Name string

	// Container names the job's one container, and Image is its image, by
	// digest.
	Container string
	Image     string

	// ServiceAccount is the email of the account the job runs as.
	ServiceAccount string

	// Timeout bounds one run.
	Timeout time.Duration

	// Labels are the job's labels.
	Labels map[string]string
}

// JobRun is one finished execution of a job.
type JobRun struct {
	// Name is the execution's resource name, and LogURI where its logs
	// are.
	Name   string
	LogURI string

	// Created is when the execution was created, so a read of its logs
	// looks no further back; zero when Cloud Run did not say.
	Created time.Time

	// Succeeded is whether its one task succeeded; Message is Cloud Run's
	// account of why it did not.
	Succeeded bool
	Message   string
}

// NewCloud returns the Cloud over Google Cloud's client libraries. Each
// client is made on first use, so a command that never reaches Google
// Cloud, such as resolution, needs no credentials.
func NewCloud() Cloud { return &googleCloud{} }

// googleCloud is Cloud over the client libraries.
type googleCloud struct {
	mu       sync.Mutex
	usage    *serviceusage.Client
	storage  *storage.Client
	kms      *kms.KeyManagementClient
	secrets  *secretmanager.Client
	registry *artifactregistry.Client
	projects *resourcemanager.ProjectsClient
	builds   *cloudbuild.Client
	jobs     *run.JobsClient
	logs     *logging.Client
	clientOK bool
}

// clients makes the clients once.
func (c *googleCloud) clients(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.clientOK {
		return nil
	}
	var err error
	if c.usage, err = serviceusage.NewClient(ctx); err != nil {
		return fmt.Errorf("gcp: the Service Usage client (application default credentials: gcloud auth application-default login): %w", err)
	}
	if c.storage, err = storage.NewClient(ctx); err != nil {
		return fmt.Errorf("gcp: the Cloud Storage client: %w", err)
	}
	if c.kms, err = kms.NewKeyManagementClient(ctx); err != nil {
		return fmt.Errorf("gcp: the Cloud KMS client: %w", err)
	}
	if c.secrets, err = secretmanager.NewClient(ctx); err != nil {
		return fmt.Errorf("gcp: the Secret Manager client: %w", err)
	}
	if c.registry, err = artifactregistry.NewClient(ctx); err != nil {
		return fmt.Errorf("gcp: the Artifact Registry client: %w", err)
	}
	if c.projects, err = resourcemanager.NewProjectsClient(ctx); err != nil {
		return fmt.Errorf("gcp: the Resource Manager client: %w", err)
	}
	if c.builds, err = cloudbuild.NewClient(ctx); err != nil {
		return fmt.Errorf("gcp: the Cloud Build client: %w", err)
	}
	if c.jobs, err = run.NewJobsClient(ctx); err != nil {
		return fmt.Errorf("gcp: the Cloud Run jobs client: %w", err)
	}
	if c.logs, err = logging.NewClient(ctx); err != nil {
		return fmt.Errorf("gcp: the Cloud Logging client: %w", err)
	}
	c.clientOK = true
	return nil
}

// enableBatch is the most services one BatchEnableServices call takes.
const enableBatch = 20

func (c *googleCloud) EnableServices(ctx context.Context, project string, services []string) error {
	if err := c.clients(ctx); err != nil {
		return err
	}
	for batch := range slices.Chunk(services, enableBatch) {
		op, err := c.usage.BatchEnableServices(ctx, &serviceusagepb.BatchEnableServicesRequest{
			Parent:     "projects/" + project,
			ServiceIds: batch,
		})
		if err != nil {
			return fmt.Errorf("gcp: enable %v on %s: %w", batch, project, err)
		}
		if _, err := op.Wait(ctx); err != nil {
			return fmt.Errorf("gcp: enable %v on %s: %w", batch, project, err)
		}
	}
	return nil
}

func (c *googleCloud) ProjectNumber(ctx context.Context, project string) (string, error) {
	if err := c.clients(ctx); err != nil {
		return "", err
	}
	p, err := c.projects.GetProject(ctx, &resourcemanagerpb.GetProjectRequest{Name: "projects/" + project})
	if err != nil {
		return "", fmt.Errorf("gcp: project %s: %w", project, err)
	}
	number, ok := strings.CutPrefix(p.GetName(), "projects/")
	if !ok || number == "" || strings.Trim(number, "0123456789") != "" {
		return "", fmt.Errorf("gcp: project %s is named %q, not projects/<number>", project, p.GetName())
	}
	return number, nil
}

func (c *googleCloud) EnsureBucket(ctx context.Context, project, bucket, location string) (bool, error) {
	if err := c.clients(ctx); err != nil {
		return false, err
	}
	handle := c.storage.Bucket(bucket)
	_, err := handle.Attrs(ctx)
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, storage.ErrBucketNotExist) {
		return false, fmt.Errorf("gcp: bucket %s: %w", bucket, err)
	}
	err = handle.Create(ctx, project, &storage.BucketAttrs{
		Location:                 location,
		UniformBucketLevelAccess: storage.UniformBucketLevelAccess{Enabled: true},
		PublicAccessPrevention:   storage.PublicAccessPreventionEnforced,
		VersioningEnabled:        true,
	})
	if status.Code(err) == codes.AlreadyExists || isConflict(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("gcp: create bucket %s in %s: %w", bucket, project, err)
	}
	return true, nil
}

func (c *googleCloud) EnsureLifecycleRule(ctx context.Context, bucket string, rule LifecycleRule) (bool, error) {
	if err := c.clients(ctx); err != nil {
		return false, err
	}
	handle := c.storage.Bucket(bucket)
	attrs, err := handle.Attrs(ctx)
	if err != nil {
		return false, fmt.Errorf("gcp: bucket %s: %w", bucket, err)
	}
	rules, changed := withLifecycleRule(attrs.Lifecycle.Rules, rule)
	if !changed {
		return false, nil
	}
	// The update replaces the bucket's whole lifecycle, so it applies only
	// to the configuration it was read from.
	_, err = handle.If(storage.BucketConditions{MetagenerationMatch: attrs.MetaGeneration}).
		Update(ctx, storage.BucketAttrsToUpdate{Lifecycle: &storage.Lifecycle{Rules: rules}})
	if preconditionFailed(err) {
		return false, fmt.Errorf("gcp: set the lifecycle of bucket %s: %w", bucket, ErrBucketChanged)
	}
	if err != nil {
		return false, fmt.Errorf("gcp: set the lifecycle of bucket %s: %w", bucket, err)
	}
	return true, nil
}

// ErrBucketChanged is what EnsureLifecycleRule wraps when another writer
// changed the bucket between its read of the lifecycle and its write.
var ErrBucketChanged = errors.New("another writer changed the bucket's configuration; read it again")

// withLifecycleRule returns rules with rule in place of the first rule
// that deletes objects under the same prefixes, in any order, and with no
// other such rule, or with rule after them when none does; and whether
// that differs from rules.
func withLifecycleRule(rules []storage.LifecycleRule, rule LifecycleRule) ([]storage.LifecycleRule, bool) {
	want := storage.LifecycleRule{
		Action:    storage.LifecycleAction{Type: storage.DeleteAction},
		Condition: storage.LifecycleCondition{AgeInDays: int64(rule.AgeDays), MatchesPrefix: slices.Sorted(slices.Values(rule.Prefixes))},
	}
	ours := func(r storage.LifecycleRule) bool {
		return r.Action.Type == storage.DeleteAction &&
			slices.Equal(slices.Sorted(slices.Values(r.Condition.MatchesPrefix)), want.Condition.MatchesPrefix)
	}
	out := make([]storage.LifecycleRule, 0, len(rules)+1)
	placed := false
	for _, r := range rules {
		switch {
		case !ours(r):
			out = append(out, r)
		case !placed:
			out = append(out, want)
			placed = true
		}
	}
	if !placed {
		out = append(out, want)
	}
	if len(out) != len(rules) {
		return out, true
	}
	for i := range out {
		a, b := out[i], rules[i]
		a.Condition.MatchesPrefix = slices.Sorted(slices.Values(a.Condition.MatchesPrefix))
		b.Condition.MatchesPrefix = slices.Sorted(slices.Values(b.Condition.MatchesPrefix))
		if !reflect.DeepEqual(a, b) {
			return out, true
		}
	}
	return rules, false
}

// isConflict reports whether err is the JSON API's 409, which a bucket
// another run created in between returns.
func isConflict(err error) bool {
	var coded interface{ HTTPCode() int }
	return errors.As(err, &coded) && coded.HTTPCode() == 409
}

func (c *googleCloud) EnsureKey(ctx context.Context, project, location, keyRing, key string) (bool, error) {
	if err := c.clients(ctx); err != nil {
		return false, err
	}
	parent := fmt.Sprintf("projects/%s/locations/%s", project, location)
	ring := parent + "/keyRings/" + keyRing
	created := false
	if _, err := c.kms.GetKeyRing(ctx, &kmspb.GetKeyRingRequest{Name: ring}); status.Code(err) == codes.NotFound {
		_, err := c.kms.CreateKeyRing(ctx, &kmspb.CreateKeyRingRequest{Parent: parent, KeyRingId: keyRing, KeyRing: &kmspb.KeyRing{}})
		if err != nil && status.Code(err) != codes.AlreadyExists {
			return false, fmt.Errorf("gcp: create key ring %s: %w", ring, err)
		}
		created = true
	} else if err != nil {
		return false, fmt.Errorf("gcp: key ring %s: %w", ring, err)
	}
	name := ring + "/cryptoKeys/" + key
	if _, err := c.kms.GetCryptoKey(ctx, &kmspb.GetCryptoKeyRequest{Name: name}); status.Code(err) == codes.NotFound {
		_, err := c.kms.CreateCryptoKey(ctx, &kmspb.CreateCryptoKeyRequest{
			Parent:      ring,
			CryptoKeyId: key,
			CryptoKey:   &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT},
		})
		if err != nil && status.Code(err) != codes.AlreadyExists {
			return false, fmt.Errorf("gcp: create key %s: %w", name, err)
		}
		created = true
	} else if err != nil {
		return false, fmt.Errorf("gcp: key %s: %w", name, err)
	}
	return created, nil
}

func (c *googleCloud) ReadObject(ctx context.Context, bucket, object string) ([]byte, error) {
	if err := c.clients(ctx); err != nil {
		return nil, err
	}
	r, err := c.storage.Bucket(bucket).Object(object).NewReader(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil, fmt.Errorf("gs://%s/%s: %w", bucket, object, fs.ErrNotExist)
	}
	if err != nil {
		return nil, fmt.Errorf("gcp: read gs://%s/%s: %w", bucket, object, err)
	}
	defer func() { _ = r.Close() }()
	return io.ReadAll(r)
}

func (c *googleCloud) WriteObject(ctx context.Context, bucket, object string, data []byte) error {
	if err := c.clients(ctx); err != nil {
		return err
	}
	w := c.storage.Bucket(bucket).Object(object).NewWriter(ctx)
	w.ContentType = contentType(object)
	if _, err := w.Write(data); err != nil {
		_ = w.Close()
		return fmt.Errorf("gcp: write gs://%s/%s: %w", bucket, object, err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("gcp: write gs://%s/%s: %w", bucket, object, err)
	}
	return nil
}

func (c *googleCloud) WriteSiteObject(ctx context.Context, bucket, object string, data []byte, contentType, cacheControl string) error {
	if err := c.clients(ctx); err != nil {
		return err
	}
	w := c.storage.Bucket(bucket).Object(object).NewWriter(ctx)
	w.ContentType = contentType
	w.CacheControl = cacheControl
	_, err := w.Write(data)
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	var gerr *googleapi.Error
	if errors.As(err, &gerr) && gerr.Code == http.StatusNotFound {
		return fmt.Errorf("gcp: write gs://%s/%s: bucket %s: %w", bucket, object, bucket, fs.ErrNotExist)
	}
	if err != nil {
		return fmt.Errorf("gcp: write gs://%s/%s: %w", bucket, object, err)
	}
	return nil
}

// contentType is the content type of an object the target writes: a
// build context's tarball, or a JSON document.
func contentType(object string) string {
	if strings.HasSuffix(object, ".tar.gz") {
		return "application/gzip"
	}
	return "application/json"
}

func (c *googleCloud) DeleteObject(ctx context.Context, bucket, object string) error {
	if err := c.clients(ctx); err != nil {
		return err
	}
	err := c.storage.Bucket(bucket).Object(object).Delete(ctx)
	if err != nil && !errors.Is(err, storage.ErrObjectNotExist) {
		return fmt.Errorf("gcp: delete gs://%s/%s: %w", bucket, object, err)
	}
	return nil
}

func (c *googleCloud) CreateObject(ctx context.Context, bucket, object string, data []byte) error {
	if err := c.clients(ctx); err != nil {
		return err
	}
	w := c.storage.Bucket(bucket).Object(object).If(storage.Conditions{DoesNotExist: true}).NewWriter(ctx)
	w.ContentType = contentType(object)
	_, err := w.Write(data)
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	switch {
	case preconditionFailed(err):
		return fmt.Errorf("gs://%s/%s: %w", bucket, object, fs.ErrExist)
	case err != nil:
		return fmt.Errorf("gcp: create gs://%s/%s: %w", bucket, object, err)
	}
	return nil
}

func (c *googleCloud) ReadObjectGeneration(ctx context.Context, bucket, object string) ([]byte, int64, error) {
	if err := c.clients(ctx); err != nil {
		return nil, 0, err
	}
	r, err := c.storage.Bucket(bucket).Object(object).NewReader(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil, 0, fmt.Errorf("gs://%s/%s: %w", bucket, object, fs.ErrNotExist)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("gcp: read gs://%s/%s: %w", bucket, object, err)
	}
	defer func() { _ = r.Close() }()
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, 0, fmt.Errorf("gcp: read gs://%s/%s: %w", bucket, object, err)
	}
	return data, r.Attrs.Generation, nil
}

func (c *googleCloud) DeleteObjectGeneration(ctx context.Context, bucket, object string, generation int64) (bool, error) {
	if err := c.clients(ctx); err != nil {
		return false, err
	}
	err := c.storage.Bucket(bucket).Object(object).If(storage.Conditions{GenerationMatch: generation}).Delete(ctx)
	switch {
	case errors.Is(err, storage.ErrObjectNotExist), preconditionFailed(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("gcp: delete gs://%s/%s: %w", bucket, object, err)
	}
	return true, nil
}

func (c *googleCloud) DeleteObjectVersion(ctx context.Context, bucket, object string, generation int64) error {
	if err := c.clients(ctx); err != nil {
		return err
	}
	err := c.storage.Bucket(bucket).Object(object).Generation(generation).Delete(ctx)
	if err != nil && !errors.Is(err, storage.ErrObjectNotExist) {
		return fmt.Errorf("gcp: delete gs://%s/%s#%d: %w", bucket, object, generation, err)
	}
	return nil
}

// preconditionFailed reports whether err is Cloud Storage's refusal of a
// write or a delete whose generation precondition did not hold: 412 over
// the JSON API, FAILED_PRECONDITION over gRPC.
func preconditionFailed(err error) bool {
	if err == nil {
		return false
	}
	var gerr *googleapi.Error
	if errors.As(err, &gerr) {
		return gerr.Code == http.StatusPreconditionFailed
	}
	return status.Code(err) == codes.FailedPrecondition
}

func (c *googleCloud) EnsureSecret(ctx context.Context, project, secret string) (bool, error) {
	if err := c.clients(ctx); err != nil {
		return false, err
	}
	_, err := c.secrets.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{
		Parent:   "projects/" + project,
		SecretId: secret,
		Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{
			Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}},
		}},
	})
	if status.Code(err) == codes.AlreadyExists {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("gcp: create secret %s in %s: %w", secret, project, err)
	}
	return true, nil
}

// secretAccessor is the role that reads a secret's versions.
const secretAccessor = "roles/secretmanager.secretAccessor"

func (c *googleCloud) GrantSecretAccess(ctx context.Context, project, secret string, members []string) error {
	if err := c.clients(ctx); err != nil {
		return err
	}
	resource := secretResource(project, secret)
	policy, err := c.secrets.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: resource})
	if err != nil {
		return fmt.Errorf("gcp: the IAM policy of %s: %w", resource, err)
	}
	if !addMembers(policy, secretAccessor, members) {
		return nil
	}
	if _, err := c.secrets.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: resource, Policy: policy}); err != nil {
		return fmt.Errorf("gcp: grant %s on %s: %w", secretAccessor, resource, err)
	}
	return nil
}

// addMembers adds members to role's binding in policy and reports whether
// it changed anything.
func addMembers(policy *iampb.Policy, role string, members []string) bool {
	var binding *iampb.Binding
	for _, b := range policy.Bindings {
		if b.Role == role && b.Condition == nil {
			binding = b
			break
		}
	}
	if binding == nil {
		binding = &iampb.Binding{Role: role}
		policy.Bindings = append(policy.Bindings, binding)
	}
	changed := false
	for _, m := range members {
		if !slices.Contains(binding.Members, m) {
			binding.Members = append(binding.Members, m)
			changed = true
		}
	}
	return changed
}

func secretResource(project, secret string) string {
	return fmt.Sprintf("projects/%s/secrets/%s", project, secret)
}

func (c *googleCloud) SecretHasValue(ctx context.Context, project, secret string) (bool, error) {
	if err := c.clients(ctx); err != nil {
		return false, err
	}
	v, err := c.secrets.GetSecretVersion(ctx, &secretmanagerpb.GetSecretVersionRequest{Name: secretResource(project, secret) + "/versions/latest"})
	if status.Code(err) == codes.NotFound {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("gcp: secret %s in %s: %w", secret, project, err)
	}
	return v.State == secretmanagerpb.SecretVersion_ENABLED, nil
}

func (c *googleCloud) AddSecretVersion(ctx context.Context, project, secret string, value []byte) error {
	if err := c.clients(ctx); err != nil {
		return err
	}
	_, err := c.secrets.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{
		Parent:  secretResource(project, secret),
		Payload: &secretmanagerpb.SecretPayload{Data: value},
	})
	if status.Code(err) == codes.NotFound {
		return fmt.Errorf("gcp: secret %s in %s: %w", secret, project, registry.ErrSecretNotCreated)
	}
	if err != nil {
		// The error names the secret, never the value.
		return fmt.Errorf("gcp: add a version of secret %s in %s: %w", secret, project, err)
	}
	return nil
}

func (c *googleCloud) AccessSecret(ctx context.Context, project, secret string) ([]byte, error) {
	if err := c.clients(ctx); err != nil {
		return nil, err
	}
	v, err := c.secrets.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: secretResource(project, secret) + "/versions/latest"})
	if err != nil {
		return nil, fmt.Errorf("gcp: read secret %s in %s: %w", secret, project, err)
	}
	return v.Payload.Data, nil
}

// tagResource returns the Artifact Registry resource name of an image's
// tag: `<region>-docker.pkg.dev/<project>/<repository>/<image>:<tag>` is
// projects/<project>/locations/<region>/repositories/<repository>/packages/<image>/tags/<tag>,
// with each slash of the image's name escaped.
func tagResource(image string) (string, error) {
	slash := strings.LastIndex(image, "/")
	colon := strings.LastIndex(image, ":")
	if colon < slash || colon < 0 {
		return "", fmt.Errorf("gcp: image %q names no tag", image)
	}
	pkg, ok := packageResource(image[:colon])
	if !ok || image[colon+1:] == "" {
		return "", fmt.Errorf("gcp: image %q is not <region>-docker.pkg.dev/<project>/<repository>/<image>:<tag>", image)
	}
	return pkg + "/tags/" + image[colon+1:], nil
}

// versionResource returns the Artifact Registry resource name of an image
// given by digest: `<region>-docker.pkg.dev/<project>/<repository>/<image>@sha256:<hex>`
// is projects/<project>/locations/<region>/repositories/<repository>/packages/<image>/versions/sha256:<hex>.
func versionResource(image string) (string, error) {
	ref, digest, ok := strings.Cut(image, "@")
	if !ok || !digestPattern.MatchString(digest) {
		return "", fmt.Errorf("gcp: image %q names no digest", image)
	}
	pkg, ok := packageResource(ref)
	if !ok {
		return "", fmt.Errorf("gcp: image %q is not <region>-docker.pkg.dev/<project>/<repository>/<image>@sha256:<hex>", image)
	}
	return pkg + "/versions/" + digest, nil
}

// packageResource returns the Artifact Registry resource name of an
// image's package, `<region>-docker.pkg.dev/<project>/<repository>/<image>`
// with no tag or digest, and whether ref is one.
func packageResource(ref string) (string, bool) {
	host, rest, _ := strings.Cut(ref, "/")
	region, ok := strings.CutSuffix(host, "-docker.pkg.dev")
	parts := strings.SplitN(rest, "/", 3)
	if !ok || region == "" || len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" || strings.ContainsAny(rest, ":@") {
		return "", false
	}
	return fmt.Sprintf("projects/%s/locations/%s/repositories/%s/packages/%s", parts[0], region, parts[1], url.PathEscape(parts[2])), true
}

func (c *googleCloud) ImageDigest(ctx context.Context, image string) (string, error) {
	if _, digest, ok := strings.Cut(image, "@"); ok {
		name, err := versionResource(image)
		if err != nil {
			return "", err
		}
		if err := c.clients(ctx); err != nil {
			return "", err
		}
		_, err = c.registry.GetVersion(ctx, &artifactregistrypb.GetVersionRequest{Name: name})
		if status.Code(err) == codes.NotFound {
			return "", fmt.Errorf("gcp: %s: %w", image, fs.ErrNotExist)
		}
		if err != nil {
			return "", fmt.Errorf("gcp: the version of %s: %w", image, err)
		}
		return digest, nil
	}
	name, err := tagResource(image)
	if err != nil {
		return "", err
	}
	if err := c.clients(ctx); err != nil {
		return "", err
	}
	tag, err := c.registry.GetTag(ctx, &artifactregistrypb.GetTagRequest{Name: name})
	if status.Code(err) == codes.NotFound {
		return "", fmt.Errorf("gcp: %s: %w", image, fs.ErrNotExist)
	}
	if err != nil {
		return "", fmt.Errorf("gcp: the tag of %s: %w", image, err)
	}
	_, digest, ok := strings.Cut(tag.Version, "/versions/")
	if !ok || !strings.HasPrefix(digest, "sha256:") {
		return "", fmt.Errorf("gcp: the tag of %s names version %q, not a digest", image, tag.Version)
	}
	return digest, nil
}

// dockerStep is the Cloud Build step that builds and pushes an image. BuildKit
// reads the Dockerfile's cache mounts and its Dockerfile.dockerignore.
const dockerStep = "gcr.io/cloud-builders/docker"

func (c *googleCloud) RunBuild(ctx context.Context, project, region string, spec BuildSpec) (*BuildResult, error) {
	if err := c.clients(ctx); err != nil {
		return nil, err
	}
	build := &cloudbuildpb.Build{
		Source: &cloudbuildpb.Source{Source: &cloudbuildpb.Source_StorageSource{
			StorageSource: &cloudbuildpb.StorageSource{Bucket: spec.Bucket, Object: spec.Object},
		}},
		Steps:          buildSteps(spec),
		Images:         []string{spec.Image},
		ServiceAccount: "projects/" + project + "/serviceAccounts/" + spec.ServiceAccount,
		Timeout:        durationpb.New(spec.Timeout),
		Options: &cloudbuildpb.BuildOptions{
			// A build that names its account sends its logs to Cloud
			// Logging only, and the server images compile Rust and Go.
			Logging:     cloudbuildpb.BuildOptions_CLOUD_LOGGING_ONLY,
			MachineType: cloudbuildpb.BuildOptions_E2_HIGHCPU_8,
		},
	}
	op, err := c.builds.CreateBuild(ctx, &cloudbuildpb.CreateBuildRequest{
		Parent:    fmt.Sprintf("projects/%s/locations/%s", project, region),
		ProjectId: project,
		Build:     build,
	})
	if err != nil {
		return nil, fmt.Errorf("gcp: start the build of %s: %w", spec.Image, err)
	}
	// The operation of a build in a region is one the operations service
	// does not find, so op.Wait fails with NotFound at once: the build
	// itself is polled, by the name its operation's metadata gives it.
	meta, err := op.Metadata()
	if err != nil || meta.GetBuild().GetId() == "" {
		return nil, fmt.Errorf("gcp: the build of %s started, but its operation %s names no build: %v", spec.Image, op.Name(), err)
	}
	name := fmt.Sprintf("projects/%s/locations/%s/builds/%s", project, region, meta.GetBuild().GetId())
	done, err := c.waitBuild(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("gcp: the build of %s (logs: %s): %w", spec.Image, meta.GetBuild().GetLogUrl(), err)
	}
	if done.GetStatus() != cloudbuildpb.Build_SUCCESS {
		return nil, fmt.Errorf("gcp: the build of %s ended %s: %s (logs: %s)", spec.Image, done.GetStatus(), done.GetStatusDetail(), done.GetLogUrl())
	}
	for _, image := range done.GetResults().GetImages() {
		if image.GetName() == spec.Image {
			return &BuildResult{ID: done.GetId(), LogURL: done.GetLogUrl(), Digest: image.GetDigest()}, nil
		}
	}
	return nil, fmt.Errorf("gcp: the build of %s pushed no image of that name (logs: %s)", spec.Image, done.GetLogUrl())
}

// BuildBaseTag is the tag a build gives the image its generated Dockerfile
// builds when another Dockerfile extends it (D144). It names the image in
// the build's own Docker daemon alone, for the extending build's FROM: the
// build pushes the extended image and never this one.
const BuildBaseTag = "superschematic-generated:base"

// buildSteps are the steps of a build of spec: one docker build of its
// Dockerfile, tagged as the image the build pushes, or, when a Dockerfile
// extends the image (D144), that build tagged BuildBaseTag and then the
// extending Dockerfile's, with the build argument BASE naming it, tagged
// as the image. Both run in one build, so the second reads the first from
// the build's daemon.
func buildSteps(spec BuildSpec) []*cloudbuildpb.BuildStep {
	step := func(args ...string) *cloudbuildpb.BuildStep {
		return &cloudbuildpb.BuildStep{Name: dockerStep, Env: []string{"DOCKER_BUILDKIT=1"}, Args: args}
	}
	if spec.Extend == "" {
		return []*cloudbuildpb.BuildStep{step("build", "-f", spec.Dockerfile, "-t", spec.Image, ".")}
	}
	return []*cloudbuildpb.BuildStep{
		step("build", "-f", spec.Dockerfile, "-t", BuildBaseTag, "."),
		step("build", "-f", spec.Extend, "--build-arg", registry.ImageBaseArg+"="+BuildBaseTag, "-t", spec.Image, "."),
	}
}

// buildPoll is how often waitBuild reads a running build.
const buildPoll = 5 * time.Second

// waitBuild reads the build name names until it ends, or ctx is done.
func (c *googleCloud) waitBuild(ctx context.Context, name string) (*cloudbuildpb.Build, error) {
	for {
		build, err := c.builds.GetBuild(ctx, &cloudbuildpb.GetBuildRequest{Name: name})
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		if buildEnded(build.GetStatus()) {
			return build, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(buildPoll):
		}
	}
}

// buildEnded reports whether a build in status has ended, whether or not
// it succeeded.
func buildEnded(status cloudbuildpb.Build_Status) bool {
	switch status {
	case cloudbuildpb.Build_SUCCESS, cloudbuildpb.Build_FAILURE, cloudbuildpb.Build_INTERNAL_ERROR,
		cloudbuildpb.Build_TIMEOUT, cloudbuildpb.Build_CANCELLED, cloudbuildpb.Build_EXPIRED:
		return true
	}
	return false
}

// jobResource is a job's resource name.
func jobResource(project, region, job string) string {
	return fmt.Sprintf("projects/%s/locations/%s/jobs/%s", project, region, job)
}

// jobOf is the job spec describes.
func jobOf(spec JobSpec) *runpb.Job {
	return &runpb.Job{
		Labels: spec.Labels,
		Template: &runpb.ExecutionTemplate{
			TaskCount:   1,
			Parallelism: 1,
			Template: &runpb.TaskTemplate{
				Containers:     []*runpb.Container{{Name: spec.Container, Image: spec.Image}},
				Retries:        &runpb.TaskTemplate_MaxRetries{MaxRetries: 0},
				Timeout:        durationpb.New(spec.Timeout),
				ServiceAccount: spec.ServiceAccount,
			},
		},
	}
}

// jobMatches reports whether a job runs what spec describes.
func jobMatches(job *runpb.Job, spec JobSpec) bool {
	task := job.GetTemplate().GetTemplate()
	containers := task.GetContainers()
	return len(containers) == 1 && containers[0].GetName() == spec.Container && containers[0].GetImage() == spec.Image &&
		task.GetServiceAccount() == spec.ServiceAccount && task.GetMaxRetries() == 0 &&
		task.GetTimeout().AsDuration() == spec.Timeout && job.GetTemplate().GetTaskCount() == 1
}

func (c *googleCloud) EnsureJob(ctx context.Context, project, region string, spec JobSpec) (bool, error) {
	if err := c.clients(ctx); err != nil {
		return false, err
	}
	name := jobResource(project, region, spec.Name)
	current, err := c.jobs.GetJob(ctx, &runpb.GetJobRequest{Name: name})
	switch {
	case status.Code(err) == codes.NotFound:
		op, err := c.jobs.CreateJob(ctx, &runpb.CreateJobRequest{
			Parent: fmt.Sprintf("projects/%s/locations/%s", project, region),
			JobId:  spec.Name,
			Job:    jobOf(spec),
		})
		if err != nil {
			return false, fmt.Errorf("gcp: create job %s: %w", name, err)
		}
		if _, err := op.Wait(ctx); err != nil {
			return false, fmt.Errorf("gcp: create job %s: %w", name, err)
		}
		return true, nil
	case err != nil:
		return false, fmt.Errorf("gcp: job %s: %w", name, err)
	case jobMatches(current, spec):
		return false, nil
	}
	job := jobOf(spec)
	job.Name = name
	op, err := c.jobs.UpdateJob(ctx, &runpb.UpdateJobRequest{Job: job})
	if err != nil {
		return false, fmt.Errorf("gcp: update job %s: %w", name, err)
	}
	if _, err := op.Wait(ctx); err != nil {
		return false, fmt.Errorf("gcp: update job %s: %w", name, err)
	}
	return true, nil
}

func (c *googleCloud) JobImage(ctx context.Context, project, region, job string) (string, error) {
	if err := c.clients(ctx); err != nil {
		return "", err
	}
	name := jobResource(project, region, job)
	current, err := c.jobs.GetJob(ctx, &runpb.GetJobRequest{Name: name})
	switch {
	case status.Code(err) == codes.NotFound:
		return "", fmt.Errorf("gcp: job %s: %w", name, fs.ErrNotExist)
	case err != nil:
		return "", fmt.Errorf("gcp: job %s: %w", name, err)
	}
	containers := current.GetTemplate().GetTemplate().GetContainers()
	if len(containers) != 1 {
		return "", fmt.Errorf("gcp: job %s has %d containers, not one", name, len(containers))
	}
	return containers[0].GetImage(), nil
}

func (c *googleCloud) RunJob(ctx context.Context, project, region, job string, args []string) (*JobRun, error) {
	if err := c.clients(ctx); err != nil {
		return nil, err
	}
	name := jobResource(project, region, job)
	req := &runpb.RunJobRequest{Name: name}
	// A run of the job as it is, a graph-owned job's (D52), sends no
	// overrides, which would need run.jobs.runWithOverrides beside
	// run.jobs.run.
	if args != nil {
		current, err := c.jobs.GetJob(ctx, &runpb.GetJobRequest{Name: name})
		if err != nil {
			return nil, fmt.Errorf("gcp: job %s: %w", name, err)
		}
		container := ""
		if containers := current.GetTemplate().GetTemplate().GetContainers(); len(containers) == 1 {
			container = containers[0].GetName()
		} else if len(containers) > 1 {
			container = containers[0].GetName()
			for _, ctr := range containers {
				if ctr.GetName() == "app" {
					container = "app"
					break
				}
			}
		}
		req.Overrides = &runpb.RunJobRequest_Overrides{
			ContainerOverrides: []*runpb.RunJobRequest_Overrides_ContainerOverride{{Name: container, Args: args}},
		}
	}
	op, err := c.jobs.RunJob(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("gcp: run job %s: %w", name, err)
	}
	return waitExecution(ctx, name, op)
}

// executionOperation is what RunJob reads of the operation that runs an
// execution, a run.RunJobOperation, which a test fakes.
type executionOperation interface {
	Wait(ctx context.Context, opts ...gax.CallOption) (*runpb.Execution, error)
	Done() bool
	Metadata() (*runpb.Execution, error)
}

// waitExecution waits for the execution op runs. The operation ends with
// an error when the execution fails, which the JobRun reports. An error
// while the operation is not done is the wait's own, from the transport
// or ctx, and the execution may still be running.
func waitExecution(ctx context.Context, job string, op executionOperation) (*JobRun, error) {
	execution, err := op.Wait(ctx)
	if err == nil {
		out := executionRun(execution)
		out.Succeeded = execution.GetSucceededCount() == 1 && execution.GetFailedCount() == 0
		if !out.Succeeded {
			for _, cond := range execution.GetConditions() {
				if cond.GetMessage() != "" {
					out.Message = cond.GetMessage()
					break
				}
			}
		}
		return out, nil
	}
	// The metadata is the execution as the last poll saw it.
	meta, _ := op.Metadata()
	if !op.Done() {
		what := "its execution"
		if meta.GetName() != "" {
			what = "execution " + meta.GetName()
		}
		return nil, fmt.Errorf("gcp: job %s: waiting for %s, which may still be running: %w", job, what, err)
	}
	out := executionRun(meta)
	out.Message = err.Error()
	if s, ok := status.FromError(err); ok && s.Message() != "" {
		out.Message = s.Message()
	}
	return out, nil
}

// executionRun is the JobRun of an execution, without its outcome.
func executionRun(execution *runpb.Execution) *JobRun {
	out := &JobRun{Name: execution.GetName(), LogURI: execution.GetLogUri()}
	if created := execution.GetCreateTime(); created != nil {
		out.Created = created.AsTime()
	}
	return out
}

// stderrLines is the most lines ExecutionStderr returns.
const stderrLines = 100

func (c *googleCloud) ExecutionStderr(ctx context.Context, run *JobRun, match string, wait time.Duration) ([]string, error) {
	project, filter, err := stderrFilter(run, match)
	if err != nil {
		return nil, err
	}
	if err := c.clients(ctx); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	pause := 2 * time.Second
	for {
		lines, err := c.logLines(ctx, project, filter)
		if err != nil {
			return nil, fmt.Errorf("gcp: Cloud Logging: %w", err)
		}
		if len(lines) > 0 || time.Now().Add(pause).After(deadline) {
			return lines, nil
		}
		t := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
		pause = min(2*pause, 8*time.Second)
	}
}

// logLines returns the lines of the log entries filter matches in a
// project, oldest first, at most stderrLines of them.
func (c *googleCloud) logLines(ctx context.Context, project, filter string) ([]string, error) {
	it := c.logs.ListLogEntries(ctx, &loggingpb.ListLogEntriesRequest{
		ResourceNames: []string{"projects/" + project},
		Filter:        filter,
		OrderBy:       "timestamp asc",
		PageSize:      stderrLines,
	})
	var lines []string
	for len(lines) < stderrLines {
		entry, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if status.Code(err) == codes.PermissionDenied {
			return nil, fmt.Errorf("%w (the deployer reads logs with roles/logging.viewer, which stack bootstrap gives it)", err)
		}
		if err != nil {
			return nil, err
		}
		if line := entryLine(entry); line != "" {
			lines = append(lines, line)
		}
	}
	return lines, nil
}

// stderrFilter returns the project of run's execution and the Cloud
// Logging filter of the lines its task wrote to stderr that match selects,
// every one when it is empty: Cloud Run logs each as an entry of the job's
// resource, labeled with the execution.
func stderrFilter(run *JobRun, match string) (project, filter string, err error) {
	// projects/<project>/locations/<region>/jobs/<job>/executions/<execution>
	parts := strings.Split(run.Name, "/")
	if len(parts) != 8 || parts[0] != "projects" || parts[2] != "locations" || parts[4] != "jobs" || parts[6] != "executions" || slices.Contains(parts, "") {
		return "", "", fmt.Errorf("gcp: %q names no execution of a Cloud Run job", run.Name)
	}
	project = parts[1]
	clauses := []string{
		fmt.Sprintf("logName=%q", "projects/"+project+"/logs/run.googleapis.com%2Fstderr"),
		`resource.type="cloud_run_job"`,
		fmt.Sprintf("resource.labels.location=%q", parts[3]),
		fmt.Sprintf("resource.labels.job_name=%q", parts[5]),
		fmt.Sprintf(`labels."run.googleapis.com/execution_name"=%q`, parts[7]),
	}
	if !run.Created.IsZero() {
		// A minute early, for the task's clock against Cloud Run's.
		clauses = append(clauses, fmt.Sprintf("timestamp>=%q", run.Created.Add(-time.Minute).UTC().Format(time.RFC3339)))
	}
	if match != "" {
		clauses = append(clauses, "("+match+")")
	}
	return project, strings.Join(clauses, " AND "), nil
}

// entryLine is the line a log entry holds: its text, or the message of a
// JSON line, which Cloud Run logs as a JSON payload.
func entryLine(entry *loggingpb.LogEntry) string {
	if text := entry.GetTextPayload(); text != "" {
		return strings.TrimSpace(text)
	}
	payload := entry.GetJsonPayload()
	if payload == nil {
		return ""
	}
	if msg := payload.GetFields()["message"].GetStringValue(); msg != "" {
		return strings.TrimSpace(msg)
	}
	data, err := protojson.Marshal(payload)
	if err != nil {
		return ""
	}
	return string(data)
}
