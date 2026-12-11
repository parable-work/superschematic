package agents

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/mcp"
)

// The run's MCP endpoint negotiates the revisions every MCP endpoint does
// (mcp.InitializeVersions), as TypeScript's and Rust's run endpoints, which
// serve through the shared server, do: the one a client asks for when it is
// one of them, else the newest.
func TestRunMCPInitializeNegotiatesTheSharedVersions(t *testing.T) {
	initialize := func(asked string) string {
		t.Helper()
		params, _ := json.Marshal(map[string]string{"protocolVersion": asked})
		reply := (&Agents{}).dispatchMCP(context.Background(), rpcMessage{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "initialize", Params: params}, nil)
		result, _ := reply.(map[string]any)["result"].(map[string]any)
		version, _ := result["protocolVersion"].(string)
		return version
	}
	for _, asked := range mcp.InitializeVersions {
		if got := initialize(asked); got != asked {
			t.Errorf("initialize asking %q answered %q", asked, got)
		}
	}
	if got := initialize("1999-01-01"); got != mcp.InitializeVersions[0] {
		t.Errorf("initialize asking an unknown revision answered %q, want the newest, %q", got, mcp.InitializeVersions[0])
	}
}
