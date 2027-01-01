package gke

import (
	"encoding/json"
	"fmt"
)

// The registry validates settings against the platform schema before lowering.
// Decode once for the whole workload, including its sidecars, routes and
// policies. Pointers retain explicit false and zero. A nil rule slice means
// unspecified, while an empty slice explicitly denies traffic. Values forwarded
// directly to the resource graph use its JSON types, including int-or-string ports.
func decodeWorkloadSettings(settings map[string]any) (*workloadSettings, error) {
	var cfg workloadSettings
	raw, err := json.Marshal(settings)
	if err == nil {
		err = json.Unmarshal(raw, &cfg)
	}
	if err != nil {
		return nil, fmt.Errorf("gke: decode workload settings: %w", err)
	}
	return &cfg, nil
}

// Connector planning needs only the names and selectors of each endpoint.
type workloadNaming struct {
	AppName, ServiceAccountName string
	ExistingServiceAccount      bool
	SelectorLabels              map[string]any
}

type workloadSettings struct {
	workloadNaming
	containerSettings
	Disabled                                    bool
	ResourceName                                string
	EphemeralStorage, EphemeralStorageLimit     string
	RuntimeClassName, SeccompProfile            string
	NodeSelector                                map[string]any
	NodeAffinity                                map[string][]any
	PodAntiAffinity, PodAntiAffinityTopologyKey string
	Tolerations                                 []any
	FSGroup                                     int
	AutomountServiceAccountToken                *bool
	TerminationGracePeriodSeconds               *int
	WorkloadIdentity                            *bool
	ExistingGSAEmail                            string
	ExistingWorkloadIdentity                    bool
	ServiceAccountAnnotations                   map[string]any
	PodLabels, PodAnnotations                   map[string]any
	PodNameEnv                                  string
	FieldRefEnv, ExtraEnv                       map[string]string
	ConfigMaps                                  []inlineConfigMap
	HostAliases                                 []struct {
		IP        string
		Hostnames []any
	}
	EmptyDirVolumes, ConfigMapVolumes, SecretVolumes []volumeSettings
	ExtraContainers                                  []sidecarSettings
	CloudSQLConnections                              []struct {
		Instance string
		Port     int
	}
	IngressRules      []ingressRule
	EgressRules       []egressRule
	RBAC, ClusterRBAC []any

	// Serving workloads.
	routeSettings
	Strategy                                    string
	Replicas, MinReplicas, MaxReplicas          int
	TargetCPUUtilizationPercentage              int
	HPAMetrics                                  []hpaMetric
	HPABehavior                                 *struct{ ScaleUp, ScaleDown *scalingRules }
	MinAvailable, MaxUnavailable                any
	Port                                        int
	PortName, PortAppProtocol, ServiceType      string
	Headless                                    bool
	ExposePrimaryPort                           *bool
	ReadinessProbe, LivenessProbe, StartupProbe *probeSettings
	ExtraPorts                                  []extraPort
	Hostname                                    string
	ExtraRoutes                                 []extraRoute

	// Scheduled jobs.
	Schedule, ConcurrencyPolicy                        string
	Suspend                                            *bool
	ActiveDeadlineSeconds                              int
	BackoffLimit                                       *int
	SuccessfulJobsHistoryLimit, FailedJobsHistoryLimit *int
}

type containerSettings struct {
	Image, CPU, CPULimit, Memory, MemoryLimit string
	Command, Args                             []any
	ReadOnlyRootFilesystem                    *bool
	ReadinessPath, LivenessPath               string
	ReadinessPort, LivenessPort               any
	ExistingSecrets, ExistingConfigMaps       []envRef
}

type sidecarSettings struct {
	containerSettings
	Name, ReadinessScheme, LivenessScheme string
	RunAsUser, RunAsGroup                 int
	Env                                   map[string]string
	Ports                                 []extraPort
	VolumeMounts                          []volumeSettings
	TCPProbePort                          any
}

type inlineConfigMap struct {
	Name         string
	Labels, Data map[string]string
}

type envRef struct {
	Env, Name, Key string
	Optional       *bool
}

type extraPort struct {
	Name, AppProtocol          string
	ContainerPort, ServicePort int
}

type volumeSettings struct {
	Name, MountPath, SubPath  string
	ReadOnly, Optional        *bool
	ConfigMapName, SecretName string
	Medium, SizeLimit         string
	Items                     []struct{ Key, Path string }
}

type networkPeer struct {
	CIDR, Namespace            string
	Except, ExcludeNamespaces  []any
	PodNames                   []string
	PodLabels, NamespaceLabels map[string]any
}

type ingressRule struct {
	From  []networkPeer
	Ports []int
}

type egressRule struct {
	To    []networkPeer
	Ports []struct {
		Port     int
		Protocol string
	}
}

type probeSettings struct {
	HTTPGet *struct {
		Path, Scheme string
		Port         any
	}
	GRPC *struct {
		Port    int
		Service *string
	}
	Exec                                               *struct{ Command []any }
	TCPSocket                                          *struct{ Port any }
	InitialDelaySeconds, PeriodSeconds, TimeoutSeconds *int
	SuccessThreshold, FailureThreshold                 *int
}

type hpaMetric struct {
	Type                     string
	Resource, External, Pods *struct {
		Name, AverageValue, Value, TargetType string
		MatchLabels                           map[string]any
		AverageUtilization                    *int
	}
}

type scalingRules struct {
	StabilizationWindowSeconds *int
	SelectPolicy               string
	Policies                   []struct {
		Type                 string
		Value, PeriodSeconds int
	}
}

type pathSettings struct {
	ExactPaths, PathPrefixes []string
}

type routeSettings struct {
	pathSettings
	Hostnames                                     []any
	ServiceName                                   string
	ServicePort                                   int
	HealthCheckPath, HealthCheckPortSpecification string
	SecurityPolicy                                string
	BackendTimeoutSec                             int
	BackendConnectionDrainingSec                  *int
	BackendLogging                                *struct {
		Enabled    *bool
		SampleRate *int
	}
}

type extraRoute struct {
	routeSettings
	Name, SectionName, ServicePortName, ServiceAppProtocol string
	Rules                                                  []routeRule
}

type routeRule struct {
	pathSettings
	URLRewrite      *struct{ Type, ReplaceFullPath, ReplacePrefixMatch string }
	RequestRedirect *struct {
		Scheme, Hostname string
		StatusCode       *int
	}
	Backends []struct {
		ServiceName string
		Port        int
		Weight      *int
	}
}
