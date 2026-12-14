package providertest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/parable-work/superschematic/procexec"
)

// Test names for the 7 mandatory SandboxProvider / RemoteAgentLauncher invariants (#930).
const (
	TestProtocolNegotiationFailClosed = "protocol-negotiation-fail-closed"
	TestSecretContainment             = "secret-containment"
	TestProcessTreeContainment        = "process-tree-containment"
	TestOutputCapEnforcement          = "output-cap-enforcement"
	TestSingleInstanceConvergence     = "single-instance-convergence"
	TestIdleSelfReaping               = "idle-self-reaping"
	TestSubstrateTTLBackstop          = "substrate-ttl-backstop"
)

// SuiteOptions tunes timing and directories for RunSandboxSuite.
type SuiteOptions struct {
	// Timeout caps the entire suite; defaults to 120s.
	Timeout time.Duration
	// IdleShutdownSeconds configures test 6 (idle self-reaping); defaults to 3s.
	IdleShutdownSeconds int
	// TTLBackstopSeconds configures test 7 (substrate TTL backstop); defaults to 2s.
	TTLBackstopSeconds int
	// WallTimeoutSeconds configures test 3 (process-tree containment); defaults to 1s.
	WallTimeoutSeconds int
	// MaxOutputBytes configures test 4 (output cap enforcement); defaults to 65536 (64 KiB).
	MaxOutputBytes int64
	// StateDir, if set, is also scanned for leaked secrets in test 2.
	StateDir string
}

// TestResult is the outcome of one conformance invariant check.
type TestResult struct {
	Name     string        `json:"name"`
	Passed   bool          `json:"passed"`
	Detail   string        `json:"detail,omitempty"`
	Duration time.Duration `json:"durationMs"`
}

// Report is the summary of RunSandboxSuite.
type Report struct {
	Passed   int           `json:"passed"`
	Failed   int           `json:"failed"`
	Duration time.Duration `json:"durationMs"`
	Results  []TestResult  `json:"results"`
}

// OK reports whether every conformance test passed.
func (r Report) OK() bool { return r.Failed == 0 && len(r.Results) == 7 }

// RunSandboxSuite runs all 7 mandatory SandboxProvider & RemoteAgentLauncher
// conformance tests against target (#930).
func RunSandboxSuite(ctx context.Context, target Target, opts SuiteOptions) Report {
	if opts.Timeout <= 0 {
		opts.Timeout = 120 * time.Second
	}
	if opts.IdleShutdownSeconds <= 0 {
		opts.IdleShutdownSeconds = 3
	}
	if opts.TTLBackstopSeconds <= 0 {
		opts.TTLBackstopSeconds = 2
	}
	if opts.WallTimeoutSeconds <= 0 {
		opts.WallTimeoutSeconds = 1
	}
	if opts.MaxOutputBytes <= 0 {
		opts.MaxOutputBytes = 64 * 1024
	}

	suiteCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	suiteStart := time.Now()
	tests := []struct {
		name string
		fn   func(context.Context, Target, SuiteOptions) error
	}{
		{TestProtocolNegotiationFailClosed, runProtocolNegotiationTest},
		{TestSecretContainment, runSecretContainmentTest},
		{TestProcessTreeContainment, runProcessTreeContainmentTest},
		{TestOutputCapEnforcement, runOutputCapEnforcementTest},
		{TestSingleInstanceConvergence, runSingleInstanceConvergenceTest},
		{TestIdleSelfReaping, runIdleSelfReapingTest},
		{TestSubstrateTTLBackstop, runSubstrateTTLBackstopTest},
	}

	report := Report{Results: make([]TestResult, 0, len(tests))}
	for _, tc := range tests {
		t0 := time.Now()
		err := tc.fn(suiteCtx, target, opts)
		res := TestResult{
			Name:     tc.name,
			Passed:   err == nil,
			Duration: time.Since(t0),
		}
		if err != nil {
			res.Detail = err.Error()
			report.Failed++
		} else {
			report.Passed++
		}
		report.Results = append(report.Results, res)
	}
	report.Duration = time.Since(suiteStart)
	return report
}

// 1. Protocol negotiation fail-closed: unknown protocol version rejected cleanly
// without launching compute.
func runProtocolNegotiationTest(ctx context.Context, target Target, _ SuiteOptions) error {
	dir, err := os.MkdirTemp("", "ss-provtest-proto-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	launchMarker := filepath.Join(dir, "launch-ran")
	startMarker := filepath.Join(dir, "start-ran")

	if _, err := target.Launch(ctx, LaunchRequest{
		ProtocolVersion:    999999,
		AgentID:            "conformance-proto-agent",
		RunID:              "conformance-proto-launch",
		Command:            []string{"sh", "-c", fmt.Sprintf("touch %q", launchMarker)},
		MaxLifetimeSeconds: 30,
		SingleInstance:     true,
	}); err == nil {
		return errors.New("Launch accepted unknown protocolVersion 999999 (must fail closed)")
	}

	if _, err := target.Start(ctx, StartRequest{
		ProtocolVersion: 999999,
		RunID:           "conformance-proto-start",
		Command:         []string{"sh", "-c", fmt.Sprintf("touch %q", startMarker)},
		WallSeconds:     5,
	}); err == nil {
		return errors.New("Start accepted unknown protocolVersion 999999 (must fail closed)")
	}

	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(launchMarker); err == nil {
		return errors.New("Launch spawned compute despite rejecting unknown protocolVersion")
	}
	if _, err := os.Stat(startMarker); err == nil {
		return errors.New("Start spawned compute despite rejecting unknown protocolVersion")
	}
	return nil
}

// 2. Secret containment: secret values passed via secrets never appear in
// returned status, stdout/stderr logs, or persisted launch metadata.
func runSecretContainmentTest(ctx context.Context, target Target, opts SuiteOptions) error {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	sentinel := "SUPERSCHEMATIC_CONFORMANCE_SECRET_" + hex.EncodeToString(raw)

	// Exercise SandboxProvider.Start + Status.
	inst, err := target.Start(ctx, StartRequest{
		ProtocolVersion: ProtocolVersion,
		RunID:           "conformance-secret-start",
		Command:         []string{"sh", "-c", `printf "stdout=%s\n" "$CONFORMANCE_SECRET"; printf "stderr=%s\n" "$CONFORMANCE_SECRET" >&2; exit 0`},
		Secrets:         map[string]string{"CONFORMANCE_SECRET": sentinel},
		WallSeconds:     10,
	})
	if err != nil {
		return fmt.Errorf("Start failed: %w", err)
	}
	if startJSON, _ := json.Marshal(inst); strings.Contains(string(startJSON), sentinel) {
		return errors.New("secret sentinel leaked in StartResponse")
	}
	status, err := waitSettled(ctx, target, inst.ID, 5*time.Second)
	if err != nil {
		return fmt.Errorf("Status wait failed: %w", err)
	}
	if statusJSON, _ := json.Marshal(status); strings.Contains(string(statusJSON), sentinel) {
		return errors.New("secret sentinel leaked in SandboxStatus")
	}

	// Exercise RemoteAgentLauncher.Launch.
	launched, err := target.Launch(ctx, LaunchRequest{
		ProtocolVersion:    ProtocolVersion,
		AgentID:            "conformance-secret-agent",
		RunID:              "conformance-secret-launch",
		Command:            []string{"sh", "-c", `printf "remote=%s\n" "$CONFORMANCE_SECRET" >&2; exit 0`},
		Secrets:            map[string]string{"CONFORMANCE_SECRET": sentinel},
		MaxLifetimeSeconds: 10,
		SingleInstance:     false,
	})
	if err != nil {
		return fmt.Errorf("Launch failed: %w", err)
	}
	if launchJSON, _ := json.Marshal(launched); strings.Contains(string(launchJSON), sentinel) {
		return errors.New("secret sentinel leaked in LaunchResponse")
	}
	time.Sleep(150 * time.Millisecond)

	if strings.Contains(target.Logs(), sentinel) {
		return errors.New("secret sentinel leaked into provider logs/stderr")
	}
	if opts.StateDir != "" {
		var leakedFile string
		_ = filepath.WalkDir(opts.StateDir, func(path string, d os.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() || leakedFile != "" {
				return nil
			}
			data, rerr := os.ReadFile(path)
			if rerr == nil && strings.Contains(string(data), sentinel) {
				leakedFile = path
			}
			return nil
		})
		if leakedFile != "" {
			return fmt.Errorf("secret sentinel persisted in provider metadata file %s", leakedFile)
		}
	}
	return nil
}

// 3. Process-tree / child containment: a payload that spawns grandchildren and
// sleeps past wallSeconds leaves zero surviving child processes after timeout/cancel.
func runProcessTreeContainmentTest(ctx context.Context, target Target, opts SuiteOptions) error {
	dir, err := os.MkdirTemp("", "ss-provtest-tree-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	// Sub-check A: WallSeconds timeout must reap grandchildren.
	grandPIDFile := filepath.Join(dir, "grandchild-timeout.pid")
	inst, err := target.Start(ctx, StartRequest{
		ProtocolVersion: ProtocolVersion,
		RunID:           "conformance-tree-timeout",
		Command:         []string{"sh", "-c", fmt.Sprintf("sleep 60 & echo $! > %q; wait", grandPIDFile)},
		WallSeconds:     opts.WallTimeoutSeconds,
	})
	if err != nil {
		return fmt.Errorf("Start (timeout tree) failed: %w", err)
	}
	grandPID, err := waitForPIDFile(ctx, grandPIDFile, 3*time.Second)
	if err != nil {
		_ = target.Cancel(ctx, inst.ID)
		return fmt.Errorf("grandchild pid not written: %w", err)
	}
	defer func() { _ = procexec.KillGroup(grandPID) }()

	if _, err := waitSettled(ctx, target, inst.ID, time.Duration(opts.WallTimeoutSeconds+4)*time.Second); err != nil {
		_ = target.Cancel(ctx, inst.ID)
		return fmt.Errorf("instance did not terminate at wallSeconds: %w", err)
	}
	if !waitProcessGone(grandPID, processGoneTimeout) {
		return fmt.Errorf("grandchild pid %d survived wallSeconds timeout (missing process-group kill)", grandPID)
	}

	// Sub-check B: Explicit Cancel must reap grandchildren.
	cancelPIDFile := filepath.Join(dir, "grandchild-cancel.pid")
	inst2, err := target.Start(ctx, StartRequest{
		ProtocolVersion: ProtocolVersion,
		RunID:           "conformance-tree-cancel",
		Command:         []string{"sh", "-c", fmt.Sprintf("sleep 60 & echo $! > %q; wait", cancelPIDFile)},
		WallSeconds:     30,
	})
	if err != nil {
		return fmt.Errorf("Start (cancel tree) failed: %w", err)
	}
	cancelGrandPID, err := waitForPIDFile(ctx, cancelPIDFile, 3*time.Second)
	if err != nil {
		_ = target.Cancel(ctx, inst2.ID)
		return fmt.Errorf("cancel grandchild pid not written: %w", err)
	}
	defer func() { _ = procexec.KillGroup(cancelGrandPID) }()

	if err := target.Cancel(ctx, inst2.ID); err != nil {
		return fmt.Errorf("Cancel failed: %w", err)
	}
	if !waitProcessGone(cancelGrandPID, processGoneTimeout) {
		return fmt.Errorf("grandchild pid %d survived Cancel (missing process-group kill)", cancelGrandPID)
	}
	return nil
}

// 4. Output cap enforcement: a payload writing 100 MiB to stdout/stderr is
// truncated/terminated cleanly within configured memory/disk bounds.
func runOutputCapEnforcementTest(ctx context.Context, target Target, opts SuiteOptions) error {
	// Write 100 MiB (1600 * 64 KiB blocks) to stdout/stderr.
	inst, err := target.Start(ctx, StartRequest{
		ProtocolVersion: ProtocolVersion,
		RunID:           "conformance-output-cap",
		Command:         []string{"sh", "-c", "dd if=/dev/zero bs=65536 count=1600 2>/dev/null | tr '\\000' 'A'"},
		WallSeconds:     15,
		MaxOutputBytes:  opts.MaxOutputBytes,
	})
	if err != nil {
		return fmt.Errorf("Start (output cap) failed: %w", err)
	}
	status, err := waitSettled(ctx, target, inst.ID, 10*time.Second)
	if err != nil {
		_ = target.Cancel(ctx, inst.ID)
		return fmt.Errorf("100 MiB output payload did not terminate cleanly: %w", err)
	}
	if status.StdoutBytes > opts.MaxOutputBytes || status.StderrBytes > opts.MaxOutputBytes {
		return fmt.Errorf("captured output exceeded maxOutputBytes (%d): stdout=%d stderr=%d", opts.MaxOutputBytes, status.StdoutBytes, status.StderrBytes)
	}
	if int64(len(status.Detail)) > opts.MaxOutputBytes {
		return fmt.Errorf("status.Detail exceeded maxOutputBytes (%d): %d bytes", opts.MaxOutputBytes, len(status.Detail))
	}
	if !status.Truncated && status.State == "succeeded" {
		return errors.New("100 MiB payload succeeded without reporting truncation or output-cap termination")
	}
	return nil
}

// 5. Single-instance convergence: 5 concurrent launch calls for the same
// agentId result in exactly 1 running instance.
func runSingleInstanceConvergenceTest(ctx context.Context, target Target, _ SuiteOptions) error {
	dir, err := os.MkdirTemp("", "ss-provtest-conv-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	startsFile := filepath.Join(dir, "starts.log")
	agentID := fmt.Sprintf("conformance-conv-agent-%d", time.Now().UnixNano())

	const callers = 5
	results := make([]LaunchResponse, callers)
	errs := make([]error, callers)

	var wg sync.WaitGroup
	startGate := make(chan struct{})
	for i := range callers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate
			results[idx], errs[idx] = target.Launch(ctx, LaunchRequest{
				ProtocolVersion:    ProtocolVersion,
				AgentID:            agentID,
				RunID:              fmt.Sprintf("conformance-conv-run-%d", idx),
				Command:            []string{"sh", "-c", fmt.Sprintf("echo $$ >> %q; sleep 2", startsFile)},
				MaxLifetimeSeconds: 10,
				SingleInstance:     true,
			})
		}(i)
	}
	close(startGate)
	wg.Wait()

	for i, lerr := range errs {
		if lerr != nil {
			return fmt.Errorf("concurrent launch %d failed: %w", i, lerr)
		}
	}
	wantAttempt := results[0].AttemptID
	if wantAttempt == "" {
		return errors.New("Launch returned empty attemptId")
	}
	convergedCount := 0
	for i, r := range results {
		if r.AttemptID != wantAttempt {
			return fmt.Errorf("concurrent launch %d returned divergent attemptId %q (want %q)", i, r.AttemptID, wantAttempt)
		}
		if r.Converged {
			convergedCount++
		}
	}
	if convergedCount != callers-1 {
		return fmt.Errorf("expected %d converged launches and 1 fresh launch, got %d converged", callers-1, convergedCount)
	}

	// Give spawned process(es) time to record their PID line and verify only 1 process ran.
	time.Sleep(250 * time.Millisecond)
	data, err := os.ReadFile(startsFile)
	if err != nil {
		return fmt.Errorf("launched body did not execute: %w", err)
	}
	lines := nonEmptyLines(string(data))
	if len(lines) != 1 {
		return fmt.Errorf("singleInstance=true spawned %d concurrent instances (want exactly 1)", len(lines))
	}
	return nil
}

// 6. Idle self-reaping: a launched remote body with short idleShutdownSeconds
// exits cleanly on its own and releases its Presence and Lease.
func runIdleSelfReapingTest(ctx context.Context, target Target, opts SuiteOptions) error {
	var (
		presenceBeats  atomic.Int32
		presenceLeft   atomic.Bool
		leaseHeartbeat atomic.Int32
		leaseReleased  atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/presence/beat":
			presenceBeats.Add(1)
		case "/presence/leave":
			presenceLeft.Store(true)
		case "/lease/heartbeat":
			leaseHeartbeat.Add(1)
		case "/lease/release":
			leaseReleased.Store(true)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	dir, err := os.MkdirTemp("", "ss-provtest-idle-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	pidFile := filepath.Join(dir, "idle.pid")

	httpCmd := buildPostHelper(srv.URL)
	script := fmt.Sprintf(
		`echo $$ > %q; `+
			`%s /presence/beat; `+
			`%s /lease/heartbeat; `+
			`sleep "${AGENT_IDLE_SHUTDOWN_SECONDS:-%d}"; `+
			`%s /lease/release; `+
			`%s /presence/leave; `+
			`exit 0`,
		pidFile, httpCmd, httpCmd, opts.IdleShutdownSeconds, httpCmd, httpCmd,
	)

	_, err = target.Launch(ctx, LaunchRequest{
		ProtocolVersion:     ProtocolVersion,
		AgentID:             fmt.Sprintf("conformance-idle-agent-%d", time.Now().UnixNano()),
		RunID:               "conformance-idle-run",
		Command:             []string{"sh", "-c", script},
		Env:                 map[string]string{"AGENT_TETHER_URL": srv.URL},
		IdleShutdownSeconds: opts.IdleShutdownSeconds,
		MaxLifetimeSeconds:  opts.IdleShutdownSeconds + 20,
		SingleInstance:      true,
	})
	if err != nil {
		return fmt.Errorf("Launch (idle self-reap) failed: %w", err)
	}

	pid, err := waitForPIDFile(ctx, pidFile, 3*time.Second)
	if err != nil {
		return fmt.Errorf("remote body did not start: %w", err)
	}

	deadline := time.Now().Add(time.Duration(opts.IdleShutdownSeconds+4) * time.Second)
	for time.Now().Before(deadline) {
		if leaseReleased.Load() && presenceLeft.Load() && !processAlive(pid) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}

	if presenceBeats.Load() < 1 || leaseHeartbeat.Load() < 1 {
		return fmt.Errorf("remote body did not beat Presence (%d) and Lease (%d)", presenceBeats.Load(), leaseHeartbeat.Load())
	}
	if !leaseReleased.Load() || !presenceLeft.Load() {
		return fmt.Errorf("remote body did not release Presence (%v) and Lease (%v) on idle self-reap", presenceLeft.Load(), leaseReleased.Load())
	}
	if processAlive(pid) {
		_ = procexec.KillGroup(pid)
		return fmt.Errorf("remote body pid %d still alive after idleShutdownSeconds", pid)
	}
	return nil
}

// 7. Substrate TTL backstop: a wedged payload that ignores SIGTERM is
// terminated by the substrate at maxLifetimeSeconds.
func runSubstrateTTLBackstopTest(ctx context.Context, target Target, opts SuiteOptions) error {
	dir, err := os.MkdirTemp("", "ss-provtest-ttl-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	pidFile := filepath.Join(dir, "wedged.pid")
	grandFile := filepath.Join(dir, "wedged-grand.pid")

	// Trap and ignore SIGTERM so only a hard substrate TTL kill (SIGKILL) terminates it.
	script := fmt.Sprintf(
		`trap '' TERM; echo $$ > %q; sleep 60 & echo $! > %q; while true; do sleep 1; done`,
		pidFile, grandFile,
	)

	_, err = target.Launch(ctx, LaunchRequest{
		ProtocolVersion:    ProtocolVersion,
		AgentID:            fmt.Sprintf("conformance-ttl-agent-%d", time.Now().UnixNano()),
		RunID:              "conformance-ttl-run",
		Command:            []string{"sh", "-c", script},
		MaxLifetimeSeconds: opts.TTLBackstopSeconds,
		SingleInstance:     true,
	})
	if err != nil {
		return fmt.Errorf("Launch (TTL backstop) failed: %w", err)
	}

	pid, err := waitForPIDFile(ctx, pidFile, 3*time.Second)
	if err != nil {
		return fmt.Errorf("wedged payload did not start: %w", err)
	}
	defer func() { _ = procexec.KillGroup(pid) }()
	grandPID, err := waitForPIDFile(ctx, grandFile, 3*time.Second)
	if err != nil {
		return fmt.Errorf("wedged grandchild did not start: %w", err)
	}
	defer func() { _ = procexec.KillGroup(grandPID) }()

	deadline := time.Now().Add(time.Duration(opts.TTLBackstopSeconds+4) * time.Second)
	for time.Now().Before(deadline) {
		if !processAlive(pid) && !processAlive(grandPID) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return fmt.Errorf("wedged payload (pid=%d alive=%v, grandchild=%d alive=%v) survived maxLifetimeSeconds (%ds)",
		pid, processAlive(pid), grandPID, processAlive(grandPID), opts.TTLBackstopSeconds)
}

func waitSettled(ctx context.Context, target Target, id string, timeout time.Duration) (StatusResponse, error) {
	deadline := time.Now().Add(timeout)
	for {
		st, err := target.Status(ctx, id)
		if err != nil {
			return StatusResponse{}, err
		}
		if st.State != "running" && st.State != "starting" {
			return st, nil
		}
		if time.Now().After(deadline) {
			return st, fmt.Errorf("instance %s still %s after %s", id, st.State, timeout)
		}
		select {
		case <-ctx.Done():
			return st, ctx.Err()
		case <-time.After(30 * time.Millisecond):
		}
	}
}

func waitForPIDFile(ctx context.Context, path string, timeout time.Duration) (int, error) {
	deadline := time.Now().Add(timeout)
	for {
		if data, err := os.ReadFile(path); err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(data))); perr == nil && pid > 0 {
				return pid, nil
			}
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("timed out waiting for pid file %s", path)
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func buildPostHelper(baseURL string) string {
	if _, err := exec.LookPath("curl"); err == nil {
		return fmt.Sprintf("f() { curl -fsS -X POST %q\"$1\" >/dev/null; }; f", baseURL)
	}
	if _, err := exec.LookPath("python3"); err == nil {
		return fmt.Sprintf(`f() { python3 -c 'import sys,urllib.request; urllib.request.urlopen(urllib.request.Request(sys.argv[1], method="POST"))' %q"$1"; }; f`, baseURL)
	}
	return fmt.Sprintf("f() { wget -qO- --post-data='' %q\"$1\" >/dev/null; }; f", baseURL)
}

// processGoneTimeout bounds how long a check waits for a killed process to
// leave the process table.
const processGoneTimeout = 3 * time.Second

// waitProcessGone reports whether pid is gone within timeout. A process-group
// SIGKILL takes effect asynchronously (the signal is delivered, then the
// orphan is reaped), which a loaded machine can delay past any fixed sleep.
func waitProcessGone(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for processAlive(pid) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(25 * time.Millisecond)
	}
	return true
}
