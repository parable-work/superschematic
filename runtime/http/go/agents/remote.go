package agents

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
)

// Zero-backchannel remote agent execution lifecycle (#930).
//
// For executionMode "remote-body", the app's own API (Presence + Lease + MCP)
// is the sole tether between the dispatcher and the remote agent body:
// - Launch is a one-way idempotent handoff via providers.RemoteAgentLauncher.
// - Availability flows via Presence heartbeats (abrupt kill expires in ttlMs).
// - Graceful stop flows via Lease directives ("stop") and immediate grant
//   revocation on the server.
// - An independent inactivity timer self-reaps idle bodies after
//   idleShutdownSeconds, backed by a mandatory substrate maxLifetimeSeconds TTL.

// Execution modes for @agents("definitions") and @agents("runs") (#930).
const (
	ExecutionModeTurnLoop   = "turn-loop"
	ExecutionModeACPSession = "acp-session"
	ExecutionModeRemoteBody = "remote-body"
)

// ValidateExecutionConfig validates an agent definition's executionMode,
// idleShutdownSeconds, and mandatory maxLifetimeSeconds backstop (#930).
func ValidateExecutionConfig(mode string, maxLifetimeSeconds, idleShutdownSeconds int64, hasMaxLifetime, hasIdle bool) error {
	if mode == "" {
		mode = ExecutionModeTurnLoop
	}
	switch mode {
	case ExecutionModeTurnLoop, ExecutionModeACPSession, ExecutionModeRemoteBody:
	default:
		return fmt.Errorf("executionMode %q is none of turn-loop, acp-session, remote-body (#930)", mode)
	}
	if hasIdle && idleShutdownSeconds <= 0 {
		return fmt.Errorf("idleShutdownSeconds must be positive (#930)")
	}
	if mode == ExecutionModeRemoteBody && (!hasMaxLifetime || maxLifetimeSeconds <= 0) {
		return fmt.Errorf("executionMode %q requires a positive maxLifetimeSeconds as a mandatory substrate TTL backstop (#930)", ExecutionModeRemoteBody)
	}
	if hasMaxLifetime && maxLifetimeSeconds <= 0 {
		return fmt.Errorf("maxLifetimeSeconds must be positive when set (#930)")
	}
	return nil
}

func validateDefinitionExecution(definition orchestration.Row) (string, error) {
	mode := strings.TrimSpace(definition.Str("executionMode"))
	if mode == "" {
		mode = ExecutionModeTurnLoop
	}
	maxVal, hasMax := definition["maxLifetimeSeconds"]
	hasMax = hasMax && maxVal != nil
	var maxLife int64
	if hasMax {
		maxLife = orchestration.IntOf(maxVal)
	}
	idleVal, hasIdle := definition["idleShutdownSeconds"]
	hasIdle = hasIdle && idleVal != nil
	var idle int64
	if hasIdle {
		idle = orchestration.IntOf(idleVal)
	}
	return mode, ValidateExecutionConfig(mode, maxLife, idle, hasMax, hasIdle)
}

func (a *Agents) remoteLauncherOf(ctx context.Context, definition orchestration.Row) (string, providers.RemoteAgentLauncher, error) {
	if a.opts.RemoteLauncher != nil {
		slot := definition.Str("sandboxSlot")
		if slot == "" {
			slot = a.opts.RemoteLauncherSlot
		}
		if slot == "" {
			slot = "REMOTE"
		}
		return slot, a.opts.RemoteLauncher, nil
	}
	if a.opts.Providers == nil {
		return "", nil, fmt.Errorf("agents: no providers, and a remote-body run needs a RemoteAgentLauncher (#930)")
	}
	slot := definition.Str("sandboxSlot")
	if slot == "" {
		slot = a.opts.RemoteLauncherSlot
	}
	if slot == "" {
		if configured := a.opts.Providers.Configured(providers.RemoteLauncher); len(configured) > 0 {
			slot = configured[0].Slot
		}
	}
	if slot == "" {
		return "", nil, fmt.Errorf("agents: no remote-launcher slot is configured (#930)")
	}
	launcher, err := a.opts.Providers.RemoteLauncher(ctx, slot)
	return slot, launcher, err
}

func (a *Agents) leaseDirect(ctx context.Context, runID, name string, data map[string]any) {
	input := map[string]any{
		"name":      name,
		"dedupeKey": name + ":" + runID,
	}
	if len(data) > 0 {
		input["data"] = data
	}
	_, _, _ = a.operation(a.self(ctx), a.runs.Type, "lease", runID, "direct", input)
}

// RemoteLeaseDirective is a directive delivered to a remote body on a Lease heartbeat.
type RemoteLeaseDirective struct {
	ID   string
	Name string
	Data map[string]any
}

// RemotePresenceClient is the minimal Presence surface used by a remote body tether.
type RemotePresenceClient interface {
	Beat(ctx context.Context) error
	Leave(ctx context.Context) error
}

// RemoteLeaseClient is the minimal Lease surface used by a remote body tether.
type RemoteLeaseClient interface {
	Heartbeat(ctx context.Context, acknowledge []string) ([]RemoteLeaseDirective, error)
	Release(ctx context.Context) error
}

// RemoteBodyTetherOptions configures RunRemoteBodyTether (#930).
type RemoteBodyTetherOptions struct {
	Presence     RemotePresenceClient
	Lease        RemoteLeaseClient
	Heartbeat    time.Duration
	IdleShutdown time.Duration
	OnDirective  func(ctx context.Context, directive RemoteLeaseDirective)
	OnFarewell   func(ctx context.Context, reason, detail string) error
}

// RemoteBodyTetherContext is passed to a remote body's work loop.
type RemoteBodyTetherContext struct {
	stopCtx       context.Context
	mu            sync.Mutex
	lastActivity  time.Time
	stopReason    string
	stopDetail    string
	requestStopFn func(reason, detail string)
}

// Done returns a channel closed when graceful stop begins (stop directive, idle shutdown, or cancel).
func (c *RemoteBodyTetherContext) Done() <-chan struct{} { return c.stopCtx.Done() }

// TouchActivity resets the internal idle-shutdown inactivity timer.
func (c *RemoteBodyTetherContext) TouchActivity() {
	c.mu.Lock()
	c.lastActivity = time.Now()
	c.mu.Unlock()
}

// StopReason returns the reason graceful stop was requested, or "" if still active.
func (c *RemoteBodyTetherContext) StopReason() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopReason
}

// RemoteBodyTetherResult summarizes how a remote body exited (#930).
type RemoteBodyTetherResult struct {
	Reason          string
	Detail          string
	PresenceBeats   int
	LeaseHeartbeats int
	FarewellPosted  bool
	LeaseReleased   bool
	PresenceLeft    bool
}

// RunRemoteBodyTether runs a zero-backchannel remote body over Presence + Lease
// + internal inactivity self-reaping (#930).
func RunRemoteBodyTether(
	ctx context.Context,
	opts RemoteBodyTetherOptions,
	work func(tctx *RemoteBodyTetherContext) error,
) (RemoteBodyTetherResult, error) {
	hb := opts.Heartbeat
	if hb <= 0 {
		hb = time.Second
	}
	stopCtx, stopCancel := context.WithCancel(ctx)
	defer stopCancel()

	tctx := &RemoteBodyTetherContext{
		stopCtx:      stopCtx,
		lastActivity: time.Now(),
	}
	requestStop := func(reason, detail string) {
		tctx.mu.Lock()
		if tctx.stopReason != "" {
			tctx.mu.Unlock()
			return
		}
		tctx.stopReason = reason
		tctx.stopDetail = detail
		tctx.mu.Unlock()
		stopCancel()
	}
	tctx.requestStopFn = requestStop

	var (
		mu              sync.Mutex
		presenceBeats   int
		leaseHeartbeats int
		pendingAck      []string
	)

	beatOnce := func(bctx context.Context) error {
		if err := opts.Presence.Beat(bctx); err != nil {
			return err
		}
		mu.Lock()
		presenceBeats++
		ack := append([]string(nil), pendingAck...)
		pendingAck = nil
		mu.Unlock()

		dirs, err := opts.Lease.Heartbeat(bctx, ack)
		if err != nil {
			return err
		}
		mu.Lock()
		leaseHeartbeats++
		mu.Unlock()

		for _, d := range dirs {
			mu.Lock()
			pendingAck = append(pendingAck, d.ID)
			mu.Unlock()
			if d.Name == "stop" {
				detail := "received Lease stop directive"
				if s, ok := d.Data["detail"].(string); ok && s != "" {
					detail = s
				}
				requestStop("stop_directive", detail)
			} else {
				tctx.TouchActivity()
				if opts.OnDirective != nil {
					opts.OnDirective(bctx, d)
				}
			}
		}
		return nil
	}

	if err := beatOnce(ctx); err != nil {
		return RemoteBodyTetherResult{}, err
	}

	loopDone := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		beatTicker := time.NewTicker(hb)
		defer beatTicker.Stop()

		var idleTicker *time.Ticker
		var idleCh <-chan time.Time
		if opts.IdleShutdown > 0 {
			check := min(hb, max(10*time.Millisecond, opts.IdleShutdown/4))
			idleTicker = time.NewTicker(check)
			defer idleTicker.Stop()
			idleCh = idleTicker.C
		}

		for {
			select {
			case <-loopDone:
				return
			case <-ctx.Done():
				requestStop("aborted", "remote body context cancelled")
				return
			case <-beatTicker.C:
				_ = beatOnce(context.WithoutCancel(ctx))
			case <-idleCh:
				tctx.mu.Lock()
				idle := time.Since(tctx.lastActivity)
				tctx.mu.Unlock()
				if idle >= opts.IdleShutdown {
					requestStop("idle_shutdown", fmt.Sprintf("remote body idle for %s", opts.IdleShutdown))
				}
			}
		}
	}()

	workErr := work(tctx)
	close(loopDone)
	wg.Wait()

	cleanupCtx := context.WithoutCancel(ctx)
	mu.Lock()
	ack := append([]string(nil), pendingAck...)
	pendingAck = nil
	mu.Unlock()
	if len(ack) > 0 {
		_, _ = opts.Lease.Heartbeat(cleanupCtx, ack)
	}

	tctx.mu.Lock()
	reason := tctx.stopReason
	detail := tctx.stopDetail
	tctx.mu.Unlock()
	if reason == "" {
		reason = "completed"
		detail = "remote body finished"
	}

	farewellPosted := false
	if opts.OnFarewell != nil {
		if err := opts.OnFarewell(cleanupCtx, reason, detail); err == nil {
			farewellPosted = true
		}
	}
	leaseReleased := opts.Lease.Release(cleanupCtx) == nil
	presenceLeft := opts.Presence.Leave(cleanupCtx) == nil

	mu.Lock()
	pb, lh := presenceBeats, leaseHeartbeats
	mu.Unlock()

	return RemoteBodyTetherResult{
		Reason:          reason,
		Detail:          detail,
		PresenceBeats:   pb,
		LeaseHeartbeats: lh,
		FarewellPosted:  farewellPosted,
		LeaseReleased:   leaseReleased,
		PresenceLeft:    presenceLeft,
	}, workErr
}
