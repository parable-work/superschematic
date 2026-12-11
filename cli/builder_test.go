package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func sendBuilderRPC(t *testing.T, root string, requests ...string) []builderRPCResponse {
	t.Helper()
	var out bytes.Buffer
	in := strings.NewReader(strings.Join(requests, "\n") + "\n")
	if err := serveBuilderMCP(context.Background(), &app{}, root, "main", in, &out); err != nil {
		t.Fatalf("serveBuilderMCP failed: %v", err)
	}
	var resps []builderRPCResponse
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var r builderRPCResponse
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("unmarshal response %q: %v", line, err)
		}
		resps = append(resps, r)
	}
	return resps
}

func TestBuilderMCPHandshakeAndToolsList(t *testing.T) {
	root := t.TempDir()
	resps := sendBuilderRPC(t, root,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"ping"}`,
	)
	if len(resps) != 3 {
		t.Fatalf("expected 3 responses (notification must produce none), got %d", len(resps))
	}
	initResult, ok := resps[0].Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map initResult, got %T", resps[0].Result)
	}
	serverInfo := initResult["serverInfo"].(map[string]any)
	if serverInfo["plane"] != "platform" {
		t.Fatalf("expected serverInfo.plane=platform, got %v", serverInfo["plane"])
	}

	toolsResult := resps[1].Result.(map[string]any)
	tools := toolsResult["tools"].([]any)
	if len(tools) != 5 {
		t.Fatalf("expected 5 builder tools, got %d", len(tools))
	}
}

func TestBuilderMCPAnalyzeMigrationsAndPathContainment(t *testing.T) {
	root := t.TempDir()
	sqlPath := filepath.Join(root, "migration.sql")
	if err := os.WriteFile(sqlPath, []byte("DROP TABLE legacy_accounts;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	resps := sendBuilderRPC(t, root,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"builder.analyze_migrations","arguments":{"sqlFile":"migration.sql"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"builder.analyze_migrations","arguments":{"sqlFile":"migration.sql","allowDestructive":true}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"builder.analyze_migrations","arguments":{"sqlFile":"../outside.sql"}}}`,
	)
	if len(resps) != 3 {
		t.Fatalf("expected 3 responses, got %d", len(resps))
	}

	r1 := resps[0].Result.(map[string]any)
	sc1 := r1["structuredContent"].(map[string]any)
	if sc1["verdict"] != "blocked" {
		t.Fatalf("expected blocked verdict, got %v", sc1["verdict"])
	}

	r2 := resps[1].Result.(map[string]any)
	sc2 := r2["structuredContent"].(map[string]any)
	if sc2["verdict"] != "warn" || sc2["hasDestructive"] != true {
		t.Fatalf("expected warn + hasDestructive=true under override, got %+v", sc2)
	}

	r3 := resps[2].Result.(map[string]any)
	if r3["isError"] != true {
		t.Fatalf("expected path traversal escape to return isError=true, got %+v", r3)
	}
}

func TestBuilderMCPBuildDeployApprovalSpecGuardsAndPin(t *testing.T) {
	root := t.TempDir()
	resps := sendBuilderRPC(t, root,
		// 1. Protected branch main must be refused.
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"builder.build_deploy_approval_spec","arguments":{"branch":"main","commitSha":"abc123def456","migrationHash":"sha256:1111","migrationVerdict":"safe","checksPassed":true}}}`,
		// 2. Blocked migration verdict must be refused.
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"builder.build_deploy_approval_spec","arguments":{"branch":"builder/add-receipts","commitSha":"abc123def456","migrationHash":"sha256:1111","migrationVerdict":"blocked","checksPassed":true}}}`,
		// 3. Failed checks must be refused.
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"builder.build_deploy_approval_spec","arguments":{"branch":"builder/add-receipts","commitSha":"abc123def456","migrationHash":"sha256:1111","migrationVerdict":"safe","checksPassed":false}}}`,
		// 4. Valid feature branch + passing checks + safe migration returns SHA-pinned spec.
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"builder.build_deploy_approval_spec","arguments":{"branch":"builder/add-receipts","commitSha":"abc123def4567890","migrationHash":"sha256:deadbeef","migrationVerdict":"safe","previewUrl":"https://preview-123.example.workers.dev","diff":"+CREATE TABLE receipts(id text);","checksPassed":true,"checks":[{"name":"superschematic check","status":"passed"}]}}}`,
	)
	if len(resps) != 4 {
		t.Fatalf("expected 4 responses, got %d", len(resps))
	}
	for i := 0; i < 3; i++ {
		res := resps[i].Result.(map[string]any)
		if res["isError"] != true {
			t.Fatalf("case %d expected isError=true, got %+v", i+1, res)
		}
	}

	okRes := resps[3].Result.(map[string]any)
	if okRes["isError"] == true {
		t.Fatalf("expected valid spec, got error: %+v", okRes)
	}
	sc := okRes["structuredContent"].(map[string]any)
	expectedPin := ComputeDeployPinHash("builder/add-receipts", "abc123def4567890", "sha256:deadbeef", "production")
	if sc["pinHash"] != expectedPin {
		t.Fatalf("pinHash mismatch: got %v, want %v", sc["pinHash"], expectedPin)
	}
	spec := sc["actionSpec"].(map[string]any)
	blocks := spec["blocks"].([]any)
	if len(blocks) != 3 {
		t.Fatalf("expected 3 blocks (diff_preview, approval, text), got %d", len(blocks))
	}
	approvalBlock := blocks[1].(map[string]any)
	if approvalBlock["permission"] != "platform.deploy" {
		t.Fatalf("expected approval block permission=platform.deploy, got %v", approvalBlock["permission"])
	}
}

func TestBuilderMCPGitStatusInspectsFeatureBranch(t *testing.T) {
	root := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(root, "schema.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "initial")
	runGit("checkout", "-b", "builder/receipts")
	if err := os.WriteFile(filepath.Join(root, "schema.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	resps := sendBuilderRPC(t, root,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"builder.git_status","arguments":{"baseRef":"main"}}}`,
	)
	sc := resps[0].Result.(map[string]any)["structuredContent"].(map[string]any)
	if sc["branch"] != "builder/receipts" {
		t.Fatalf("expected branch builder/receipts, got %v", sc["branch"])
	}
	if sc["onProtectedBranch"] != false {
		t.Fatalf("expected onProtectedBranch=false, got %v", sc["onProtectedBranch"])
	}
	if sc["dirty"] != true {
		t.Fatalf("expected dirty=true, got %v", sc["dirty"])
	}
	if !strings.Contains(sc["diff"].(string), "+v2") {
		t.Fatalf("expected diff to include +v2, got %q", sc["diff"])
	}

	// A baseRef from the MCP client that reads as an option is no ref: the
	// tool diffs against HEAD, and git writes no file it names.
	written := filepath.Join(t.TempDir(), "written")
	resps = sendBuilderRPC(t, root,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"builder.git_status","arguments":{"baseRef":"--output=`+written+`"}}}`,
	)
	sc = resps[0].Result.(map[string]any)["structuredContent"].(map[string]any)
	if !strings.Contains(sc["diff"].(string), "+v2") {
		t.Fatalf("an option-shaped baseRef: expected the HEAD diff, got %q", sc["diff"])
	}
	if _, err := os.Stat(written); !os.IsNotExist(err) {
		t.Fatalf("an option-shaped baseRef reached git as an option: %s exists (%v)", written, err)
	}
}
