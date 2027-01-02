package gcp

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/deploylock"
)

// The gcp target's deploy state and secret store (docs/stack-model.md,
// sections 4.2, 7.3 and 11.2). Bootstrap creates, in each environment's
// project, a state bucket and a Cloud KMS key; Pulumi keeps its state in
// the bucket, encrypted with the key, and the deploy manifests sit beside
// it. The bucket keeps every version of an object, so a manifest a deploy
// replaced, or a state file, can be read back.

// The names bootstrap gives what it creates directly.
const (
	// stateKeyRing and stateKey are the KMS key ring and key that encrypt
	// the secrets in Pulumi's state, in the environment's region.
	stateKeyRing = "superschematic"
	stateKey     = "pulumi-state"

	// manifestPrefix is where the deploy manifests sit in the bucket, and
	// lockPrefix where each run's deploy lock does (D46, amended).
	manifestPrefix = "superschematic/manifests/"
	lockPrefix     = "superschematic/locks/"

	// stateRetentionDays is how long the state bucket keeps a build
	// context, a migration job document or a plan (stateLifecycle).
	stateRetentionDays = 30
)

// stateLifecycle is the state bucket's lifecycle rule (D46): it deletes
// the build contexts under buildPrefix, and the job documents and plans
// under migrationPrefix, once they are stateRetentionDays old. A deploy
// writes each just before the build or the execution that reads it, every
// time it needs one, and nothing reads one afterwards: the deploy compares
// a context's digest with the one the manifest records, the builder finds
// an image by its tag, `context-<digest>`, and uploads the context again
// for a build it runs, so a deleted context costs nothing. Pulumi's state,
// under `.pulumi/`, and the deploy manifests, under manifestPrefix, have
// no rule. A site's files sit in the site's own bucket, not this one.
func stateLifecycle() LifecycleRule {
	return LifecycleRule{Prefixes: []string{buildPrefix, migrationPrefix}, AgeDays: stateRetentionDays}
}

// stateBucket is the state bucket of a project: the project id, which is
// unique, and a fixed suffix.
func stateBucket(project string) string { return project + "-superschematic-state" }

// stateKeyName is the resource name of the state key.
func stateKeyName(v values) string {
	return fmt.Sprintf("projects/%s/locations/%s/keyRings/%s/cryptoKeys/%s", v.project, v.region, stateKeyRing, stateKey)
}

// envValues reads the gcp values of a resolved environment.
func envValues(env *ir.ResolvedEnvironment) (values, error) {
	v := valuesOf(registry.StackEnvironment{Values: env.Values})
	if v.project == "" || v.region == "" {
		return v, fmt.Errorf("gcp: environment %s sets no project or region", env.Environment)
	}
	return v, nil
}

// cloud returns the extension's Cloud, or the client libraries'.
func (e Extension) cloud() Cloud {
	if e.Cloud != nil {
		return e.Cloud
	}
	return defaultCloud()
}

// StateLocation names the provisioner's backend and the storage for a
// run's manifests and locks. Stack uses the target's spelling. A local
// directory replaces both the GCS bucket and its prefix.
type StateLocation struct {
	Backend                          registry.StateBackend
	Stack, Bucket, Prefix, Directory string
}

func stateLocation(env *ir.ResolvedEnvironment) (StateLocation, error) {
	v, err := envValues(env)
	if err != nil {
		return StateLocation{}, err
	}
	bucket := stateBucket(v.project)
	return StateLocation{Stack: kebab(env.Stack), Bucket: bucket, Backend: registry.StateBackend{
		URL:             "gs://" + bucket,
		SecretsProvider: "gcpkms://" + stateKeyName(v),
	}}, nil
}

// StateStore shares GCS and file-backed state between targets. Locations
// are resolved per environment, including members of a parameterized one.
func (e Extension) StateStore(provider string, locate func(*ir.ResolvedEnvironment) (StateLocation, error)) registry.StateStore {
	s := stateStore{ext: e, locate: locate}
	s.Store = deploylock.Store{Provider: provider, Open: s.lockObject}
	return s
}

type stateStore struct {
	deploylock.Store
	ext    Extension
	locate func(*ir.ResolvedEnvironment) (StateLocation, error)
}

var _ registry.StateLocker = stateStore{}

func (s stateStore) Backend(_ context.Context, env *ir.ResolvedEnvironment) (registry.StateBackend, error) {
	l, err := s.locate(env)
	if err != nil {
		return registry.StateBackend{}, err
	}
	if l.Directory != "" {
		if err := os.MkdirAll(l.Directory, 0o755); err != nil {
			return registry.StateBackend{}, fmt.Errorf("%s: create local state dir %s: %w", s.Provider, l.Directory, err)
		}
	}
	return l.Backend, nil
}

// A configured prefix may already end with the default namespace.
func prefixedObject(prefix, rel string) string {
	p := strings.Trim(prefix, "/")
	if p == "" {
		return rel
	}
	if p == "superschematic" || strings.HasSuffix(p, "/superschematic") {
		rel = strings.TrimPrefix(rel, "superschematic/")
	}
	return p + "/" + rel
}

func (l StateLocation) object(prefix string, run registry.Run) string {
	key := prefix + l.Stack + "/" + run.Name() + ".json"
	if l.Directory != "" {
		return filepath.Join(l.Directory, filepath.FromSlash(key))
	}
	return prefixedObject(l.Prefix, key)
}

func (s stateStore) ReadManifest(ctx context.Context, run registry.Run) ([]byte, error) {
	l, err := s.locate(run.Environment)
	if err != nil {
		return nil, err
	}
	key := l.object(manifestPrefix, run)
	var data []byte
	if l.Directory != "" {
		data, err = os.ReadFile(key)
	} else {
		data, err = s.ext.cloud().ReadObject(ctx, l.Bucket, key)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s: %w", run.Name(), registry.ErrNoManifest)
	}
	return data, err
}

func (s stateStore) WriteManifest(ctx context.Context, run registry.Run, data []byte) error {
	l, err := s.locate(run.Environment)
	if err != nil {
		return err
	}
	key := l.object(manifestPrefix, run)
	if l.Directory != "" {
		if err := os.MkdirAll(filepath.Dir(key), 0o755); err != nil {
			return err
		}
		return os.WriteFile(key, data, 0o644)
	}
	return s.ext.cloud().WriteObject(ctx, l.Bucket, key, data)
}

func (s stateStore) DeleteManifest(ctx context.Context, run registry.Run) error {
	l, err := s.locate(run.Environment)
	if err != nil {
		return err
	}
	key := l.object(manifestPrefix, run)
	if l.Directory != "" {
		if err := os.Remove(key); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	return s.ext.cloud().DeleteObject(ctx, l.Bucket, key)
}

func (s stateStore) lockObject(run registry.Run) (deploylock.Target, error) {
	l, err := s.locate(run.Environment)
	if err != nil {
		return deploylock.Target{}, err
	}
	key := l.object(lockPrefix, run)
	if l.Directory != "" {
		return deploylock.File(key), nil
	}
	uri := "gs://" + l.Bucket + "/" + key
	return deploylock.Target{
		Object:   &gcsLock{cloud: s.ext.cloud(), bucket: l.Bucket, key: key},
		Location: uri, Remove: "gcloud storage rm " + uri,
	}, nil
}

// GCS compares the live generation even on a versioned bucket.
type gcsLock struct {
	cloud       Cloud
	bucket, key string
	generation  int64
}

func (l *gcsLock) Create(ctx context.Context, data []byte) (bool, error) {
	err := l.cloud.CreateObject(ctx, l.bucket, l.key, data)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	return err == nil, err
}

func (l *gcsLock) Read(ctx context.Context) ([]byte, error) {
	data, generation, err := l.cloud.ReadObjectGeneration(ctx, l.bucket, l.key)
	l.generation = generation
	return data, err
}

func (l *gcsLock) DeleteIfUnchanged(ctx context.Context) (bool, error) {
	return l.cloud.DeleteObjectGeneration(ctx, l.bucket, l.key, l.generation)
}

// storedName is the Secret Manager name of the secret id names: for an
// application secret, its graph node's, which a member of a parameterized
// environment has from its parent, or the one the environment's values
// give when its graph holds none.
func storedName(env *ir.ResolvedEnvironment, id string) string {
	if !strings.Contains(id, ".") {
		return id
	}
	if node := env.Resources.Resource(secretNodeID(id)); node != nil && node.Type == TypeSecret {
		if name, ok := node.Properties["secretId"].(string); ok {
			return name
		}
	}
	return secretName(registry.StackEnvironment{Stack: env.Stack, Name: env.Environment, Values: env.Values}, id)
}

func secretProject(env *ir.ResolvedEnvironment) (string, error) {
	v, err := envValues(env)
	return v.project, err
}

// SecretStore keeps credentials and application secrets in Secret Manager.
// A target may exempt externally supplied bindings from presence checks.
// Explicit reads and writes still address the target's Secret Manager name.
func (e Extension) SecretStore(project func(*ir.ResolvedEnvironment) (string, error), name func(*ir.ResolvedEnvironment, string) string, external func(*ir.ResolvedEnvironment, string) bool) registry.SecretStore {
	return secretStore{ext: e, project: project, name: name, external: external}
}

type secretStore struct {
	ext      Extension
	project  func(*ir.ResolvedEnvironment) (string, error)
	name     func(*ir.ResolvedEnvironment, string) string
	external func(*ir.ResolvedEnvironment, string) bool
}

func (s secretStore) Exists(ctx context.Context, env *ir.ResolvedEnvironment, id string) (bool, error) {
	if s.external != nil && s.external(env, id) {
		return true, nil
	}
	project, err := s.project(env)
	if err != nil {
		return false, err
	}
	return s.ext.cloud().SecretHasValue(ctx, project, s.name(env, id))
}

// Secret Manager exposes version presence per secret. Check only the
// declared IDs, bounding outstanding requests and joining them on error.
const secretChecks = 8

func (s secretStore) List(ctx context.Context, env *ir.ResolvedEnvironment) ([]string, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	found := make([]bool, len(env.Secrets))
	jobs := make(chan int)
	var workers sync.WaitGroup
	for range min(secretChecks, len(found)) {
		workers.Go(func() {
			for i := range jobs {
				ok, err := s.Exists(ctx, env, env.Secrets[i].ID)
				if err != nil {
					cancel(err)
					return
				}
				found[i] = ok
			}
		})
	}
send:
	for i := range found {
		select {
		case jobs <- i:
		case <-ctx.Done():
			break send
		}
	}
	close(jobs)
	workers.Wait()
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	var ids []string
	for i, ok := range found {
		if ok {
			ids = append(ids, env.Secrets[i].ID)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

func (s secretStore) Set(ctx context.Context, env *ir.ResolvedEnvironment, id string, value []byte) error {
	project, err := s.project(env)
	if err != nil {
		return err
	}
	return s.ext.cloud().AddSecretVersion(ctx, project, s.name(env, id), value)
}

func (s secretStore) Get(ctx context.Context, env *ir.ResolvedEnvironment, id string) ([]byte, error) {
	project, err := s.project(env)
	if err != nil {
		return nil, err
	}
	return s.ext.cloud().AccessSecret(ctx, project, s.name(env, id))
}
