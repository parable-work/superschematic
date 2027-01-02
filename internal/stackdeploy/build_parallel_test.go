package stackdeploy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

type imageBuilderFunc func(context.Context, registry.BuildRequest) (string, error)

func (f imageBuilderFunc) Build(ctx context.Context, req registry.BuildRequest) (string, error) {
	return f(ctx, req)
}

type buildSecrets struct {
	registry.SecretStore
	reads int
}

func (s *buildSecrets) Get(context.Context, *ir.ResolvedEnvironment, string) ([]byte, error) {
	s.reads++
	return []byte("fixture"), nil
}

// No ignore files: every image sees the same repository and therefore
// has the same digest. Each server still needs its own build and result.
func imageFixture(t *testing.T, builder imageBuilderFunc) (*session, *Sources, []string) {
	t.Helper()
	root := t.TempDir()
	src := &Sources{RepositoryRoot: root, OutputRoot: filepath.Join(root, "out")}
	env := &ir.ResolvedEnvironment{Stack: "demo", Environment: "test"}
	var names []string
	for i := 2*imageParallelism + 1; i > 0; i-- {
		name := fmt.Sprintf("server-%d", i)
		names = append(names, name)
		env.Deployables = append(env.Deployables, &ir.ResolvedDeployable{Kind: ir.DeployableServer, Name: name})
		dockerfile := src.Dockerfile(env.Stack, name)
		if err := os.MkdirAll(filepath.Dir(dockerfile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dockerfile, []byte("FROM scratch\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return &session{env: env, run: registry.Run{Environment: env}, log: io.Discard, target: registry.TargetSpec{Builder: builder}}, src, names
}

func TestParallelImageBuilds(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	started := make(chan struct{}, imageParallelism)
	release := make(chan struct{})
	var active atomic.Int32
	builder := imageBuilderFunc(func(ctx context.Context, req registry.BuildRequest) (string, error) {
		if req.Run.Env["TOKEN"] != "fixture" {
			return "", errors.New("missing guest credential")
		}
		req.Run.Env["TOKEN"] = req.Deployable // a private map for each request
		defer active.Add(-1)
		if active.Add(1) > imageParallelism {
			return "", errors.New("unbounded build concurrency")
		}
		_, _ = fmt.Fprint(req.Log, "progress ", req.Deployable)
		select {
		case started <- struct{}{}:
		case <-release:
		}
		select {
		case <-release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		_, _ = fmt.Fprintln(req.Log, " ready")
		return req.Deployable + ":tag@" + req.ContextDigest, nil
	})
	s, src, names := imageFixture(t, builder)
	var log bytes.Buffer
	buffer := bufio.NewWriter(&log)
	s.log = buffer
	secrets := &buildSecrets{}
	s.target.Secrets = secrets
	provider := &ir.GuestProvider{Provider: "other", Credentials: []*ir.PlatformCredential{{Env: "TOKEN", Secret: "token"}}}
	s.guests = map[string]guest{}
	for _, name := range names {
		s.guests[name] = guest{provider: provider, target: s.target}
	}
	p, err := s.planImages(ctx, nil, nil, src, nil, false)
	defer p.cleanup()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.runBuilds(ctx, p) }()
	for range imageParallelism {
		select {
		case <-started:
		case err := <-done:
			t.Fatalf("builds ended before workers overlapped: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := buffer.Flush(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.built, names) || secrets.reads != 1 {
		t.Fatalf("built %v with %d credential reads", p.built, secrets.reads)
	}
	for _, name := range names {
		if p.images[name] != name+"@"+p.contexts[names[0]] || !strings.Contains(log.String(), "progress "+name+" ready\n") {
			t.Fatalf("image or log for %s: %v\n%s", name, p.images, log.String())
		}
	}

	prev := &Manifest{Images: p.images, Contexts: p.contexts}
	unchanged, err := s.planImages(ctx, prev, nil, src, nil, false)
	defer unchanged.cleanup()
	if err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(unchanged.dir)
	if err != nil || len(files) > 0 || len(unchanged.builds) != 0 || !slices.Equal(unchanged.unchanged, names) {
		t.Fatalf("same digest: archives %v, unchanged %v, err %v", files, unchanged.unchanged, err)
	}
}

func TestImageFailureStopsAndJoinsWorkers(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	failure := errors.New("build failed")
	var calls, stopped atomic.Int32
	ready := make(chan struct{}, imageParallelism-1)
	s, src, _ := imageFixture(t, func(ctx context.Context, req registry.BuildRequest) (string, error) {
		if calls.Add(1) == 1 {
			for range imageParallelism - 1 {
				select {
				case <-ready:
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			return "", failure
		}
		ready <- struct{}{}
		<-ctx.Done()
		if _, err := os.Stat(req.Context); err != nil {
			t.Errorf("context removed before builder returned: %v", err)
		}
		stopped.Add(1)
		return "", ctx.Err()
	})
	p, err := s.planImages(ctx, nil, nil, src, nil, false)
	defer p.cleanup()
	if err != nil {
		t.Fatal(err)
	}
	// An invalid later request must be discovered before the first upload.
	last := p.builds[len(p.builds)-1]
	good := last.context.Digest
	last.context.Digest = "invalid"
	if err := s.runBuilds(ctx, p); err == nil || calls.Load() != 0 {
		t.Fatalf("preflight: %d calls, err %v", calls.Load(), err)
	}
	last.context.Digest = good
	if err := s.runBuilds(ctx, p); !errors.Is(err, failure) {
		t.Fatalf("build error: %v", err)
	}
	if calls.Load() != imageParallelism || stopped.Load() != imageParallelism-1 || len(p.built)+len(p.images)+len(p.contexts) != 0 {
		t.Fatalf("calls %d, stopped %d, results %+v", calls.Load(), stopped.Load(), p)
	}
	p.cleanup()
	if _, err := os.Stat(p.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup of %s: %v", p.dir, err)
	}
}

func TestPrepareImageBatchCleanupAndRetry(t *testing.T) {
	s, src, names := imageFixture(t, nil)
	opts := PrepareOptions{Stack: s.env.Stack, Environments: []*ir.ResolvedEnvironment{s.env}, Sources: src, Dir: filepath.Join(src.RepositoryRoot, "prepared")}
	broken := src.Dockerfile(s.env.Stack, names[1]) + ".dockerignore"
	if err := os.WriteFile(broken, []byte("!missing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing source: %v", err)
	}
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Prepare(canceled, opts); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled prepare: %v", err)
	}
	want, err := WriteContext(io.Discard, src.RepositoryRoot, src.Dockerfile(s.env.Stack, names[0]))
	if err != nil {
		t.Fatal(err)
	}
	p, err := Prepare(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if c := p.Contexts[name]; c == nil || c.Digest != want.Digest {
			t.Fatalf("prepared context %s includes another worker's output: %+v", name, c)
		}
	}
}
