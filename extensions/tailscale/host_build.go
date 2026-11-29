package tailscale

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/parable-work/superschematic/registry"
)

// LocalCommandExec runs a build tool (go, bun, cargo) on the deploying machine.
type LocalCommandExec func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error)

func (d hostDeployer) runLocal(ctx context.Context, dir string, extraEnv []string, name string, args ...string) ([]byte, error) {
	if d.ext.LocalExec != nil {
		return d.ext.LocalExec(ctx, dir, extraEnv, name, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	return cmd.CombinedOutput()
}

// BunCompileTarget maps a ResolvedHost (os, arch) pair to the `bun build --compile --target`
// identifier for cross-compiling standalone TypeScript executables.
func BunCompileTarget(hostOS, arch string) (string, error) {
	switch hostOS + "/" + arch {
	case "macos/arm64":
		return "bun-darwin-arm64", nil
	case "macos/amd64":
		return "bun-darwin-x64", nil
	case "linux/arm64":
		return "bun-linux-arm64", nil
	case "linux/amd64":
		return "bun-linux-x64", nil
	default:
		return "", fmt.Errorf("unsupported TypeScript host build target %s/%s", hostOS, arch)
	}
}

// RustTargetTriple maps a ResolvedHost (os, arch) pair to the Cargo/rustc
// target triple for cross-compiling Rust host binaries.
func RustTargetTriple(hostOS, arch string) (string, error) {
	switch hostOS + "/" + arch {
	case "macos/arm64":
		return "aarch64-apple-darwin", nil
	case "macos/amd64":
		return "x86_64-apple-darwin", nil
	case "linux/arm64":
		return "aarch64-unknown-linux-gnu", nil
	case "linux/amd64":
		return "x86_64-unknown-linux-gnu", nil
	default:
		return "", fmt.Errorf("unsupported Rust host build target %s/%s", hostOS, arch)
	}
}

func (d hostDeployer) buildHostArtifact(ctx context.Context, req registry.HostDeployRequest) (string, func(), error) {
	noop := func() {}
	srcDir := filepath.Join(req.OutputRoot, "server", req.Run.Environment.Stack, req.Deployable.Name)
	tmpDir, err := os.MkdirTemp("", "superschematic-host-build-*")
	if err != nil {
		return "", noop, err
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }

	switch req.Deployable.Language {
	case "", registry.APILanguageGo:
		outBin, err := d.buildGoHostArtifact(ctx, req, srcDir, tmpDir)
		if err != nil {
			cleanup()
			return "", noop, err
		}
		return outBin, cleanup, nil
	case registry.APILanguageTypeScript:
		outBin, err := d.buildTypeScriptHostArtifact(ctx, req, srcDir, tmpDir)
		if err != nil {
			cleanup()
			return "", noop, err
		}
		return outBin, cleanup, nil
	case registry.APILanguageRust:
		outBin, err := d.buildRustHostArtifact(ctx, req, srcDir, tmpDir)
		if err != nil {
			cleanup()
			return "", noop, err
		}
		return outBin, cleanup, nil
	default:
		cleanup()
		return "", noop, fmt.Errorf("unsupported language %q for managed host deployable %s", req.Deployable.Language, req.Deployable.Name)
	}
}

func (d hostDeployer) buildGoHostArtifact(ctx context.Context, req registry.HostDeployRequest, srcDir, tmpDir string) (string, error) {
	goos := req.Host.OS
	if goos == "macos" {
		goos = "darwin"
	}
	outBin := filepath.Join(tmpDir, slug(req.Deployable.Name))
	out, err := d.runLocal(
		ctx,
		srcDir,
		[]string{"CGO_ENABLED=0", "GOOS=" + goos, "GOARCH=" + req.Host.Arch},
		"go", "build", "-trimpath", "-buildvcs=false", "-o", outBin, ".",
	)
	if err != nil {
		return "", fmt.Errorf("go build %s (%s/%s): %w: %s", srcDir, goos, req.Host.Arch, err, strings.TrimSpace(string(out)))
	}
	return outBin, nil
}

func (d hostDeployer) buildTypeScriptHostArtifact(ctx context.Context, req registry.HostDeployRequest, srcDir, tmpDir string) (string, error) {
	target, err := BunCompileTarget(req.Host.OS, req.Host.Arch)
	if err != nil {
		return "", err
	}

	// Ensure workspace dependencies are installed when OutputRoot holds a Bun workspace.
	if fileExists(filepath.Join(req.OutputRoot, "package.json")) && !dirExists(filepath.Join(req.OutputRoot, "node_modules")) {
		installArgs := []string{"install"}
		if fileExists(filepath.Join(req.OutputRoot, "bun.lock")) || fileExists(filepath.Join(req.OutputRoot, "bun.lockb")) {
			installArgs = append(installArgs, "--frozen-lockfile")
		}
		if out, err := d.runLocal(ctx, req.OutputRoot, nil, "bun", installArgs...); err != nil {
			return "", fmt.Errorf("bun %s in %s: %w: %s", strings.Join(installArgs, " "), req.OutputRoot, err, strings.TrimSpace(string(out)))
		}
	}

	entrypoint := filepath.Join(srcDir, "main.ts")
	if !fileExists(entrypoint) {
		alt := filepath.Join(srcDir, "index.ts")
		if fileExists(alt) {
			entrypoint = alt
		} else {
			return "", fmt.Errorf("TypeScript host entrypoint not found at %s (or index.ts)", entrypoint)
		}
	}

	outBin := filepath.Join(tmpDir, slug(req.Deployable.Name))
	out, err := d.runLocal(
		ctx,
		srcDir,
		nil,
		"bun", "build", "--compile", "--target="+target, "--outfile="+outBin, entrypoint,
	)
	if err != nil {
		return "", fmt.Errorf("bun build --compile %s (%s): %w: %s", entrypoint, target, err, strings.TrimSpace(string(out)))
	}
	return outBin, nil
}

func (d hostDeployer) buildRustHostArtifact(ctx context.Context, req registry.HostDeployRequest, srcDir, tmpDir string) (string, error) {
	triple, err := RustTargetTriple(req.Host.OS, req.Host.Arch)
	if err != nil {
		return "", err
	}
	manifestPath := filepath.Join(srcDir, "Cargo.toml")
	manifestBytes, err := os.ReadFile(manifestPath)
	if err != nil {
		return "", fmt.Errorf("read Rust manifest %s: %w", manifestPath, err)
	}
	binName, err := cargoBinaryName(string(manifestBytes))
	if err != nil {
		return "", fmt.Errorf("parse %s: %w", manifestPath, err)
	}

	workDir := srcDir
	if fileExists(filepath.Join(req.OutputRoot, "Cargo.toml")) {
		workDir = req.OutputRoot
	}
	targetDir := filepath.Join(tmpDir, "target")
	args := []string{
		"build",
		"--release",
		"--manifest-path", manifestPath,
		"--target", triple,
		"--target-dir", targetDir,
	}
	if fileExists(filepath.Join(workDir, "Cargo.lock")) {
		args = append(args, "--locked")
	}

	out, err := d.runLocal(ctx, workDir, nil, "cargo", args...)
	if err != nil {
		return "", fmt.Errorf("cargo build %s (%s): %w: %s", manifestPath, triple, err, strings.TrimSpace(string(out)))
	}
	return filepath.Join(targetDir, triple, "release", binName), nil
}

// cargoBinaryName extracts the primary binary name from Cargo.toml, preferring
// an explicit [[bin]] name and falling back to [package] name.
func cargoBinaryName(tomlText string) (string, error) {
	var section, pkgName, binName string
	for _, rawLine := range strings.Split(tomlText, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line)
			continue
		}
		if section != "[package]" && section != "[[bin]]" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) != "name" {
			continue
		}
		v = strings.TrimSpace(v)
		if idx := strings.IndexByte(v, '#'); idx >= 0 {
			v = strings.TrimSpace(v[:idx])
		}
		v = strings.Trim(v, `"'`)
		if v == "" {
			continue
		}
		if section == "[[bin]]" && binName == "" {
			binName = v
		} else if section == "[package]" && pkgName == "" {
			pkgName = v
		}
	}
	if binName != "" {
		return binName, nil
	}
	if pkgName != "" {
		return pkgName, nil
	}
	return "", fmt.Errorf("Cargo.toml declares no [package] or [[bin]] name")
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}
