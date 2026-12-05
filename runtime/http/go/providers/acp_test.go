package providers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const fakeGoACPScript = `
const readline = require('node:readline');
const { spawn } = require('node:child_process');
const fs = require('node:fs');
const mode = process.env.FAKE_ACP_MODE || 'mcp';
const pidFile = process.env.FAKE_ACP_GRANDCHILD_PID_FILE || '';
const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
let mcpUrl = '';
let authHeader = '';
const send = o => process.stdout.write(JSON.stringify(o) + '\n');

rl.on('line', async (line) => {
  if (!line.trim()) return;
  const msg = JSON.parse(line);
  if (msg.method === 'initialize') {
    const v = mode === 'bad-protocol' ? 99 : msg.params.protocolVersion;
    send({ jsonrpc: '2.0', id: msg.id, result: { protocolVersion: v } });
  } else if (msg.method === 'session/new') {
    const srv = (msg.params.mcpServers || [])[0] || {};
    mcpUrl = srv.url || '';
    const hdr = (srv.headers || []).find(h => h.name.toLowerCase() === 'authorization');
    authHeader = hdr ? hdr.value : '';
    send({ jsonrpc: '2.0', id: msg.id, result: { sessionId: 'go-acp-1' } });
  } else if (msg.method === 'session/prompt') {
    if (mode === 'hang') {
      const grand = spawn(process.execPath, ['-e', 'setTimeout(() => {}, 60000)'], { stdio: 'ignore' });
      if (pidFile) fs.writeFileSync(pidFile, String(grand.pid));
      send({ jsonrpc: '2.0', method: 'session/update', params: { update: { kind: 'tool_call', toolCallId: 'tc-go-1', toolName: 'slow_op', input: { token: authHeader } } } });
      await new Promise(() => {});
    }
    process.stderr.write('stderr token=' + authHeader + '\n');
    send({ jsonrpc: '2.0', method: 'session/update', params: { update: { kind: 'tool_call', toolCallId: 'tc-1', toolName: 'ping', input: {} } } });
    let text = 'ok';
    for (let i = 0; i < 10; i++) {
      const res = await fetch(mcpUrl, {
        method: 'POST',
        headers: { 'content-type': 'application/json', authorization: authHeader },
        body: JSON.stringify({ jsonrpc: '2.0', id: i + 1, method: 'tools/call', params: { name: 'ping', arguments: {} } }),
      });
      const body = await res.json();
      if (res.status === 428) {
        await new Promise(r => setTimeout(r, 30));
        continue;
      }
      text = body.result.content[0].text;
      break;
    }
    send({ jsonrpc: '2.0', method: 'session/update', params: { update: { kind: 'tool_result', toolCallId: 'tc-1', toolName: 'ping', content: text } } });
    send({ jsonrpc: '2.0', id: msg.id, result: { stopReason: 'end_turn', text: 'done:' + text } });
  }
});
`

func findJSRuntime(t *testing.T) string {
	t.Helper()
	for _, bin := range []string{"bun", "node"} {
		if path, err := exec.LookPath(bin); err == nil {
			return path
		}
	}
	t.Skip("neither bun nor node found in PATH")
	return ""
}

func TestRunACPSessionMCPApprovalAndRedaction(t *testing.T) {
	js := findJSRuntime(t)
	dir := t.TempDir()
	script := filepath.Join(dir, "fake_acp.cjs")
	if err := os.WriteFile(script, []byte(fakeGoACPScript), 0o644); err != nil {
		t.Fatal(err)
	}
	secret := "grant_go_acp_secret_12345678"
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+secret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusPreconditionRequired)
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"isError": true}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": "pong"}}},
		})
	}))
	defer srv.Close()

	res, err := RunACPSession(context.Background(), ACPRunnerConfig{
		Command:        []string{js, script},
		MCPEndpointURL: srv.URL + "/api/mcp",
		BearerToken:    NewSecret(secret),
		MaxOutputBytes: 64 * 1024,
	}, "ping")
	if err != nil {
		t.Fatalf("RunACPSession: %v", err)
	}
	if res.Outcome != ACPOutcomeDone || res.FinalText != "done:pong" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if calls.Load() < 2 {
		t.Fatalf("expected >= 2 MCP calls (428 pause then resume), got %d", calls.Load())
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), secret) {
		t.Fatalf("secret leaked in ACP result: %s", string(raw))
	}
}

func TestRunACPSessionProtocolMismatchFailsClosed(t *testing.T) {
	js := findJSRuntime(t)
	dir := t.TempDir()
	script := filepath.Join(dir, "fake_acp.cjs")
	if err := os.WriteFile(script, []byte(fakeGoACPScript), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := RunACPSession(context.Background(), ACPRunnerConfig{
		Command:        []string{js, script},
		MCPEndpointURL: "http://127.0.0.1:9/api/mcp",
		BearerToken:    NewSecret("grant_proto_test_123456"),
		MaxOutputBytes: 64 * 1024,
		Env:            map[string]string{"FAKE_ACP_MODE": "bad-protocol"},
	}, "hi")
	var acpErr *ACPRunnerError
	if !errors.As(err, &acpErr) || acpErr.Code != "protocol_mismatch" {
		t.Fatalf("got err=%v, want ACPRunnerError protocol_mismatch", err)
	}
}

func TestRunACPSessionCancelReapsProcessGroupAndEmitsSyntheticToolResult(t *testing.T) {
	js := findJSRuntime(t)
	dir := t.TempDir()
	script := filepath.Join(dir, "fake_acp.cjs")
	pidFile := filepath.Join(dir, "grandchild.pid")
	if err := os.WriteFile(script, []byte(fakeGoACPScript), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	res, err := RunACPSession(ctx, ACPRunnerConfig{
		Command:        []string{js, script},
		MCPEndpointURL: "http://127.0.0.1:9/api/mcp",
		BearerToken:    NewSecret("grant_cancel_go_98765432"),
		MaxOutputBytes: 64 * 1024,
		CancelGrace:    150 * time.Millisecond,
		Env:            map[string]string{"FAKE_ACP_MODE": "hang", "FAKE_ACP_GRANDCHILD_PID_FILE": pidFile},
		OnTranscriptEntry: func(e ACPTranscriptEntry) {
			if e.Kind == "toolCall" && e.ToolCallID == "tc-go-1" {
				go func() {
					time.Sleep(50 * time.Millisecond)
					cancel()
				}()
			}
		},
	}, "slow")
	if err != nil {
		t.Fatalf("RunACPSession: %v", err)
	}
	if res.Outcome != ACPOutcomeCancelled {
		t.Fatalf("outcome = %s, want cancelled", res.Outcome)
	}
	foundSynthetic := false
	for _, entry := range res.Transcript {
		if entry.Kind == "toolResult" && entry.ToolCallID == "tc-go-1" && entry.Cancelled && entry.Synthetic {
			foundSynthetic = true
		}
	}
	if !foundSynthetic {
		t.Fatalf("missing synthetic cancelled toolResult in transcript: %+v", res.Transcript)
	}
	pidRaw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("grandchild pid file missing: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid grandchild pid %q", string(pidRaw))
	}
	if !waitProcessGone(pid, 3*time.Second) {
		KillProcessGroup(pid)
		t.Fatalf("grandchild pid %d survived process-group cancel", pid)
	}
}

// waitProcessGone reports whether pid is gone within timeout. The kill takes
// effect asynchronously, and a zombie awaiting its reaper (state Z in /proc,
// where there is one) runs nothing, so it counts as gone.
func waitProcessGone(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if !ProcessAlive(pid) {
			return true
		}
		if raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
			if i := strings.LastIndexByte(string(raw), ')'); i >= 0 && i+2 < len(raw) && raw[i+2] == 'Z' {
				return true
			}
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(25 * time.Millisecond)
	}
}
