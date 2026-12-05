package agents

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
)

type memoryTether struct {
	mu           sync.Mutex
	ttl          time.Duration
	lastBeat     time.Time
	presenceLeft bool
	leaseHeld    bool
	directives   []RemoteLeaseDirective
	acked        map[string]bool
	farewells    []string
}

func newMemoryTether(ttl time.Duration) *memoryTether {
	return &memoryTether{ttl: ttl, leaseHeld: true, acked: map[string]bool{}}
}

func (m *memoryTether) Beat(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastBeat = time.Now()
	m.presenceLeft = false
	return nil
}

func (m *memoryTether) Leave(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.presenceLeft = true
	return nil
}

func (m *memoryTether) Online() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.presenceLeft || m.lastBeat.IsZero() {
		return false
	}
	return time.Since(m.lastBeat) < m.ttl
}

func (m *memoryTether) Direct(name string, data map[string]any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.directives = append(m.directives, RemoteLeaseDirective{
		ID:   fmt.Sprintf("d-%d", len(m.directives)+1),
		Name: name,
		Data: data,
	})
}

func (m *memoryTether) Heartbeat(_ context.Context, acknowledge []string) ([]RemoteLeaseDirective, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range acknowledge {
		m.acked[id] = true
	}
	var out []RemoteLeaseDirective
	for _, d := range m.directives {
		if !m.acked[d.ID] {
			out = append(out, d)
		}
	}
	return out, nil
}

func (m *memoryTether) Release(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.leaseHeld = false
	return nil
}

type convergingLauncher struct {
	mu       sync.Mutex
	active   map[string]string
	launches int
}

func (l *convergingLauncher) ProtocolVersion() int { return providers.RemoteAgentProtocolVersion }

func (l *convergingLauncher) Launch(_ context.Context, spec providers.RemoteAgentLaunchSpec) (providers.RemoteAgentLaunchResult, error) {
	if err := providers.ValidateRemoteAgentLaunchSpec(spec, l.ProtocolVersion(), false); err != nil {
		return providers.RemoteAgentLaunchResult{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active == nil {
		l.active = map[string]string{}
	}
	if spec.SingleInstance {
		if existing, ok := l.active[spec.AgentID]; ok {
			return providers.RemoteAgentLaunchResult{AttemptID: existing, Converged: true}, nil
		}
	}
	l.launches++
	attemptID := fmt.Sprintf("attempt-%d", l.launches)
	if spec.SingleInstance {
		l.active[spec.AgentID] = attemptID
	}
	return providers.RemoteAgentLaunchResult{AttemptID: attemptID, Converged: false}, nil
}

func TestValidateExecutionConfig(t *testing.T) {
	if err := ValidateExecutionConfig(ExecutionModeRemoteBody, 0, 0, false, false); err == nil || !strings.Contains(err.Error(), "maxLifetimeSeconds") {
		t.Fatalf("expected refusal when maxLifetimeSeconds missing for remote-body, got %v", err)
	}
	if err := ValidateExecutionConfig("bogus", 60, 0, true, false); err == nil {
		t.Fatalf("expected refusal for bogus mode")
	}
	if err := ValidateExecutionConfig(ExecutionModeRemoteBody, 3600, 600, true, true); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRemoteBodyLifecyclePresenceLeaseIdleAndConvergence(t *testing.T) {
	// 1. Presence expiry on abrupt kill.
	abrupt := newMemoryTether(50 * time.Millisecond)
	_ = abrupt.Beat(context.Background())
	if !abrupt.Online() {
		t.Fatal("expected Presence online right after beat")
	}
	time.Sleep(70 * time.Millisecond)
	if abrupt.Online() {
		t.Fatal("expected Presence expired after ttlMs without beat")
	}

	// 2. Lease stop directive triggers graceful exit + farewell + lease release.
	stopTether := newMemoryTether(500 * time.Millisecond)
	res, err := RunRemoteBodyTether(context.Background(), RemoteBodyTetherOptions{
		Presence:     stopTether,
		Lease:        stopTether,
		Heartbeat:    15 * time.Millisecond,
		IdleShutdown: 10 * time.Second,
		OnFarewell: func(_ context.Context, reason, detail string) error {
			stopTether.mu.Lock()
			stopTether.farewells = append(stopTether.farewells, reason+":"+detail)
			stopTether.mu.Unlock()
			return nil
		},
	}, func(tctx *RemoteBodyTetherContext) error {
		stopTether.Direct("stop", map[string]any{"detail": "graceful shutdown"})
		<-tctx.Done()
		return nil
	})
	if err != nil {
		t.Fatalf("RunRemoteBodyTether(stop): %v", err)
	}
	if res.Reason != "stop_directive" || !res.FarewellPosted || !res.LeaseReleased || !res.PresenceLeft {
		t.Fatalf("unexpected stop result: %+v", res)
	}
	if stopTether.Online() || stopTether.leaseHeld {
		t.Fatal("expected Presence offline and Lease released after stop")
	}

	// 3. Idle self-reap releases Presence and Lease.
	idleTether := newMemoryTether(500 * time.Millisecond)
	idleRes, err := RunRemoteBodyTether(context.Background(), RemoteBodyTetherOptions{
		Presence:     idleTether,
		Lease:        idleTether,
		Heartbeat:    15 * time.Millisecond,
		IdleShutdown: 60 * time.Millisecond,
	}, func(tctx *RemoteBodyTetherContext) error {
		<-tctx.Done()
		return nil
	})
	if err != nil {
		t.Fatalf("RunRemoteBodyTether(idle): %v", err)
	}
	if idleRes.Reason != "idle_shutdown" || !idleRes.LeaseReleased || !idleRes.PresenceLeft {
		t.Fatalf("unexpected idle result: %+v", idleRes)
	}

	// 4. 5-way parallel launch convergence + fail-closed protocol version.
	launcher := &convergingLauncher{}
	var wg sync.WaitGroup
	results := make([]providers.RemoteAgentLaunchResult, 5)
	errs := make([]error, 5)
	for i := range 5 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = launcher.Launch(context.Background(), providers.RemoteAgentLaunchSpec{
				ProtocolVersion:    providers.RemoteAgentProtocolVersion,
				AgentID:            "agent-go-1",
				RunID:              fmt.Sprintf("run-%d", idx),
				MaxLifetimeSeconds: 3600,
				SingleInstance:     true,
				Secrets:            map[string]providers.SecretValue{"AGENT_RUN_TOKEN": providers.NewSecret("grant_go_123456")},
			})
		}(i)
	}
	wg.Wait()
	convergedCount := 0
	attemptID := results[0].AttemptID
	for i := range 5 {
		if errs[i] != nil {
			t.Fatalf("launch %d failed: %v", i, errs[i])
		}
		if results[i].AttemptID != attemptID {
			t.Fatalf("divergent attemptId %q vs %q", results[i].AttemptID, attemptID)
		}
		if results[i].Converged {
			convergedCount++
		}
	}
	if launcher.launches != 1 || convergedCount != 4 {
		t.Fatalf("launches=%d converged=%d, want 1 and 4", launcher.launches, convergedCount)
	}
	if _, err := launcher.Launch(context.Background(), providers.RemoteAgentLaunchSpec{
		ProtocolVersion:    999,
		AgentID:            "agent-bad-proto",
		RunID:              "run-bad",
		MaxLifetimeSeconds: 3600,
		SingleInstance:     true,
	}); err == nil {
		t.Fatal("expected unknown protocolVersion to fail closed")
	}
}
