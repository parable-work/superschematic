package workerd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// EnvStateDir overrides the local state directory used by the workerd target's
// deploy state store to persist deploy manifests and local Pulumi state.
const EnvStateDir = "WORKERD_STATE_DIR"

type stateStore struct{ ext Extension }

var _ registry.StateStore = stateStore{}

func (e Extension) stateStore() registry.StateStore {
	return stateStore{ext: e}
}

func (s stateStore) rootDir() (string, error) {
	if d := strings.TrimSpace(s.ext.getenv(EnvStateDir)); d != "" {
		return filepath.Abs(d)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("workerd state: locate home directory (or set %s): %w", EnvStateDir, err)
	}
	return filepath.Join(home, ".superschematic", "workerd-state"), nil
}

func (s stateStore) manifestPath(run registry.Run) (string, error) {
	if err := run.Check(); err != nil {
		return "", err
	}
	root, err := s.rootDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "manifests", run.Environment.Stack, run.Name()+".json"), nil
}

func (s stateStore) Backend(_ context.Context, env *ir.ResolvedEnvironment) (registry.StateBackend, error) {
	if env == nil {
		return registry.StateBackend{}, errors.New("workerd state: no environment")
	}
	v := valuesFromMap(env.Values)
	if v.mode == ModeCluster && v.cluster != nil && v.cluster.bucket != "" {
		return registry.StateBackend{
			URL:             strings.TrimRight(v.cluster.bucket, "/") + "/superschematic-state/" + kebab(env.Stack) + "/" + kebab(env.Environment),
			SecretsProvider: "passphrase",
		}, nil
	}
	root, err := s.rootDir()
	if err != nil {
		return registry.StateBackend{}, err
	}
	dir := filepath.Join(root, "pulumi", env.Stack, env.Environment)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return registry.StateBackend{}, fmt.Errorf("workerd state: mkdir %s: %w", dir, err)
	}
	return registry.StateBackend{
		URL:             "file://" + filepath.ToSlash(dir),
		SecretsProvider: "passphrase",
	}, nil
}

func (s stateStore) ReadManifest(_ context.Context, run registry.Run) ([]byte, error) {
	p, err := s.manifestPath(run)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %s", registry.ErrNoManifest, p)
		}
		return nil, err
	}
	return data, nil
}

func (s stateStore) WriteManifest(_ context.Context, run registry.Run, manifest []byte) error {
	p, err := s.manifestPath(run)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, manifest, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (s stateStore) DeleteManifest(_ context.Context, run registry.Run) error {
	p, err := s.manifestPath(run)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
