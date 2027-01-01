package gke

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/parable-work/superschematic/extensions/gcp"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

const (
	stateKeyRing   = "superschematic"
	stateKey       = "pulumi-state"
	manifestPrefix = "superschematic/manifests/"
	lockPrefix     = "superschematic/locks/"
	buildPrefix    = "superschematic/builds/"
	lockAttempts   = 3
	buildTimeout   = time.Hour
)

var (
	defaultCloudOnce sync.Once
	defaultCloudInst gcp.Cloud
	digestPattern    = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

func defaultCloud() gcp.Cloud {
	defaultCloudOnce.Do(func() { defaultCloudInst = gcp.NewCloud() })
	return defaultCloudInst
}

func (e Extension) cloud() gcp.Cloud {
	if e.GCP.Cloud != nil {
		return e.GCP.Cloud
	}
	return defaultCloud()
}

func envValues(env *ir.ResolvedEnvironment) (values, error) {
	v := valuesOf(registry.StackEnvironment{Stack: env.Stack, Name: env.Environment, Values: env.Values})
	if v.project == "" || v.region == "" {
		return v, fmt.Errorf("gke: environment %s sets no project or region", env.Environment)
	}
	return v, nil
}

func stateBucketOf(v values) string {
	if v.stateBucket != "" {
		return v.stateBucket
	}
	return v.project + "-superschematic-state"
}

func stateURLOf(v values) string {
	if v.stateURL != "" {
		return strings.TrimRight(v.stateURL, "/")
	}
	u := "gs://" + stateBucketOf(v)
	if v.statePrefix != "" {
		u += "/" + v.statePrefix
	}
	return u
}

func localStateDir(v values) (string, bool) {
	if dir, ok := strings.CutPrefix(strings.TrimRight(v.stateURL, "/"), "file://"); ok && dir != "" {
		return dir, true
	}
	return "", false
}

func gcsTarget(v values) (bucket, prefix string) {
	if rest, ok := strings.CutPrefix(strings.TrimRight(v.stateURL, "/"), "gs://"); ok && rest != "" {
		if b, p, hasSlash := strings.Cut(rest, "/"); hasSlash {
			return b, strings.Trim(p, "/")
		}
		return rest, v.statePrefix
	}
	return stateBucketOf(v), v.statePrefix
}

func secretsProviderOf(v values) string {
	if v.stateKmsKey != "" {
		if v.stateKmsKey == "passphrase" || strings.HasPrefix(v.stateKmsKey, "gcpkms://") {
			return v.stateKmsKey
		}
		return "gcpkms://" + v.stateKmsKey
	}
	return fmt.Sprintf("gcpkms://projects/%s/locations/%s/keyRings/%s/cryptoKeys/%s", v.project, v.region, stateKeyRing, stateKey)
}

func prefixedObject(prefix, rel string) string {
	if prefix != "" {
		p := strings.Trim(prefix, "/")
		if p == "superschematic" || strings.HasSuffix(p, "/superschematic") {
			rel = strings.TrimPrefix(rel, "superschematic/")
		}
		return p + "/" + rel
	}
	return rel
}

func manifestObject(prefix string, run registry.Run) string {
	return prefixedObject(prefix, manifestPrefix+legacyName(run.Environment.Stack)+"/"+run.Name()+".json")
}

func lockObject(prefix string, run registry.Run) string {
	return prefixedObject(prefix, lockPrefix+legacyName(run.Environment.Stack)+"/"+run.Name()+".json")
}

// stateStore keeps Pulumi state, deploy manifests, and deploy locks in GCS
// (or a local directory when stateUrl uses file:// for local/smoke deploys).
type stateStore struct{ ext Extension }

var (
	_ registry.StateStore  = stateStore{}
	_ registry.StateLocker = stateStore{}
)

func (s stateStore) Backend(_ context.Context, env *ir.ResolvedEnvironment) (registry.StateBackend, error) {
	v, err := envValues(env)
	if err != nil {
		return registry.StateBackend{}, err
	}
	if dir, ok := localStateDir(v); ok {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return registry.StateBackend{}, fmt.Errorf("gke: create local state dir %s: %w", dir, err)
		}
	}
	return registry.StateBackend{
		URL:             stateURLOf(v),
		SecretsProvider: secretsProviderOf(v),
		Env: map[string]string{
			"GOOGLE_PROJECT": v.project,
			"GOOGLE_REGION":  v.region,
		},
	}, nil
}

func (s stateStore) ReadManifest(ctx context.Context, run registry.Run) ([]byte, error) {
	v, err := envValues(run.Environment)
	if err != nil {
		return nil, err
	}
	if dir, ok := localStateDir(v); ok {
		p := filepath.Join(dir, filepath.FromSlash(manifestObject("", run)))
		data, err := os.ReadFile(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%s: %w", run.Name(), registry.ErrNoManifest)
		}
		return data, err
	}
	bucket, prefix := gcsTarget(v)
	data, err := s.ext.cloud().ReadObject(ctx, bucket, manifestObject(prefix, run))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s: %w", run.Name(), registry.ErrNoManifest)
	}
	return data, err
}

func (s stateStore) WriteManifest(ctx context.Context, run registry.Run, data []byte) error {
	v, err := envValues(run.Environment)
	if err != nil {
		return err
	}
	if dir, ok := localStateDir(v); ok {
		p := filepath.Join(dir, filepath.FromSlash(manifestObject("", run)))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		return os.WriteFile(p, data, 0o644)
	}
	bucket, prefix := gcsTarget(v)
	return s.ext.cloud().WriteObject(ctx, bucket, manifestObject(prefix, run), data)
}

func (s stateStore) DeleteManifest(ctx context.Context, run registry.Run) error {
	v, err := envValues(run.Environment)
	if err != nil {
		return err
	}
	if dir, ok := localStateDir(v); ok {
		p := filepath.Join(dir, filepath.FromSlash(manifestObject("", run)))
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	bucket, prefix := gcsTarget(v)
	return s.ext.cloud().DeleteObject(ctx, bucket, manifestObject(prefix, run))
}

func (s stateStore) Lock(ctx context.Context, run registry.Run, lock registry.DeployLock) error {
	v, err := envValues(run.Environment)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(lock, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if dir, ok := localStateDir(v); ok {
		p := filepath.Join(dir, filepath.FromSlash(lockObject("", run)))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, fs.ErrExist) {
			held, rerr := readLocalLock(p)
			if rerr != nil {
				return rerr
			}
			if held != nil {
				return &registry.LockHeldError{Lock: *held}
			}
			return err
		}
		if err != nil {
			return err
		}
		_, werr := f.Write(data)
		cerr := f.Close()
		return errors.Join(werr, cerr)
	}
	bucket, prefix := gcsTarget(v)
	object := lockObject(prefix, run)
	cloud := s.ext.cloud()
	for range lockAttempts {
		err := cloud.CreateObject(ctx, bucket, object, data)
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
		held, _, err := readLock(ctx, cloud, bucket, object)
		if err != nil {
			return err
		}
		if held != nil {
			return &registry.LockHeldError{Lock: *held}
		}
	}
	return fmt.Errorf("gke: the deploy lock of %s changed hands %d times while this deploy took it; deploy again", run.Name(), lockAttempts)
}

func (s stateStore) ReadLock(ctx context.Context, run registry.Run) (*registry.DeployLock, error) {
	v, err := envValues(run.Environment)
	if err != nil {
		return nil, err
	}
	if dir, ok := localStateDir(v); ok {
		p := filepath.Join(dir, filepath.FromSlash(lockObject("", run)))
		return readLocalLock(p)
	}
	bucket, prefix := gcsTarget(v)
	held, _, err := readLock(ctx, s.ext.cloud(), bucket, lockObject(prefix, run))
	return held, err
}

func (s stateStore) Unlock(ctx context.Context, run registry.Run, id string) error {
	v, err := envValues(run.Environment)
	if err != nil {
		return err
	}
	if dir, ok := localStateDir(v); ok {
		p := filepath.Join(dir, filepath.FromSlash(lockObject("", run)))
		held, err := readLocalLock(p)
		switch {
		case err != nil:
			return err
		case held == nil:
			return nil
		case held.ID != id:
			return &registry.LockHeldError{Lock: *held}
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	bucket, prefix := gcsTarget(v)
	object := lockObject(prefix, run)
	cloud := s.ext.cloud()
	for range lockAttempts {
		held, generation, err := readLock(ctx, cloud, bucket, object)
		switch {
		case err != nil:
			return err
		case held == nil:
			return nil
		case held.ID != id:
			return &registry.LockHeldError{Lock: *held}
		}
		deleted, err := cloud.DeleteObjectGeneration(ctx, bucket, object, generation)
		if err != nil || deleted {
			return err
		}
	}
	return fmt.Errorf("gke: the deploy lock of %s changed %d times while it was released; run `stack unlock` to remove it", run.Name(), lockAttempts)
}

func readLocalLock(path string) (*registry.DeployLock, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var held registry.DeployLock
	if err := json.Unmarshal(data, &held); err != nil || held.ID == "" {
		if err == nil {
			err = errors.New("it has no id")
		}
		return nil, fmt.Errorf("gke: %s holds no deploy lock superschematic reads (%v)", path, err)
	}
	return &held, nil
}

func readLock(ctx context.Context, cloud gcp.Cloud, bucket, object string) (*registry.DeployLock, int64, error) {
	data, generation, err := cloud.ReadObjectGeneration(ctx, bucket, object)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	var held registry.DeployLock
	if err := json.Unmarshal(data, &held); err != nil || held.ID == "" {
		if err == nil {
			err = errors.New("it has no id")
		}
		return nil, 0, fmt.Errorf("gke: gs://%s/%s holds no deploy lock superschematic reads (%v); once no deploy runs, delete it with `gcloud storage rm gs://%s/%s`", bucket, object, err, bucket, object)
	}
	return &held, generation, nil
}

// secretStore stores platform credentials and stack secrets in Secret Manager.
type secretStore struct{ ext Extension }

var _ registry.SecretStore = secretStore{}

func storedSecretName(env *ir.ResolvedEnvironment, id string) string {
	if !strings.Contains(id, ".") {
		return id
	}
	return env.Stack + "-" + strings.ReplaceAll(id, ".", "-")
}

func hasExistingEnvRef(settings map[string]any, key, envName string) bool {
	raw, ok := settings[key].([]any)
	if !ok {
		return false
	}
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if name, _ := m["env"].(string); name == envName {
			return true
		}
	}
	return false
}

// secretProvidedByExistingK8s reports whether every enabled reader of secret id
// already binds the secret's environment variable from a pre-existing Kubernetes
// Secret or ConfigMap (existingSecrets / existingConfigMaps). When true, the
// secret is managed outside GCP Secret Manager and stack plan/deploy does not
// need Secret Manager permissions for it.
func secretProvidedByExistingK8s(env *ir.ResolvedEnvironment, id string) bool {
	if env == nil {
		return false
	}
	var target *ir.StackSecret
	for _, s := range env.Secrets {
		if s.ID == id {
			target = s
			break
		}
	}
	if target == nil || target.Field == "" || len(target.Readers) == 0 {
		return false
	}
	for _, reader := range target.Readers {
		dep := env.Deployable(reader)
		if dep == nil {
			return false
		}
		if disabled, _ := dep.Settings["disabled"].(bool); disabled {
			continue
		}
		if !hasExistingEnvRef(dep.Settings, "existingSecrets", target.Field) &&
			!hasExistingEnvRef(dep.Settings, "existingConfigMaps", target.Field) {
			return false
		}
	}
	return true
}

func (s secretStore) Exists(ctx context.Context, env *ir.ResolvedEnvironment, id string) (bool, error) {
	if secretProvidedByExistingK8s(env, id) {
		return true, nil
	}
	v, err := envValues(env)
	if err != nil {
		return false, err
	}
	if v.secretsMode == "kubernetes" {
		return true, nil
	}
	return s.ext.cloud().SecretHasValue(ctx, v.project, storedSecretName(env, id))
}

func (s secretStore) List(ctx context.Context, env *ir.ResolvedEnvironment) ([]string, error) {
	var ids []string
	for _, secret := range env.Secrets {
		ok, err := s.Exists(ctx, env, secret.ID)
		if err != nil {
			return nil, err
		}
		if ok {
			ids = append(ids, secret.ID)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

func (s secretStore) Set(ctx context.Context, env *ir.ResolvedEnvironment, id string, value []byte) error {
	v, err := envValues(env)
	if err != nil {
		return err
	}
	return s.ext.cloud().AddSecretVersion(ctx, v.project, storedSecretName(env, id), value)
}

func (s secretStore) Get(ctx context.Context, env *ir.ResolvedEnvironment, id string) ([]byte, error) {
	v, err := envValues(env)
	if err != nil {
		return nil, err
	}
	return s.ext.cloud().AccessSecret(ctx, v.project, storedSecretName(env, id))
}

// imageBuilder builds container images for GKE deployables via Cloud Build
// and pushes them to the environment's Artifact Registry repository.
type imageBuilder struct{ ext Extension }

var _ registry.ImageBuilder = imageBuilder{}

func (b imageBuilder) Build(ctx context.Context, req registry.BuildRequest) (string, error) {
	if err := req.Check(); err != nil {
		return "", err
	}
	env := req.Run.Environment
	v, err := envValues(env)
	if err != nil {
		return "", err
	}
	log := req.Log
	if log == nil {
		log = io.Discard
	}
	logf := func(format string, args ...any) { _, _ = fmt.Fprintf(log, "  "+format+"\n", args...) }
	hex := strings.TrimPrefix(req.ContextDigest, "sha256:")
	repo := v.imageRepository + "/" + legacyName(req.Deployable)
	if dep := env.Deployable(req.Deployable); dep != nil {
		if override, ok := dep.Settings["image"].(string); ok && override != "" {
			repo = override
		}
	}
	tag := "context-" + hex
	image := repo + ":" + tag
	cloud := b.ext.cloud()
	switch digest, err := cloud.ImageDigest(ctx, image); {
	case err == nil:
		logf("%s exists: %s", image, digest)
		return repo + "@" + digest, nil
	case !errors.Is(err, fs.ErrNotExist):
		return "", err
	}
	data, err := os.ReadFile(req.Context)
	if err != nil {
		return "", err
	}
	bucket, prefix := gcsTarget(v)
	object := prefixedObject(prefix, buildPrefix+legacyName(env.Stack)+"/"+legacyName(req.Deployable)+"/"+hex+".tar.gz")
	if err := cloud.WriteObject(ctx, bucket, object, data); err != nil {
		return "", err
	}
	logf("build %s with Cloud Build from gs://%s/%s", image, bucket, object)
	result, err := cloud.RunBuild(ctx, v.project, v.region, gcp.BuildSpec{
		Bucket:     bucket,
		Object:     object,
		Dockerfile: req.Dockerfile,
		Extend:     req.Extend,
		Image:      image,
		Timeout:    buildTimeout,
	})
	if err != nil {
		return "", err
	}
	if !digestPattern.MatchString(result.Digest) {
		return "", fmt.Errorf("gke: build %s pushed %s with digest %q", result.ID, image, result.Digest)
	}
	logf("built %s: %s (logs: %s)", image, result.Digest, result.LogURL)
	return repo + "@" + result.Digest, nil
}
