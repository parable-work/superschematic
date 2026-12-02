package cli

import (
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/stack/local"
)

func TestResolveStackDevRustCodegenPrecedence(t *testing.T) {
	llvmCfg := naming.RustConfig{DevCodegenBackend: naming.RustCodegenLLVM}
	craneliftCfg := naming.RustConfig{DevCodegenBackend: naming.RustCodegenCranelift}

	cases := []struct {
		name    string
		flagVal string
		envVal  string
		rustCfg naming.RustConfig
		want    string
		wantErr bool
	}{
		{
			name:    "default is llvm",
			rustCfg: llvmCfg,
			want:    local.RustCodegenLLVM,
		},
		{
			name:    "toml cranelift applies when flag and env are unset",
			rustCfg: craneliftCfg,
			want:    local.RustCodegenCranelift,
		},
		{
			name:    "env llvm overrides toml cranelift",
			envVal:  "llvm",
			rustCfg: craneliftCfg,
			want:    local.RustCodegenLLVM,
		},
		{
			name:    "env cranelift overrides toml llvm",
			envVal:  "cranelift",
			rustCfg: llvmCfg,
			want:    local.RustCodegenCranelift,
		},
		{
			name:    "flag llvm overrides env and toml cranelift",
			flagVal: "llvm",
			envVal:  "cranelift",
			rustCfg: craneliftCfg,
			want:    local.RustCodegenLLVM,
		},
		{
			name:    "flag cranelift overrides env and toml llvm",
			flagVal: "cranelift",
			envVal:  "llvm",
			rustCfg: llvmCfg,
			want:    local.RustCodegenCranelift,
		},
		{
			name:    "invalid flag fails",
			flagVal: "gcc",
			rustCfg: llvmCfg,
			wantErr: true,
		},
		{
			name:    "invalid env fails",
			envVal:  "gcc",
			rustCfg: llvmCfg,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveStackDevRustCodegen(tc.flagVal, tc.envVal, tc.rustCfg)
			if (err != nil) != tc.wantErr {
				t.Fatalf("resolveStackDevRustCodegen(%q, %q, %+v) err=%v wantErr=%v", tc.flagVal, tc.envVal, tc.rustCfg, err, tc.wantErr)
			}
			if !tc.wantErr && got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}
