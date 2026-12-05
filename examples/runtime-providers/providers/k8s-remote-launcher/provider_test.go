package k8sremotelauncher

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
)

const pinnedImage = "ghcr.io/example/agent@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestManifestMatchesDefinition(t *testing.T) {
	manifest, err := providers.ReadManifest(".")
	if err != nil {
		t.Fatal(err)
	}
	launcher := New("agents", pinnedImage, NewMemoryKubeClient(), nil)
	if err := providers.CheckManifest(manifest, Definition(), launcher); err != nil {
		t.Fatal(err)
	}
}

func TestK8sRemoteLauncherHardeningAndConvergence(t *testing.T) {
	client := NewMemoryKubeClient()
	launcher := New("agents-ns", "", client, nil)

	// 1. Unknown protocol version fails closed with zero resources created.
	if _, err := launcher.Launch(context.Background(), providers.RemoteAgentLaunchSpec{
		ProtocolVersion:    99,
		AgentID:            "agent-1",
		RunID:              "run-1",
		Image:              pinnedImage,
		MaxLifetimeSeconds: 3600,
		SingleInstance:     true,
	}); err == nil {
		t.Fatal("expected unknown protocolVersion to fail closed")
	}
	if len(client.Jobs) != 0 || len(client.Secrets) != 0 {
		t.Fatalf("expected 0 jobs/secrets on rejected protocol, got %d/%d", len(client.Jobs), len(client.Secrets))
	}

	// 2. Mutable image tag refused (must be digest-pinned).
	if _, err := launcher.Launch(context.Background(), providers.RemoteAgentLaunchSpec{
		ProtocolVersion:    providers.RemoteAgentProtocolVersion,
		AgentID:            "agent-1",
		RunID:              "run-1",
		Image:              "ghcr.io/example/agent:latest",
		MaxLifetimeSeconds: 3600,
		SingleInstance:     true,
	}); err == nil {
		t.Fatal("expected unpinned :latest image to be refused")
	}

	// 3. 5 concurrent launches for same agentId converge to 1 Job and 1 immutable Secret.
	const secretVal = "grant_k8s_super_secret_token_abc123"
	var wg sync.WaitGroup
	results := make([]providers.RemoteAgentLaunchResult, 5)
	errs := make([]error, 5)
	for i := range 5 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = launcher.Launch(context.Background(), providers.RemoteAgentLaunchSpec{
				ProtocolVersion:    providers.RemoteAgentProtocolVersion,
				AgentID:            "agent-branch-main",
				RunID:              fmt.Sprintf("run-%d", idx),
				Image:              pinnedImage,
				Env:                map[string]string{"AGENT_ENDPOINT": "https://api.example.test"},
				Secrets:            map[string]providers.SecretValue{"AGENT_RUN_TOKEN": providers.NewSecret(secretVal)},
				MaxLifetimeSeconds: 7200,
				SingleInstance:     true,
			})
		}(i)
	}
	wg.Wait()

	converged := 0
	attemptID := results[0].AttemptID
	for i := range 5 {
		if errs[i] != nil {
			t.Fatalf("launch %d failed: %v", i, errs[i])
		}
		if results[i].AttemptID != attemptID {
			t.Fatalf("divergent attemptId %q vs %q", results[i].AttemptID, attemptID)
		}
		if results[i].Converged {
			converged++
		}
	}
	if converged != 4 {
		t.Fatalf("converged=%d, want 4", converged)
	}
	if len(client.Jobs) != 1 || len(client.Secrets) != 1 {
		t.Fatalf("expected 1 job and 1 secret after convergence, got %d jobs and %d secrets", len(client.Jobs), len(client.Secrets))
	}

	// Verify Job hardening invariants: automountServiceAccountToken=false, activeDeadlineSeconds=7200,
	// immutable Secret, and secret value NEVER in Job manifest JSON.
	for _, active := range client.Jobs {
		jobJSON, _ := json.Marshal(active.Job)
		if strings.Contains(string(jobJSON), secretVal) {
			t.Fatalf("secret value leaked into Job manifest: %s", string(jobJSON))
		}
		if active.Job.Spec.ActiveDeadlineSeconds != 7200 {
			t.Fatalf("activeDeadlineSeconds=%d, want 7200", active.Job.Spec.ActiveDeadlineSeconds)
		}
		if active.Job.Spec.Template.Spec.AutomountServiceAccountToken {
			t.Fatal("automountServiceAccountToken must be false")
		}
		if len(active.Job.Spec.Template.Spec.Containers[0].EnvFrom) != 1 {
			t.Fatal("expected secret mounted via envFrom.secretRef")
		}
	}
	for _, sec := range client.Secrets {
		if !sec.Immutable {
			t.Fatal("per-attempt Secret must be immutable=true")
		}
		if sec.StringData["AGENT_RUN_TOKEN"] != secretVal {
			t.Fatal("per-attempt Secret missing AGENT_RUN_TOKEN")
		}
	}
}
