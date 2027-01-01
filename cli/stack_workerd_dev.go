package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/childenv"
	"github.com/parable-work/superschematic/internal/console"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/stack/local"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/procexec"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

const (
	workerdTargetName     = "workerd"
	workerdDevDefaultPort = 8080
	workerdAdminD1Path    = "/__superschematic/admin/d1-migrate"
	workerdDevMigrateEnv  = workerdconfig.MigrateTokenBinding
	workerdBinaryEnvVar   = "SUPERSCHEMATIC_WORKERD"
	workerdCapnpFile      = "workerd.capnp"
)

// runStackDevWorkerd runs an environment targeting `workerd` directly on this
// machine using the generated composed (`wrangler.jsonc`, or `workerd.capnp`
// when it reaches Postgres) or multi-isolate (`workerd.capnp`) bundle, with
// local D1/R2/DO state persisted under the environment's state directory until
// Ctrl-C. What env places off the target, on a managed host say, it does not
// run. A Postgres database is the caller's: stack dev neither starts nor
// migrates one, and wants its connection string in the variable the bundle
// reads it from. It serves the console over the D1 databases' files
// (workerdConsoleLive) unless --console-port is 0.
func runStackDevWorkerd(cmd *cobra.Command, p *stackProject, env *ir.ResolvedEnvironment, flags *stackDevFlags) error {
	out := cmd.OutOrStdout()
	stateDir, err := local.EnsureStateDir(p.schemasRoot, env.Stack, env.Environment)
	if err != nil {
		return err
	}
	// The console keeps stack dev's lines, and workerd's as the lines of
	// console.WorkerdProcess.
	consoleAt, err := consolePort(flags, p.schemasRoot, env)
	if err != nil {
		return err
	}
	var output *console.OutputLog
	workerdOut, workerdErr := out, cmd.ErrOrStderr()
	if consoleAt > 0 {
		output = console.NewOutputLog(0)
		out = output.Tee(out)
		workerdOut = output.TeeProcess(workerdOut, console.WorkerdProcess)
		workerdErr = output.TeeProcess(workerdErr, console.WorkerdProcess)
	}
	dataDir := filepath.Join(stateDir, "workerd-data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}

	bundleDir := servergen.WorkerdDir(p.outputRoot, env.Stack, env.Environment)
	bundleScript := filepath.Join(bundleDir, "bundle.ts")
	elsewhere := workerdElsewhere(env)
	if _, err := os.Stat(bundleScript); err != nil {
		if errors.Is(err, os.ErrNotExist) && elsewhere != "" {
			return fmt.Errorf("stack dev has nothing to run: environment %s runs nothing on the workerd target, so the build writes no bundle for it. Not on the target: %s", env.Environment, elsewhere)
		}
		return fmt.Errorf("workerd bundle not found at %s (run `superschematic stack build` first): %w", bundleDir, err)
	}

	if err := checkWorkerdPostgresURLs(env, os.Getenv); err != nil {
		return err
	}

	bunBin, err := exec.LookPath("bun")
	if err != nil {
		return fmt.Errorf("bun is required on PATH to bundle %s: %w", bundleDir, err)
	}
	workerdBin, err := findWorkerdDevBinary(p.dir, p.outputRoot)
	if err != nil {
		return err
	}

	ctx, stop := interruptible(cmd)
	defer stop()

	// The build rewrote the servers' packages, and with them the links to
	// what they import, so the workspace is installed again, as the local
	// target does before it runs a TypeScript server.
	if err := (&local.Provisioner{Out: out}).InstallWorkspace(ctx, p.outputRoot, bunBin); err != nil {
		return err
	}

	_, _ = fmt.Fprintf(out, "Bundling workerd environment %s/%s...\n", env.Stack, env.Environment)
	// The bundle runs the build's plugins over the project's code, so it
	// gets no credential in its environment and a scratch home (childenv,
	// D47), as a deploy's bundle does.
	childEnv, cleanupChildEnv, err := childenv.Environ()
	if err != nil {
		return err
	}
	buildCmd := exec.CommandContext(ctx, bunBin, "bundle.ts", "./dist")
	buildCmd.Dir, buildCmd.Env = bundleDir, childEnv
	buildOut, err := buildCmd.CombinedOutput()
	cleanupChildEnv()
	if err != nil {
		return fmt.Errorf("bun bundle.ts ./dist in %s: %w\n%s", bundleDir, err, strings.TrimSpace(string(buildOut)))
	}

	port := workerdDevDefaultPort
	if env.Values != nil {
		if n, ok := env.Values["port"].(float64); ok && int(n) > 0 {
			port = int(n)
		}
	}
	isolateMode, _ := env.Values["isolateMode"].(string)
	isMultiIsolate := isolateMode == "multi-isolate"

	migrateToken := strings.TrimSpace(os.Getenv(workerdDevMigrateEnv))
	if migrateToken == "" {
		migrateToken = randomHexToken(24)
	}

	var args []string
	var configLabel string
	// The variable the bundle's configuration reads the token from: a
	// composed one binds it as a secret, a multi-isolate one by its name.
	tokenEnv := workerdconfig.SecretEnvVar(workerdconfig.MigrateTokenSecret)
	capnpPath := filepath.Join(bundleDir, workerdCapnpFile)
	hasCapnp, err := workerdHasCapnp(bundleDir)
	if err != nil {
		return err
	}
	switch {
	case isMultiIsolate:
		disks, err := workerdDiskArgs(capnpPath, dataDir, workerdconfig.IsolateDisks())
		if err != nil {
			return err
		}
		args = append([]string{
			"serve", "--experimental",
			"--socket-addr", fmt.Sprintf("http=127.0.0.1:%d", port),
		}, append(disks, capnpPath)...)
		configLabel = "workerd.capnp (multi-isolate)"
		tokenEnv = workerdconfig.MigrateTokenBinding
	case hasCapnp:
		disks, err := workerdDiskArgs(capnpPath, dataDir, workerdconfig.ComposedDisks(false))
		if err != nil {
			return err
		}
		args = append([]string{
			"serve", "--experimental",
			"--socket-addr", fmt.Sprintf("http=127.0.0.1:%d", port),
		}, append(disks, capnpPath)...)
		configLabel = "workerd.capnp (composed)"
	default:
		wranglerPath := filepath.Join(bundleDir, "wrangler.jsonc")
		args = []string{
			"serve", "--experimental",
			"--socket-addr", fmt.Sprintf("http=127.0.0.1:%d", port),
			"--data-dir", dataDir,
			wranglerPath,
		}
		configLabel = "wrangler.jsonc (composed)"
	}

	run := exec.Command(workerdBin, args...)
	run.Dir = bundleDir
	run.Env = append(os.Environ(), tokenEnv+"="+migrateToken)
	run.Stdout = workerdOut
	run.Stderr = workerdErr
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	process, err := startWorkerdDev(ctx, run, baseURL)
	if err != nil {
		return err
	}

	// Apply local D1 SQLite migrations via the live admin hook so the dev
	// database always matches the current schema.
	modelsDir := workerdModels(stateDir, isMultiIsolate)
	hosted, err := migrateWorkerdDevD1Databases(ctx, out, p, env, modelsDir, baseURL, migrateToken)
	if err != nil {
		return errors.Join(err, stopWorkerdDev(process))
	}

	_, _ = fmt.Fprintf(out, "\nStack %s environment %s running on workerd (%s):\n  url     %s\n  data    %s\n",
		env.Stack, env.Environment, configLabel, baseURL, dataDir)
	if elsewhere != "" {
		_, _ = fmt.Fprintf(out, "  not run %s\n", elsewhere)
	}
	_, _ = fmt.Fprint(out, "Press Ctrl-C to stop.\n")
	// The console reads the D1 databases' files workerd holds, and
	// changes nothing.
	if consoleAt > 0 {
		files, err := workerdD1Files(env, bundleDir, dataDir, isMultiIsolate)
		if err != nil {
			_, _ = fmt.Fprintf(out, "\nConsole: not served (the D1 databases' files: %v); the environment runs without it\n", err)
		} else {
			live := workerdConsoleLive{
				files:  local.SQLiteFiles{Environment: env, Files: files},
				models: modelsDir,
			}
			defer startConsole(ctx, out, consoleAt, workerdConsoleEnvironment(env), hosted, live, output)()
		}
	}

	var runErr error
	select {
	case <-process.Done():
		runErr = process.Err()
		if runErr == nil {
			runErr = fmt.Errorf("workerd stopped before Ctrl-C")
		}
	case <-ctx.Done():
		_, _ = fmt.Fprintf(out, "\nStopping stack %s environment %s\n", env.Stack, env.Environment)
		if err := stopWorkerdDev(process); err != nil {
			runErr = fmt.Errorf("workerd: %w", err)
		}
	}

	if flags.removeData {
		if err := os.RemoveAll(dataDir); err != nil {
			runErr = errors.Join(runErr, err)
		}
		if err := os.RemoveAll(filepath.Join(stateDir, workerdModelsDir)); err != nil {
			runErr = errors.Join(runErr, err)
		}
	}
	return runErr
}

// workerdHasCapnp reports whether the bundle in dir is configured by a
// workerd.capnp, as a multi-isolate one is and a composed one that reaches
// Postgres, and not by a wrangler.jsonc.
func workerdHasCapnp(dir string) (bool, error) {
	_, err := os.Stat(filepath.Join(dir, workerdCapnpFile))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// workerdDiskArgs points each of the disk services the bundle's
// workerd.capnp defines at its directory under dataDir, which it makes:
// workerd refuses to start without one. The configuration names directories
// of the bundle's data/, where its image keeps the data, but each build
// deletes the bundle. A composed bundle's are the ones where workerd keeps
// the same data for a wrangler.jsonc.
func workerdDiskArgs(capnpPath, dataDir string, disks []workerdconfig.Disk) ([]string, error) {
	config, err := os.ReadFile(capnpPath)
	if err != nil {
		return nil, err
	}
	var args []string
	for _, disk := range disks {
		if !bytes.Contains(config, []byte("(name = "+workerdconfig.CapnpQuote(disk.Service)+", ")) {
			continue
		}
		dir := filepath.Join(dataDir, filepath.FromSlash(disk.Dir))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		args = append(args, "--directory-path", disk.Service+"="+dir)
	}
	return args, nil
}

// checkWorkerdPostgresURLs refuses an environment with a Postgres database
// whose connection string is not in the variable its bundle reads it from:
// its servers would stop as they load.
func checkWorkerdPostgresURLs(env *ir.ResolvedEnvironment, getenv func(string) string) error {
	if env.Resources == nil {
		return nil
	}
	var missing []string
	for _, node := range env.Resources.Resources {
		if node == nil {
			continue
		}
		secret, _ := node.Properties["urlSecret"].(string)
		if secret == "" || strings.TrimSpace(getenv(workerdconfig.SecretEnvVar(secret))) != "" {
			continue
		}
		missing = append(missing, fmt.Sprintf("%s (the database of %v)", workerdconfig.SecretEnvVar(secret), node.Properties["service"]))
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("environment %s reaches Postgres, which stack dev neither starts nor migrates on the workerd target; set each connection string: %s", env.Environment, strings.Join(missing, ", "))
}

// workerdElsewhere names what env runs off the workerd target, which is in
// no bundle and which stack dev does not run, each with its platform.
func workerdElsewhere(env *ir.ResolvedEnvironment) string {
	var out []string
	for _, d := range env.Deployables {
		if d.Kind.RollsOut() && servergen.OffWorkerd(env, d) {
			out = append(out, fmt.Sprintf("%s (%s)", d.Name, d.Platform))
		}
	}
	return strings.Join(out, ", ")
}

func findWorkerdDevBinary(dirs ...string) (string, error) {
	if p := strings.TrimSpace(os.Getenv(workerdBinaryEnvVar)); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
		return "", fmt.Errorf("%s=%q not found", workerdBinaryEnvVar, p)
	}
	if p, err := exec.LookPath("workerd"); err == nil {
		return p, nil
	}
	for _, start := range dirs {
		if start == "" {
			continue
		}
		cur, err := filepath.Abs(start)
		if err != nil {
			continue
		}
		for {
			cand := filepath.Join(cur, "node_modules", ".bin", "workerd")
			if _, err := os.Stat(cand); err == nil {
				return cand, nil
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	return "", fmt.Errorf("workerd binary not found on PATH or node_modules/.bin (install workerd or set %s)", workerdBinaryEnvVar)
}

func startWorkerdDev(ctx context.Context, run *exec.Cmd, baseURL string) (*procexec.Process, error) {
	process, err := procexec.StartGroup(run)
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", run.Path, err)
	}
	if err := waitForWorkerdDevReady(ctx, process, baseURL); err != nil {
		return nil, errors.Join(err, stopWorkerdDev(process))
	}
	return process, nil
}

func stopWorkerdDev(process *procexec.Process) error {
	if err := process.Stop(devStopTimeout); err != nil {
		return err
	}
	// A workerd stopped by a signal normally exits with a nonzero status.
	err := process.Err()
	if _, ok := errors.AsType[*exec.ExitError](err); ok {
		return nil
	}
	return err
}

func waitForWorkerdDevReady(ctx context.Context, process *procexec.Process, baseURL string) error {
	client := &http.Client{Timeout: 2 * time.Second}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case <-process.Done():
			if err := process.Err(); err != nil {
				return fmt.Errorf("workerd exited before becoming ready: %w", err)
			}
			return errors.New("workerd exited before becoming ready")
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("workerd did not become ready at %s within 15s", baseURL)
		case <-ticker.C:
			for _, path := range []string{"/readyz", "/healthz"} {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+path, nil)
				if err != nil {
					return err
				}
				resp, err := client.Do(req)
				if err == nil {
					_ = resp.Body.Close()
					if resp.StatusCode >= 200 && resp.StatusCode < 500 {
						return nil
					}
				}
			}
		}
	}
}

func migrateWorkerdDevD1Databases(
	ctx context.Context,
	out io.Writer,
	p *stackProject,
	env *ir.ResolvedEnvironment,
	modelsDir, baseURL, token string,
) (map[string]console.Service, error) {
	hosted := map[string]console.Service{}
	var d1Services []struct {
		deployable string
		service    string
		binding    string
	}
	edgesByID := map[string]*ir.Edge{}
	for _, e := range env.Edges {
		edgesByID[e.ID] = e
	}
	findBinding := func(dbDep, svc string) string {
		for _, d := range env.Deployables {
			for _, b := range d.Bindings {
				if b.Source != ir.BindingDerived {
					continue
				}
				e := edgesByID[b.Edge]
				if e != nil && e.Kind == ir.EdgeSQL && e.To == dbDep && e.Service.Name == svc {
					return b.Field
				}
			}
		}
		return ir.EnvName(svc)
	}
	for _, d := range env.Deployables {
		if d.Kind != ir.DeployableDatabase || d.Dialect != "sqlite" {
			continue
		}
		for _, svc := range d.Services {
			d1Services = append(d1Services, struct {
				deployable string
				service    string
				binding    string
			}{
				deployable: d.Name,
				service:    svc.Name,
				binding:    findBinding(d.Name, svc.Name),
			})
		}
	}
	if len(d1Services) == 0 {
		return hosted, nil
	}

	version, err := openSchemaVersion(p.servicesRoot, p.names, p.reg)
	if err != nil {
		return nil, err
	}
	defer version.close()

	client := &http.Client{Timeout: 30 * time.Second}
	for _, item := range d1Services {
		to, err := version.model(item.service, sqlmigrate.SQLite)
		if err != nil {
			return nil, fmt.Errorf("load SQLite model for %s: %w", item.service, err)
		}
		if err := applyWorkerdDevD1Migration(ctx, client, out, modelsDir, baseURL, token, item.service, item.binding, to); err != nil {
			return nil, err
		}
		// model loaded the schema, so this reads it back; the console
		// describes each D1 database with both.
		schema, _, err := version.load(item.service)
		if err != nil {
			return nil, err
		}
		hosted[item.service] = console.Service{Schema: schema, Model: to}
	}
	return hosted, nil
}

func applyWorkerdDevD1Migration(
	ctx context.Context,
	client *http.Client,
	out io.Writer,
	modelsDir, baseURL, token, service, binding string,
	to *sqlmigrate.Model,
) error {
	if err := os.MkdirAll(modelsDir, 0o755); err != nil {
		return err
	}
	modelPath := filepath.Join(modelsDir, service+".model.json")
	var from *sqlmigrate.Model
	if prevBytes, err := os.ReadFile(modelPath); err == nil {
		var m sqlmigrate.Model
		if err := json.Unmarshal(prevBytes, &m); err == nil {
			from = &m
		}
	}

	plan, err := sqlmigrate.Diff(from, to, sqlmigrate.Options{})
	if err != nil {
		return fmt.Errorf("plan D1 migration for %s: %w", service, err)
	}
	var stmts []string
	for _, step := range plan.Steps {
		for _, s := range step.Statements {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				stmts = append(stmts, trimmed)
			}
		}
	}
	if len(stmts) == 0 {
		return nil
	}

	payload, err := json.Marshal(struct {
		Binding    string   `json:"binding"`
		Statements []string `json:"statements"`
	}{
		Binding:    binding,
		Statements: stmts,
	})
	if err != nil {
		return err
	}
	endpoint := strings.TrimRight(baseURL, "/") + workerdAdminD1Path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("apply D1 migration for %s via %s: %w", service, endpoint, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("apply D1 migration for %s returned %d: %s", service, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	modelJSON, err := json.Marshal(to)
	if err != nil {
		return err
	}
	if err := os.WriteFile(modelPath, modelJSON, 0o644); err != nil {
		return err
	}
	if out != nil {
		_, _ = fmt.Fprintf(out, "  migrated D1 %s (%d statements)\n", service, len(stmts))
	}
	return nil
}

func randomHexToken(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("dev-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
