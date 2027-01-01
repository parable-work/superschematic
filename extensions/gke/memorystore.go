package gke

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/extensions/gcp"
	"github.com/parable-work/superschematic/registry"
)

const memoryStoreSettings = `{
  "type": "object",
  "properties": {
    "nodeType": {"enum": ["SHARED_CORE_NANO", "STANDARD_SMALL", "HIGHCPU_MEDIUM", "HIGHMEM_MEDIUM", "HIGHMEM_XLARGE", "STANDARD_LARGE", "HIGHMEM_2XLARGE", "CUSTOM_PICO", "CUSTOM_MICRO", "CUSTOM_MINI"]},
    "replicas": {"type": "integer", "minimum": 0, "maximum": 5},
    "existingInstance": {
      "type": "string", "minLength": 1,
      "description": "Adopt a pre-existing Memorystore instance without provisioning a new VPC, PSC subnet, ServiceConnectionPolicy, or instance."
    },
    "existingUrl": {
      "type": "string", "pattern": "^rediss?://.+",
      "description": "Connection URL (redis:// or rediss://) for an adopted Memorystore instance. Required when existingInstance is set."
    }
  },
  "additionalProperties": false
}`

func memoryStoreName(ctx registry.PlatformContext) any {
	if inst, ok := ctx.Deployable.Settings["existingInstance"].(string); ok && inst != "" {
		if idx := strings.LastIndexAny(inst, ":/"); idx >= 0 && idx+1 < len(inst) {
			return inst[idx+1:]
		}
		return inst
	}
	return gcp.MemoryStoreName(ctx)
}

func memoryStoreAddress(ctx registry.PlatformContext) any {
	if inst, ok := ctx.Deployable.Settings["existingInstance"].(string); ok && inst != "" {
		if url, ok := ctx.Deployable.Settings["existingUrl"].(string); ok && url != "" {
			return url
		}
		return ""
	}
	return gcp.MemoryStoreAddress(ctx)
}

// lowerMemoryStore either adopts a pre-existing Memorystore instance (emitting
// zero creation resources when existingInstance is set) or delegates to
// gcp.LowerMemoryStore for stack-managed Valkey instances.
func lowerMemoryStore(ctx registry.PlatformContext) (registry.Lowered, error) {
	if inst, ok := ctx.Deployable.Settings["existingInstance"].(string); ok && inst != "" {
		url, _ := ctx.Deployable.Settings["existingUrl"].(string)
		if url == "" {
			return registry.Lowered{}, fmt.Errorf("memory store %s: existingInstance requires existingUrl (redis:// or rediss://)", ctx.Deployable.Name)
		}
		return registry.Lowered{}, nil
	}
	return gcp.LowerMemoryStore(ctx)
}
