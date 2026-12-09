package cli

import (
	"testing"

	"github.com/parable-work/superschematic/internal/stack/local"
	ir "github.com/parable-work/superschematic/ir"
)

func TestResolveStackDevRuntime(t *testing.T) {
	bunEnv := &ir.ResolvedEnvironment{Target: local.Target}
	workerdEnv := &ir.ResolvedEnvironment{Target: local.Target, Values: map[string]any{"runtime": "workerd"}}

	tests := []struct {
		name    string
		flag    string
		envVar  string
		env     *ir.ResolvedEnvironment
		want    string
		wantErr bool
	}{
		{"default bun", "", "", bunEnv, local.RuntimeBun, false},
		{"schema workerd", "", "", workerdEnv, local.RuntimeWorkerd, false},
		{"env overrides schema", "", "bun", workerdEnv, local.RuntimeBun, false},
		{"env enables workerd", "", "workerd", bunEnv, local.RuntimeWorkerd, false},
		{"flag overrides env and schema", "workerd", "bun", bunEnv, local.RuntimeWorkerd, false},
		{"flag overrides schema to bun", "bun", "", workerdEnv, local.RuntimeBun, false},
		{"invalid flag rejected", "deno", "", bunEnv, "", true},
		{"invalid env rejected", "", "node", bunEnv, "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveStackDevRuntime(tc.flag, tc.envVar, tc.env)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
