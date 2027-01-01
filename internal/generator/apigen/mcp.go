package apigen

import (
	"fmt"
	"maps"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// resolveOperationMCP returns a copy of the operation's @mcp record with the
// generated presentation filled in. A visible tool takes its name and
// description from @docs, which it must declare, its icon from @icon when
// it has one, its invocation policy from the record, or the policy's
// default when the record has none, and its annotations from its replay
// mode and @mcp additive (D123). A hidden record carries only its reason. The loader checks the same rules and fills in the same default;
// they are applied again here for IR that did not come through it.
func resolveOperationMCP(op *ir.FieldDef, namespace string, invocation ToolInvocationPolicy) (*ir.OperationMCP, error) {
	if op.MCP == nil && op.FileDownload != nil {
		// A file is no tool result (D81): the tool is listed hidden.
		return &ir.OperationMCP{Hidden: true, HiddenReason: ir.FileDownloadToolReason}, nil
	}
	if op.MCP == nil {
		return nil, nil
	}
	if op.FileDownload != nil && !op.MCP.Hidden {
		return nil, fmt.Errorf("apigen: operation %s.%s answers a FileDownload, which is no tool result; declare @mcp({ hidden: true, reason }) or no @mcp", namespace, op.Name)
	}
	if err := ir.ValidateOperationMCP(op.MCP); err != nil {
		return nil, fmt.Errorf("apigen: operation %s.%s has an invalid @mcp: %w", namespace, op.Name, err)
	}
	resolved := *op.MCP
	if resolved.Hidden {
		return &resolved, nil
	}
	if op.Docs == nil {
		return nil, fmt.Errorf("apigen: visible @mcp tool %s.%s must also declare @docs", namespace, op.Name)
	}
	policy, err := invocation.Resolve(op.MCP.Invocation)
	if err != nil {
		return nil, fmt.Errorf("apigen: operation %s.%s has an invalid @mcp: %w", namespace, op.Name, err)
	}
	resolved.Invocation = policy
	resolved.Meta = maps.Clone(op.MCP.Meta)
	resolved.Name = op.Docs.Title
	resolved.Description = op.Docs.Description
	if resolved.Additive && op.Docs.ReplayMode == ir.DocsReplayModeReadOnly {
		return nil, fmt.Errorf("apigen: visible operation %s.%s declares @mcp additive, but a read_only operation writes nothing", namespace, op.Name)
	}
	resolved.Annotations = ir.ResolveMCPToolAnnotations(op.Docs.ReplayMode, resolved.Additive)
	if op.Icon != "" {
		if err := ir.ValidateOperationIcon(op.Icon); err != nil {
			return nil, fmt.Errorf("apigen: operation %s.%s has an invalid @icon: %w", namespace, op.Name, err)
		}
		resolved.Icon = &ir.MCPIcon{Name: op.Icon}
	}
	return &resolved, nil
}

// validateMCPInvocations checks the invocation policy of every visible tool
// again once the tool hooks have run: a hook may change a tool's value, but
// only to another value of the build's policy.
func validateMCPInvocations(endpoints []EndpointInfo, invocation ToolInvocationPolicy) error {
	for _, endpoint := range endpoints {
		if endpoint.MCP == nil || endpoint.MCP.Hidden {
			continue
		}
		if endpoint.MCP.Invocation.IsZero() {
			return fmt.Errorf("apigen: visible @mcp tool %s.%s has no %s after the tool hooks ran", endpoint.Namespace, endpoint.Name, invocation.Key)
		}
		if _, err := invocation.Resolve(endpoint.MCP.Invocation); err != nil {
			return fmt.Errorf("apigen: visible @mcp tool %s.%s after the tool hooks ran: %w", endpoint.Namespace, endpoint.Name, err)
		}
	}
	return nil
}

// validateMCPCollisions rejects two visible tools in one API with the same
// handle, or with display names that differ only by case: a client lists
// tools by both, so either would be ambiguous. Tools of different APIs are
// the consumer's to reconcile.
func validateMCPCollisions(endpoints []EndpointInfo) error {
	var index codegen.OperationIndex
	for _, endpoint := range endpoints {
		if err := index.CheckResolvedMCP(endpoint.Namespace+"."+endpoint.Name, endpoint.MCP); err != nil {
			return fmt.Errorf("apigen: %w", err)
		}
	}
	return nil
}
