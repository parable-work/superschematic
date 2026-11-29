package tailscale

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// HostTarget identifies the remote BYO host reached over Tailscale SSH.
type HostTarget struct {
	Hostname string
	User     string
	OS       string
}

// HostTransport uploads files and runs shell scripts on a managed BYO host.
// Production uses TailscaleSSHTransport (`tailscale ssh`); tests inject a fake.
type HostTransport interface {
	Upload(ctx context.Context, target HostTarget, remotePath string, data []byte, mode fs.FileMode) error
	Run(ctx context.Context, target HostTarget, script string) (stdout, stderr string, err error)
}

// CommandExec runs a local binary with optional stdin bytes and captures output.
type CommandExec func(ctx context.Context, name string, args []string, stdin []byte) (stdout, stderr string, err error)

// TailscaleSSHTransport implements HostTransport over `tailscale ssh`.
type TailscaleSSHTransport struct {
	// TailscaleBin is the path or name of the tailscale CLI (defaults to "tailscale").
	TailscaleBin string

	// Exec overrides local command execution (for tests).
	Exec CommandExec
}

// NewTailscaleSSHTransport returns a HostTransport backed by `tailscale ssh`.
func NewTailscaleSSHTransport() *TailscaleSSHTransport {
	return &TailscaleSSHTransport{TailscaleBin: "tailscale"}
}

func (t *TailscaleSSHTransport) bin() string {
	if t != nil && strings.TrimSpace(t.TailscaleBin) != "" {
		return t.TailscaleBin
	}
	return "tailscale"
}

func (t *TailscaleSSHTransport) execCmd(ctx context.Context, args []string, stdin []byte) (string, string, error) {
	if t != nil && t.Exec != nil {
		return t.Exec(ctx, t.bin(), args, stdin)
	}
	cmd := exec.CommandContext(ctx, t.bin(), args...)
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func sshDest(target HostTarget) string {
	if target.User != "" {
		return target.User + "@" + target.Hostname
	}
	return target.Hostname
}

// Run executes script via `/bin/sh -s` over `tailscale ssh`, passing the script
// on stdin to avoid nested SSH argument quoting hazards.
func (t *TailscaleSSHTransport) Run(ctx context.Context, target HostTarget, script string) (string, string, error) {
	return t.execCmd(ctx, []string{"ssh", sshDest(target), "--", "/bin/sh", "-s"}, []byte(script))
}

// Upload atomically writes data to remotePath with permissions mode (using
// `umask 077` before creating the temporary file so secrets are never exposed
// with permissive permissions even momentarily).
func (t *TailscaleSSHTransport) Upload(ctx context.Context, target HostTarget, remotePath string, data []byte, mode fs.FileMode) error {
	octal := fmt.Sprintf("%04o", mode.Perm())
	remoteCmd := fmt.Sprintf(
		`set -eu; p=%s; d=$(dirname "$p"); mkdir -p "$d"; umask 077; tmp="$p.tmp.$$"; cat > "$tmp"; chmod %s "$tmp"; mv -f "$tmp" "$p"`,
		shellSingleQuote(remotePath),
		octal,
	)
	_, stderr, err := t.execCmd(ctx, []string{"ssh", sshDest(target), "--", "/bin/sh", "-c", remoteCmd}, data)
	if err != nil {
		if strings.TrimSpace(stderr) != "" {
			return fmt.Errorf("upload %s to %s: %w: %s", remotePath, sshDest(target), err, strings.TrimSpace(stderr))
		}
		return fmt.Errorf("upload %s to %s: %w", remotePath, sshDest(target), err)
	}
	return nil
}

type hostDeployer struct {
	ext Extension
}

func (e Extension) hostDeployer() registry.HostDeployer {
	return hostDeployer{ext: e}
}

func (d hostDeployer) transport() HostTransport {
	if d.ext.HostTransport != nil {
		return d.ext.HostTransport
	}
	return NewTailscaleSSHTransport()
}

type hostPaths struct {
	slug        string
	binLink     string
	wrapper     string
	envFile     string
	stdoutLog   string
	stderrLog   string
	unitPath    string
	releasesDir string
}

func pathsForHost(dep ir.ResolvedDeployable, host ir.ResolvedHost) hostPaths {
	s := slug(dep.Name)
	base := strings.TrimRight(host.InstallDir, "/")
	p := hostPaths{
		slug:        s,
		binLink:     path.Join(base, "bin", s),
		wrapper:     path.Join(base, "bin", s+"-run"),
		envFile:     path.Join(base, "env", s+".env"),
		stdoutLog:   path.Join(base, "logs", s+".out.log"),
		stderrLog:   path.Join(base, "logs", s+".err.log"),
		releasesDir: path.Join(base, "releases"),
	}
	switch host.ServiceManager {
	case "launchd":
		if host.User == "root" {
			p.unitPath = path.Join("/Library/LaunchDaemons", host.UnitName+".plist")
		} else {
			p.unitPath = path.Join(base, "launchd", host.UnitName+".plist")
		}
	case "systemd":
		if host.User == "root" {
			p.unitPath = path.Join("/etc/systemd/system", host.UnitName)
		} else {
			p.unitPath = path.Join(base, "systemd", host.UnitName)
		}
	}
	return p
}

func targetForHost(host ir.ResolvedHost) HostTarget {
	return HostTarget{
		Hostname: host.Hostname,
		User:     host.User,
		OS:       host.OS,
	}
}

// DeployHost cross-compiles or loads the deployable artifact, uploads binary,
// 0600 env file, exec wrapper, and launchd/systemd unit over Tailscale SSH,
// flips the current release symlink atomically, reloads the service manager,
// and rolls back automatically if a server's /healthz check fails.
func (d hostDeployer) DeployHost(ctx context.Context, req registry.HostDeployRequest) (*registry.HostDeployResult, error) {
	host := req.Host
	if host.Hostname == "" || host.UnitName == "" || host.InstallDir == "" {
		return nil, fmt.Errorf("tailscale host deploy %s: incomplete ResolvedHost metadata", req.Deployable.Name)
	}
	artifactPath, cleanup, err := d.resolveArtifact(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("prepare artifact for %s (%s/%s): %w", req.Deployable.Name, host.OS, host.Arch, err)
	}
	defer cleanup()

	binaryData, err := os.ReadFile(artifactPath)
	if err != nil {
		return nil, fmt.Errorf("read artifact %s for %s: %w", artifactPath, req.Deployable.Name, err)
	}
	sum := sha256.Sum256(binaryData)
	fullHex := hex.EncodeToString(sum[:])
	release := "sha256:" + fullHex
	shortDigest := fullHex[:16]

	tr := d.transport()
	target := targetForHost(host)
	p := pathsForHost(req.Deployable, host)
	releaseBin := path.Join(p.releasesDir, shortDigest, p.slug)

	logf(req.Log, "deploy %s (%s) to %s@%s (%s/%s, %s)\n",
		req.Deployable.Name, shortDigest, host.User, host.Hostname, host.OS, host.Arch, host.ServiceManager)

	// Record the current symlink before flipping so a failed health check rolls back cleanly.
	prevOut, _, _ := tr.Run(ctx, target, fmt.Sprintf("readlink %s 2>/dev/null || true\n", shellSingleQuote(p.binLink)))
	prevTarget := strings.TrimSpace(prevOut)

	// Ensure base directories (including logs) exist before starting the service.
	prepScript := fmt.Sprintf("set -eu\nmkdir -p %s %s %s %s\n",
		shellSingleQuote(path.Dir(p.binLink)),
		shellSingleQuote(path.Dir(p.envFile)),
		shellSingleQuote(path.Dir(p.stdoutLog)),
		shellSingleQuote(path.Dir(releaseBin)),
	)
	if _, stderr, err := tr.Run(ctx, target, prepScript); err != nil {
		return nil, fmt.Errorf("prepare directories on %s: %w: %s", host.Hostname, err, strings.TrimSpace(stderr))
	}

	if err := tr.Upload(ctx, target, releaseBin, binaryData, 0o755); err != nil {
		return nil, err
	}
	envContent := RenderEnvFile(req.Env)
	if err := tr.Upload(ctx, target, p.envFile, []byte(envContent), 0o600); err != nil {
		return nil, err
	}
	wrapperContent := RenderWrapperScript(p.envFile, p.binLink)
	if err := tr.Upload(ctx, target, p.wrapper, []byte(wrapperContent), 0o700); err != nil {
		return nil, err
	}

	var unitContent string
	switch host.ServiceManager {
	case "launchd":
		unitContent = RenderLaunchdPlist(host, p.wrapper, p.stdoutLog, p.stderrLog)
	case "systemd":
		unitContent = RenderSystemdUnit(host, req.Deployable.Name, p.wrapper)
	default:
		return nil, fmt.Errorf("unsupported service manager %q on %s", host.ServiceManager, host.Hostname)
	}
	if err := tr.Upload(ctx, target, p.unitPath, []byte(unitContent), 0o644); err != nil {
		return nil, err
	}

	// Atomically flip the current binary symlink and reload the service manager.
	activate := fmt.Sprintf("set -eu\nln -sfn %s %s\n%s",
		shellSingleQuote(releaseBin),
		shellSingleQuote(p.binLink),
		reloadUnitScript(host, p),
	)
	if _, stderr, err := tr.Run(ctx, target, activate); err != nil {
		return nil, fmt.Errorf("activate %s on %s: %w: %s", host.UnitName, host.Hostname, err, strings.TrimSpace(stderr))
	}

	// Verify /healthz for HTTP servers; automatically roll back on failure.
	if host.Port > 0 {
		healthScript := fmt.Sprintf(
			"set -eu\nfor i in 1 2 3 4 5 6 7 8 9 10; do\n  if curl -fsS --max-time 2 http://127.0.0.1:%d/healthz >/dev/null 2>&1; then\n    exit 0\n  fi\n  sleep 1\ndone\nexit 1\n",
			host.Port,
		)
		if _, stderr, err := tr.Run(ctx, target, healthScript); err != nil {
			if prevTarget != "" && prevTarget != releaseBin {
				logf(req.Log, "health check failed for %s on %s; rolling back to %s\n", req.Deployable.Name, host.Hostname, prevTarget)
				rbScript := fmt.Sprintf("set -eu\nln -sfn %s %s\n%s",
					shellSingleQuote(prevTarget),
					shellSingleQuote(p.binLink),
					reloadUnitScript(host, p),
				)
				_, _, rbErr := tr.Run(ctx, target, rbScript)
				if rbErr != nil {
					return nil, fmt.Errorf("health check on %s:%d failed (%w: %s); rollback also failed: %v", host.Hostname, host.Port, err, strings.TrimSpace(stderr), rbErr)
				}
				return nil, fmt.Errorf("health check on %s:%d failed (%w); rolled back to previous release %s", host.Hostname, host.Port, err, prevTarget)
			}
			return nil, fmt.Errorf("health check on %s:%d failed: %w: %s", host.Hostname, host.Port, err, strings.TrimSpace(stderr))
		}
	}

	return &registry.HostDeployResult{Release: release}, nil
}

func (d hostDeployer) resolveArtifact(ctx context.Context, req registry.HostDeployRequest) (string, func(), error) {
	noop := func() {}
	if req.ArtifactPath != "" {
		return req.ArtifactPath, noop, nil
	}
	if d.ext.BuildHostArtifact != nil {
		p, err := d.ext.BuildHostArtifact(ctx, req)
		return p, noop, err
	}
	if req.OutputRoot == "" {
		return "", noop, fmt.Errorf("no ArtifactPath or OutputRoot supplied to build %s", req.Deployable.Name)
	}
	if req.Deployable.Language != registry.APILanguageGo {
		return "", noop, fmt.Errorf("automatic host cross-compilation is built in for Go; supply an ArtifactPath or BuildHostArtifact hook for %s (%s)", req.Deployable.Name, req.Deployable.Language)
	}
	goos := req.Host.OS
	if goos == "macos" {
		goos = "darwin"
	}
	srcDir := filepath.Join(req.OutputRoot, "server", req.Run.Environment.Stack, req.Deployable.Name)
	tmpDir, err := os.MkdirTemp("", "superschematic-host-build-*")
	if err != nil {
		return "", noop, err
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }
	outBin := filepath.Join(tmpDir, slug(req.Deployable.Name))
	cmd := exec.CommandContext(ctx, "go", "build", "-o", outBin, ".")
	cmd.Dir = srcDir
	cmd.Env = append(os.Environ(),
		"CGO_ENABLED=0",
		"GOOS="+goos,
		"GOARCH="+req.Host.Arch,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		cleanup()
		return "", noop, fmt.Errorf("go build %s (%s/%s): %w: %s", srcDir, goos, req.Host.Arch, err, strings.TrimSpace(string(out)))
	}
	return outBin, cleanup, nil
}

// HostStatus queries the remote OS service manager and release symlink.
func (d hostDeployer) HostStatus(ctx context.Context, _ registry.Run, dep ir.ResolvedDeployable) (*registry.HostServiceStatus, error) {
	if dep.Host == nil {
		return nil, fmt.Errorf("deployable %s has no ResolvedHost metadata", dep.Name)
	}
	host := *dep.Host
	tr := d.transport()
	target := targetForHost(host)
	p := pathsForHost(dep, host)

	st := &registry.HostServiceStatus{
		Deployable: dep.Name,
		Host:       host.Host,
		Hostname:   host.Hostname,
		UnitName:   host.UnitName,
	}

	var statusCmd string
	switch host.ServiceManager {
	case "launchd":
		if host.User == "root" {
			statusCmd = fmt.Sprintf("launchctl print system/%s 2>&1 || true\n", shellSingleQuote(host.UnitName))
		} else {
			statusCmd = fmt.Sprintf("launchctl print \"gui/$(id -u)/%s\" 2>&1 || true\n", host.UnitName)
		}
	case "systemd":
		if host.User == "root" {
			statusCmd = fmt.Sprintf("systemctl is-active %s 2>&1 || true\n", shellSingleQuote(host.UnitName))
		} else {
			statusCmd = fmt.Sprintf("systemctl --user is-active %s 2>&1 || true\n", shellSingleQuote(host.UnitName))
		}
	}

	out, _, err := tr.Run(ctx, target, fmt.Sprintf("echo \"REL=$(readlink %s 2>/dev/null || true)\"\n%s", shellSingleQuote(p.binLink), statusCmd))
	if err != nil {
		st.Detail = err.Error()
		return st, nil
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) > 0 && strings.HasPrefix(lines[0], "REL=") {
		relPath := strings.TrimPrefix(lines[0], "REL=")
		st.Release = releaseDigestFromPath(relPath)
		lines = lines[1:]
	}
	body := strings.TrimSpace(strings.Join(lines, "\n"))
	st.Detail = body
	switch host.ServiceManager {
	case "launchd":
		st.Active = strings.Contains(body, "state = running")
	case "systemd":
		st.Active = body == "active"
	}

	if host.Port > 0 && st.Active {
		hOut, _, hErr := tr.Run(ctx, target, fmt.Sprintf("curl -fsS --max-time 2 http://127.0.0.1:%d/healthz >/dev/null 2>&1 && echo ok\n", host.Port))
		st.Healthy = hErr == nil && strings.TrimSpace(hOut) == "ok"
	}
	return st, nil
}

// HostLogs fetches trailing service logs from the remote host.
func (d hostDeployer) HostLogs(ctx context.Context, _ registry.Run, dep ir.ResolvedDeployable, lines int) (string, error) {
	if dep.Host == nil {
		return "", fmt.Errorf("deployable %s has no ResolvedHost metadata", dep.Name)
	}
	host := *dep.Host
	if lines <= 0 {
		lines = 100
	}
	tr := d.transport()
	target := targetForHost(host)
	p := pathsForHost(dep, host)

	var script string
	switch host.ServiceManager {
	case "launchd":
		script = fmt.Sprintf("tail -n %d %s %s 2>/dev/null || true\n", lines, shellSingleQuote(p.stdoutLog), shellSingleQuote(p.stderrLog))
	case "systemd":
		if host.User == "root" {
			script = fmt.Sprintf("journalctl -u %s -n %d --no-pager\n", shellSingleQuote(host.UnitName), lines)
		} else {
			script = fmt.Sprintf("journalctl --user -u %s -n %d --no-pager\n", shellSingleQuote(host.UnitName), lines)
		}
	default:
		return "", fmt.Errorf("unsupported service manager %q", host.ServiceManager)
	}
	out, stderr, err := tr.Run(ctx, target, script)
	if err != nil {
		return "", fmt.Errorf("fetch logs for %s on %s: %w: %s", dep.Name, host.Hostname, err, strings.TrimSpace(stderr))
	}
	return out, nil
}

// RestartHost restarts the service on the remote host.
func (d hostDeployer) RestartHost(ctx context.Context, _ registry.Run, dep ir.ResolvedDeployable) error {
	if dep.Host == nil {
		return fmt.Errorf("deployable %s has no ResolvedHost metadata", dep.Name)
	}
	host := *dep.Host
	tr := d.transport()
	target := targetForHost(host)

	var script string
	switch host.ServiceManager {
	case "launchd":
		if host.User == "root" {
			script = fmt.Sprintf("set -eu\nlaunchctl kickstart -k system/%s\n", shellSingleQuote(host.UnitName))
		} else {
			script = fmt.Sprintf("set -eu\nlaunchctl kickstart -k \"gui/$(id -u)/%s\"\n", host.UnitName)
		}
	case "systemd":
		if host.User == "root" {
			script = fmt.Sprintf("set -eu\nsystemctl restart %s\n", shellSingleQuote(host.UnitName))
		} else {
			script = fmt.Sprintf("set -eu\nsystemctl --user restart %s\n", shellSingleQuote(host.UnitName))
		}
	default:
		return fmt.Errorf("unsupported service manager %q", host.ServiceManager)
	}
	_, stderr, err := tr.Run(ctx, target, script)
	if err != nil {
		return fmt.Errorf("restart %s on %s: %w: %s", host.UnitName, host.Hostname, err, strings.TrimSpace(stderr))
	}
	return nil
}

// UninstallHost idempotently stops and removes the remote service, its unit,
// wrapper, env file, and release symlink.
func (d hostDeployer) UninstallHost(ctx context.Context, _ registry.Run, dep ir.ResolvedDeployable) error {
	if dep.Host == nil {
		return fmt.Errorf("deployable %s has no ResolvedHost metadata", dep.Name)
	}
	host := *dep.Host
	tr := d.transport()
	target := targetForHost(host)
	p := pathsForHost(dep, host)

	var b strings.Builder
	b.WriteString("set -eu\n")
	switch host.ServiceManager {
	case "launchd":
		if host.User == "root" {
			fmt.Fprintf(&b, "launchctl bootout system/%s 2>/dev/null || true\n", shellSingleQuote(host.UnitName))
		} else {
			fmt.Fprintf(&b, "AGENT=\"$HOME/Library/LaunchAgents/%s.plist\"\n", host.UnitName)
			fmt.Fprintf(&b, "launchctl bootout \"gui/$(id -u)/%s\" 2>/dev/null || true\n", host.UnitName)
			b.WriteString("rm -f \"$AGENT\"\n")
		}
	case "systemd":
		if host.User == "root" {
			fmt.Fprintf(&b, "systemctl disable --now %s 2>/dev/null || true\n", shellSingleQuote(host.UnitName))
			fmt.Fprintf(&b, "rm -f %s\n", shellSingleQuote(p.unitPath))
			b.WriteString("systemctl daemon-reload 2>/dev/null || true\n")
		} else {
			fmt.Fprintf(&b, "UNIT=\"$HOME/.config/systemd/user/%s\"\n", host.UnitName)
			fmt.Fprintf(&b, "systemctl --user disable --now %s 2>/dev/null || true\n", shellSingleQuote(host.UnitName))
			b.WriteString("rm -f \"$UNIT\"\n")
			b.WriteString("systemctl --user daemon-reload 2>/dev/null || true\n")
		}
	}
	if host.TailscaleServe && host.Port > 0 {
		fmt.Fprintf(&b, "tailscale serve --https=443 off 2>/dev/null || true\n")
	}
	fmt.Fprintf(&b, "rm -f %s %s %s %s\n",
		shellSingleQuote(p.unitPath),
		shellSingleQuote(p.wrapper),
		shellSingleQuote(p.envFile),
		shellSingleQuote(p.binLink),
	)
	_, stderr, err := tr.Run(ctx, target, b.String())
	if err != nil {
		return fmt.Errorf("uninstall %s on %s: %w: %s", host.UnitName, host.Hostname, err, strings.TrimSpace(stderr))
	}
	return nil
}

func reloadUnitScript(host ir.ResolvedHost, p hostPaths) string {
	var b strings.Builder
	switch host.ServiceManager {
	case "launchd":
		if host.User == "root" {
			fmt.Fprintf(&b, "launchctl bootout system/%s 2>/dev/null || true\n", shellSingleQuote(host.UnitName))
			fmt.Fprintf(&b, "launchctl bootstrap system %s\n", shellSingleQuote(p.unitPath))
			fmt.Fprintf(&b, "launchctl kickstart -k system/%s\n", shellSingleQuote(host.UnitName))
		} else {
			b.WriteString("mkdir -p \"$HOME/Library/LaunchAgents\"\n")
			fmt.Fprintf(&b, "AGENT=\"$HOME/Library/LaunchAgents/%s.plist\"\n", host.UnitName)
			fmt.Fprintf(&b, "ln -sfn %s \"$AGENT\"\n", shellSingleQuote(p.unitPath))
			fmt.Fprintf(&b, "launchctl bootout \"gui/$(id -u)/%s\" 2>/dev/null || true\n", host.UnitName)
			b.WriteString("launchctl bootstrap \"gui/$(id -u)\" \"$AGENT\"\n")
			fmt.Fprintf(&b, "launchctl kickstart -k \"gui/$(id -u)/%s\"\n", host.UnitName)
		}
	case "systemd":
		if host.User == "root" {
			b.WriteString("systemctl daemon-reload\n")
			fmt.Fprintf(&b, "systemctl enable --now %s\n", shellSingleQuote(host.UnitName))
			fmt.Fprintf(&b, "systemctl restart %s\n", shellSingleQuote(host.UnitName))
		} else {
			b.WriteString("mkdir -p \"$HOME/.config/systemd/user\"\n")
			fmt.Fprintf(&b, "UNIT=\"$HOME/.config/systemd/user/%s\"\n", host.UnitName)
			fmt.Fprintf(&b, "ln -sfn %s \"$UNIT\"\n", shellSingleQuote(p.unitPath))
			b.WriteString("systemctl --user daemon-reload\n")
			fmt.Fprintf(&b, "systemctl --user enable --now %s\n", shellSingleQuote(host.UnitName))
			fmt.Fprintf(&b, "systemctl --user restart %s\n", shellSingleQuote(host.UnitName))
		}
	}
	if host.TailscaleServe && host.Port > 0 {
		fmt.Fprintf(&b, "tailscale serve --bg http://127.0.0.1:%d\n", host.Port)
	}
	return b.String()
}

func releaseDigestFromPath(relPath string) string {
	// Expected path: <installDir>/releases/<shortDigest>/<slug>
	dir := path.Base(path.Dir(relPath))
	if dir == "" || dir == "." || dir == "/" {
		return ""
	}
	return dir
}

func logf(w io.Writer, format string, args ...any) {
	if w != nil {
		_, _ = fmt.Fprintf(w, format, args...)
	}
}
