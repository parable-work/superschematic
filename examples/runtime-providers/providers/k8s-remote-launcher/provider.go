// Package k8sremotelauncher is the reference zero-backchannel Kubernetes
// RemoteAgentLauncher provider (#930): digest-pinned container images,
// immutable per-attempt Secrets, automountServiceAccountToken=false,
// activeDeadlineSeconds=maxLifetimeSeconds, and label-based single-instance
// convergence. Ships with an offline in-memory KubeClient for tests.
package k8sremotelauncher

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"go.uber.org/zap"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
)

const (
	LabelAgentID   = "superschematic.dev/agent-id"
	LabelAttemptID = "superschematic.dev/attempt-id"
	LabelRunID     = "superschematic.dev/run-id"
)

// KubeMetadata is Kubernetes object metadata.
type KubeMetadata struct {
	Name      string            `json:"name"`
	Namespace string            `json:"namespace"`
	Labels    map[string]string `json:"labels"`
}

// KubeSecretManifest is an immutable per-attempt Kubernetes v1 Secret.
type KubeSecretManifest struct {
	APIVersion string            `json:"apiVersion"`
	Kind       string            `json:"kind"`
	Immutable  bool              `json:"immutable"`
	Metadata   KubeMetadata      `json:"metadata"`
	Type       string            `json:"type"`
	StringData map[string]string `json:"stringData"`
}

// KubeEnvVar is a non-secret container environment entry.
type KubeEnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// KubeEnvFromSecret mounts an immutable Secret by name.
type KubeEnvFromSecret struct {
	SecretRef struct {
		Name string `json:"name"`
	} `json:"secretRef"`
}

// KubeContainer is the agent container inside a Job's PodSpec.
type KubeContainer struct {
	Name    string              `json:"name"`
	Image   string              `json:"image"`
	Command []string            `json:"command,omitempty"`
	Env     []KubeEnvVar        `json:"env,omitempty"`
	EnvFrom []KubeEnvFromSecret `json:"envFrom,omitempty"`
}

// KubePodSpec is the hardened Pod template spec.
type KubePodSpec struct {
	RestartPolicy                string          `json:"restartPolicy"`
	AutomountServiceAccountToken bool            `json:"automountServiceAccountToken"`
	ActiveDeadlineSeconds        int64           `json:"activeDeadlineSeconds"`
	Containers                   []KubeContainer `json:"containers"`
}

// KubeJobManifest is a batch/v1 Job manifest enforcing substrate TTL and secret isolation.
type KubeJobManifest struct {
	APIVersion string       `json:"apiVersion"`
	Kind       string       `json:"kind"`
	Metadata   KubeMetadata `json:"metadata"`
	Spec       struct {
		BackoffLimit            int32 `json:"backoffLimit"`
		ActiveDeadlineSeconds   int64 `json:"activeDeadlineSeconds"`
		TTLSecondsAfterFinished int32 `json:"ttlSecondsAfterFinished"`
		Template                struct {
			Metadata struct {
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Spec KubePodSpec `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
}

// KubeActiveJob represents a live Job tracked by a KubeClient.
type KubeActiveJob struct {
	Name      string
	AttemptID string
	AgentID   string
	Job       KubeJobManifest
}

// KubeClient abstracts the Kubernetes API operations needed for one-way remote launch.
type KubeClient interface {
	FindActiveJob(ctx context.Context, namespace, agentID string) (*KubeActiveJob, error)
	CreateSecret(ctx context.Context, secret KubeSecretManifest) error
	DeleteSecret(ctx context.Context, namespace, name string) error
	CreateJob(ctx context.Context, job KubeJobManifest, singleInstance bool) (created bool, existing *KubeActiveJob, err error)
}

// MemoryKubeClient is a concurrency-safe offline KubeClient for tests and local demos.
type MemoryKubeClient struct {
	mu             sync.Mutex
	Secrets        map[string]KubeSecretManifest
	Jobs           map[string]KubeActiveJob
	DeletedSecrets []string
}

// NewMemoryKubeClient returns an empty MemoryKubeClient.
func NewMemoryKubeClient() *MemoryKubeClient {
	return &MemoryKubeClient{
		Secrets: map[string]KubeSecretManifest{},
		Jobs:    map[string]KubeActiveJob{},
	}
}

func (m *MemoryKubeClient) FindActiveJob(_ context.Context, namespace, agentID string) (*KubeActiveJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.Jobs {
		if j.Job.Metadata.Namespace == namespace && j.AgentID == agentID {
			cp := j
			return &cp, nil
		}
	}
	return nil, nil
}

func (m *MemoryKubeClient) CreateSecret(_ context.Context, secret KubeSecretManifest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := secret.Metadata.Namespace + "/" + secret.Metadata.Name
	if _, exists := m.Secrets[key]; exists {
		return fmt.Errorf("k8s secret %s already exists", key)
	}
	m.Secrets[key] = secret
	return nil
}

func (m *MemoryKubeClient) DeleteSecret(_ context.Context, namespace, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := namespace + "/" + name
	delete(m.Secrets, key)
	m.DeletedSecrets = append(m.DeletedSecrets, key)
	return nil
}

func (m *MemoryKubeClient) CreateJob(_ context.Context, job KubeJobManifest, singleInstance bool) (bool, *KubeActiveJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ns := job.Metadata.Namespace
	agentID := job.Metadata.Labels[LabelAgentID]
	attemptID := job.Metadata.Labels[LabelAttemptID]
	if singleInstance {
		for _, j := range m.Jobs {
			if j.Job.Metadata.Namespace == ns && j.AgentID == agentID {
				cp := j
				return false, &cp, nil
			}
		}
	}
	key := ns + "/" + job.Metadata.Name
	m.Jobs[key] = KubeActiveJob{Name: job.Metadata.Name, AttemptID: attemptID, AgentID: agentID, Job: job}
	return true, nil, nil
}

var nonKubeChar = regexp.MustCompile(`[^a-z0-9-]+`)

func sanitizeKubeName(raw string) string {
	s := strings.ToLower(raw)
	s = nonKubeChar.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if s == "" {
		s = "agent"
	}
	if len(s) > 48 {
		s = s[:48]
	}
	return strings.TrimRight(s, "-")
}

// BuildKubeLaunchManifests builds the immutable per-attempt Secret and hardened
// batch/v1 Job manifest for a validated RemoteAgentLaunchSpec.
func BuildKubeLaunchManifests(namespace string, spec providers.RemoteAgentLaunchSpec, attemptID string) (*KubeSecretManifest, KubeJobManifest) {
	slug := sanitizeKubeName(spec.AgentID + "-" + attemptID)
	jobName := "agent-" + slug
	if len(jobName) > 63 {
		jobName = strings.TrimRight(jobName[:63], "-")
	}
	secretName := "agent-sec-" + slug
	if len(secretName) > 63 {
		secretName = strings.TrimRight(secretName[:63], "-")
	}
	labels := map[string]string{
		LabelAgentID:   spec.AgentID,
		LabelAttemptID: attemptID,
		LabelRunID:     spec.RunID,
	}

	var secret *KubeSecretManifest
	if len(spec.Secrets) > 0 {
		data := make(map[string]string, len(spec.Secrets))
		for k, v := range spec.Secrets {
			data[k] = v.Reveal()
		}
		secret = &KubeSecretManifest{
			APIVersion: "v1",
			Kind:       "Secret",
			Immutable:  true,
			Metadata:   KubeMetadata{Name: secretName, Namespace: namespace, Labels: labels},
			Type:       "Opaque",
			StringData: data,
		}
	}

	envKeys := make([]string, 0, len(spec.Env))
	for k := range spec.Env {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	envList := make([]KubeEnvVar, 0, len(envKeys))
	for _, k := range envKeys {
		envList = append(envList, KubeEnvVar{Name: k, Value: spec.Env[k]})
	}

	container := KubeContainer{
		Name:    "agent",
		Image:   spec.Image,
		Command: append([]string(nil), spec.Command...),
		Env:     envList,
	}
	if secret != nil {
		var ef KubeEnvFromSecret
		ef.SecretRef.Name = secretName
		container.EnvFrom = []KubeEnvFromSecret{ef}
	}

	var job KubeJobManifest
	job.APIVersion = "batch/v1"
	job.Kind = "Job"
	job.Metadata = KubeMetadata{Name: jobName, Namespace: namespace, Labels: labels}
	job.Spec.BackoffLimit = 0
	job.Spec.ActiveDeadlineSeconds = int64(spec.MaxLifetimeSeconds)
	job.Spec.TTLSecondsAfterFinished = 300
	job.Spec.Template.Metadata.Labels = labels
	job.Spec.Template.Spec = KubePodSpec{
		RestartPolicy:                "Never",
		AutomountServiceAccountToken: false,
		ActiveDeadlineSeconds:        int64(spec.MaxLifetimeSeconds),
		Containers:                   []KubeContainer{container},
	}
	return secret, job
}

// Launcher implements providers.RemoteAgentLauncher against any KubeClient.
type Launcher struct {
	namespace    string
	defaultImage string
	client       KubeClient
	log          *zap.Logger
	seq          atomic.Int64
}

// New constructs a Kubernetes RemoteAgentLauncher over client.
func New(namespace, defaultImage string, client KubeClient, logger *zap.Logger) *Launcher {
	if strings.TrimSpace(namespace) == "" {
		namespace = "default"
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Launcher{namespace: namespace, defaultImage: defaultImage, client: client, log: logger}
}

// ProtocolVersion returns the supported remote agent launch protocol version.
func (l *Launcher) ProtocolVersion() int { return providers.RemoteAgentProtocolVersion }

// Launch validates spec fail-closed, creates an immutable per-attempt Secret,
// and creates or converges a hardened Kubernetes Job (#930).
func (l *Launcher) Launch(ctx context.Context, spec providers.RemoteAgentLaunchSpec) (providers.RemoteAgentLaunchResult, error) {
	if spec.Image == "" {
		spec.Image = l.defaultImage
	}
	if err := providers.ValidateRemoteAgentLaunchSpec(spec, l.ProtocolVersion(), true); err != nil {
		return providers.RemoteAgentLaunchResult{}, err
	}
	if spec.SingleInstance {
		existing, err := l.client.FindActiveJob(ctx, l.namespace, spec.AgentID)
		if err != nil {
			return providers.RemoteAgentLaunchResult{}, err
		}
		if existing != nil {
			l.log.Info("remote agent launch converged to existing job",
				zap.String("agentId", spec.AgentID),
				zap.String("attemptId", existing.AttemptID),
				zap.Bool("converged", true),
			)
			return providers.RemoteAgentLaunchResult{AttemptID: existing.AttemptID, Converged: true}, nil
		}
	}

	attemptID := strings.TrimSpace(spec.AttemptID)
	if attemptID == "" {
		attemptID = fmt.Sprintf("att-%d", l.seq.Add(1))
	}
	secret, job := BuildKubeLaunchManifests(l.namespace, spec, attemptID)
	if secret != nil {
		if err := l.client.CreateSecret(ctx, *secret); err != nil {
			return providers.RemoteAgentLaunchResult{}, err
		}
	}
	created, existing, err := l.client.CreateJob(ctx, job, spec.SingleInstance)
	if err != nil {
		if secret != nil {
			_ = l.client.DeleteSecret(ctx, l.namespace, secret.Metadata.Name)
		}
		return providers.RemoteAgentLaunchResult{}, err
	}
	if !created && existing != nil {
		if secret != nil {
			_ = l.client.DeleteSecret(ctx, l.namespace, secret.Metadata.Name)
		}
		return providers.RemoteAgentLaunchResult{AttemptID: existing.AttemptID, Converged: true}, nil
	}

	secretNames := make([]string, 0, len(spec.Secrets))
	for k := range spec.Secrets {
		secretNames = append(secretNames, k)
	}
	sort.Strings(secretNames)
	l.log.Info("remote agent job launched",
		zap.String("agentId", spec.AgentID),
		zap.String("runId", spec.RunID),
		zap.String("attemptId", attemptID),
		zap.String("namespace", l.namespace),
		zap.Int64("activeDeadlineSeconds", job.Spec.ActiveDeadlineSeconds),
		zap.Strings("secretKeys", secretNames),
	)
	return providers.RemoteAgentLaunchResult{AttemptID: attemptID, Converged: false}, nil
}

// Definition is the provider a Go server links.
func Definition() providers.Definition {
	return providers.MustDefine(providers.Definition{
		Name:       "k8s-remote-launcher",
		Implements: providers.RemoteLauncher,
		Config: map[string]providers.SettingSpec{
			"NAMESPACE":     {Optional: true, Description: "Kubernetes namespace for remote agent Jobs and Secrets; defaults to default."},
			"DEFAULT_IMAGE": {Optional: true, Description: "Default digest-pinned container image (<repo>@sha256:<64-hex>) when a spec omits image."},
		},
		Create: func(_ context.Context, settings providers.Settings, pc providers.Context) (any, error) {
			ns, _, err := settings.OptionalText("NAMESPACE")
			if err != nil {
				return nil, err
			}
			img, _, err := settings.OptionalText("DEFAULT_IMAGE")
			if err != nil {
				return nil, err
			}
			return New(ns, img, NewMemoryKubeClient(), pc.Logger), nil
		},
	})
}
