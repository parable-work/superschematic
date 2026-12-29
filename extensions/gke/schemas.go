package gke

import (
	"encoding/json"
	"fmt"

	"github.com/parable-work/superschematic/extensions/gcp"
	gcpschemas "github.com/parable-work/superschematic/extensions/gcp/schemas"
	"github.com/parable-work/superschematic/extensions/kubernetes"
	k8sschemas "github.com/parable-work/superschematic/extensions/kubernetes/schemas"
)

const k8sProviderSchema = `{
  "type": "object",
  "properties": {
    "context": {"type": "string", "minLength": 1},
    "enableServerSideApply": {"type": "boolean"},
    "namespace": {"type": "string"},
    "upsertExistingObjects": {"type": "boolean"}
  },
  "additionalProperties": false
}`

const k8sNamespaceSchema = `{
  "type": "object",
  "required": ["metadata"],
  "properties": {
    "metadata": {"type": "object"}
  },
  "additionalProperties": true
}`

const k8sConfigMapSchema = `{
  "type": "object",
  "required": ["metadata"],
  "properties": {
    "metadata": {"type": "object"},
    "data": {"type": "object"}
  },
  "additionalProperties": true
}`

const k8sConfigGroupSchema = `{
  "type": "object",
  "required": ["objs"],
  "properties": {
    "objs": {"type": "array", "items": {"type": "object"}}
  },
  "additionalProperties": true
}`

const k8sObjectWithSpecSchema = `{
  "type": "object",
  "required": ["metadata", "spec"],
  "properties": {
    "metadata": {"type": "object"},
    "spec": {"type": "object"}
  },
  "additionalProperties": true
}`

const k8sRoleSchema = `{
  "type": "object",
  "required": ["metadata", "rules"],
  "properties": {
    "metadata": {"type": "object"},
    "rules": {"type": "array"}
  },
  "additionalProperties": true
}`

const k8sRoleBindingSchema = `{
  "type": "object",
  "required": ["metadata", "subjects", "roleRef"],
  "properties": {
    "metadata": {"type": "object"},
    "subjects": {"type": "array"},
    "roleRef": {"type": "object"}
  },
  "additionalProperties": true
}`

func resourceTypeSchemas() (map[string]json.RawMessage, error) {
	types := map[string]json.RawMessage{}

	k8sTypes, err := k8sschemas.ResourceTypes(kubernetes.ProviderVersion)
	if err != nil {
		return nil, fmt.Errorf("gke: kubernetes schemas: %w", err)
	}
	for k, v := range k8sTypes {
		types[k] = v
	}

	gcpTypes, err := gcpschemas.ResourceTypes(gcp.ProviderVersion)
	if err != nil {
		return nil, fmt.Errorf("gke: gcp schemas: %w", err)
	}
	for k, v := range gcpTypes {
		types[k] = v
	}

	extra := map[string]string{
		TypeK8sProvider:        k8sProviderSchema,
		TypeNamespace:          k8sNamespaceSchema,
		TypeConfigMap:          k8sConfigMapSchema,
		TypeConfigGroup:        k8sConfigGroupSchema,
		TypeHPA:                k8sObjectWithSpecSchema,
		TypePDB:                k8sObjectWithSpecSchema,
		TypeRole:               k8sRoleSchema,
		TypeRoleBinding:        k8sRoleBindingSchema,
		TypeClusterRole:        k8sRoleSchema,
		TypeClusterRoleBinding: k8sRoleBindingSchema,
		TypeHTTPRoute:          k8sObjectWithSpecSchema,
		TypeHealthCheckPolicy:  k8sObjectWithSpecSchema,
		TypeBackendPolicy:      k8sObjectWithSpecSchema,
	}
	for k, raw := range extra {
		types[k] = json.RawMessage(raw)
	}
	return types, nil
}
