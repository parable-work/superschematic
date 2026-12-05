package providers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ACP (Agent Client Protocol) JSON-RPC 2.0 stdio bridge runner (#930).
//
// Drives any ACP-compliant agent subprocess over stdio while wiring the
// generated API's POST /api/mcp endpoint and run grant bearer token,
// enforcing strict process-group containment, bounded stdout/stderr capture,
// credential redaction, and synthetic cancelled tool-result history repair.

// ACPProtocolVersion is the supported ACP wire protocol version (#930).
const ACPProtocolVersion = 1

// DefaultACPMaxOutputBytes is the default cap on captured stdout/stderr bytes.
const DefaultACPMaxOutputBytes = 1024 * 1024 // 1 MiB

// ACPRunnerConfig configures RunACPSession (#930).
type ACPRunnerConfig struct {
	Command             []string
	MCPEndpointURL      string
	BearerToken         SecretValue
	MaxOutputBytes      int64
	IdleShutdownSeconds int
	WallSeconds         int
	Cwd                 string
	Env                 map[string]string
	ProtocolVersion     int
	RedactSecrets       []string
	RedactPatterns      []*regexp.Regexp
	CancelGrace         time.Duration
	OnTranscriptEntry   func(ACPTranscriptEntry)
	OnNotification      func(method string, params map[string]any)
}

// ACPTranscriptEntry is a redacted transcript entry recorded from an ACP session (#930).
type ACPTranscriptEntry struct {
	Kind       string    `json:"kind"`
	Role       string    `json:"role,omitempty"`
	Content    string    `json:"content,omitempty"`
	ToolCallID string    `json:"toolCallId,omitempty"`
	ToolName   string    `json:"toolName,omitempty"`
	Input      any       `json:"input,omitempty"`
	Cancelled  bool      `json:"cancelled,omitempty"`
	Synthetic  bool      `json:"synthetic,omitempty"`
	At         time.Time `json:"at"`
}

// ACPSessionOutcome classifies how an ACP session ended (#930).
type ACPSessionOutcome string

const (
	ACPOutcomeDone         ACPSessionOutcome = "done"
	ACPOutcomeCancelled    ACPSessionOutcome = "cancelled"
	ACPOutcomeIdle         ACPSessionOutcome = "idle"
	ACPOutcomeTimeout      ACPSessionOutcome = "timeout"
	ACPOutcomeFailed       ACPSessionOutcome = "failed"
	ACPOutcomeOutputCapped ACPSessionOutcome = "output_capped"
)

// ACPSessionResult summarizes a completed or terminated ACP session (#930).
type ACPSessionResult struct {
	SessionID   string               `json:"sessionId"`
	Outcome     ACPSessionOutcome    `json:"outcome"`
	StopReason  string               `json:"stopReason,omitempty"`
	FinalText   string               `json:"finalText"`
	Transcript  []ACPTranscriptEntry `json:"transcript"`
	Stderr      string               `json:"stderr"`
	StdoutBytes int64                `json:"stdoutBytes"`
	StderrBytes int64                `json:"stderrBytes"`
	Truncated   bool                 `json:"truncated"`
	ExitCode    *int                 `json:"exitCode,omitempty"`
}

// ACPRunnerError reports a fail-closed containment, protocol, or config error.
type ACPRunnerError struct {
	Code    string
	Message string
}

func (e *ACPRunnerError) Error() string { return e.Message }

var defaultACPRedactPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._~+/=-]{8,}`),
	regexp.MustCompile(`\bgrant_[A-Za-z0-9_-]{8,}\b`),
}

func redactACPText(text string, secrets []string, patterns []*regexp.Regexp) string {
	out := text
	for _, s := range secrets {
		if s != "" {
			out = strings.ReplaceAll(out, s, "[redacted]")
		}
	}
	for _, p := range defaultACPRedactPatterns {
		out = p.ReplaceAllString(out, "[redacted]")
	}
	for _, p := range patterns {
		if p != nil {
			out = p.ReplaceAllString(out, "[redacted]")
		}
	}
	return out
}

func redactACPValue(v any, secrets []string, patterns []*regexp.Regexp) any {
	switch x := v.(type) {
	case string:
		return redactACPText(x, secrets, patterns)
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = redactACPValue(elem, secrets, patterns)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, elem := range x {
			out[k] = redactACPValue(elem, secrets, patterns)
		}
		return out
	default:
		return v
	}
}

type acpRPCMessage struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      *int           `json:"id,omitempty"`
	Method  string         `json:"method,omitempty"`
	Params  map[string]any `json:"params,omitempty"`
	Result  map[string]any `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// RunACPSession drives an ACP subprocess over JSON-RPC 2.0 stdio (#930).
func RunACPSession(ctx context.Context, cfg ACPRunnerConfig, prompt string) (ACPSessionResult, error) {
	if len(cfg.Command) == 0 || strings.TrimSpace(cfg.Command[0]) == "" {
		return ACPSessionResult{}, &ACPRunnerError{Code: "invalid_config", Message: "ACPRunnerConfig.Command must specify a program to run"}
	}
	if strings.TrimSpace(cfg.MCPEndpointURL) == "" {
		return ACPSessionResult{}, &ACPRunnerError{Code: "invalid_config", Message: "ACPRunnerConfig.MCPEndpointURL is required"}
	}
	if cfg.MaxOutputBytes <= 0 {
		return ACPSessionResult{}, &ACPRunnerError{Code: "invalid_config", Message: "ACPRunnerConfig.MaxOutputBytes must be positive"}
	}
	expectedProtocol := cfg.ProtocolVersion
	if expectedProtocol == 0 {
		expectedProtocol = ACPProtocolVersion
	}
	cancelGrace := cfg.CancelGrace
	if cancelGrace <= 0 {
		cancelGrace = 2 * time.Second
	}
	token := cfg.BearerToken.Reveal()
	secrets := make([]string, 0, len(cfg.RedactSecrets)+1)
	if token != "" {
		secrets = append(secrets, token)
	}
	for _, s := range cfg.RedactSecrets {
		if s != "" {
			secrets = append(secrets, s)
		}
	}

	cmd := exec.Command(cfg.Command[0], cfg.Command[1:]...)
	cmd.Dir = cfg.Cwd
	env := []string{"PATH=" + os.Getenv("PATH")}
	for k, v := range cfg.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	if err := ConfigureProcessGroup(cmd); err != nil {
		return ACPSessionResult{}, &ACPRunnerError{Code: "containment_failed", Message: fmt.Sprintf("process group containment setup failed: %v", err)}
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return ACPSessionResult{}, &ACPRunnerError{Code: "containment_failed", Message: err.Error()}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return ACPSessionResult{}, &ACPRunnerError{Code: "containment_failed", Message: err.Error()}
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return ACPSessionResult{}, &ACPRunnerError{Code: "containment_failed", Message: err.Error()}
	}
	if err := cmd.Start(); err != nil {
		return ACPSessionResult{}, &ACPRunnerError{Code: "containment_failed", Message: fmt.Sprintf("failed to start ACP subprocess: %v", err)}
	}
	if cmd.Process == nil || cmd.Process.Pid <= 0 {
		return ACPSessionResult{}, &ACPRunnerError{Code: "containment_failed", Message: "ACP subprocess has no valid PID"}
	}
	pgid := cmd.Process.Pid

	var (
		mu              sync.Mutex
		stdinMu         sync.Mutex
		nextID          int
		sessionID       string
		pending         = map[int]chan acpRPCMessage{}
		transcript      []ACPTranscriptEntry
		inFlightTools   = map[string]string{}
		assistantChunks []string
		stdoutBytes     int64
		stderrBytes     int64
		stdoutExceeded  bool
		stderrExceeded  bool
		stopOutcome     ACPSessionOutcome
		stopReasonText  string
		cancelSent      bool
		exitCode        *int
	)

	doneCh := make(chan struct{})
	activityCh := make(chan struct{}, 16)
	signalActivity := func() {
		select {
		case activityCh <- struct{}{}:
		default:
		}
	}

	pushEntry := func(entry ACPTranscriptEntry) {
		entry.Content = redactACPText(entry.Content, secrets, cfg.RedactPatterns)
		if entry.Input != nil {
			entry.Input = redactACPValue(entry.Input, secrets, cfg.RedactPatterns)
		}
		if entry.At.IsZero() {
			entry.At = time.Now().UTC()
		}
		mu.Lock()
		transcript = append(transcript, entry)
		mu.Unlock()
		if cfg.OnTranscriptEntry != nil {
			cfg.OnTranscriptEntry(entry)
		}
	}

	writeMsg := func(msg map[string]any) error {
		raw, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		raw = append(raw, '\n')
		stdinMu.Lock()
		defer stdinMu.Unlock()
		_, err = stdin.Write(raw)
		return err
	}

	triggerStop := func(outcome ACPSessionOutcome, reason string) {
		mu.Lock()
		if stopOutcome != "" {
			mu.Unlock()
			return
		}
		stopOutcome = outcome
		stopReasonText = reason
		sid := sessionID
		sendCancel := sid != "" && !cancelSent && outcome != ACPOutcomeOutputCapped
		if sendCancel {
			cancelSent = true
		}
		for id, ch := range pending {
			close(ch)
			delete(pending, id)
		}
		mu.Unlock()
		if sendCancel {
			_ = writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/cancel",
				"params":  map[string]any{"sessionId": sid, "reason": reason},
			})
		}
		if outcome == ACPOutcomeOutputCapped {
			KillProcessGroup(pgid)
		} else {
			go func() {
				select {
				case <-doneCh:
				case <-time.After(cancelGrace):
					KillProcessGroup(pgid)
				}
			}()
		}
	}

	// Capture stderr bounded to MaxOutputBytes+1 to detect overflow without unbounded memory.
	stderrDone := make(chan string, 1)
	go func() {
		limited := io.LimitReader(stderr, cfg.MaxOutputBytes+1)
		data, _ := io.ReadAll(limited)
		mu.Lock()
		stderrBytes = int64(len(data))
		exceeded := int64(len(data)) > cfg.MaxOutputBytes
		if exceeded {
			stderrExceeded = true
		}
		mu.Unlock()
		if exceeded {
			triggerStop(ACPOutcomeOutputCapped, "ACP subprocess stderr exceeded maxOutputBytes")
			stderrDone <- "[stderr truncated: exceeded maxOutputBytes]"
			return
		}
		stderrDone <- redactACPText(string(data), secrets, cfg.RedactPatterns)
	}()

	// Read stdout line-by-line with strict byte cap.
	stdoutDone := make(chan struct{})
	go func() {
		defer close(stdoutDone)
		reader := bufio.NewReaderSize(stdout, 64*1024)
		for {
			line, readErr := reader.ReadBytes('\n')
			if len(line) > 0 {
				mu.Lock()
				stdoutBytes += int64(len(line))
				over := stdoutBytes > cfg.MaxOutputBytes
				if over {
					stdoutExceeded = true
				}
				mu.Unlock()
				if over {
					triggerStop(ACPOutcomeOutputCapped, "ACP subprocess stdout exceeded maxOutputBytes")
					return
				}
				trimmed := bytes.TrimSpace(line)
				if len(trimmed) > 0 {
					var msg acpRPCMessage
					if json.Unmarshal(trimmed, &msg) == nil {
						signalActivity()
						if msg.ID != nil {
							mu.Lock()
							ch, ok := pending[*msg.ID]
							if ok {
								delete(pending, *msg.ID)
							}
							mu.Unlock()
							if ok {
								ch <- msg
							}
						} else if msg.Method != "" {
							params := msg.Params
							if params == nil {
								params = map[string]any{}
							}
							if cfg.OnNotification != nil {
								if rmap, ok := redactACPValue(params, secrets, cfg.RedactPatterns).(map[string]any); ok {
									cfg.OnNotification(msg.Method, rmap)
								}
							}
							now := time.Now().UTC()
							switch msg.Method {
							case "session/update":
								upd, _ := params["update"].(map[string]any)
								if upd == nil {
									upd = params
								}
								kind := strField(upd, "kind", "type")
								switch kind {
								case "tool_call", "toolCall":
									callID := strField(upd, "toolCallId", "id")
									if callID == "" {
										callID = fmt.Sprintf("call-%d", len(transcript)+1)
									}
									name := strField(upd, "toolName", "name")
									if name == "" {
										name = "tool"
									}
									mu.Lock()
									inFlightTools[callID] = name
									mu.Unlock()
									inVal := upd["input"]
									if inVal == nil {
										inVal = upd["arguments"]
									}
									pushEntry(ACPTranscriptEntry{
										Kind: "toolCall", Role: "assistant", ToolCallID: callID, ToolName: name, Input: inVal, At: now,
									})
								case "tool_result", "toolResult":
									callID := strField(upd, "toolCallId", "id")
									mu.Lock()
									fallbackName := inFlightTools[callID]
									delete(inFlightTools, callID)
									mu.Unlock()
									name := strField(upd, "toolName", "name")
									if name == "" {
										name = fallbackName
									}
									pushEntry(ACPTranscriptEntry{
										Kind: "toolResult", Role: "tool", ToolCallID: callID, ToolName: name, Content: stringifyField(upd, "content", "result"), At: now,
									})
								case "agent_message_chunk", "assistant":
									text := strField(upd, "text", "content")
									if text != "" {
										mu.Lock()
										assistantChunks = append(assistantChunks, redactACPText(text, secrets, cfg.RedactPatterns))
										mu.Unlock()
										pushEntry(ACPTranscriptEntry{Kind: "assistant", Role: "assistant", Content: text, At: now})
									}
								default:
									text := strField(upd, "message", "text")
									if text == "" {
										raw, _ := json.Marshal(upd)
										text = string(raw)
									}
									pushEntry(ACPTranscriptEntry{Kind: "progress", Content: text, At: now})
								}
							case "tool/call":
								callID := strField(params, "toolCallId", "id")
								name := strField(params, "name", "toolName")
								if name == "" {
									name = "tool"
								}
								mu.Lock()
								inFlightTools[callID] = name
								mu.Unlock()
								inVal := params["arguments"]
								if inVal == nil {
									inVal = params["input"]
								}
								pushEntry(ACPTranscriptEntry{Kind: "toolCall", Role: "assistant", ToolCallID: callID, ToolName: name, Input: inVal, At: now})
							case "tool/result":
								callID := strField(params, "toolCallId", "id")
								mu.Lock()
								fallbackName := inFlightTools[callID]
								delete(inFlightTools, callID)
								mu.Unlock()
								name := strField(params, "name", "toolName")
								if name == "" {
									name = fallbackName
								}
								pushEntry(ACPTranscriptEntry{Kind: "toolResult", Role: "tool", ToolCallID: callID, ToolName: name, Content: stringifyField(params, "content", "result"), At: now})
							}
						}
					}
				}
			}
			if readErr != nil {
				return
			}
		}
	}()

	// Waiter goroutine reaps the child and closes doneCh.
	go func() {
		waitErr := cmd.Wait()
		if cmd.ProcessState != nil {
			code := cmd.ProcessState.ExitCode()
			mu.Lock()
			exitCode = &code
			mu.Unlock()
		}
		_ = waitErr
		mu.Lock()
		for id, ch := range pending {
			close(ch)
			delete(pending, id)
		}
		mu.Unlock()
		close(doneCh)
	}()

	// Monitor context cancellation, wall timeout, and idle shutdown timer.
	monitorDone := make(chan struct{})
	go func() {
		var wallCh <-chan time.Time
		if cfg.WallSeconds > 0 {
			t := time.NewTimer(time.Duration(cfg.WallSeconds) * time.Second)
			defer t.Stop()
			wallCh = t.C
		}
		var idleTimer *time.Timer
		var idleCh <-chan time.Time
		if cfg.IdleShutdownSeconds > 0 {
			idleTimer = time.NewTimer(time.Duration(cfg.IdleShutdownSeconds) * time.Second)
			defer idleTimer.Stop()
			idleCh = idleTimer.C
		}
		for {
			select {
			case <-monitorDone:
				return
			case <-doneCh:
				return
			case <-ctx.Done():
				triggerStop(ACPOutcomeCancelled, "ACP session cancelled by context")
				return
			case <-wallCh:
				triggerStop(ACPOutcomeTimeout, fmt.Sprintf("ACP session exceeded wallSeconds (%ds)", cfg.WallSeconds))
				return
			case <-idleCh:
				triggerStop(ACPOutcomeIdle, fmt.Sprintf("ACP session idle for %ds", cfg.IdleShutdownSeconds))
				return
			case <-activityCh:
				if idleTimer != nil {
					if !idleTimer.Stop() {
						select {
						case <-idleTimer.C:
						default:
						}
					}
					idleTimer.Reset(time.Duration(cfg.IdleShutdownSeconds) * time.Second)
				}
			}
		}
	}()

	sendRequest := func(method string, params map[string]any) (acpRPCMessage, error) {
		mu.Lock()
		if stopOutcome != "" {
			reason := stopReasonText
			mu.Unlock()
			return acpRPCMessage{}, errors.New(reason)
		}
		nextID++
		id := nextID
		ch := make(chan acpRPCMessage, 1)
		pending[id] = ch
		mu.Unlock()

		if err := writeMsg(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
			mu.Lock()
			delete(pending, id)
			mu.Unlock()
			return acpRPCMessage{}, err
		}
		res, ok := <-ch
		if !ok {
			mu.Lock()
			reason := stopReasonText
			mu.Unlock()
			if reason == "" {
				reason = fmt.Sprintf("ACP subprocess exited before responding to %s", method)
			}
			return acpRPCMessage{}, errors.New(reason)
		}
		return res, nil
	}

	var (
		outcome   = ACPOutcomeDone
		stopRsn   string
		finalText string
		hardErr   error
	)

	// 1. Handshake with explicit protocol version (fail closed).
	initRes, err := sendRequest("initialize", map[string]any{
		"protocolVersion": expectedProtocol,
		"clientInfo":      map[string]any{"name": "superschematic-acp", "version": "1"},
		"clientCapabilities": map[string]any{
			"fs":       false,
			"terminal": false,
		},
	})
	if err != nil {
		mu.Lock()
		so := stopOutcome
		mu.Unlock()
		if so != "" {
			outcome = so
		} else {
			outcome = ACPOutcomeFailed
			pushEntry(ACPTranscriptEntry{Kind: "error", Content: err.Error()})
		}
	} else if initRes.Error != nil {
		hardErr = &ACPRunnerError{Code: "rpc_error", Message: "ACP initialize failed: " + redactACPText(initRes.Error.Message, secrets, cfg.RedactPatterns)}
	} else {
		gotProto, ok := intFromAny(initRes.Result["protocolVersion"])
		if !ok || gotProto != expectedProtocol {
			hardErr = &ACPRunnerError{
				Code:    "protocol_mismatch",
				Message: fmt.Sprintf("ACP protocolVersion mismatch: client requested %d, agent returned %v", expectedProtocol, initRes.Result["protocolVersion"]),
			}
		}
	}

	// 2. Open session passing POST /api/mcp and bearer token.
	if hardErr == nil && outcome == ACPOutcomeDone {
		cwd := cfg.Cwd
		if cwd == "" {
			cwd, _ = os.Getwd()
		}
		sessRes, err := sendRequest("session/new", map[string]any{
			"cwd": cwd,
			"mcpServers": []map[string]any{
				{
					"name": "superschematic",
					"type": "http",
					"url":  cfg.MCPEndpointURL,
					"headers": []map[string]any{
						{"name": "Authorization", "value": "Bearer " + token},
					},
				},
			},
		})
		if err != nil {
			mu.Lock()
			so := stopOutcome
			mu.Unlock()
			if so != "" {
				outcome = so
			} else {
				outcome = ACPOutcomeFailed
				pushEntry(ACPTranscriptEntry{Kind: "error", Content: err.Error()})
			}
		} else if sessRes.Error != nil || strField(sessRes.Result, "sessionId") == "" {
			msg := "missing sessionId"
			if sessRes.Error != nil && sessRes.Error.Message != "" {
				msg = sessRes.Error.Message
			}
			hardErr = &ACPRunnerError{Code: "rpc_error", Message: "ACP session/new failed: " + redactACPText(msg, secrets, cfg.RedactPatterns)}
		} else {
			mu.Lock()
			sessionID = strField(sessRes.Result, "sessionId")
			mu.Unlock()
		}
	}

	// 3. Send prompt turn.
	if hardErr == nil && outcome == ACPOutcomeDone {
		pushEntry(ACPTranscriptEntry{Kind: "prompt", Role: "user", Content: prompt})
		mu.Lock()
		sid := sessionID
		mu.Unlock()
		promptRes, err := sendRequest("session/prompt", map[string]any{
			"sessionId": sid,
			"prompt":    []map[string]any{{"type": "text", "text": prompt}},
		})
		if err != nil {
			mu.Lock()
			so := stopOutcome
			mu.Unlock()
			if so != "" {
				outcome = so
			} else {
				outcome = ACPOutcomeFailed
			}
			kind := "error"
			if outcome == ACPOutcomeCancelled || outcome == ACPOutcomeIdle || outcome == ACPOutcomeTimeout {
				kind = "cancelled"
			}
			pushEntry(ACPTranscriptEntry{Kind: kind, Content: err.Error()})
		} else if promptRes.Error != nil {
			mu.Lock()
			so := stopOutcome
			mu.Unlock()
			if so != "" {
				outcome = so
			} else {
				outcome = ACPOutcomeFailed
			}
			pushEntry(ACPTranscriptEntry{Kind: "error", Content: promptRes.Error.Message})
		} else {
			stopRsn = strField(promptRes.Result, "stopReason")
			if stopRsn == "" {
				stopRsn = "end_turn"
			}
			if txt := strField(promptRes.Result, "text"); txt != "" {
				finalText = redactACPText(txt, secrets, cfg.RedactPatterns)
				mu.Lock()
				hasChunks := len(assistantChunks) > 0
				mu.Unlock()
				if !hasChunks {
					pushEntry(ACPTranscriptEntry{Kind: "assistant", Role: "assistant", Content: txt})
				}
			}
			mu.Lock()
			so := stopOutcome
			mu.Unlock()
			if so != "" {
				outcome = so
			} else if stopRsn == "cancelled" {
				outcome = ACPOutcomeCancelled
			}
		}
	}

	close(monitorDone)
	_ = stdin.Close()
	// Always kill the process group on exit so zero child/grandchild processes survive.
	select {
	case <-doneCh:
	case <-time.After(min(cancelGrace, 300*time.Millisecond)):
		KillProcessGroup(pgid)
		<-doneCh
	}
	KillProcessGroup(pgid)
	<-stdoutDone
	stderrText := <-stderrDone

	if hardErr != nil {
		return ACPSessionResult{}, hardErr
	}

	// Emit synthetic cancelled tool-result frames for any tool calls still in-flight (#930).
	mu.Lock()
	remaining := make(map[string]string, len(inFlightTools))
	for k, v := range inFlightTools {
		remaining[k] = v
	}
	reason := stopReasonText
	mu.Unlock()
	if len(remaining) > 0 {
		if reason == "" {
			reason = fmt.Sprintf("session ended (%s)", outcome)
		}
		for callID, toolName := range remaining {
			pushEntry(ACPTranscriptEntry{
				Kind:       "toolResult",
				Role:       "tool",
				ToolCallID: callID,
				ToolName:   toolName,
				Cancelled:  true,
				Synthetic:  true,
				Content:    "Tool call cancelled: " + reason,
			})
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if stderrExceeded || stdoutExceeded {
		outcome = ACPOutcomeOutputCapped
	}
	if finalText == "" {
		finalText = strings.Join(assistantChunks, "")
	}
	return ACPSessionResult{
		SessionID:   sessionID,
		Outcome:     outcome,
		StopReason:  stopRsn,
		FinalText:   finalText,
		Transcript:  transcript,
		Stderr:      stderrText,
		StdoutBytes: stdoutBytes,
		StderrBytes: stderrBytes,
		Truncated:   stdoutExceeded || stderrExceeded,
		ExitCode:    exitCode,
	}, nil
}

func strField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

func stringifyField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		if s, ok := v.(string); ok {
			return s
		}
		raw, _ := json.Marshal(v)
		return string(raw)
	}
	return ""
}

func intFromAny(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if float64(int(n)) == n {
			return int(n), true
		}
	}
	return 0, false
}
