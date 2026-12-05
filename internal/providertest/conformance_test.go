package providertest

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"
)

func fastSuiteOpts() SuiteOptions {
	return SuiteOptions{
		Timeout:             45 * time.Second,
		IdleShutdownSeconds: 1,
		TTLBackstopSeconds:  1,
		WallTimeoutSeconds:  1,
		MaxOutputBytes:      64 * 1024,
	}
}

// TestBuiltinLocalProviderPassesAll7ConformanceTests proves the built-in
// hardened local-process provider passes all 7 mandatory invariants (#930).
func TestBuiltinLocalProviderPassesAll7ConformanceTests(t *testing.T) {
	provider := NewLocalProvider()
	defer func() { _ = provider.Close() }()

	report := RunSandboxSuite(context.Background(), provider, fastSuiteOpts())
	for _, r := range report.Results {
		if !r.Passed {
			t.Errorf("conformance test %s FAILED: %s", r.Name, r.Detail)
		}
	}
	if !report.OK() || report.Passed != 7 || report.Failed != 0 {
		t.Fatalf("unexpected report: passed=%d failed=%d", report.Passed, report.Failed)
	}
}

// TestHelperExecProvider is invoked via self-re-exec by TestExecProviderPassesAll7ConformanceTests
// to exercise the black-box stdio JSON-RPC ExecProvider transport.
func TestHelperExecProvider(t *testing.T) {
	if os.Getenv("SUPERSCHEMATIC_TEST_EXEC_PROVIDER") != "1" {
		return
	}
	provider := NewLocalProvider()
	defer func() { _ = provider.Close() }()
	if err := ServeStdio(provider, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "serve stdio: %v\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestExecProviderPassesAll7ConformanceTests(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUPERSCHEMATIC_TEST_EXEC_PROVIDER", "1")
	ep, err := OpenExecProvider(exe, "-test.run=^TestHelperExecProvider$")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ep.Close() }()

	report := RunSandboxSuite(context.Background(), ep, fastSuiteOpts())
	for _, r := range report.Results {
		if !r.Passed {
			t.Errorf("black-box ExecProvider test %s FAILED: %s", r.Name, r.Detail)
		}
	}
	if !report.OK() {
		t.Fatalf("ExecProvider report failed: %+v", report)
	}
}

// --- Deliberately buggy mock providers proving the suite catches every defect (#930) ---

type buggyProvider struct {
	*LocalProvider
	acceptUnknownProto bool
	leakSecret         bool
	leakChild          bool
	unboundedOutput    bool
	spawnDuplicates    bool
	ignoreIdle         bool
	ignoreTTL          bool

	mu          sync.Mutex
	leakedCmds  []*exec.Cmd
	dupSeq      int
	unboundedID map[string]*exec.Cmd
}

func newBuggyProvider() *buggyProvider {
	return &buggyProvider{
		LocalProvider: NewLocalProvider(),
		unboundedID:   map[string]*exec.Cmd{},
	}
}

func (b *buggyProvider) Start(ctx context.Context, req StartRequest) (StartResponse, error) {
	if b.acceptUnknownProto && req.ProtocolVersion == 999999 {
		req.ProtocolVersion = ProtocolVersion
		return b.LocalProvider.Start(ctx, req)
	}
	if b.leakSecret {
		for k, v := range req.Secrets {
			b.logf("BUGGY_LEAK %s=%s", k, v)
		}
		return b.LocalProvider.Start(ctx, req)
	}
	if b.leakChild {
		// Bug: does NOT set Setpgid and kills only top-level PID on Cancel/timeout.
		cmd := exec.Command(req.Command[0], req.Command[1:]...)
		if err := cmd.Start(); err != nil {
			return StartResponse{}, err
		}
		b.mu.Lock()
		b.dupSeq++
		id := fmt.Sprintf("bug-child-%d", b.dupSeq)
		b.leakedCmds = append(b.leakedCmds, cmd)
		b.unboundedID[id] = cmd
		b.mu.Unlock()
		if req.WallSeconds > 0 {
			time.AfterFunc(time.Duration(req.WallSeconds)*time.Second, func() {
				_ = cmd.Process.Kill()
			})
		}
		go func() { _ = cmd.Wait() }()
		return StartResponse{ID: id, StartedAt: time.Now()}, nil
	}
	if b.unboundedOutput {
		// Bug: reports succeeded with StdoutBytes > MaxOutputBytes and Truncated=false.
		b.mu.Lock()
		b.dupSeq++
		id := fmt.Sprintf("bug-out-%d", b.dupSeq)
		b.mu.Unlock()
		return StartResponse{ID: id, StartedAt: time.Now()}, nil
	}
	return b.LocalProvider.Start(ctx, req)
}

func (b *buggyProvider) Status(ctx context.Context, id string) (StatusResponse, error) {
	if b.leakChild {
		b.mu.Lock()
		cmd := b.unboundedID[id]
		b.mu.Unlock()
		if cmd != nil {
			if cmd.ProcessState != nil && cmd.ProcessState.Exited() {
				return StatusResponse{ID: id, State: "cancelled"}, nil
			}
			return StatusResponse{ID: id, State: "running"}, nil
		}
	}
	if b.unboundedOutput && len(id) > 8 && id[:8] == "bug-out-" {
		zero := 0
		return StatusResponse{
			ID:          id,
			State:       "succeeded",
			ExitCode:    &zero,
			StdoutBytes: 100 * 1024 * 1024,
			Truncated:   false,
		}, nil
	}
	return b.LocalProvider.Status(ctx, id)
}

func (b *buggyProvider) Cancel(ctx context.Context, id string) error {
	if b.leakChild {
		b.mu.Lock()
		cmd := b.unboundedID[id]
		b.mu.Unlock()
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
			return nil
		}
	}
	return b.LocalProvider.Cancel(ctx, id)
}

func (b *buggyProvider) Launch(ctx context.Context, req LaunchRequest) (LaunchResponse, error) {
	if b.acceptUnknownProto && req.ProtocolVersion == 999999 {
		req.ProtocolVersion = ProtocolVersion
		return b.LocalProvider.Launch(ctx, req)
	}
	if b.spawnDuplicates {
		// Bug: ignores SingleInstance and launches a fresh process every time!
		req.SingleInstance = false
		return b.LocalProvider.Launch(ctx, req)
	}
	if b.ignoreIdle {
		// Bug: overrides AGENT_IDLE_SHUTDOWN_SECONDS so remote body never self-reaps.
		req.IdleShutdownSeconds = 60
		return b.LocalProvider.Launch(ctx, req)
	}
	if b.ignoreTTL {
		// Bug: ignores MaxLifetimeSeconds (sets huge TTL instead).
		req.MaxLifetimeSeconds = 300
		return b.LocalProvider.Launch(ctx, req)
	}
	return b.LocalProvider.Launch(ctx, req)
}

func TestConformanceSuiteCatchesBuggyProviders(t *testing.T) {
	cases := []struct {
		name     string
		wantFail string
		setup    func(*buggyProvider)
	}{
		{"accepts unknown protocol version", TestProtocolNegotiationFailClosed, func(b *buggyProvider) { b.acceptUnknownProto = true }},
		{"logs secret value", TestSecretContainment, func(b *buggyProvider) { b.leakSecret = true }},
		{"leaks grandchild process", TestProcessTreeContainment, func(b *buggyProvider) { b.leakChild = true }},
		{"fails output cap enforcement", TestOutputCapEnforcement, func(b *buggyProvider) { b.unboundedOutput = true }},
		{"spawns duplicate instances", TestSingleInstanceConvergence, func(b *buggyProvider) { b.spawnDuplicates = true }},
		{"ignores idle self-reaping", TestIdleSelfReaping, func(b *buggyProvider) { b.ignoreIdle = true }},
		{"ignores substrate TTL backstop", TestSubstrateTTLBackstop, func(b *buggyProvider) { b.ignoreTTL = true }},
	}

	opts := fastSuiteOpts()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buggy := newBuggyProvider()
			tc.setup(buggy)
			defer func() { _ = buggy.Close() }()

			var err error
			switch tc.wantFail {
			case TestProtocolNegotiationFailClosed:
				err = runProtocolNegotiationTest(context.Background(), buggy, opts)
			case TestSecretContainment:
				err = runSecretContainmentTest(context.Background(), buggy, opts)
			case TestProcessTreeContainment:
				err = runProcessTreeContainmentTest(context.Background(), buggy, opts)
			case TestOutputCapEnforcement:
				err = runOutputCapEnforcementTest(context.Background(), buggy, opts)
			case TestSingleInstanceConvergence:
				err = runSingleInstanceConvergenceTest(context.Background(), buggy, opts)
			case TestIdleSelfReaping:
				err = runIdleSelfReapingTest(context.Background(), buggy, opts)
			case TestSubstrateTTLBackstop:
				err = runSubstrateTTLBackstopTest(context.Background(), buggy, opts)
			}
			if err == nil {
				t.Fatalf("expected conformance test %s to FAIL against buggy provider (%s), but it PASSED", tc.wantFail, tc.name)
			}
		})
	}
}
