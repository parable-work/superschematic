package gke

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/parable-work/superschematic/extensions/gcp"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
)

const (
	migrateImageName         = "superschematic-migrate"
	migrateModule            = "github.com/parable-work/superschematic/runtime/migrate/go/cmd/superschematic-migrate"
	gkeExtensionModule       = "github.com/parable-work/superschematic/extensions/gke"
	migrateMountPath         = "/var/run/superschematic-migrate"
	migrateJobTimeoutSeconds = 3600
	migrateJobTTLSeconds     = 600
	migratePollInterval      = 2 * time.Second
	migrateGzipThreshold     = 256 * 1024
)

// migrationRunner executes Superschematic SQL migrations as ephemeral,
// non-root Kubernetes batch/v1 Jobs inside the target GKE cluster.
//
// Two database authentication modes are supported:
//   - Direct Kubernetes Secret mode: when the database deployable declares
//     `migrationSecretName` and `migrationSecretKey`, the Job mounts the
//     non-secret SQL plan(s) from an ephemeral ConfigMap and injects
//     `DATABASE_URL` via `secretKeyRef`, running `superschematic-migrate apply`.
//     No credentials are placed in ConfigMaps or process arguments.
//   - Cloud SQL IAM mode (default): writes `job.json` + plan documents into an
//     ephemeral ConfigMap and runs `superschematic-migrate job` under a
//     Workload Identity Kubernetes ServiceAccount.
type migrationRunner struct{ ext Extension }

var (
	_ registry.MigrationRunner   = migrationRunner{}
	_ registry.MigrationPreparer = migrationRunner{}
)

type gkeMigrateJobDoc struct {
	Version   int                     `json:"version"`
	Phase     string                  `json:"phase"`
	CloudSQL  *gkeMigrateCloudSQL     `json:"cloudSql,omitempty"`
	Databases []*gkeMigrateTargetSpec `json:"databases"`
}

type gkeMigrateCloudSQL struct {
	Instance string `json:"instance"`
	User     string `json:"user"`
}

type gkeMigrateTargetSpec struct {
	Service    string               `json:"service"`
	Database   string               `json:"database"`
	Plan       string               `json:"plan,omitempty"`
	Privileges *gkeMigratePrivilege `json:"privileges,omitempty"`
}

type gkeMigratePrivilege struct {
	ReadWrite []string `json:"readWrite"`
}

func (e Extension) runKubectl(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	if e.Kubectl != nil {
		return e.Kubectl(ctx, stdin, args...)
	}
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("kubectl %s: %w\n%s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func (r migrationRunner) kubectlBaseArgs(v values) []string {
	var args []string
	if !v.inCluster && v.kubeContext != "" {
		args = append(args, "--context", v.kubeContext)
	}
	if v.namespace != "" {
		args = append(args, "-n", v.namespace)
	}
	return args
}

func (r migrationRunner) PrepareMigrations(ctx context.Context, run registry.Run, log io.Writer) error {
	if err := run.Check(); err != nil {
		return err
	}
	v, err := envValues(run.Environment)
	if err != nil {
		return err
	}
	_, err = r.resolveMigrateImage(ctx, run.Environment, v, log)
	return err
}

func gkeReleaseVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	version := ""
	if info.Main.Path == gkeExtensionModule {
		version = info.Main.Version
	}
	for _, dep := range info.Deps {
		if dep.Path == gkeExtensionModule {
			version = dep.Version
		}
	}
	version = strings.TrimPrefix(version, "v")
	if version == "" || version == "(devel)" || version == "0.0.0" || strings.HasPrefix(version, "0.0.0-") {
		return ""
	}
	return version
}

func gkeMigrateDockerfile(version string) string {
	return fmt.Sprintf(`ARG GO_VERSION=%[2]s

FROM golang:${GO_VERSION}-trixie AS build
ENV GOTOOLCHAIN=local CGO_ENABLED=0 GOBIN=/out GOFLAGS=-trimpath
RUN go install %[3]s@v%[1]s

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/superschematic-migrate /superschematic-migrate
ENTRYPOINT ["/superschematic-migrate"]
`, version, stack.GoVersion, migrateModule)
}

func (r migrationRunner) resolveMigrateImage(ctx context.Context, env *ir.ResolvedEnvironment, v values, log io.Writer) (string, error) {
	if log == nil {
		log = io.Discard
	}
	if envImg := strings.TrimSpace(os.Getenv(gcp.MigrateImageEnv)); envImg != "" {
		_, digest, ok := strings.Cut(envImg, "@")
		if !ok || !digestPattern.MatchString(digest) {
			return "", fmt.Errorf("gke: %s=%q must pin an immutable @sha256:... image digest", gcp.MigrateImageEnv, envImg)
		}
		return envImg, nil
	}
	version := gkeReleaseVersion()
	if version == "" {
		return "", fmt.Errorf("gke: this binary pins no release version for %s; set %s=<repository>@sha256:<digest>", migrateImageName, gcp.MigrateImageEnv)
	}
	repo := v.imageRepository + "/" + migrateImageName
	tagged := repo + ":" + version
	cloud := r.ext.cloud()
	digest, err := cloud.ImageDigest(ctx, tagged)
	if err == nil {
		return repo + "@" + digest, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("gke: look up migration image %s: %w", tagged, err)
	}
	tarBytes, err := singleFileTar("Dockerfile", []byte(gkeMigrateDockerfile(version)))
	if err != nil {
		return "", err
	}
	bucket, prefix := gcsTarget(v)
	object := prefixedObject(prefix, buildPrefix+legacyName(env.Stack)+"/"+migrateImageName+"/"+version+".tar.gz")
	if err := cloud.WriteObject(ctx, bucket, object, tarBytes); err != nil {
		return "", err
	}
	_, _ = fmt.Fprintf(log, "  build %s with Cloud Build\n", tagged)
	res, err := cloud.RunBuild(ctx, v.project, v.region, gcp.BuildSpec{
		Bucket:     bucket,
		Object:     object,
		Dockerfile: "Dockerfile",
		Image:      tagged,
		Timeout:    buildTimeout,
	})
	if err != nil {
		return "", err
	}
	if !digestPattern.MatchString(res.Digest) {
		return "", fmt.Errorf("gke: migration image build %s returned invalid digest %q", res.ID, res.Digest)
	}
	return repo + "@" + res.Digest, nil
}

func (r migrationRunner) Migrate(ctx context.Context, req registry.MigrationRequest) error {
	if err := req.Run.Check(); err != nil {
		return err
	}
	env := req.Run.Environment
	v, err := envValues(env)
	if err != nil {
		return err
	}
	log := req.Log
	if log == nil {
		log = io.Discard
	}
	logf := func(format string, args ...any) { _, _ = fmt.Fprintf(log, "  "+format+"\n", args...) }

	db := env.Deployable(req.Database)
	if db == nil || db.Kind != ir.DeployableDatabase {
		return fmt.Errorf("gke: environment %s has no database %s", env.Environment, req.Database)
	}

	image, err := r.resolveMigrateImage(ctx, env, v, log)
	if err != nil {
		return err
	}

	secretName := settingString(db.Settings, "migrationSecretName", "")
	secretKey := settingString(db.Settings, "migrationSecretKey", "")
	if (secretName != "") != (secretKey != "") {
		return fmt.Errorf("gke: database %s must set both migrationSecretName and migrationSecretKey together", req.Database)
	}

	serviceAccount, nodeSelector, tolerations := migrationPodScheduling(env, db, req.Plans)

	if secretName != "" {
		return r.runSecretApplyJobs(ctx, req, v, image, secretName, secretKey, serviceAccount, nodeSelector, tolerations, logf)
	}
	return r.runCloudSQLIAMJob(ctx, req, v, db, image, serviceAccount, nodeSelector, tolerations, logf)
}

func (r migrationRunner) runSecretApplyJobs(
	ctx context.Context,
	req registry.MigrationRequest,
	v values,
	image, secretName, secretKey, serviceAccount string,
	nodeSelector map[string]string,
	tolerations []map[string]any,
	logf func(string, ...any),
) error {
	for _, plan := range req.Plans {
		if len(plan.Plan) == 0 || plan.Steps == 0 {
			continue
		}
		sum := sha256.Sum256(plan.Plan)
		jobName := sanitizeK8sName(fmt.Sprintf("ss-mig-%s-%s-%s", legacyName(plan.Service), req.Phase, hex.EncodeToString(sum[:4])))
		cmData := map[string]string{
			"plan.json": string(plan.Plan),
		}
		args := []string{"apply", "--plan", migrateMountPath + "/plan.json", "--phase", string(req.Phase)}
		envVars := []map[string]any{{
			"name": "DATABASE_URL",
			"valueFrom": map[string]any{
				"secretKeyRef": map[string]any{
					"name": secretName,
					"key":  secretKey,
				},
			},
		}}
		logf("run GKE migration job %s for %s (%s)", jobName, plan.Service, req.Phase)
		if err := r.executeK8sJob(ctx, v, jobName, image, serviceAccount, cmData, args, envVars, nodeSelector, tolerations); err != nil {
			return fmt.Errorf("gke: %s phase on %s (%s) failed: %w", req.Phase, req.Database, plan.Service, err)
		}
		logf("GKE migration job %s succeeded", jobName)
	}
	return nil
}

func (r migrationRunner) runCloudSQLIAMJob(
	ctx context.Context,
	req registry.MigrationRequest,
	v values,
	db *ir.ResolvedDeployable,
	image, serviceAccount string,
	nodeSelector map[string]string,
	tolerations []map[string]any,
	logf func(string, ...any),
) error {
	instance, err := resolveCloudSQLInstance(req, db, v)
	if err != nil {
		return err
	}
	iamUser, err := resolveMigrationIAMUser(req.Run.Environment, req.Plans, v)
	if err != nil {
		return err
	}
	cmData := map[string]string{}
	jobDoc := &gkeMigrateJobDoc{
		Version:  1,
		Phase:    string(req.Phase),
		CloudSQL: &gkeMigrateCloudSQL{Instance: instance, User: iamUser},
	}
	existingDB := settingString(db.Settings, "existingDatabase", "")
	for _, plan := range req.Plans {
		dbName := existingDB
		if dbName == "" {
			dbName = strings.ReplaceAll(legacyName(plan.Service), "-", "_")
		}
		target := &gkeMigrateTargetSpec{
			Service:  plan.Service,
			Database: dbName,
		}
		if len(plan.Plan) > 0 && plan.Steps > 0 {
			fileName := "plan-" + legacyName(plan.Service) + ".json"
			cmData[fileName] = string(plan.Plan)
			target.Plan = fileName
		}
		var rw []string
		for _, srv := range plan.Servers {
			if dep := req.Run.Environment.Deployable(srv); dep != nil {
				if gsa := settingString(dep.Settings, "existingGsaEmail", ""); gsa != "" {
					rw = append(rw, strings.TrimSuffix(gsa, ".gserviceaccount.com"))
				}
			}
		}
		slices.Sort(rw)
		rw = slices.Compact(rw)
		if len(rw) > 0 {
			target.Privileges = &gkeMigratePrivilege{ReadWrite: rw}
		}
		jobDoc.Databases = append(jobDoc.Databases, target)
	}
	docBytes, err := json.MarshalIndent(jobDoc, "", "  ")
	if err != nil {
		return err
	}
	cmData["job.json"] = string(docBytes) + "\n"
	sum := sha256.Sum256(docBytes)
	jobName := sanitizeK8sName(fmt.Sprintf("ss-mig-%s-%s-%s", legacyName(req.Database), req.Phase, hex.EncodeToString(sum[:4])))
	args := []string{"job", "--job", migrateMountPath + "/job.json"}
	logf("run GKE migration job %s for %s (%s)", jobName, req.Database, req.Phase)
	if err := r.executeK8sJob(ctx, v, jobName, image, serviceAccount, cmData, args, nil, nodeSelector, tolerations); err != nil {
		return fmt.Errorf("gke: %s phase on %s failed: %w", req.Phase, req.Database, err)
	}
	logf("GKE migration job %s succeeded", jobName)
	return nil
}

func (r migrationRunner) executeK8sJob(
	ctx context.Context,
	v values,
	jobName, image, serviceAccount string,
	cmData map[string]string,
	containerArgs []string,
	envVars []map[string]any,
	nodeSelector map[string]string,
	tolerations []map[string]any,
) error {
	base := r.kubectlBaseArgs(v)

	plainData := make(map[string]string)
	binaryData := make(map[string]string)
	for k, val := range cmData {
		if len(val) > migrateGzipThreshold {
			var gzBuf bytes.Buffer
			zw := gzip.NewWriter(&gzBuf)
			if _, err := zw.Write([]byte(val)); err != nil {
				return fmt.Errorf("compress migration ConfigMap entry %s: %w", k, err)
			}
			if err := zw.Close(); err != nil {
				return fmt.Errorf("finalize compressed migration ConfigMap entry %s: %w", k, err)
			}
			binaryData[k] = base64.StdEncoding.EncodeToString(gzBuf.Bytes())
		} else {
			plainData[k] = val
		}
	}

	cmObj := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      jobName,
			"namespace": v.namespace,
			"labels": map[string]string{
				"app.kubernetes.io/managed-by": "superschematic",
				"app.kubernetes.io/component":  "migration",
			},
		},
	}
	if len(plainData) > 0 {
		cmObj["data"] = plainData
	}
	if len(binaryData) > 0 {
		cmObj["binaryData"] = binaryData
	}
	cmBytes, err := json.Marshal(cmObj)
	if err != nil {
		return err
	}

	container := map[string]any{
		"name":  "migrate",
		"image": image,
		"args":  containerArgs,
		"volumeMounts": []map[string]any{{
			"name":      "migration-plan",
			"mountPath": migrateMountPath,
			"readOnly":  true,
		}},
		"securityContext": map[string]any{
			"allowPrivilegeEscalation": false,
			"readOnlyRootFilesystem":   true,
			"capabilities": map[string]any{
				"drop": []string{"ALL"},
			},
		},
	}
	if len(envVars) > 0 {
		container["env"] = envVars
	}

	podSpec := map[string]any{
		"restartPolicy": "Never",
		"securityContext": map[string]any{
			"runAsNonRoot": true,
			"runAsUser":    65532,
			"runAsGroup":   65532,
			"seccompProfile": map[string]any{
				"type": "RuntimeDefault",
			},
		},
		"containers": []map[string]any{container},
		"volumes": []map[string]any{{
			"name": "migration-plan",
			"configMap": map[string]any{
				"name": jobName,
			},
		}},
	}
	if serviceAccount != "" {
		podSpec["serviceAccountName"] = serviceAccount
	} else {
		podSpec["automountServiceAccountToken"] = false
	}
	if len(nodeSelector) > 0 {
		podSpec["nodeSelector"] = nodeSelector
	}
	if len(tolerations) > 0 {
		podSpec["tolerations"] = tolerations
	}

	jobObj := map[string]any{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata": map[string]any{
			"name":      jobName,
			"namespace": v.namespace,
			"labels": map[string]string{
				"app.kubernetes.io/managed-by": "superschematic",
				"app.kubernetes.io/component":  "migration",
			},
		},
		"spec": map[string]any{
			"backoffLimit":            0,
			"activeDeadlineSeconds":   migrateJobTimeoutSeconds,
			"ttlSecondsAfterFinished": migrateJobTTLSeconds,
			"template": map[string]any{
				"metadata": map[string]any{
					"labels": map[string]string{
						"app.kubernetes.io/managed-by": "superschematic",
						"app.kubernetes.io/component":  "migration",
					},
				},
				"spec": podSpec,
			},
		},
	}
	jobBytes, err := json.Marshal(jobObj)
	if err != nil {
		return err
	}

	// Best-effort cleanup of both ephemeral ConfigMap and Job when finished.
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, _ = r.ext.runKubectl(cleanCtx, nil, append(slices.Clone(base), "delete", "job", jobName, "--ignore-not-found=true")...)
		_, _ = r.ext.runKubectl(cleanCtx, nil, append(slices.Clone(base), "delete", "configmap", jobName, "--ignore-not-found=true")...)
	}()

	// Replace any stale object from an interrupted run before creating.
	// Use `kubectl create` rather than `kubectl apply` so Kubernetes does not
	// duplicate the full plan into the last-applied-configuration annotation.
	_, _ = r.ext.runKubectl(ctx, nil, append(slices.Clone(base), "delete", "job", jobName, "--ignore-not-found=true")...)
	_, _ = r.ext.runKubectl(ctx, nil, append(slices.Clone(base), "delete", "configmap", jobName, "--ignore-not-found=true")...)
	if _, err := r.ext.runKubectl(ctx, cmBytes, append(slices.Clone(base), "create", "-f", "-")...); err != nil {
		return fmt.Errorf("create migration ConfigMap %s: %w", jobName, err)
	}
	if _, err := r.ext.runKubectl(ctx, jobBytes, append(slices.Clone(base), "create", "-f", "-")...); err != nil {
		return fmt.Errorf("create migration Job %s: %w", jobName, err)
	}

	return r.waitForJob(ctx, base, jobName)
}

func (r migrationRunner) waitForJob(ctx context.Context, base []string, jobName string) error {
	deadline := time.Now().Add(time.Duration(migrateJobTimeoutSeconds) * time.Second)
	for {
		out, err := r.ext.runKubectl(ctx, nil, append(slices.Clone(base),
			"get", "job", jobName,
			"-o", "jsonpath={.status.succeeded},{.status.failed}",
		)...)
		if err != nil {
			return fmt.Errorf("poll migration Job %s: %w", jobName, err)
		}
		parts := strings.Split(strings.TrimSpace(string(out)), ",")
		succeeded := len(parts) > 0 && parts[0] != "" && parts[0] != "0"
		failed := len(parts) > 1 && parts[1] != "" && parts[1] != "0"
		if succeeded {
			return nil
		}
		if failed {
			logs, _ := r.ext.runKubectl(ctx, nil, append(slices.Clone(base), "logs", "job/"+jobName)...)
			msg := strings.TrimSpace(string(logs))
			if msg == "" {
				return fmt.Errorf("job %s failed (no container logs available)", jobName)
			}
			return fmt.Errorf("job %s failed:\n%s", jobName, msg)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("job %s timed out after %ds", jobName, migrateJobTimeoutSeconds)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(migratePollInterval):
		}
	}
}

func migrationPodScheduling(env *ir.ResolvedEnvironment, db *ir.ResolvedDeployable, plans []registry.MigrationPlan) (string, map[string]string, []map[string]any) {
	sa := settingString(db.Settings, "migrationServiceAccountName", "")
	var nodeSelector map[string]string
	var tolerations []map[string]any
	for _, p := range plans {
		for _, srv := range p.Servers {
			dep := env.Deployable(srv)
			if dep == nil {
				continue
			}
			if sa == "" {
				if explicit := settingString(dep.Settings, "serviceAccountName", ""); explicit != "" {
					sa = explicit
				} else {
					sa = workloadResourceNameValue(dep)
				}
			}
			if nodeSelector == nil {
				if raw, ok := dep.Settings["nodeSelector"].(map[string]any); ok && len(raw) > 0 {
					nodeSelector = make(map[string]string, len(raw))
					for k, val := range raw {
						if s, ok := val.(string); ok {
							nodeSelector[k] = s
						}
					}
				}
			}
			if tolerations == nil {
				if raw, ok := dep.Settings["tolerations"].([]any); ok && len(raw) > 0 {
					for _, item := range raw {
						if m, ok := item.(map[string]any); ok {
							tolerations = append(tolerations, m)
						}
					}
				}
			}
			if sa != "" {
				return sa, nodeSelector, tolerations
			}
		}
	}
	return sa, nodeSelector, tolerations
}

func workloadResourceNameValue(d *ir.ResolvedDeployable) string {
	if r := settingString(d.Settings, "resourceName", ""); r != "" {
		return r
	}
	return legacyName(d.Name)
}

func resolveCloudSQLInstance(req registry.MigrationRequest, db *ir.ResolvedDeployable, v values) (string, error) {
	if inst := settingString(db.Settings, "existingInstance", ""); inst != "" {
		return inst, nil
	}
	if req.Outputs != nil {
		if outs, err := req.Outputs(context.Background()); err == nil {
			if node, ok := outs[req.Database+".instance"]; ok {
				if conn, ok := node["connectionName"].(string); ok && conn != "" {
					return conn, nil
				}
			}
		}
	}
	return fmt.Sprintf("%s:%s:%s", v.project, v.region, legacyName(req.Database)), nil
}

func resolveMigrationIAMUser(env *ir.ResolvedEnvironment, plans []registry.MigrationPlan, v values) (string, error) {
	for _, p := range plans {
		for _, srv := range p.Servers {
			if dep := env.Deployable(srv); dep != nil {
				if gsa := settingString(dep.Settings, "existingGsaEmail", ""); gsa != "" {
					return strings.TrimSuffix(gsa, ".gserviceaccount.com"), nil
				}
			}
		}
	}
	return fmt.Sprintf("%s-migrator@%s.iam", legacyName(env.Stack), v.project), nil
}

func sanitizeK8sName(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(raw) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	s := strings.Trim(b.String(), "-")
	if len(s) > 63 {
		s = strings.TrimRight(s[:63], "-")
	}
	if s == "" {
		return "ss-migrate"
	}
	return s
}

func singleFileTar(name string, content []byte) ([]byte, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	if err := tw.WriteHeader(&tar.Header{
		Name: name,
		Mode: 0o644,
		Size: int64(len(content)),
	}); err != nil {
		return nil, err
	}
	if _, err := tw.Write(content); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
