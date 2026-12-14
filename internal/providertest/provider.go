// Package providertest implements the black-box SandboxProvider and
// RemoteAgentLauncher conformance test suite (#930), run via
// `superschematic provider test sandbox`.
package providertest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"time"

	"github.com/parable-work/superschematic/procexec"
)

// ProtocolVersion is the current SandboxProvider / RemoteAgentLauncher wire
// protocol version tested by the conformance suite (#930).
const ProtocolVersion = 1

// StartRequest starts a sandbox instance.
type StartRequest struct {
	ProtocolVersion int               `json:"protocolVersion"`
	RunID           string            `json:"runId"`
	Command         []string          `json:"command"`
	Env             map[string]string `json:"env,omitempty"`
	Secrets         map[string]string `json:"secrets,omitempty"`
	WallSeconds     int               `json:"wallSeconds,omitempty"`
	MaxOutputBytes  int64             `json:"maxOutputBytes,omitempty"`
}

// StartResponse is returned by Target.Start.
type StartResponse struct {
	ID        string    `json:"id"`
	StartedAt time.Time `json:"startedAt"`
}

// StatusResponse is returned by Target.Status.
type StatusResponse struct {
	ID          string `json:"id"`
	State       string `json:"state"` // starting | running | succeeded | failed | cancelled
	ExitCode    *int   `json:"exitCode,omitempty"`
	Detail      string `json:"detail,omitempty"`
	StdoutBytes int64  `json:"stdoutBytes,omitempty"`
	StderrBytes int64  `json:"stderrBytes,omitempty"`
	Truncated   bool   `json:"truncated,omitempty"`
}

// CostResponse is returned by Target.Cost.
type CostResponse struct {
	ID          string  `json:"id"`
	WallSeconds float64 `json:"wallSeconds"`
	CPUSeconds  float64 `json:"cpuSeconds"`
}

// LaunchRequest performs a one-way remote agent launch handoff.
type LaunchRequest struct {
	ProtocolVersion     int               `json:"protocolVersion"`
	AgentID             string            `json:"agentId"`
	RunID               string            `json:"runId"`
	AttemptID           string            `json:"attemptId,omitempty"`
	Command             []string          `json:"command"`
	Env                 map[string]string `json:"env,omitempty"`
	Secrets             map[string]string `json:"secrets,omitempty"`
	IdleShutdownSeconds int               `json:"idleShutdownSeconds,omitempty"`
	MaxLifetimeSeconds  int               `json:"maxLifetimeSeconds"`
	SingleInstance      bool              `json:"singleInstance"`
	MaxOutputBytes      int64             `json:"maxOutputBytes,omitempty"`
}

// LaunchResponse is returned by Target.Launch.
type LaunchResponse struct {
	AttemptID string `json:"attemptId"`
	Converged bool   `json:"converged"`
}

// Target is the black-box provider interface exercised by the conformance suite.
type Target interface {
	ProtocolVersion() int
	Start(ctx context.Context, req StartRequest) (StartResponse, error)
	Status(ctx context.Context, id string) (StatusResponse, error)
	Cancel(ctx context.Context, id string) error
	Cost(ctx context.Context, id string) (CostResponse, error)
	Launch(ctx context.Context, req LaunchRequest) (LaunchResponse, error)
	// Logs returns provider diagnostic logs/stderr captured so far for secret-leak auditing.
	Logs() string
	Close() error
}

// ExecProvider drives an external SandboxProvider / RemoteAgentLauncher
// executable over newline-delimited JSON-RPC 2.0 on stdio (#930).
type ExecProvider struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	stdout   *bufio.Reader
	stderrMu sync.Mutex
	stderr   bytes.Buffer
	rpcMu    sync.Mutex
	nextID   int
	closed   bool
}

// OpenExecProvider launches path as a black-box conformance provider subprocess.
func OpenExecProvider(path string, args ...string) (*ExecProvider, error) {
	cmd := exec.Command(path, args...)
	procexec.SetGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start provider %q: %w", path, err)
	}
	ep := &ExecProvider{
		cmd:    cmd,
		stdin:  stdin,
		stdout: bufio.NewReaderSize(stdout, 1024*1024),
	}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, rerr := stderr.Read(buf)
			if n > 0 {
				ep.stderrMu.Lock()
				if ep.stderr.Len() < 1024*1024 {
					ep.stderr.Write(buf[:n])
				}
				ep.stderrMu.Unlock()
			}
			if rerr != nil {
				return
			}
		}
	}()
	return ep, nil
}

func (e *ExecProvider) ProtocolVersion() int { return ProtocolVersion }

func (e *ExecProvider) call(ctx context.Context, method string, params any, out any) error {
	e.rpcMu.Lock()
	defer e.rpcMu.Unlock()
	if e.closed {
		return errors.New("provider closed")
	}
	e.nextID++
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      e.nextID,
		"method":  method,
		"params":  params,
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if _, err := e.stdin.Write(raw); err != nil {
		return fmt.Errorf("provider write %s: %w", method, err)
	}
	lineCh := make(chan struct {
		line []byte
		err  error
	}, 1)
	go func() {
		line, rerr := e.stdout.ReadBytes('\n')
		lineCh <- struct {
			line []byte
			err  error
		}{line, rerr}
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case res := <-lineCh:
		if res.err != nil {
			return fmt.Errorf("provider read %s: %w", method, res.err)
		}
		var env struct {
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(res.line), &env); err != nil {
			return fmt.Errorf("provider decode %s: %w", method, err)
		}
		if env.Error != nil {
			return errors.New(env.Error.Message)
		}
		if out != nil && len(env.Result) > 0 {
			if err := json.Unmarshal(env.Result, out); err != nil {
				return fmt.Errorf("provider decode %s result: %w", method, err)
			}
		}
		return nil
	}
}

func (e *ExecProvider) Start(ctx context.Context, req StartRequest) (StartResponse, error) {
	var out StartResponse
	err := e.call(ctx, "start", req, &out)
	return out, err
}

func (e *ExecProvider) Status(ctx context.Context, id string) (StatusResponse, error) {
	var out StatusResponse
	err := e.call(ctx, "status", map[string]string{"id": id}, &out)
	return out, err
}

func (e *ExecProvider) Cancel(ctx context.Context, id string) error {
	return e.call(ctx, "cancel", map[string]string{"id": id}, nil)
}

func (e *ExecProvider) Cost(ctx context.Context, id string) (CostResponse, error) {
	var out CostResponse
	err := e.call(ctx, "cost", map[string]string{"id": id}, &out)
	return out, err
}

func (e *ExecProvider) Launch(ctx context.Context, req LaunchRequest) (LaunchResponse, error) {
	var out LaunchResponse
	err := e.call(ctx, "launch", req, &out)
	return out, err
}

func (e *ExecProvider) Logs() string {
	e.stderrMu.Lock()
	defer e.stderrMu.Unlock()
	return e.stderr.String()
}

func (e *ExecProvider) Close() error {
	e.rpcMu.Lock()
	e.closed = true
	e.rpcMu.Unlock()
	_ = e.stdin.Close()
	if e.cmd.Process != nil {
		_ = procexec.KillGroup(e.cmd.Process.Pid)
	}
	_ = e.cmd.Wait()
	return nil
}

// ServeStdio serves a Target over JSON-RPC 2.0 newline-delimited stdio,
// enabling any Go provider binary to expose the black-box conformance protocol.
func ServeStdio(target Target, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var outMu sync.Mutex
	writeResp := func(id any, result any, err error) {
		resp := map[string]any{"jsonrpc": "2.0", "id": id}
		if err != nil {
			resp["error"] = map[string]any{"code": -32000, "message": err.Error()}
		} else {
			resp["result"] = result
		}
		raw, _ := json.Marshal(resp)
		raw = append(raw, '\n')
		outMu.Lock()
		_, _ = out.Write(raw)
		outMu.Unlock()
	}
	var wg sync.WaitGroup
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req struct {
			ID     any             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(line, &req); err != nil {
			writeResp(nil, nil, err)
			continue
		}
		wg.Add(1)
		go func(id any, method string, params json.RawMessage) {
			defer wg.Done()
			ctx := context.Background()
			switch method {
			case "start":
				var p StartRequest
				if err := json.Unmarshal(params, &p); err != nil {
					writeResp(id, nil, err)
					return
				}
				res, err := target.Start(ctx, p)
				writeResp(id, res, err)
			case "status":
				var p struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal(params, &p); err != nil {
					writeResp(id, nil, err)
					return
				}
				res, err := target.Status(ctx, p.ID)
				writeResp(id, res, err)
			case "cancel":
				var p struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal(params, &p); err != nil {
					writeResp(id, nil, err)
					return
				}
				err := target.Cancel(ctx, p.ID)
				writeResp(id, map[string]bool{"ok": true}, err)
			case "cost":
				var p struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal(params, &p); err != nil {
					writeResp(id, nil, err)
					return
				}
				res, err := target.Cost(ctx, p.ID)
				writeResp(id, res, err)
			case "launch":
				var p LaunchRequest
				if err := json.Unmarshal(params, &p); err != nil {
					writeResp(id, nil, err)
					return
				}
				res, err := target.Launch(ctx, p)
				writeResp(id, res, err)
			default:
				writeResp(id, nil, fmt.Errorf("unknown method %q", method))
			}
		}(req.ID, req.Method, req.Params)
	}
	wg.Wait()
	return scanner.Err()
}
