package gke

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/extensions/gcp"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

const (
	stateKeyRing = "superschematic"
	stateKey     = "pulumi-state"
)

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

func stateLocation(env *ir.ResolvedEnvironment) (gcp.StateLocation, error) {
	v, err := envValues(env)
	if err != nil {
		return gcp.StateLocation{}, err
	}
	bucket, prefix := gcsTarget(v)
	dir, _ := localStateDir(v)
	return gcp.StateLocation{
		Stack: legacyName(env.Stack), Directory: dir, Bucket: bucket, Prefix: prefix,
		Backend: registry.StateBackend{
			URL: stateURLOf(v), SecretsProvider: secretsProviderOf(v),
			Env: map[string]string{"GOOGLE_PROJECT": v.project, "GOOGLE_REGION": v.region},
		},
	}, nil
}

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

func secretProject(env *ir.ResolvedEnvironment) (string, error) {
	v, err := envValues(env)
	return v.project, err
}

func externalSecret(env *ir.ResolvedEnvironment, id string) bool {
	if secretProvidedByExistingK8s(env, id) {
		return true
	}
	v, err := envValues(env)
	return err == nil && v.secretsMode == "kubernetes"
}

func imageLocation(env *ir.ResolvedEnvironment, name string) (gcp.ImageLocation, error) {
	v, err := envValues(env)
	if err != nil {
		return gcp.ImageLocation{}, err
	}
	loc := buildLocation(v, env.Stack, legacyName(name))
	if dep := env.Deployable(name); dep != nil {
		if override, ok := dep.Settings["image"].(string); ok && override != "" {
			loc.Repository = override
		}
	}
	return loc, nil
}

func buildLocation(v values, stack, name string) gcp.ImageLocation {
	// Even a file-backed state store uploads build contexts to GCS.
	bucket, prefix := gcsTarget(v)
	return gcp.ImageLocation{Provider: Name, Project: v.project, Region: v.region,
		Bucket: bucket, Prefix: prefix, Stack: legacyName(stack), Name: name,
		Repository: v.imageRepository + "/" + name,
	}
}
