package servergen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	ir "github.com/parable-work/superschematic/ir"
)

func TestTypeScriptWorkerAttachMcpOption(t *testing.T) {
	makeOutput := func(hasAgents, hasMCP, workerMCP bool) *tsrestgen.APIOutput {
		out := &tsrestgen.APIOutput{
			SchemaName:   "chat-api",
			PackageName:  "@schemas/chat-api",
			HasEnvConfig: true,
			Deps: tsrestgen.DepsInfo{
				Database:             "chat-db",
				DatabaseTypesPackage: "@schemas/chat-db-types",
				ORM:                  "ChatDbOrm",
			},
			Workers: []tsrestgen.WorkerInfo{
				{Name: "RunTurn", Method: "runTurn", Queue: "ChatTurn", Concurrency: 4, MCP: workerMCP},
			},
		}
		if hasAgents {
			out.Deps.Agents = &tsrestgen.DepsAgents{
				Requests: "AgentRunRequest",
			}
		}
		if hasMCP {
			out.MCP = &tsrestgen.MCPInfo{RequiresAuth: true, Instructions: "Chat domain instructions"}
		}
		return out
	}

	makeConfig := func() *envgen.ConfigOutput {
		return &envgen.ConfigOutput{
			Derived: []envgen.DerivedField{
				{Key: "CHAT_DB_URL", Kind: ir.EdgeSQL, Service: "chat-db"},
			},
		}
	}

	t.Run("wires attachMcp in both main.ts and drain.ts when mcp is true", func(t *testing.T) {
		dir := t.TempDir()
		plan, err := servergen.PlanTypeScript(servergen.TypeScriptInput{
			Stack:   "chat-stack",
			Server:  "chat-turn-worker",
			Dir:     dir,
			Worker:  &servergen.WorkerInput{Name: "RunTurn", GraceSeconds: 10},
			Workers: true,
			APIs: []servergen.TypeScriptAPIInput{
				{
					Output: makeOutput(true, true, true),
					Config: makeConfig(),
					Implementation: servergen.TypeScriptImplementation{
						Package: "@app/chat-api-impl",
						Dir:     filepath.Join(dir, "impl"),
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("PlanTypeScript: %v", err)
		}
		if err := servergen.WriteTypeScript(plan, dir); err != nil {
			t.Fatalf("WriteTypeScript: %v", err)
		}
		for _, file := range []string{servergen.TypeScriptMainFile, servergen.TypeScriptDrainFile} {
			raw, err := os.ReadFile(filepath.Join(dir, file))
			if err != nil {
				t.Fatalf("read %s: %v", file, err)
			}
			src := string(raw)
			for _, want := range []string{
				"chatApiImpl.create(chatApiDeps)",
				"const chatApiRouter = chatApiApi.buildRouter(chatApiImplementations",
				"chatApiDeps.agents.attachMcp(chatApiApi.mcpBridge(chatApiRouter",
				"chatApiImpl.createWorkers(chatApiDeps)",
			} {
				if !strings.Contains(src, want) {
					t.Errorf("%s missing %q:\n%s", file, want, src)
				}
			}
			if strings.Index(src, "attachMcp(") > strings.Index(src, "createWorkers(") {
				t.Errorf("%s calls attachMcp after createWorkers:\n%s", file, src)
			}
		}
	})

	t.Run("refuses mcp true when API lacks @agents or MCP", func(t *testing.T) {
		for name, tc := range map[string]struct{ agents, mcp bool }{
			"missing agents": {agents: false, mcp: true},
			"missing mcp":    {agents: true, mcp: false},
		} {
			t.Run(name, func(t *testing.T) {
				_, err := servergen.PlanTypeScript(servergen.TypeScriptInput{
					Stack:  "chat-stack",
					Server: "chat-turn-worker",
					Dir:    t.TempDir(),
					Worker: &servergen.WorkerInput{Name: "RunTurn"},
					APIs: []servergen.TypeScriptAPIInput{
						{
							Output: makeOutput(tc.agents, tc.mcp, true),
							Config: makeConfig(),
							Implementation: servergen.TypeScriptImplementation{
								Package: "@app/chat-api-impl",
							},
						},
					},
				})
				if err == nil || !strings.Contains(err.Error(), "sets mcp: true") {
					t.Fatalf("PlanTypeScript = %v, want mcp: true refusal", err)
				}
			})
		}
	})
}
