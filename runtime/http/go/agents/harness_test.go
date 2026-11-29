package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

func TestMatchesToolPatternAndAllowlist(t *testing.T) {
	if !MatchesToolPattern("tasks.*", "tasks.update") {
		t.Fatal("tasks.* should match tasks.update")
	}
	if MatchesToolPattern("tasks.*", "calendar.create") {
		t.Fatal("tasks.* should not match calendar.create")
	}
	if !MatchesToolPattern("*_read", "ledger_read") {
		t.Fatal("*_read should match ledger_read")
	}
	allow := []string{"tasks.*", "calendar.list", "!tasks.delete"}
	if !IsToolAllowed(allow, "tasks.update") {
		t.Fatal("tasks.update should be allowed")
	}
	if IsToolAllowed(allow, "tasks.delete") {
		t.Fatal("tasks.delete should be denied by !exclusion")
	}
	if !IsToolAllowed(allow, "calendar.list") {
		t.Fatal("calendar.list should be allowed")
	}
	if IsToolAllowed(allow, "billing.pay") {
		t.Fatal("billing.pay should not be allowed")
	}
	// Exclusion-only allowlist admits everything except excluded patterns.
	if !IsToolAllowed([]string{"!bash"}, "read") || IsToolAllowed([]string{"!bash"}, "bash") {
		t.Fatal("exclusion-only allowlist failed")
	}
}

func TestSandboxPresetsAndProfiles(t *testing.T) {
	lite, ok := providers.SandboxSizePreset(providers.SandboxSizeLite)
	if !ok || lite.MemoryMB != 512 {
		t.Fatalf("lite preset = %+v, ok=%v", lite, ok)
	}
	std1, ok := providers.SandboxSizePreset(providers.SandboxSizeStandard1)
	if !ok || std1.MemoryMB != 4096 {
		t.Fatalf("standard-1 preset = %+v, ok=%v", std1, ok)
	}
	if !providers.DefaultInternetForProfile(providers.ProfileBrowser) || providers.DefaultInternetForProfile(providers.ProfileAppOnly) {
		t.Fatal("unexpected DefaultInternetForProfile behavior")
	}
	if !providers.ProfileAllowsBash(providers.ProfileCodeDev) || providers.ProfileAllowsBash(providers.ProfileBrowser) {
		t.Fatal("unexpected ProfileAllowsBash behavior")
	}
}

func TestValidateActionSpecRejectsRawHTMLAndScripts(t *testing.T) {
	valid := ActionSpec{
		Context: ActionContext{
			Title:  "Confirm 2 Movie Tickets",
			Reason: "Approve $38.50 charge and provide a one-shot payment card.",
			Target: &rowrefs.RowRef{Table: "Task", Key: "task-1"},
		},
		Blocks: []ActionBlock{
			{ID: "preview", Type: "record_preview", Table: "Task", Key: "task-1", Fields: []string{"title"}},
			{ID: "seats", Type: "select", Label: "Row", Options: []ActionOption{{Value: "F", Label: "Row F"}}},
			{ID: "card", Type: "sealed", Label: "Card", Kind: "card", Site: "https://tickets.example", Selector: "#cc", Required: true},
		},
	}
	if err := ValidateActionSpec(valid); err != nil {
		t.Fatalf("valid spec rejected: %v", err)
	}

	badCases := []ActionSpec{
		{
			Context: ActionContext{Reason: "Click <script>alert(1)</script>"},
			Blocks:  []ActionBlock{{ID: "ok", Type: "boolean", Label: "OK"}},
		},
		{
			Context: ActionContext{Reason: "Normal"},
			Blocks:  []ActionBlock{{ID: "bad", Type: "html", Label: "Raw HTML"}},
		},
		{
			Context: ActionContext{Reason: "Normal"},
			Blocks:  []ActionBlock{{ID: "ok", Type: "text", Label: "Hello onclick=evil()"}},
		},
		{
			Context: ActionContext{Reason: "Normal"},
			Blocks: []ActionBlock{
				{ID: "dup", Type: "boolean", Label: "One"},
				{ID: "dup", Type: "boolean", Label: "Two"},
			},
		},
		{
			Context: ActionContext{Reason: "Normal"},
			Blocks:  []ActionBlock{{ID: "card", Type: "sealed", Kind: "raw_dump", Site: "https://ok.example"}},
		},
	}
	for i, tc := range badCases {
		if err := ValidateActionSpec(tc); err == nil {
			t.Errorf("bad case %d unexpectedly passed ValidateActionSpec", i)
		}
	}
}

type mockInjectionRunner struct {
	filledSelector, filledValue string
	headerName, headerValue     string
}

func (m *mockInjectionRunner) Fill(_ context.Context, selector, value string) error {
	m.filledSelector, m.filledValue = selector, value
	return nil
}

func (m *mockInjectionRunner) SetHeader(_ context.Context, name, value string) error {
	m.headerName, m.headerValue = name, value
	return nil
}

func TestEphemeralSecretStoreAESGCMOneShotAndPinning(t *testing.T) {
	key, err := ParseAES256Key("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("ParseAES256Key: %v", err)
	}
	store, err := NewMemoryEphemeralSecretStore(key)
	if err != nil {
		t.Fatalf("NewMemoryEphemeralSecretStore: %v", err)
	}
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	cardSecret := "4242-4242-4242-9999"
	info, err := store.Seal(context.Background(), SealSecretInput{
		RunID:     "run-1",
		ActionID:  "act-1",
		BlockID:   "card",
		Kind:      "card",
		Value:     cardSecret,
		Site:      "https://tickets.example",
		Selector:  "#cc-num",
		ExpiresAt: now.Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if !strings.HasPrefix(info.Ref, EphemeralCredentialPrefix) {
		t.Fatalf("unexpected ref %q", info.Ref)
	}
	// Ciphertext must never contain plaintext card digits.
	env := store.entries[info.Ref]
	if bytes.Contains(env.ciphertext, []byte(cardSecret)) {
		t.Fatal("ciphertext contains plaintext secret")
	}
	active, _ := store.HasActiveForRun(context.Background(), "run-1", now)
	if !active {
		t.Fatal("expected run-1 to have active ephemeral secret")
	}
	// Wrong site must be refused without consuming the secret.
	if _, err := store.Consume(context.Background(), info.Ref, "run-1", providers.FillTarget("https://evil.example", "#cc-num"), now); err == nil {
		t.Fatal("wrong site should be refused")
	}
	// Wrong run must be refused.
	if _, err := store.Consume(context.Background(), info.Ref, "run-other", providers.FillTarget("https://tickets.example", "#cc-num"), now); err == nil {
		t.Fatal("wrong run should be refused")
	}
	// Correct site + selector + run succeeds via sealed UseCredential.
	runner := &mockInjectionRunner{}
	provider := runEphemeralCredentialProvider{store: store, runID: "run-1", now: func() time.Time { return now }}
	use, err := providers.UseCredential(context.Background(), providers.UseCredentialInput{
		Provider:     provider,
		ProviderName: "ephemeral-broker",
		Ref:          info.Ref,
		Target:       providers.FillTarget("https://tickets.example", "#cc-num"),
		Runner:       runner,
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("UseCredential: %v", err)
	}
	if runner.filledSelector != "#cc-num" || runner.filledValue != cardSecret {
		t.Fatalf("unexpected fill: %q = %q", runner.filledSelector, runner.filledValue)
	}
	if use.Ref != info.Ref {
		t.Fatalf("unexpected CredentialUse: %+v", use)
	}
	// One-shot guarantee: immediately gone, HasActiveForRun == false, second Consume fails.
	active, _ = store.HasActiveForRun(context.Background(), "run-1", now)
	if active {
		t.Fatal("expected secret to be wiped after one-shot consumption")
	}
	if _, err := store.Consume(context.Background(), info.Ref, "run-1", providers.FillTarget("https://tickets.example", "#cc-num"), now); err == nil {
		t.Fatal("second Consume should fail after one-shot wipe")
	}
}

func TestActionRoutesGroupChatAuthRBACSealedCardAnd410Gone(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	secrets, err := NewMemoryEphemeralSecretStore(nil)
	if err != nil {
		t.Fatal(err)
	}
	store := NewMemoryActionStore()
	a := &Agents{
		actionStore:   store,
		actionSecrets: secrets,
		opts: Options{
			Now: func() time.Time { return now },
			Actions: &ActionOptions{
				Store:   store,
				Secrets: secrets,
				BaseURL: "https://app.example.com",
				VisibleTarget: func(_ context.Context, p orchestration.Principal, target rowrefs.RowRef) (bool, error) {
					return p.Subject != "outsider" && target.Key == "task-tickets", nil
				},
			},
		},
	}

	run := orchestration.Row{
		"id":        "run-tickets",
		"agent":     "def-buyer",
		"agentName": "ticket-buyer",
		"targets":   []any{map[string]any{"table": "Task", "key": "task-tickets"}},
	}
	rec, link, err := a.RequestAction(context.Background(), run, ActionSpec{
		Context: ActionContext{
			Title:  "Buy 2 Movie Tickets",
			Reason: "Confirm seats and enter one-shot payment card.",
			Target: &rowrefs.RowRef{Table: "Task", Key: "task-tickets"},
		},
		Blocks: []ActionBlock{
			{ID: "seats", Type: "select", Label: "Row", Required: true, Options: []ActionOption{{Value: "F", Label: "Row F"}}},
			{ID: "card", Type: "sealed", Label: "Card", Kind: "card", Permission: "payments.card", Site: "https://tickets.example", Selector: "#cc", Required: true},
		},
	}, 600)
	if err != nil {
		t.Fatalf("RequestAction: %v", err)
	}
	if !strings.HasPrefix(link, "https://app.example.com/a/") {
		t.Fatalf("unexpected link %q", link)
	}

	sessions := map[string]*orchestration.Principal{
		"outsider": {Principal: access.Principal{Subject: "outsider", Kind: access.KindUser}, Permissions: []string{"payments.card"}},
		"viewer":   {Principal: access.Principal{Subject: "viewer", Kind: access.KindUser}, Permissions: []string{"tasks.read"}},
		"partner":  {Principal: access.Principal{Subject: "partner", Kind: access.KindUser}, Permissions: []string{"tasks.read", "payments.card"}},
	}
	handler := a.ActionRoutes(ActionRoutesOptions{
		Authenticate: func(r *http.Request) (*orchestration.Principal, error) {
			return sessions[r.Header.Get("X-Session")], nil
		},
	})

	// 1. Unauthenticated -> 401 with redirectTo (zero ambient authority in URL)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/a/"+rec.ID, nil))
	if rr.Code != 401 || !strings.Contains(rr.Body.String(), "redirectTo") {
		t.Fatalf("unauthenticated = %d %s", rr.Code, rr.Body.String())
	}

	// 2. Group-chat outsider without row visibility -> 403
	req := httptest.NewRequest(http.MethodGet, "/a/"+rec.ID, nil)
	req.Header.Set("X-Session", "outsider")
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != 403 {
		t.Fatalf("outsider = %d, want 403", rr.Code)
	}

	// 3. Viewer without payments.card cannot submit the sealed card block -> 403
	submitBody := `{"values":{"seats":"F","card":"4111-2222-3333-4444"}}`
	req = httptest.NewRequest(http.MethodPost, "/a/"+rec.ID+"/submit", strings.NewReader(submitBody))
	req.Header.Set("X-Session", "viewer")
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != 403 {
		t.Fatalf("viewer submit = %d, want 403", rr.Code)
	}

	// 4. Authorized partner submits -> 200, card is sealed (never stored in ActionRecord!), link becomes 410 Gone
	req = httptest.NewRequest(http.MethodPost, "/a/"+rec.ID+"/submit", strings.NewReader(submitBody))
	req.Header.Set("X-Session", "partner")
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("partner submit = %d %s", rr.Code, rr.Body.String())
	}
	stored, _ := store.Get(context.Background(), rec.ID)
	rawStored, _ := json.Marshal(stored)
	if strings.Contains(string(rawStored), "4111-2222-3333-4444") {
		t.Fatal("plaintext card leaked into ActionRecord!")
	}
	if stored.State != ActionSubmitted || len(stored.EphemeralRefs) != 1 {
		t.Fatalf("unexpected stored action: %+v", stored)
	}

	// 5. Re-visiting submitted link immediately returns 410 Gone
	req = httptest.NewRequest(http.MethodGet, "/a/"+rec.ID, nil)
	req.Header.Set("X-Session", "partner")
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != 410 {
		t.Fatalf("revisit after submit = %d, want 410 Gone", rr.Code)
	}

	// 6. Expiry transitions to expired and returns 410 Gone
	expRec, _, err := a.RequestAction(context.Background(), run, ActionSpec{
		Context: ActionContext{Reason: "Short TTL", Target: &rowrefs.RowRef{Table: "Task", Key: "task-tickets"}},
		Blocks:  []ActionBlock{{ID: "ok", Type: "boolean", Label: "OK"}},
	}, 60)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	req = httptest.NewRequest(http.MethodGet, "/a/"+expRec.ID, nil)
	req.Header.Set("X-Session", "partner")
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != 410 {
		t.Fatalf("expired action = %d, want 410 Gone", rr.Code)
	}
}

func TestTaskOfSurfacesEventPayloadAndTurnSSEFraming(t *testing.T) {
	run := orchestration.Row{
		"triggerTable": "Task",
		"triggerKey":   "task-9",
		"event": map[string]any{
			"kind":    "recurrence.opened",
			"payload": map[string]any{"key": "2026-11", "due": "2026-11-30"},
		},
	}
	def := orchestration.Row{"task": "Process recurring bill"}
	got := taskOf(run, def)
	if !strings.Contains(got, "recurrence.opened") || !strings.Contains(got, "2026-11-30") {
		t.Fatalf("taskOf missing event payload: %q", got)
	}

	rr := httptest.NewRecorder()
	writeTurnSSE(rr, 200, map[string]any{
		"thinking":  "checking prices",
		"content":   "Found 2 seats",
		"toolCalls": json.RawMessage(`[{"id":"tc1","name":"tasks.update","input":{"id":"1"}}]`),
		"stop":      providers.StopToolUse,
		"model":     "claude-sonnet-4-5",
	})
	body := rr.Body.String()
	if !strings.Contains(rr.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected SSE content-type: %q", rr.Header().Get("Content-Type"))
	}
	for _, want := range []string{"event: thinking_delta", "event: text_delta", "event: tool_call", "event: done"} {
		if !strings.Contains(body, want) {
			t.Errorf("SSE body missing %q:\n%s", want, body)
		}
	}

	// diff_preview validation, browser submit/fill_secret moneyMovement gate, and steer SSE
	if err := ValidateActionSpec(ActionSpec{
		Context: ActionContext{Reason: "Approve deploy"},
		Blocks: []ActionBlock{{
			ID:            "diff",
			Type:          "diff_preview",
			Label:         "Diff",
			Diff:          "+ <div onclick=\"code\">ok</div>",
			PreviewURL:    "https://preview.example.dev",
			CommitSHA:     "abc1234",
			MigrationHash: "sha256:000",
			Checks:        []DiffPreviewCheck{{Name: "check", Status: "passed"}},
		}},
	}); err != nil {
		t.Fatalf("valid diff_preview rejected: %v", err)
	}
	if err := ValidateActionSpec(ActionSpec{
		Context: ActionContext{Reason: "Bad preview URL"},
		Blocks:  []ActionBlock{{ID: "diff", Type: "diff_preview", PreviewURL: "javascript:alert(1)"}},
	}); err == nil {
		t.Fatal("expected javascript: previewUrl to be rejected")
	}
	if cls, untrusted := classifyLocalTool("browser", map[string]any{"action": "submit", "selector": "#pay"}); cls != MoneyMovement || !untrusted {
		t.Fatalf("browser submit = (%s, %v), want (moneyMovement, true)", cls, untrusted)
	}
	if cls, untrusted := classifyLocalTool("browser", map[string]any{"action": "fill_secret", "ref": "ephemeral://a/card"}); cls != InternalWrite || !untrusted {
		t.Fatalf("browser fill_secret = (%s, %v), want (internalWrite, true)", cls, untrusted)
	}
	steerRR := httptest.NewRecorder()
	writeSteerSSE(steerRR, map[string]any{
		"messages":  []SteeringMessage{{Seq: 1, From: "user-1", Message: "Pick 7pm"}},
		"latestSeq": int64(1),
	})
	if !strings.Contains(steerRR.Header().Get("Content-Type"), "text/event-stream") || !strings.Contains(steerRR.Body.String(), "event: steer") || !strings.Contains(steerRR.Body.String(), "event: sync") {
		t.Fatalf("unexpected steer SSE response: %s", steerRR.Body.String())
	}
}

func TestTwoPlaneGuardrails(t *testing.T) {
	stripped := StripPlatformPermissions([]string{"tasks.read", "platform.develop", "platform.deploy", "platform.*", "calendar.write"})
	if len(stripped) != 2 || stripped[0] != "tasks.read" || stripped[1] != "calendar.write" {
		t.Fatalf("unexpected StripPlatformPermissions: %+v", stripped)
	}
	if !IsPlatformToolName("builder.check") || !IsPlatformToolName("platform.deploy") || IsPlatformToolName("tasks.list") {
		t.Fatalf("IsPlatformToolName classification mismatch")
	}
	if HasExplicitPlatformPermission([]string{"*"}, PermissionPlatformDevelop) {
		t.Fatal("wildcard * must not satisfy explicit platform.develop")
	}
	if !HasExplicitPlatformPermission([]string{PermissionPlatformDevelop}, PermissionPlatformDevelop) {
		t.Fatal("explicit platform.develop must match")
	}

	clean, removed := StripBuilderProdSecrets(map[string]string{
		"AGENT_RUN_ID":         "run-1",
		"CLOUDFLARE_API_TOKEN": "cf-secret",
		"NEON_API_KEY":         "neon-secret",
		"PROD_DATABASE_URL":    "postgres://prod",
		"CUSTOM_PROD_SECRET":   "custom",
	}, []string{"CUSTOM_PROD_SECRET"})
	if len(clean) != 1 || clean["AGENT_RUN_ID"] != "run-1" {
		t.Fatalf("unexpected clean env map: %+v", clean)
	}
	if len(removed) != 4 {
		t.Fatalf("expected 4 stripped prod secrets, got %+v", removed)
	}

	productAgent := orchestration.Principal{
		Principal:   access.Principal{Subject: "run-p1", Kind: access.KindAgent},
		Permissions: []string{"*", PermissionPlatformDevelop, PermissionPlatformDeploy},
	}
	if err := RequirePlane2Caller(productAgent, PlaneProduct, PermissionPlatformDevelop); err == nil {
		t.Fatal("Plane 1 agent must be refused Plane 2 access")
	}
	if err := RequirePlane2Caller(productAgent, "", PermissionPlatformDevelop); err == nil {
		t.Fatal("unstamped agent must be refused Plane 2 access")
	}

	builderAgent := orchestration.Principal{
		Principal:   access.Principal{Subject: "run-p2", Kind: access.KindAgent},
		Permissions: []string{PermissionPlatformDevelop, PermissionPlatformDeploy, PermissionPlatformRollback},
	}
	if err := RequirePlane2Caller(builderAgent, PlanePlatform, PermissionPlatformDevelop); err != nil {
		t.Fatalf("Plane 2 builder agent should be allowed platform.develop: %v", err)
	}
	if err := RequirePlane2Caller(builderAgent, PlanePlatform, PermissionPlatformDeploy); err == nil {
		t.Fatal("Plane 2 builder agent must NEVER be allowed platform.deploy")
	}
	if err := RequirePlane2Caller(builderAgent, PlanePlatform, PermissionPlatformRollback); err == nil {
		t.Fatal("Plane 2 builder agent must NEVER be allowed platform.rollback")
	}

	humanAdmin := orchestration.Principal{
		Principal:   access.Principal{Subject: "admin-1", Kind: access.KindUser},
		Permissions: []string{PermissionPlatformDeploy, PermissionPlatformRollback},
	}
	if err := RequirePlane2Caller(humanAdmin, "", PermissionPlatformDeploy); err != nil {
		t.Fatalf("human admin with platform.deploy should pass: %v", err)
	}
	if err := RequirePlane2Caller(humanAdmin, "", PermissionPlatformRollback); err != nil {
		t.Fatalf("human admin with platform.rollback should pass: %v", err)
	}

	// Plane 1 ToolSet drops builder.* tools on add and returns 403 plane_escalation_forbidden on Call.
	set := &ToolSet{plane: PlaneProduct, calls: map[string]func(context.Context, map[string]any) (CallOutcome, error){}}
	set.add(MCPTool{Name: "builder.check"}, func(context.Context, map[string]any) (CallOutcome, error) {
		return CallOutcome{Result: "leaked"}, nil
	})
	if len(set.List()) != 0 {
		t.Fatalf("expected Plane 1 ToolSet to suppress builder.check, got %+v", set.List())
	}
	out, err := set.Call(context.Background(), "builder.check", nil)
	if err != nil || out.Problem == nil || out.Problem.Status != 403 || out.Problem.Code != "plane_escalation_forbidden" {
		t.Fatalf("expected 403 plane_escalation_forbidden, got out=%+v err=%v", out, err)
	}
}
