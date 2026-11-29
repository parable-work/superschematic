package agents

import (
	"regexp"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
)

// Execution planes for strict Plane 1 (Product Instance / Data Plane) vs.
// Plane 2 (Platform Evolution / Builder Control Plane) separation.
const (
	PlaneProduct  = "product"
	PlanePlatform = "platform"
)

// Explicit Plane 2 platform-evolution permissions. Never satisfied by bare `*`
// and always stripped from Plane 1 agent principals.
const (
	PermissionPlatformDevelop  = "platform.develop"
	PermissionPlatformDeploy   = "platform.deploy"
	PermissionPlatformRollback = "platform.rollback"
)

var builderBlockedProdSecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^CLOUDFLARE_API_TOKEN$`),
	regexp.MustCompile(`(?i)^CLOUDFLARE_ACCOUNT_API_TOKEN$`),
	regexp.MustCompile(`(?i)^CF_API_TOKEN$`),
	regexp.MustCompile(`(?i)^NEON_API_KEY$`),
	regexp.MustCompile(`(?i)^PROD_DATABASE_URL$`),
	regexp.MustCompile(`(?i)^PRODUCTION_`),
	regexp.MustCompile(`(?i)^PROD_.*(?:SECRET|TOKEN|KEY|PASSWORD|DSN|URL)`),
	regexp.MustCompile(`(?i)^PULUMI_ACCESS_TOKEN$`),
	regexp.MustCompile(`(?i)^GITHUB_DEPLOY_`),
	regexp.MustCompile(`(?i)^VERCEL_TOKEN$`),
	regexp.MustCompile(`(?i)^FLY_API_TOKEN$`),
	regexp.MustCompile(`(?i)^AWS_SECRET_ACCESS_KEY$`),
	regexp.MustCompile(`(?i)^STRIPE_LIVE_`),
	regexp.MustCompile(`(?i)^OP_SERVICE_ACCOUNT_TOKEN$`),
}

// IsPlatformPermission reports whether perm belongs to the Plane 2 platform.* namespace.
func IsPlatformPermission(perm string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(perm))
	return trimmed == "platform" || trimmed == "platform.*" || strings.HasPrefix(trimmed, "platform.")
}

// StripPlatformPermissions removes all Plane 2 platform.* permissions from a Plane 1 slice.
func StripPlatformPermissions(perms []string) []string {
	out := make([]string, 0, len(perms))
	for _, p := range perms {
		if !IsPlatformPermission(p) {
			out = append(out, p)
		}
	}
	return out
}

// IsPlatformToolName reports whether name belongs to the Plane 2 builder/platform tool namespace.
func IsPlatformToolName(name string) bool {
	lower := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(name)), "!")
	return strings.HasPrefix(lower, "builder.") ||
		strings.HasPrefix(lower, "platform.") ||
		strings.HasPrefix(lower, "builder_") ||
		strings.HasPrefix(lower, "platform_")
}

// IsBlockedBuilderSecretName reports whether an env/secret key is a Production
// deploy credential that must never enter a Plane 2 Builder sandbox.
func IsBlockedBuilderSecretName(key string, extra []string) bool {
	for _, re := range builderBlockedProdSecretPatterns {
		if re.MatchString(key) {
			return true
		}
	}
	for _, x := range extra {
		if x != "" && strings.EqualFold(key, x) {
			return true
		}
	}
	return false
}

// StripBuilderProdSecrets removes any Production deploy secret keys from m and
// returns the sorted list of stripped keys.
func StripBuilderProdSecrets[T any](m map[string]T, extra []string) (map[string]T, []string) {
	clean := make(map[string]T, len(m))
	var stripped []string
	for k, v := range m {
		if IsBlockedBuilderSecretName(k, extra) {
			stripped = append(stripped, k)
		} else {
			clean[k] = v
		}
	}
	sort.Strings(stripped)
	return clean, stripped
}

// HasExplicitPlatformPermission checks whether perms explicitly grants required
// (exact match or explicit "platform.*"). Bare wildcard "*" is deliberately ignored.
func HasExplicitPlatformPermission(perms []string, required string) bool {
	target := strings.ToLower(strings.TrimSpace(required))
	for _, raw := range perms {
		p := strings.ToLower(strings.TrimSpace(raw))
		if p == target || p == "platform.*" {
			return true
		}
	}
	return false
}

// RequirePlane2Caller enforces strict Plane 1 -> Plane 2 separation:
//   - Refuses external party principals and any caller stamped with plane == "product".
//   - Refuses agent principals without claimedPlane == "platform".
//   - Requires human admin (KindUser) for platform.deploy and platform.rollback.
//   - Requires an explicit platform.* permission (never satisfied by bare "*").
func RequirePlane2Caller(as orchestration.Principal, claimedPlane string, required string) error {
	if strings.TrimSpace(as.Principal.Subject) == "" {
		return refuse(401, "unauthenticated", "Plane 2 operation requires an authenticated principal")
	}
	if as.Principal.Kind == access.KindParty {
		return refuse(403, "plane_escalation_forbidden", "external party principals cannot access Plane 2")
	}
	if strings.EqualFold(strings.TrimSpace(claimedPlane), PlaneProduct) {
		return refuse(403, "plane_escalation_forbidden", "Plane 1 product principals cannot escalate to Plane 2")
	}
	humanOnly := required == PermissionPlatformDeploy || required == PermissionPlatformRollback
	if as.Principal.Kind == access.KindAgent {
		if humanOnly {
			return refuse(403, "human_admin_required", "%s requires an explicit human admin principal; agents cannot deploy or roll back", required)
		}
		if !strings.EqualFold(strings.TrimSpace(claimedPlane), PlanePlatform) {
			return refuse(403, "plane_escalation_forbidden", "agent principal without Plane 2 platform claim cannot access Plane 2")
		}
	}
	if !HasExplicitPlatformPermission(as.Permissions, required) {
		return refuse(403, "forbidden", "Plane 2 operation requires explicit %s permission", required)
	}
	return nil
}
