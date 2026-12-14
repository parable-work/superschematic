package providertest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/parable-work/superschematic/procexec"
)

const defaultLocalMaxOutputBytes int64 = 1024 * 1024 // 1 MiB

// LocalProvider is the hardened built-in local-process SandboxProvider and
// RemoteAgentLauncher that satisfies all 7 conformance invariants (#930):
// 1. Fail-closed protocol negotiation.
// 2. Strict secret containment (never logged or returned in status/metadata).
// 3. Process-group containment (Setpgid + SIGKILL to -pgid on timeout/cancel/TTL/close).
// 4. Strict stdout/stderr output byte caps.
// 5. Atomic single-instance convergence for RemoteAgentLauncher.
// 6. Idle self-reaping tether compatibility.
// 7. Hard substrate maxLifetimeSeconds TTL backstop killing wedged processes.
type LocalProvider struct {
	mu            sync.Mutex
	next          int
	instances     map[string]*localInstance
	activeByAgent map[string]*localInstance
	logs          bytes.Buffer
}

type localInstance struct {
	id          string
	agentID     string
	cmd         *exec.Cmd
	pid         int
	startedAt   time.Time
	endedAt     time.Time
	state       string
	exitCode    *int
	detail      string
	cpuSeconds  float64
	stdoutBytes int64
	stderrBytes int64
	truncated   bool
	done        chan struct{}
	cancelTimer func()
}

// NewLocalProvider returns a hardened built-in local-process provider.
func NewLocalProvider() *LocalProvider {
	return &LocalProvider{
		instances:     map[string]*localInstance{},
		activeByAgent: map[string]*localInstance{},
	}
}

func (p *LocalProvider) ProtocolVersion() int { return ProtocolVersion }

func (p *LocalProvider) logf(format string, args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fmt.Fprintf(&p.logs, format+"\n", args...)
}

func (p *LocalProvider) Logs() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.logs.String()
}

func (p *LocalProvider) Start(_ context.Context, req StartRequest) (StartResponse, error) {
	if req.ProtocolVersion != 0 && req.ProtocolVersion != ProtocolVersion {
		return StartResponse{}, fmt.Errorf("unsupported protocolVersion %d; provider supports %d", req.ProtocolVersion, ProtocolVersion)
	}
	if len(req.Command) == 0 || strings.TrimSpace(req.Command[0]) == "" {
		return StartResponse{}, errors.New("local-provider: command is required")
	}
	maxBytes := req.MaxOutputBytes
	if maxBytes <= 0 {
		maxBytes = defaultLocalMaxOutputBytes
	}
	inst, err := p.spawnLocked("", req.RunID, req.Command, req.Env, req.Secrets, req.WallSeconds, maxBytes)
	if err != nil {
		return StartResponse{}, err
	}
	return StartResponse{ID: inst.id, StartedAt: inst.startedAt}, nil
}

func (p *LocalProvider) Launch(_ context.Context, req LaunchRequest) (LaunchResponse, error) {
	// 1. Protocol negotiation MUST fail closed before launching any compute.
	if req.ProtocolVersion != ProtocolVersion {
		return LaunchResponse{}, fmt.Errorf("unsupported protocolVersion %d; launcher supports %d", req.ProtocolVersion, ProtocolVersion)
	}
	if strings.TrimSpace(req.AgentID) == "" {
		return LaunchResponse{}, errors.New("local-provider: agentId is required")
	}
	if req.MaxLifetimeSeconds <= 0 {
		return LaunchResponse{}, errors.New("local-provider: positive maxLifetimeSeconds is mandatory for remote-body launch")
	}
	if len(req.Command) == 0 || strings.TrimSpace(req.Command[0]) == "" {
		return LaunchResponse{}, errors.New("local-provider: command is required")
	}
	maxBytes := req.MaxOutputBytes
	if maxBytes <= 0 {
		maxBytes = defaultLocalMaxOutputBytes
	}

	// Single-instance convergence is checked atomically under p.mu while reserving the slot.
	p.mu.Lock()
	if req.SingleInstance {
		if existing, ok := p.activeByAgent[req.AgentID]; ok && existing.state == "running" {
			attemptID := existing.id
			p.mu.Unlock()
			p.logf("launch converged agentId=%s attemptId=%s", req.AgentID, attemptID)
			return LaunchResponse{AttemptID: attemptID, Converged: true}, nil
		}
	}
	// Reserve an attempt ID and placeholder before spawning so concurrent launches converge immediately.
	p.next++
	attemptID := strings.TrimSpace(req.AttemptID)
	if attemptID == "" {
		attemptID = fmt.Sprintf("attempt-%d-%s", p.next, req.RunID)
	}
	placeholder := &localInstance{
		id:        attemptID,
		agentID:   req.AgentID,
		startedAt: time.Now().UTC(),
		state:     "running",
		done:      make(chan struct{}),
	}
	p.instances[attemptID] = placeholder
	if req.SingleInstance {
		p.activeByAgent[req.AgentID] = placeholder
	}
	p.mu.Unlock()

	env := make(map[string]string, len(req.Env)+2)
	for k, v := range req.Env {
		env[k] = v
	}
	if req.IdleShutdownSeconds > 0 {
		env["AGENT_IDLE_SHUTDOWN_SECONDS"] = fmt.Sprint(req.IdleShutdownSeconds)
	}
	env["AGENT_MAX_LIFETIME_SECONDS"] = fmt.Sprint(req.MaxLifetimeSeconds)

	if err := p.startInto(placeholder, req.Command, env, req.Secrets, req.MaxLifetimeSeconds, maxBytes); err != nil {
		p.mu.Lock()
		placeholder.state = "failed"
		if p.activeByAgent[req.AgentID] == placeholder {
			delete(p.activeByAgent, req.AgentID)
		}
		p.mu.Unlock()
		close(placeholder.done)
		return LaunchResponse{}, err
	}
	return LaunchResponse{AttemptID: attemptID, Converged: false}, nil
}

func (p *LocalProvider) spawnLocked(agentID, runID string, command []string, env, secrets map[string]string, wallSeconds int, maxBytes int64) (*localInstance, error) {
	p.mu.Lock()
	p.next++
	id := fmt.Sprintf("local-%d-%s", p.next, runID)
	inst := &localInstance{
		id:        id,
		agentID:   agentID,
		startedAt: time.Now().UTC(),
		state:     "running",
		done:      make(chan struct{}),
	}
	p.instances[id] = inst
	p.mu.Unlock()

	if err := p.startInto(inst, command, env, secrets, wallSeconds, maxBytes); err != nil {
		p.mu.Lock()
		inst.state = "failed"
		p.mu.Unlock()
		close(inst.done)
		return nil, err
	}
	return inst, nil
}

func (p *LocalProvider) startInto(inst *localInstance, command []string, env, secrets map[string]string, ttlSeconds int, maxBytes int64) error {
	cmd := exec.Command(command[0], command[1:]...)
	procexec.SetGroup(cmd)

	cmdEnv := []string{"PATH=" + os.Getenv("PATH")}
	for _, k := range slices.Sorted(maps.Keys(env)) {
		cmdEnv = append(cmdEnv, k+"="+env[k])
	}
	secretNames := slices.Sorted(maps.Keys(secrets))
	for _, k := range secretNames {
		cmdEnv = append(cmdEnv, k+"="+secrets[k])
	}
	cmd.Env = cmdEnv

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("local-provider start: %w", err)
	}
	if cmd.Process == nil || cmd.Process.Pid <= 0 {
		return errors.New("local-provider: child has no valid PID")
	}
	pid := cmd.Process.Pid

	p.mu.Lock()
	inst.cmd = cmd
	inst.pid = pid
	p.mu.Unlock()

	p.logf("started id=%s secretKeys=%s ttlSeconds=%d", inst.id, strings.Join(secretNames, ","), ttlSeconds)

	var ttlTimer *time.Timer
	if ttlSeconds > 0 {
		ttlTimer = time.AfterFunc(time.Duration(ttlSeconds)*time.Second, func() {
			p.mu.Lock()
			if inst.endedAt.IsZero() {
				inst.state = "cancelled"
				inst.detail = fmt.Sprintf("terminated at substrate TTL (%ds)", ttlSeconds)
			}
			p.mu.Unlock()
			_ = procexec.KillGroup(pid)
		})
		p.mu.Lock()
		inst.cancelTimer = func() { ttlTimer.Stop() }
		p.mu.Unlock()
	}

	// Drain stdout and stderr under strict byte caps so unbounded output never exhausts memory/disk.
	drainCapped := func(r io.Reader, isStderr bool) int64 {
		buf := make([]byte, 32*1024)
		var total int64
		for {
			n, rerr := r.Read(buf)
			if n > 0 {
				total += int64(n)
				if total > maxBytes {
					p.mu.Lock()
					inst.truncated = true
					if inst.detail == "" {
						inst.detail = "output exceeded maxOutputBytes cap"
					}
					if inst.state == "running" {
						inst.state = "failed"
					}
					p.mu.Unlock()
					_ = procexec.KillGroup(pid)
					return maxBytes
				}
			}
			if rerr != nil {
				return total
			}
		}
	}

	var ioWG sync.WaitGroup
	ioWG.Add(2)
	go func() {
		defer ioWG.Done()
		n := drainCapped(stdout, false)
		p.mu.Lock()
		inst.stdoutBytes = n
		p.mu.Unlock()
	}()
	go func() {
		defer ioWG.Done()
		n := drainCapped(stderr, true)
		p.mu.Lock()
		inst.stderrBytes = n
		p.mu.Unlock()
	}()

	go func() {
		ioWG.Wait()
		waitErr := cmd.Wait()
		if ttlTimer != nil {
			ttlTimer.Stop()
		}
		// Always ensure the entire process group is reaped on exit.
		_ = procexec.KillGroup(pid)

		p.mu.Lock()
		inst.endedAt = time.Now().UTC()
		if cmd.ProcessState != nil {
			code := cmd.ProcessState.ExitCode()
			inst.exitCode = &code
			inst.cpuSeconds = (cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()).Seconds()
		}
		if inst.state == "running" {
			if waitErr == nil {
				inst.state = "succeeded"
			} else {
				inst.state = "failed"
			}
		}
		if inst.agentID != "" && p.activeByAgent[inst.agentID] == inst {
			delete(p.activeByAgent, inst.agentID)
		}
		state := inst.state
		p.mu.Unlock()
		p.logf("ended id=%s state=%s", inst.id, state)
		close(inst.done)
	}()

	return nil
}

func (p *LocalProvider) instanceOf(id string) (*localInstance, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	inst, ok := p.instances[id]
	if !ok {
		return nil, fmt.Errorf("local-provider: no instance %s", id)
	}
	return inst, nil
}

func (p *LocalProvider) Cancel(_ context.Context, id string) error {
	inst, err := p.instanceOf(id)
	if err != nil {
		return err
	}
	p.mu.Lock()
	if !inst.endedAt.IsZero() {
		p.mu.Unlock()
		return nil
	}
	inst.state = "cancelled"
	inst.detail = "cancelled"
	pid := inst.pid
	if inst.cancelTimer != nil {
		inst.cancelTimer()
	}
	p.mu.Unlock()
	_ = procexec.KillGroup(pid)
	<-inst.done
	return nil
}

func (p *LocalProvider) Status(_ context.Context, id string) (StatusResponse, error) {
	inst, err := p.instanceOf(id)
	if err != nil {
		return StatusResponse{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return StatusResponse{
		ID:          inst.id,
		State:       inst.state,
		ExitCode:    inst.exitCode,
		Detail:      inst.detail,
		StdoutBytes: inst.stdoutBytes,
		StderrBytes: inst.stderrBytes,
		Truncated:   inst.truncated,
	}, nil
}

func (p *LocalProvider) Cost(_ context.Context, id string) (CostResponse, error) {
	inst, err := p.instanceOf(id)
	if err != nil {
		return CostResponse{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	end := inst.endedAt
	if end.IsZero() {
		end = time.Now().UTC()
	}
	return CostResponse{
		ID:          inst.id,
		WallSeconds: end.Sub(inst.startedAt).Seconds(),
		CPUSeconds:  inst.cpuSeconds,
	}, nil
}

func (p *LocalProvider) Close() error {
	p.mu.Lock()
	list := make([]*localInstance, 0, len(p.instances))
	for _, k := range slices.Sorted(maps.Keys(p.instances)) {
		list = append(list, p.instances[k])
	}
	p.mu.Unlock()
	for _, inst := range list {
		if inst.pid > 0 {
			_ = procexec.KillGroup(inst.pid)
		}
		select {
		case <-inst.done:
		case <-time.After(2 * time.Second):
		}
	}
	return nil
}
