// Package gke is the Google Kubernetes Engine (GKE) target of the stack model.
// It composes Kubernetes workloads (Deployments, CronJobs, Services,
// NetworkPolicies, HPAs, PDBs, scoped RBAC, and GKE Gateway API HTTPRoutes +
// HealthCheckPolicies) with GCP Workload Identity, Cloud SQL (via Cloud SQL
// Auth Proxy sidecar or Private IP), Cloud Storage, and Memorystore for Valkey.
//
// Like extensions/gcp and extensions/kubernetes, every platform and connector
// is a pure function emitting resource graph nodes checked offline against
// pinned Pulumi schemas, so both Pulumi today and a future GitOps/ArgoCD
// renderer consume the exact same environment.json.
package gke

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/extensions/gcp"
	"github.com/parable-work/superschematic/extensions/kubernetes"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

const (
	Name        = "gke"
	Target      = "gke"
	Provider    = gcp.Provider
	Provisioner = "pulumi"

	// Platforms registered by gke. CloudSQL supports adopting existing shared
	// instances or delegating to extensions/gcp. Other stateful platforms
	// (Storage, Memorystore, Site) are reused directly from extensions/gcp.
	Deployment = "gke.deployment"
	App        = "gke.app"
	Worker     = "gke.worker"
	CronJob    = "gke.cronjob"
	Deriver    = "gke.deriver"
	CloudSQL   = "gke.cloudsql"

	// Policy rule names.
	PolicyPublicOnlyIfExposed = "gke-public-only-if-exposed"
	PolicyNoWildcardRBAC      = "gke-no-wildcard-rbac"
	PolicyProductionHA        = "gke-production-databases-highly-available"
	PolicyConfigMapOwners     = "gke-config-maps-read-by-their-workload"
)

// Additional Kubernetes / GKE resource types beyond extensions/kubernetes.
const (
	TypeK8sProvider        = "pulumi:providers:kubernetes"
	TypeNamespace          = "kubernetes:core/v1:Namespace"
	TypeConfigMap          = "kubernetes:core/v1:ConfigMap"
	TypeConfigGroup        = "kubernetes:yaml/v2:ConfigGroup"
	TypeHPA                = "kubernetes:autoscaling/v2:HorizontalPodAutoscaler"
	TypePDB                = "kubernetes:policy/v1:PodDisruptionBudget"
	TypeRole               = "kubernetes:rbac.authorization.k8s.io/v1:Role"
	TypeRoleBinding        = "kubernetes:rbac.authorization.k8s.io/v1:RoleBinding"
	TypeClusterRole        = "kubernetes:rbac.authorization.k8s.io/v1:ClusterRole"
	TypeClusterRoleBinding = "kubernetes:rbac.authorization.k8s.io/v1:ClusterRoleBinding"
	TypeHTTPRoute          = "kubernetes:gateway.networking.k8s.io/v1:HTTPRoute"
	TypeHealthCheckPolicy  = "kubernetes:networking.gke.io/v1:HealthCheckPolicy"
	TypeBackendPolicy      = "kubernetes:networking.gke.io/v1:GCPBackendPolicy"

	k8sProviderID   = "gke.provider"
	namespaceNodeID = "gke.namespace"
)

const targetValues = `{
  "type": "object",
  "required": ["project", "region", "cluster", "namespace"],
  "properties": {
    "project": {"type": "string", "pattern": "^[a-z][a-z0-9-]{4,28}[a-z0-9]$"},
    "region": {"type": "string", "minLength": 1},
    "cluster": {"type": "string", "minLength": 1},
    "namespace": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$"},
    "createNamespace": {"type": "boolean"},
    "namespaceLabels": {"type": "object", "additionalProperties": {"type": "string"}},
    "inCluster": {"type": "boolean"},
    "kubeContext": {"type": "string", "minLength": 1},
    "stateUrl": {"type": "string", "pattern": "^(gs|file)://.+"},
    "stateBucket": {"type": "string", "pattern": "^[a-z0-9][a-z0-9._-]{1,61}[a-z0-9]$"},
    "statePrefix": {"type": "string", "pattern": "^[a-zA-Z0-9._/-]+$"},
    "stateKmsKey": {"type": "string", "minLength": 1},
    "imageRepository": {"type": "string", "minLength": 1},
    "serviceAccountIssuer": {"type": "string", "pattern": "^https://[^\\s,]+$"},
    "jwksUrl": {"type": "string", "pattern": "^https://[^\\s,]+$"},
    "clusterDomain": {"type": "string", "minLength": 1},
    "production": {"type": "boolean"},
    "mirrorImages": {"type": "boolean"},
    "cloudSqlMode": {"enum": ["proxy", "private-ip"]},
    "cloudSqlPrivateIp": {"type": "boolean"},
    "cloudSqlProxyImage": {"type": "string", "minLength": 1},
    "secretsMode": {"enum": ["secret-manager", "kubernetes"]},
    "gateway": {
      "type": "object",
      "required": ["name"],
      "properties": {
        "name": {"type": "string", "minLength": 1},
        "namespace": {"type": "string", "minLength": 1},
        "gatewayClassName": {"type": "string", "minLength": 1},
        "sectionName": {"type": "string", "minLength": 1}
      },
      "additionalProperties": false
    }
  },
  "additionalProperties": false
}`

const rbacRuleSchema = `{
  "type": "object",
  "required": ["apiGroups", "resources", "verbs"],
  "properties": {
    "apiGroups": {"type": "array", "items": {"type": "string"}},
    "resources": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}},
    "verbs": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}}
  },
  "additionalProperties": false
}`

const tolerationSchema = `{
  "type": "object",
  "properties": {
    "key": {"type": "string"},
    "operator": {"enum": ["Exists", "Equal"]},
    "value": {"type": "string"},
    "effect": {"enum": ["NoSchedule", "PreferNoSchedule", "NoExecute"]}
  },
  "additionalProperties": false
}`

const existingEnvRefSchema = `{
  "type": "object",
  "required": ["env", "name", "key"],
  "properties": {
    "env": {"type": "string", "minLength": 1},
    "name": {"type": "string", "minLength": 1},
    "key": {"type": "string", "minLength": 1},
    "optional": {"type": "boolean"}
  },
  "additionalProperties": false
}`

const cloudSqlConnSchema = `{
  "type": "object",
  "required": ["instance"],
  "properties": {
    "instance": {"type": "string", "minLength": 1},
    "port": {"type": "integer", "minimum": 1, "maximum": 65535}
  },
  "additionalProperties": false
}`

const extraPortSchema = `{
  "type": "object",
  "required": ["name", "containerPort"],
  "properties": {
    "name": {"type": "string", "minLength": 1},
    "containerPort": {"type": "integer", "minimum": 1, "maximum": 65535},
    "servicePort": {"type": "integer", "minimum": 1, "maximum": 65535},
    "appProtocol": {"type": "string", "minLength": 1}
  },
  "additionalProperties": false
}`

const emptyDirVolumeSchema = `{
  "type": "object",
  "required": ["name"],
  "properties": {
    "name": {"type": "string", "minLength": 1},
    "mountPath": {"type": "string", "minLength": 1},
    "sizeLimit": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
    "medium": {"enum": ["Memory"]}
  },
  "additionalProperties": false
}`

const configMapVolumeSchema = `{
  "type": "object",
  "required": ["name", "configMapName"],
  "properties": {
    "name": {"type": "string", "minLength": 1},
    "configMapName": {"type": "string", "minLength": 1},
    "mountPath": {"type": "string", "minLength": 1},
    "subPath": {"type": "string", "minLength": 1},
    "readOnly": {"type": "boolean"},
    "optional": {"type": "boolean"}
  },
  "additionalProperties": false
}`

const secretVolumeItemSchema = `{
  "type": "object",
  "required": ["key", "path"],
  "properties": {
    "key": {"type": "string", "minLength": 1},
    "path": {"type": "string", "minLength": 1}
  },
  "additionalProperties": false
}`

const secretVolumeSchema = `{
  "type": "object",
  "required": ["name", "secretName"],
  "properties": {
    "name": {"type": "string", "minLength": 1},
    "secretName": {"type": "string", "minLength": 1},
    "mountPath": {"type": "string", "minLength": 1},
    "subPath": {"type": "string", "minLength": 1},
    "readOnly": {"type": "boolean"},
    "optional": {"type": "boolean"},
    "items": {"type": "array", "minItems": 1, "items": ` + secretVolumeItemSchema + `}
  },
  "additionalProperties": false
}`

const volumeMountSchema = `{
  "type": "object",
  "required": ["name", "mountPath"],
  "properties": {
    "name": {"type": "string", "minLength": 1},
    "mountPath": {"type": "string", "minLength": 1},
    "subPath": {"type": "string", "minLength": 1},
    "readOnly": {"type": "boolean"}
  },
  "additionalProperties": false
}`

const sidecarContainerSchema = `{
  "type": "object",
  "required": ["name", "image"],
  "properties": {
    "name": {"type": "string", "minLength": 1},
    "image": {"type": "string", "minLength": 1},
    "command": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}},
    "args": {"type": "array", "items": {"type": "string"}},
    "ports": {"type": "array", "items": ` + extraPortSchema + `},
    "cpu": {"type": "string", "pattern": "^([0-9]+(\\.[0-9]+)?|[0-9]+m)$"},
    "cpuLimit": {"type": "string", "pattern": "^([0-9]+(\\.[0-9]+)?|[0-9]+m)$"},
    "memory": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
    "memoryLimit": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
    "readOnlyRootFilesystem": {"type": "boolean"},
    "runAsUser": {"type": "integer", "minimum": 1},
    "runAsGroup": {"type": "integer", "minimum": 1},
    "env": {"type": "object", "additionalProperties": {"type": "string"}},
    "existingSecrets": {"type": "array", "items": ` + existingEnvRefSchema + `},
    "existingConfigMaps": {"type": "array", "items": ` + existingEnvRefSchema + `},
    "volumeMounts": {"type": "array", "items": ` + volumeMountSchema + `},
    "readinessPath": {"type": "string", "pattern": "^/"},
    "readinessPort": {"oneOf": [{"type": "string", "minLength": 1}, {"type": "integer", "minimum": 1, "maximum": 65535}]},
    "readinessScheme": {"enum": ["HTTP", "HTTPS"]},
    "livenessPath": {"type": "string", "pattern": "^/"},
    "livenessPort": {"oneOf": [{"type": "string", "minLength": 1}, {"type": "integer", "minimum": 1, "maximum": 65535}]},
    "livenessScheme": {"enum": ["HTTP", "HTTPS"]},
    "tcpProbePort": {"oneOf": [{"type": "string", "minLength": 1}, {"type": "integer", "minimum": 1, "maximum": 65535}]}
  },
  "additionalProperties": false
}`

const ingressPeerSchema = `{
  "type": "object",
  "properties": {
    "cidr": {"type": "string", "minLength": 1},
    "except": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}},
    "namespace": {"type": "string", "minLength": 1},
    "namespaceLabels": {"type": "object", "additionalProperties": {"type": "string"}},
    "excludeNamespaces": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}},
    "podLabels": {"type": "object", "additionalProperties": {"type": "string"}},
    "podNames": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}}
  },
  "additionalProperties": false
}`

const ingressRuleSchema = `{
  "type": "object",
  "required": ["from"],
  "properties": {
    "from": {"type": "array", "minItems": 1, "items": ` + ingressPeerSchema + `},
    "ports": {"type": "array", "minItems": 1, "items": {"type": "integer", "minimum": 1, "maximum": 65535}}
  },
  "additionalProperties": false
}`

const inlineConfigMapSchema = `{
  "type": "object",
  "required": ["name", "data"],
  "properties": {
    "name": {"type": "string", "minLength": 1},
    "data": {"type": "object", "additionalProperties": {"type": "string"}},
    "labels": {"type": "object", "additionalProperties": {"type": "string"}}
  },
  "additionalProperties": false
}`

const hostAliasSchema = `{
  "type": "object",
  "required": ["ip", "hostnames"],
  "properties": {
    "ip": {"type": "string", "minLength": 1},
    "hostnames": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}}
  },
  "additionalProperties": false
}`

const egressPeerSchema = `{
  "type": "object",
  "properties": {
    "cidr": {"type": "string", "minLength": 1},
    "except": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}},
    "namespace": {"type": "string", "minLength": 1},
    "namespaceLabels": {"type": "object", "additionalProperties": {"type": "string"}},
    "excludeNamespaces": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}},
    "podLabels": {"type": "object", "additionalProperties": {"type": "string"}},
    "podNames": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}}
  },
  "additionalProperties": false
}`

const egressPortSchema = `{
  "type": "object",
  "required": ["port"],
  "properties": {
    "port": {"type": "integer", "minimum": 1, "maximum": 65535},
    "protocol": {"enum": ["TCP", "UDP", "SCTP"]}
  },
  "additionalProperties": false
}`

const egressRuleSchema = `{
  "type": "object",
  "properties": {
    "to": {"type": "array", "minItems": 1, "items": ` + egressPeerSchema + `},
    "ports": {"type": "array", "minItems": 1, "items": ` + egressPortSchema + `}
  },
  "additionalProperties": false
}`

const probeSchema = `{
  "type": "object",
  "properties": {
    "httpGet": {
      "type": "object",
      "required": ["path"],
      "properties": {
        "path": {"type": "string", "pattern": "^/"},
        "port": {"oneOf": [{"type": "string", "minLength": 1}, {"type": "integer", "minimum": 1, "maximum": 65535}]},
        "scheme": {"enum": ["HTTP", "HTTPS"]}
      },
      "additionalProperties": false
    },
    "grpc": {
      "type": "object",
      "required": ["port"],
      "properties": {
        "port": {"type": "integer", "minimum": 1, "maximum": 65535},
        "service": {"type": "string"}
      },
      "additionalProperties": false
    },
    "exec": {
      "type": "object",
      "required": ["command"],
      "properties": {
        "command": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}}
      },
      "additionalProperties": false
    },
    "tcpSocket": {
      "type": "object",
      "required": ["port"],
      "properties": {
        "port": {"oneOf": [{"type": "string", "minLength": 1}, {"type": "integer", "minimum": 1, "maximum": 65535}]}
      },
      "additionalProperties": false
    },
    "initialDelaySeconds": {"type": "integer", "minimum": 0, "maximum": 3600},
    "periodSeconds": {"type": "integer", "minimum": 1, "maximum": 3600},
    "timeoutSeconds": {"type": "integer", "minimum": 1, "maximum": 3600},
    "successThreshold": {"type": "integer", "minimum": 1, "maximum": 100},
    "failureThreshold": {"type": "integer", "minimum": 1, "maximum": 100}
  },
  "additionalProperties": false
}`

const hpaMetricSchema = `{
  "type": "object",
  "required": ["type"],
  "properties": {
    "type": {"enum": ["Resource", "External", "Pods"]},
    "resource": {
      "type": "object",
      "required": ["name"],
      "properties": {
        "name": {"enum": ["cpu", "memory"]},
        "averageUtilization": {"type": "integer", "minimum": 1, "maximum": 100},
        "averageValue": {"type": "string", "minLength": 1}
      },
      "additionalProperties": false
    },
    "external": {
      "type": "object",
      "required": ["name"],
      "properties": {
        "name": {"type": "string", "minLength": 1},
        "matchLabels": {"type": "object", "additionalProperties": {"type": "string"}},
        "targetType": {"enum": ["Value", "AverageValue"]},
        "value": {"type": "string", "minLength": 1},
        "averageValue": {"type": "string", "minLength": 1}
      },
      "additionalProperties": false
    },
    "pods": {
      "type": "object",
      "required": ["name", "averageValue"],
      "properties": {
        "name": {"type": "string", "minLength": 1},
        "averageValue": {"type": "string", "minLength": 1}
      },
      "additionalProperties": false
    }
  },
  "additionalProperties": false
}`

const hpaScalingPolicySchema = `{
  "type": "object",
  "required": ["type", "value", "periodSeconds"],
  "properties": {
    "type": {"enum": ["Pods", "Percent"]},
    "value": {"type": "integer", "minimum": 1},
    "periodSeconds": {"type": "integer", "minimum": 1, "maximum": 1800}
  },
  "additionalProperties": false
}`

const hpaScalingRulesSchema = `{
  "type": "object",
  "properties": {
    "stabilizationWindowSeconds": {"type": "integer", "minimum": 0, "maximum": 3600},
    "selectPolicy": {"enum": ["Max", "Min", "Disabled"]},
    "policies": {"type": "array", "minItems": 1, "items": ` + hpaScalingPolicySchema + `}
  },
  "additionalProperties": false
}`

const hpaBehaviorSchema = `{
  "type": "object",
  "properties": {
    "scaleUp": ` + hpaScalingRulesSchema + `,
    "scaleDown": ` + hpaScalingRulesSchema + `
  },
  "additionalProperties": false
}`

const backendLoggingSchema = `{
  "type": "object",
  "required": ["enabled"],
  "properties": {
    "enabled": {"type": "boolean"},
    "sampleRate": {"type": "integer", "minimum": 0, "maximum": 1000000}
  },
  "additionalProperties": false
}`

const httpRouteRuleSchema = `{
  "type": "object",
  "properties": {
    "exactPaths": {"type": "array", "minItems": 1, "items": {"type": "string", "pattern": "^/"}},
    "pathPrefixes": {"type": "array", "minItems": 1, "items": {"type": "string", "pattern": "^/"}},
    "urlRewrite": {
      "type": "object",
      "required": ["type"],
      "properties": {
        "type": {"enum": ["ReplaceFullPath", "ReplacePrefixMatch"]},
        "replaceFullPath": {"type": "string", "pattern": "^/"},
        "replacePrefixMatch": {"type": "string", "pattern": "^/"}
      },
      "additionalProperties": false
    },
    "requestRedirect": {
      "type": "object",
      "properties": {
        "scheme": {"enum": ["http", "https"]},
        "hostname": {"type": "string", "minLength": 1},
        "statusCode": {"enum": [301, 302]}
      },
      "additionalProperties": false
    },
    "backends": {
      "type": "array",
      "minItems": 1,
      "items": {
        "type": "object",
        "properties": {
          "serviceName": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$"},
          "port": {"type": "integer", "minimum": 1, "maximum": 65535},
          "weight": {"type": "integer", "minimum": 0, "maximum": 1000000}
        },
        "additionalProperties": false
      }
    }
  },
  "additionalProperties": false
}`

const extraRouteSchema = `{
  "type": "object",
  "required": ["name"],
  "properties": {
    "name": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$"},
    "sectionName": {"type": "string", "minLength": 1},
    "hostnames": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}},
    "serviceName": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$"},
    "servicePort": {"type": "integer", "minimum": 1, "maximum": 65535},
    "servicePortName": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]{0,13}[a-z0-9])?$"},
    "serviceAppProtocol": {"type": "string", "minLength": 1},
    "exactPaths": {"type": "array", "minItems": 1, "items": {"type": "string", "pattern": "^/"}},
    "pathPrefixes": {"type": "array", "minItems": 1, "items": {"type": "string", "pattern": "^/"}},
    "rules": {"type": "array", "minItems": 1, "items": ` + httpRouteRuleSchema + `},
    "securityPolicy": {"type": "string", "minLength": 1},
    "backendTimeoutSec": {"type": "integer", "minimum": 1, "maximum": 86400},
    "backendConnectionDrainingSec": {"type": "integer", "minimum": 0, "maximum": 3600},
    "backendLogging": ` + backendLoggingSchema + `,
    "healthCheckPath": {"type": "string", "pattern": "^/"},
    "healthCheckPortSpecification": {"enum": ["USE_FIXED_PORT", "USE_SERVING_PORT"]}
  },
  "additionalProperties": false
}`

const nodeAffinitySchema = `{
  "type": "object",
  "additionalProperties": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}}
}`

const deploymentSettings = `{
  "type": "object",
  "properties": {
    "disabled": {"type": "boolean"},
    "image": {"type": "string", "minLength": 1},
    "resourceName": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$"},
    "appName": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$"},
    "strategy": {"enum": ["RollingUpdate", "Recreate"]},
    "replicas": {"type": "integer", "minimum": 1, "maximum": 1000},
    "minReplicas": {"type": "integer", "minimum": 1, "maximum": 1000},
    "maxReplicas": {"type": "integer", "minimum": 1, "maximum": 1000},
    "targetCPUUtilizationPercentage": {"type": "integer", "minimum": 10, "maximum": 100},
    "hpaMetrics": {"type": "array", "minItems": 1, "items": ` + hpaMetricSchema + `},
    "hpaBehavior": ` + hpaBehaviorSchema + `,
    "minAvailable": {"oneOf": [{"type": "integer", "minimum": 1}, {"type": "string", "pattern": "^[0-9]+%$"}]},
    "maxUnavailable": {"oneOf": [{"type": "integer", "minimum": 0}, {"type": "string", "pattern": "^[0-9]+%$"}]},
    "cpu": {"type": "string", "pattern": "^([0-9]+(\\.[0-9]+)?|[0-9]+m)$"},
    "cpuLimit": {"type": "string", "pattern": "^([0-9]+(\\.[0-9]+)?|[0-9]+m)$"},
    "memory": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
    "memoryLimit": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
    "ephemeralStorage": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
    "ephemeralStorageLimit": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
    "command": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}},
    "args": {"type": "array", "items": {"type": "string"}},
    "port": {"type": "integer", "minimum": 1, "maximum": 65535},
    "portName": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]{0,13}[a-z0-9])?$"},
    "portAppProtocol": {"type": "string", "minLength": 1},
    "serviceName": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$"},
    "servicePort": {"type": "integer", "minimum": 1, "maximum": 65535},
    "serviceType": {"enum": ["ClusterIP", "LoadBalancer"]},
    "headless": {"type": "boolean"},
    "exposePrimaryPort": {"type": "boolean"},
    "readinessPath": {"type": "string", "pattern": "^/"},
    "readinessPort": {"oneOf": [{"type": "string", "minLength": 1}, {"type": "integer", "minimum": 1, "maximum": 65535}]},
    "livenessPath": {"type": "string", "pattern": "^/"},
    "livenessPort": {"oneOf": [{"type": "string", "minLength": 1}, {"type": "integer", "minimum": 1, "maximum": 65535}]},
    "readinessProbe": ` + probeSchema + `,
    "livenessProbe": ` + probeSchema + `,
    "startupProbe": ` + probeSchema + `,
    "extraPorts": {"type": "array", "items": ` + extraPortSchema + `},
    "ingressRules": {"type": "array", "items": ` + ingressRuleSchema + `},
    "egressRules": {"type": "array", "items": ` + egressRuleSchema + `},
    "hostname": {"type": "string", "minLength": 1},
    "hostnames": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}},
    "pathPrefixes": {"type": "array", "minItems": 1, "items": {"type": "string", "pattern": "^/"}},
    "exactPaths": {"type": "array", "minItems": 1, "items": {"type": "string", "pattern": "^/"}},
    "securityPolicy": {"type": "string", "minLength": 1},
    "backendTimeoutSec": {"type": "integer", "minimum": 1, "maximum": 86400},
    "backendConnectionDrainingSec": {"type": "integer", "minimum": 0, "maximum": 3600},
    "backendLogging": ` + backendLoggingSchema + `,
    "healthCheckPath": {"type": "string", "pattern": "^/"},
    "healthCheckPortSpecification": {"enum": ["USE_FIXED_PORT", "USE_SERVING_PORT"]},
    "extraRoutes": {"type": "array", "minItems": 1, "items": ` + extraRouteSchema + `},
    "runtimeClassName": {"type": "string", "minLength": 1},
    "nodeSelector": {"type": "object", "additionalProperties": {"type": "string"}},
    "nodeAffinity": ` + nodeAffinitySchema + `,
    "podAntiAffinity": {"enum": ["preferred", "required"]},
    "podAntiAffinityTopologyKey": {"type": "string", "minLength": 1},
    "tolerations": {"type": "array", "items": ` + tolerationSchema + `},
    "readOnlyRootFilesystem": {"type": "boolean"},
    "seccompProfile": {"enum": ["RuntimeDefault", "Unconfined"]},
    "fsGroup": {"type": "integer", "minimum": 1},
    "automountServiceAccountToken": {"type": "boolean"},
    "terminationGracePeriodSeconds": {"type": "integer", "minimum": 1, "maximum": 7200},
    "workloadIdentity": {"type": "boolean"},
    "existingGsaEmail": {"type": "string", "minLength": 1},
    "existingWorkloadIdentity": {"type": "boolean"},
    "serviceAccountName": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$"},
    "existingServiceAccount": {"type": "boolean"},
    "serviceAccountAnnotations": {"type": "object", "additionalProperties": {"type": "string"}},
    "selectorLabels": {"type": "object", "additionalProperties": {"type": "string"}},
    "podLabels": {"type": "object", "additionalProperties": {"type": "string"}},
    "podAnnotations": {"type": "object", "additionalProperties": {"type": "string"}},
    "podNameEnv": {"type": "string", "minLength": 1},
    "fieldRefEnv": {"type": "object", "additionalProperties": {"type": "string", "minLength": 1}},
    "extraEnv": {"type": "object", "additionalProperties": {"type": "string"}},
    "configMaps": {"type": "array", "items": ` + inlineConfigMapSchema + `},
    "hostAliases": {"type": "array", "items": ` + hostAliasSchema + `},
    "emptyDirVolumes": {"type": "array", "items": ` + emptyDirVolumeSchema + `},
    "configMapVolumes": {"type": "array", "items": ` + configMapVolumeSchema + `},
    "secretVolumes": {"type": "array", "items": ` + secretVolumeSchema + `},
    "extraContainers": {"type": "array", "items": ` + sidecarContainerSchema + `},
    "existingSecrets": {"type": "array", "items": ` + existingEnvRefSchema + `},
    "existingConfigMaps": {"type": "array", "items": ` + existingEnvRefSchema + `},
    "cloudSqlConnections": {"type": "array", "items": ` + cloudSqlConnSchema + `},
    "rbac": {"type": "array", "items": ` + rbacRuleSchema + `},
    "clusterRbac": {"type": "array", "items": ` + rbacRuleSchema + `}
  },
  "additionalProperties": false
}`

const backgroundSettings = `{
  "type": "object",
  "properties": {
    "disabled": {"type": "boolean"},
    "image": {"type": "string", "minLength": 1},
    "resourceName": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$"},
    "appName": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$"},
    "cpu": {"type": "string", "pattern": "^([0-9]+(\\.[0-9]+)?|[0-9]+m)$"},
    "cpuLimit": {"type": "string", "pattern": "^([0-9]+(\\.[0-9]+)?|[0-9]+m)$"},
    "memory": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
    "memoryLimit": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
    "ephemeralStorage": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
    "ephemeralStorageLimit": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
    "command": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}},
    "args": {"type": "array", "items": {"type": "string"}},
    "runtimeClassName": {"type": "string", "minLength": 1},
    "nodeSelector": {"type": "object", "additionalProperties": {"type": "string"}},
    "nodeAffinity": ` + nodeAffinitySchema + `,
    "podAntiAffinity": {"enum": ["preferred", "required"]},
    "podAntiAffinityTopologyKey": {"type": "string", "minLength": 1},
    "tolerations": {"type": "array", "items": ` + tolerationSchema + `},
    "readOnlyRootFilesystem": {"type": "boolean"},
    "seccompProfile": {"enum": ["RuntimeDefault", "Unconfined"]},
    "fsGroup": {"type": "integer", "minimum": 1},
    "automountServiceAccountToken": {"type": "boolean"},
    "terminationGracePeriodSeconds": {"type": "integer", "minimum": 1, "maximum": 7200},
    "workloadIdentity": {"type": "boolean"},
    "existingGsaEmail": {"type": "string", "minLength": 1},
    "existingWorkloadIdentity": {"type": "boolean"},
    "serviceAccountName": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$"},
    "existingServiceAccount": {"type": "boolean"},
    "serviceAccountAnnotations": {"type": "object", "additionalProperties": {"type": "string"}},
    "selectorLabels": {"type": "object", "additionalProperties": {"type": "string"}},
    "podLabels": {"type": "object", "additionalProperties": {"type": "string"}},
    "podAnnotations": {"type": "object", "additionalProperties": {"type": "string"}},
    "podNameEnv": {"type": "string", "minLength": 1},
    "fieldRefEnv": {"type": "object", "additionalProperties": {"type": "string", "minLength": 1}},
    "extraEnv": {"type": "object", "additionalProperties": {"type": "string"}},
    "configMaps": {"type": "array", "items": ` + inlineConfigMapSchema + `},
    "hostAliases": {"type": "array", "items": ` + hostAliasSchema + `},
    "emptyDirVolumes": {"type": "array", "items": ` + emptyDirVolumeSchema + `},
    "configMapVolumes": {"type": "array", "items": ` + configMapVolumeSchema + `},
    "secretVolumes": {"type": "array", "items": ` + secretVolumeSchema + `},
    "extraContainers": {"type": "array", "items": ` + sidecarContainerSchema + `},
    "existingSecrets": {"type": "array", "items": ` + existingEnvRefSchema + `},
    "existingConfigMaps": {"type": "array", "items": ` + existingEnvRefSchema + `},
    "cloudSqlConnections": {"type": "array", "items": ` + cloudSqlConnSchema + `},
    "ingressRules": {"type": "array", "items": ` + ingressRuleSchema + `},
    "egressRules": {"type": "array", "items": ` + egressRuleSchema + `},
    "rbac": {"type": "array", "items": ` + rbacRuleSchema + `},
    "clusterRbac": {"type": "array", "items": ` + rbacRuleSchema + `}
  },
  "additionalProperties": false
}`

const cronJobSettings = `{
  "type": "object",
  "properties": {
    "disabled": {"type": "boolean"},
    "image": {"type": "string", "minLength": 1},
    "resourceName": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$"},
    "appName": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$"},
    "schedule": {"type": "string", "minLength": 1},
    "suspend": {"type": "boolean"},
    "concurrencyPolicy": {"enum": ["Allow", "Forbid", "Replace"]},
    "activeDeadlineSeconds": {"type": "integer", "minimum": 1, "maximum": 86400},
    "backoffLimit": {"type": "integer", "minimum": 0, "maximum": 100},
    "successfulJobsHistoryLimit": {"type": "integer", "minimum": 0, "maximum": 100},
    "failedJobsHistoryLimit": {"type": "integer", "minimum": 0, "maximum": 100},
    "cpu": {"type": "string", "pattern": "^([0-9]+(\\.[0-9]+)?|[0-9]+m)$"},
    "cpuLimit": {"type": "string", "pattern": "^([0-9]+(\\.[0-9]+)?|[0-9]+m)$"},
    "memory": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
    "memoryLimit": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
    "ephemeralStorage": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
    "ephemeralStorageLimit": {"type": "string", "pattern": "^[0-9]+(Mi|Gi)$"},
    "command": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}},
    "args": {"type": "array", "items": {"type": "string"}},
    "runtimeClassName": {"type": "string", "minLength": 1},
    "nodeSelector": {"type": "object", "additionalProperties": {"type": "string"}},
    "nodeAffinity": ` + nodeAffinitySchema + `,
    "podAntiAffinity": {"enum": ["preferred", "required"]},
    "podAntiAffinityTopologyKey": {"type": "string", "minLength": 1},
    "tolerations": {"type": "array", "items": ` + tolerationSchema + `},
    "readOnlyRootFilesystem": {"type": "boolean"},
    "seccompProfile": {"enum": ["RuntimeDefault", "Unconfined"]},
    "fsGroup": {"type": "integer", "minimum": 1},
    "automountServiceAccountToken": {"type": "boolean"},
    "terminationGracePeriodSeconds": {"type": "integer", "minimum": 1, "maximum": 7200},
    "workloadIdentity": {"type": "boolean"},
    "existingGsaEmail": {"type": "string", "minLength": 1},
    "existingWorkloadIdentity": {"type": "boolean"},
    "serviceAccountName": {"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$"},
    "existingServiceAccount": {"type": "boolean"},
    "serviceAccountAnnotations": {"type": "object", "additionalProperties": {"type": "string"}},
    "selectorLabels": {"type": "object", "additionalProperties": {"type": "string"}},
    "podLabels": {"type": "object", "additionalProperties": {"type": "string"}},
    "podAnnotations": {"type": "object", "additionalProperties": {"type": "string"}},
    "podNameEnv": {"type": "string", "minLength": 1},
    "fieldRefEnv": {"type": "object", "additionalProperties": {"type": "string", "minLength": 1}},
    "extraEnv": {"type": "object", "additionalProperties": {"type": "string"}},
    "configMaps": {"type": "array", "items": ` + inlineConfigMapSchema + `},
    "hostAliases": {"type": "array", "items": ` + hostAliasSchema + `},
    "emptyDirVolumes": {"type": "array", "items": ` + emptyDirVolumeSchema + `},
    "configMapVolumes": {"type": "array", "items": ` + configMapVolumeSchema + `},
    "secretVolumes": {"type": "array", "items": ` + secretVolumeSchema + `},
    "extraContainers": {"type": "array", "items": ` + sidecarContainerSchema + `},
    "existingSecrets": {"type": "array", "items": ` + existingEnvRefSchema + `},
    "existingConfigMaps": {"type": "array", "items": ` + existingEnvRefSchema + `},
    "cloudSqlConnections": {"type": "array", "items": ` + cloudSqlConnSchema + `},
    "ingressRules": {"type": "array", "items": ` + ingressRuleSchema + `},
    "egressRules": {"type": "array", "items": ` + egressRuleSchema + `},
    "rbac": {"type": "array", "items": ` + rbacRuleSchema + `},
    "clusterRbac": {"type": "array", "items": ` + rbacRuleSchema + `}
  },
  "additionalProperties": false
}`

// Extension registers the GKE target, platforms, connectors, schemas, and policies.
// Distributions linking gke should also link gcp (for Cloud SQL, GCS, Memorystore,
// Site, and Cloud DNS) and pulumi.
type Extension struct {
	// GCP optionally supplies custom cloud/migration/job seams for gke deploys.
	GCP gcp.Extension
	// Kubectl optionally replaces exec.CommandContext(ctx, "kubectl", ...) for
	// testing GKE Kubernetes Job execution without a live cluster.
	Kubectl func(ctx context.Context, stdin []byte, args ...string) ([]byte, error)
}

func (Extension) Name() string { return Name }

func (e Extension) Register(r *registry.Registry) error {
	langs := []string{registry.APILanguageGo, registry.APILanguageTypeScript, registry.APILanguageRust}
	platforms := []registry.PlatformSpec{
		{
			Name:            Deployment,
			Extension:       Name,
			Provider:        Provider,
			Kind:            ir.DeployableServer,
			Languages:       langs,
			Settings:        json.RawMessage(deploymentSettings),
			NameOf:          workloadResourceName,
			AddressOf:       serviceAddress,
			PublicAddressOf: publicAddress,
			Lower:           lowerDeployment,
		},
		{
			Name:            App,
			Extension:       Name,
			Provider:        Provider,
			Kind:            ir.DeployableApp,
			Languages:       langs,
			Settings:        json.RawMessage(deploymentSettings),
			NameOf:          workloadResourceName,
			AddressOf:       appAddress,
			PublicAddressOf: appPublicAddress,
			Lower:           lowerApp,
		},
		{
			Name:      Worker,
			Extension: Name,
			Provider:  Provider,
			Kind:      ir.DeployableWorker,
			Languages: langs,
			Settings:  json.RawMessage(backgroundSettings),
			NameOf:    workloadResourceName,
			AddressOf: func(registry.PlatformContext) any { return nil },
			Lower:     lowerWorker,
		},
		{
			Name:      CronJob,
			Extension: Name,
			Provider:  Provider,
			Kind:      ir.DeployableJob,
			Languages: langs,
			Settings:  json.RawMessage(cronJobSettings),
			NameOf:    workloadResourceName,
			AddressOf: func(registry.PlatformContext) any { return nil },
			Lower:     lowerCronJob,
		},
		{
			Name:      Deriver,
			Extension: Name,
			Provider:  Provider,
			Kind:      ir.DeployableDeriver,
			Languages: langs,
			Settings:  json.RawMessage(backgroundSettings),
			NameOf:    workloadResourceName,
			AddressOf: func(registry.PlatformContext) any { return nil },
			Lower:     lowerDeriver,
		},
		{
			Name:      CloudSQL,
			Extension: Name,
			Provider:  Provider,
			Kind:      ir.DeployableDatabase,
			Dialects:  []string{registry.SQLDialectPostgres},
			Settings:  json.RawMessage(cloudSQLSettings),
			NameOf:    cloudSQLName,
			AddressOf: cloudSQLAddress,
			Lower:     lowerCloudSQL,
		},
	}
	for _, spec := range platforms {
		if spec.Kind.RunsCode() {
			// Every workload runs as a Google service account through
			// Workload Identity (lowerPod), whose ID token the GKE metadata
			// server answers with: roles/iam.workloadIdentityUser holds
			// iam.serviceAccounts.getOpenIdToken.
			spec.ExternalCredential = gcp.ExternalCredential
		}
		if err := r.RegisterPlatform(spec); err != nil {
			return err
		}
	}

	computePlatforms := []string{Deployment, App, Worker, CronJob, Deriver}
	for _, from := range computePlatforms {
		short := strings.TrimPrefix(from, "gke.")
		for _, conn := range []registry.ConnectorSpec{
			{Name: fmt.Sprintf("gke.%s-deployment", short), Extension: Name, Edge: ir.EdgeHTTP, From: from, To: Deployment, Connect: connectHTTP},
			{Name: fmt.Sprintf("gke.%s-cloudsql", short), Extension: Name, Edge: ir.EdgeSQL, From: from, To: CloudSQL, Connect: connectSQL},
			{Name: fmt.Sprintf("gke.%s-storage", short), Extension: Name, Edge: ir.EdgeBucket, From: from, To: gcp.Storage, Connect: connectStorage},
			{Name: fmt.Sprintf("gke.%s-memorystore", short), Extension: Name, Edge: ir.EdgeMemoryStore, From: from, To: gcp.Memorystore, Connect: connectMemoryStore},
		} {
			if err := r.RegisterConnector(conn); err != nil {
				return err
			}
		}
	}
	if err := r.RegisterConnector(registry.ConnectorSpec{
		Name:      "gke.site-deployment",
		Extension: Name,
		Edge:      ir.EdgeSite,
		From:      gcp.Site,
		To:        Deployment,
		Connect:   connectSite,
	}); err != nil {
		return err
	}

	types, err := resourceTypeSchemas()
	if err != nil {
		return err
	}

	return r.RegisterTarget(registry.TargetSpec{
		Name:      Target,
		Extension: Name,
		Platforms: map[ir.DeployableKind]string{
			ir.DeployableServer:      Deployment,
			ir.DeployableApp:         App,
			ir.DeployableWorker:      Worker,
			ir.DeployableJob:         CronJob,
			ir.DeployableDeriver:     Deriver,
			ir.DeployableDatabase:    CloudSQL,
			ir.DeployableBucket:      gcp.Storage,
			ir.DeployableMemoryStore: gcp.Memorystore,
			ir.DeployableSite:        gcp.Site,
		},
		Values:        json.RawMessage(targetValues),
		DNS:           gcp.CloudDNS,
		Provisioner:   Provisioner,
		ResourceTypes: types,
		Policies: []registry.PolicyRule{
			{Name: PolicyPublicOnlyIfExposed, Check: checkPublicOnlyIfExposed},
			{Name: PolicyNoWildcardRBAC, Check: checkNoWildcardRBAC},
			{Name: PolicyProductionHA, Check: checkProductionHA},
			{Name: PolicyConfigMapOwners, Check: checkConfigMapOwners},
		},
		Conflicts:  conflicts,
		State:      stateStore{ext: e},
		Secrets:    secretStore{ext: e},
		Builder:    imageBuilder{ext: e},
		Migrations: migrationRunner{ext: e},
	})
}

type gatewayConfig struct {
	name             string
	namespace        string
	gatewayClassName string
	sectionName      string
}

type values struct {
	project              string
	region               string
	cluster              string
	namespace            string
	createNamespace      bool
	namespaceLabels      map[string]any
	inCluster            bool
	kubeContext          string
	stateURL             string
	stateBucket          string
	statePrefix          string
	stateKmsKey          string
	imageRepository      string
	serviceAccountIssuer string
	jwksURL              string
	clusterDomain        string
	production           bool
	mirrorImages         bool
	cloudSqlMode         string
	cloudSqlPrivateIp    bool
	cloudSqlProxyImage   string
	secretsMode          string
	gateway              *gatewayConfig
}

func valuesOf(env registry.StackEnvironment) values {
	str := func(k string) string {
		s, _ := env.Values[k].(string)
		return s
	}
	v := values{
		project:              str("project"),
		region:               str("region"),
		cluster:              str("cluster"),
		namespace:            str("namespace"),
		kubeContext:          str("kubeContext"),
		stateURL:             str("stateUrl"),
		stateBucket:          str("stateBucket"),
		statePrefix:          strings.Trim(str("statePrefix"), "/"),
		stateKmsKey:          str("stateKmsKey"),
		imageRepository:      str("imageRepository"),
		serviceAccountIssuer: str("serviceAccountIssuer"),
		jwksURL:              str("jwksUrl"),
		clusterDomain:        str("clusterDomain"),
		cloudSqlMode:         str("cloudSqlMode"),
		cloudSqlProxyImage:   str("cloudSqlProxyImage"),
		secretsMode:          str("secretsMode"),
	}
	v.createNamespace, _ = env.Values["createNamespace"].(bool)
	v.namespaceLabels, _ = env.Values["namespaceLabels"].(map[string]any)
	v.inCluster, _ = env.Values["inCluster"].(bool)
	v.production, _ = env.Values["production"].(bool)
	v.mirrorImages, _ = env.Values["mirrorImages"].(bool)
	v.cloudSqlPrivateIp, _ = env.Values["cloudSqlPrivateIp"].(bool)
	if !v.inCluster && v.kubeContext == "" && v.project != "" && v.region != "" && v.cluster != "" {
		v.kubeContext = fmt.Sprintf("gke_%s_%s_%s", v.project, v.region, v.cluster)
	}
	if v.imageRepository == "" && v.region != "" && v.project != "" {
		v.imageRepository = fmt.Sprintf("%s-docker.pkg.dev/%s/%s", v.region, v.project, legacyName(env.Stack))
	}
	if v.serviceAccountIssuer == "" && v.project != "" && v.region != "" && v.cluster != "" {
		v.serviceAccountIssuer = fmt.Sprintf("https://container.googleapis.com/v1/projects/%s/locations/%s/clusters/%s", v.project, v.region, v.cluster)
	}
	if v.jwksURL == "" {
		v.jwksURL = kubernetes.DefaultJWKSURL
	}
	if v.clusterDomain == "" {
		v.clusterDomain = "cluster.local"
	}
	if v.cloudSqlMode == "" {
		v.cloudSqlMode = "proxy"
	}
	if v.cloudSqlProxyImage == "" {
		v.cloudSqlProxyImage = "gcr.io/cloud-sql-connectors/cloud-sql-proxy:2.14.3"
	}
	if v.secretsMode == "" {
		v.secretsMode = "secret-manager"
	}
	if gw, ok := env.Values["gateway"].(map[string]any); ok {
		g := &gatewayConfig{}
		g.name, _ = gw["name"].(string)
		g.namespace, _ = gw["namespace"].(string)
		g.gatewayClassName, _ = gw["gatewayClassName"].(string)
		g.sectionName, _ = gw["sectionName"].(string)
		if g.name != "" {
			v.gateway = g
		}
	}
	return v
}
