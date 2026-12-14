package cloudflare

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/resname"
)

// TestShorten: a derived name that fits is unchanged; a longer one is a
// prefix of it (with any trailing hyphen trimmed) and seven hex digits of
// its SHA-256, within the limit, stable and distinct across colliding
// prefixes, starting and ending with an alphanumeric character (D97).
func TestShorten(t *testing.T) {
	if got := resname.Shorten("calls-stack-staging-shop-pricing", MaxWorkerName, "-"); got != "calls-stack-staging-shop-pricing" {
		t.Errorf("a name that fits = %q", got)
	}
	exact := strings.Repeat("a", MaxWorkerName)
	if got := resname.Shorten(exact, MaxWorkerName, "-"); got != exact {
		t.Errorf("a name at the limit = %q", got)
	}
	// Position 54 (0-indexed) is a hyphen so truncation at 55 ends in "-"
	// and TrimRight removes it before appending "-<7 hex>".
	trailingHyphen := strings.Repeat("a", 54) + "-tail-past-the-limit"
	got := resname.Shorten(trailingHyphen, MaxWorkerName, "-")
	if !regexp.MustCompile(`^` + strings.Repeat("a", 54) + `-[0-9a-f]{7}$`).MatchString(got) {
		t.Errorf("resname.Shorten(%q) = %q, want trailing hyphen trimmed before -<7 hex>", trailingHyphen, got)
	}
	if again := resname.Shorten(trailingHyphen, MaxWorkerName, "-"); again != got {
		t.Errorf("shorten is not stable: %q, then %q", got, again)
	}

	dnsLabel := regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	prefix := "finances-production-stack-staging-finances-api-sync-all-linked"
	seen := map[string]string{}
	for _, name := range []string{
		prefix + "-accounts",
		prefix + "-accounts-wake",
		prefix + "-accountz",
		prefix + "-items",
		prefix + "-items-wake",
		trailingHyphen,
		strings.Repeat("x", 200),
	} {
		short := resname.Shorten(name, MaxWorkerName, "-")
		if len(short) > MaxWorkerName || !dnsLabel.MatchString(short) || strings.Contains(short, "--") {
			t.Errorf("resname.Shorten(%q) = %q (%d), not a valid Cloudflare name", name, short, len(short))
		}
		if other, ok := seen[short]; ok {
			t.Errorf("%q and %q both shorten to %q", name, other, short)
		}
		seen[short] = name
	}
}

// TestFitted: a name is shortened only when it exceeds MaxWorkerName, and
// under a parameter leaves resname.ParameterRoom characters for parameter values;
// parameters that leave too little room keep the name, which
// checkWorkerName and checkBucketName refuse (D97).
func TestFitted(t *testing.T) {
	plain := registry.StackEnvironment{}
	if got, short := resname.Fitted(plain, "calls-stack-staging-shop-pricing", "-", MaxWorkerName); got != "calls-stack-staging-shop-pricing" || short {
		t.Errorf("a name that fits = %v, %v", got, short)
	}
	long := "finances-production-stack-staging-finances-api-sync-all-linked-accounts"
	got, short := resname.Fitted(plain, long, "-", MaxWorkerName)
	if name, _ := got.(string); !short || len(name) > MaxWorkerName || checkWorkerName("worker", got, partsOf(plain, "the worker", "w")) != nil {
		t.Errorf("a long name = %v, %v", got, short)
	}

	pr := registry.StackEnvironment{Parameters: []string{"pr"}}
	// 59 + len("-pr") = 62 < 63: fits unchanged.
	fitsPR := strings.Repeat("a", 59)
	if got, short := resname.Fitted(pr, fitsPR, "-", MaxWorkerName); short || mustJSON(t, got) != `{"$concat":["`+fitsPR+`-pr",{"$parameter":"pr"}]}` {
		t.Errorf("a member's name that fits = %s, %v", mustJSON(t, got), short)
	}
	// 60 + len("-pr") = 63 >= 63: shortened with resname.ParameterRoom chars left.
	got, short = resname.Fitted(pr, strings.Repeat("a", 60), "-", MaxWorkerName)
	n, refs := resname.LiteralLength(got)
	if !short || !refs || n+resname.ParameterRoom > MaxWorkerName || checkWorkerName("worker", got, partsOf(pr, "the worker", "w")) != nil {
		t.Errorf("a member's long name = %s, %v: %d characters before values", mustJSON(t, got), short, n)
	}
	if again, _ := resname.Fitted(pr, strings.Repeat("a", 60), "-", MaxWorkerName); mustJSON(t, again) != mustJSON(t, got) {
		t.Error("fitted is not stable under a parameter")
	}

	tooMany := registry.StackEnvironment{Parameters: []string{"pullrequestnumber", "environmentname", "attemptnumber", "shard"}}
	got, short = resname.Fitted(tooMany, long, "-", MaxWorkerName)
	if short || checkWorkerName("worker", got, partsOf(tooMany, "the worker", "w")) == nil {
		t.Errorf("parameters leaving no room = %s, %v, want kept and refused", mustJSON(t, got), short)
	}
}

// TestAccountNameAndWakeRelay: accountName hashes the full unshortened
// name including "wake" so a long drainer and its wake relay stay distinct,
// even when their truncated prefixes match (D97).
func TestAccountNameAndWakeRelay(t *testing.T) {
	env := registry.StackEnvironment{Stack: "finances-production-stack", Name: "Staging"}
	worker := "finances-api-sync-all-linked-accounts-and-balances"
	workerRes, _ := accountName(env, worker).(string)
	wakeRes, _ := accountName(env, worker, "wake").(string)
	if len(workerRes) > MaxWorkerName || len(wakeRes) > MaxWorkerName {
		t.Fatalf("worker=%q (%d), wake=%q (%d), want <= %d", workerRes, len(workerRes), wakeRes, len(wakeRes), MaxWorkerName)
	}
	if workerRes == wakeRes {
		t.Errorf("worker and wake relay collided on %q", workerRes)
	}

	// Parameterized environment hashes full unshortened name once, not double-hashed.
	prEnv := registry.StackEnvironment{Stack: env.Stack, Name: "Preview", Parameters: []string{"pr"}}
	prWorker := accountName(prEnv, worker)
	prWake := accountName(prEnv, worker, "wake")
	if mustJSON(t, prWorker) == mustJSON(t, prWake) {
		t.Errorf("parameterized worker and wake relay collided on %s", mustJSON(t, prWorker))
	}
	for label, v := range map[string]any{"worker": prWorker, "wake": prWake} {
		n, refs := resname.LiteralLength(v)
		if !refs || n+resname.ParameterRoom > MaxWorkerName {
			t.Errorf("%s = %s (literal=%d, refs=%v), want <= %d with resname.ParameterRoom", label, mustJSON(t, v), n, refs, MaxWorkerName-resname.ParameterRoom)
		}
	}
}

// TestHostLabel: a custom domain's host label stays unchanged when <= 63
// bytes and shortens deterministically past 63 bytes (D97).
func TestHostLabel(t *testing.T) {
	plain := registry.StackEnvironment{}
	if got := hostLabel(plain, "shop-storefront"); got != "shop-storefront" {
		t.Errorf("short hostLabel = %v", got)
	}
	long := strings.Repeat("storefront-", 7) + "edge"
	got, _ := hostLabel(plain, long).(string)
	if len(got) > MaxWorkerName || !strings.HasPrefix(got, "storefront-") {
		t.Errorf("long hostLabel = %q (%d), want shortened within %d", got, len(got), MaxWorkerName)
	}
	if got == hostLabel(plain, strings.Repeat("storefront-", 7)+"api") {
		t.Errorf("distinct long hostLabels collided on %q", got)
	}

	pr := registry.StackEnvironment{Parameters: []string{"pr"}}
	prGot := hostLabel(pr, long)
	n, refs := resname.LiteralLength(prGot)
	if !refs || n+resname.ParameterRoom > MaxWorkerName {
		t.Errorf("parameterized long hostLabel = %s (literal=%d, refs=%v)", mustJSON(t, prGot), n, refs)
	}
}

// TestCustomHostname: customHostname defaults to `<hostLabel>.<domain>`,
// replaces the label when `subdomain` is non-empty (suffixed under
// parameters), and serves at the apex `<domain>` (or `<param>.<domain>`
// under parameters) when `subdomain` is empty.
func TestCustomHostname(t *testing.T) {
	plain := registry.StackEnvironment{Domain: "acme.dev"}
	pr := registry.StackEnvironment{Domain: "acme.dev", Parameters: []string{"pr"}}
	multi := registry.StackEnvironment{Domain: "acme.dev", Parameters: []string{"pr", "region"}}

	if got := customHostname(plain, ir.ResolvedDeployable{Name: "storefront-web"}); got != "storefront-web.acme.dev" {
		t.Errorf("default hostname = %v", got)
	}
	if got := customHostname(plain, ir.ResolvedDeployable{Name: "storefront-web", Settings: map[string]any{"subdomain": "app"}}); got != "app.acme.dev" {
		t.Errorf("single-label subdomain = %v", got)
	}
	if got := customHostname(plain, ir.ResolvedDeployable{Name: "storefront-web", Settings: map[string]any{"subdomain": "a.b"}}); got != "a.b.acme.dev" {
		t.Errorf("multi-label subdomain = %v", got)
	}
	if got := customHostname(plain, ir.ResolvedDeployable{Name: "storefront-web", Settings: map[string]any{"subdomain": ""}}); got != "acme.dev" {
		t.Errorf("apex subdomain = %v", got)
	}
	if got := mustJSON(t, customHostname(pr, ir.ResolvedDeployable{Name: "storefront-web", Settings: map[string]any{"subdomain": "app"}})); got != `{"$concat":["app-pr",{"$parameter":"pr"},".acme.dev"]}` {
		t.Errorf("parameterized subdomain = %s", got)
	}
	if got := mustJSON(t, customHostname(pr, ir.ResolvedDeployable{Name: "storefront-web", Settings: map[string]any{"subdomain": ""}})); got != `{"$concat":["pr",{"$parameter":"pr"},".acme.dev"]}` {
		t.Errorf("parameterized apex = %s", got)
	}
	if got := mustJSON(t, customHostname(multi, ir.ResolvedDeployable{Name: "storefront-web", Settings: map[string]any{"subdomain": ""}})); got != `{"$concat":["pr",{"$parameter":"pr"},"-region",{"$parameter":"region"},".acme.dev"]}` {
		t.Errorf("multi-parameter apex = %s", got)
	}
}

// TestCheckBucketNameRefusals: checkBucketName still refuses R2 names
// under minBucketName (3), reserved bootstrap buckets, and parameterized
// names with too little room to shorten.
func TestCheckBucketNameRefusals(t *testing.T) {
	env := registry.StackEnvironment{Stack: "s", Name: "e"}
	if err := checkBucketName("b", "ab", partsOf(env, "the Bucket service", "b")); err == nil || !strings.Contains(err.Error(), "3 to 63") {
		t.Errorf("short bucket = %v, want minBucketName refusal", err)
	}
	for _, reserved := range []string{StateBucket, BootstrapBucket} {
		if err := checkBucketName("b", reserved, partsOf(env, "the Bucket service", "b")); err == nil || !strings.Contains(err.Error(), reserved) {
			t.Errorf("reserved bucket %s = %v, want refusal", reserved, err)
		}
	}
	tooMany := registry.StackEnvironment{Stack: "stack", Name: "Preview", Parameters: []string{"pullrequestnumber", "environmentname", "attemptnumber", "shard"}}
	name := accountName(tooMany, "shop-media")
	if err := checkBucketName("shop-media", name, partsOf(tooMany, "the Bucket service", "shop-media")); err == nil || !strings.Contains(err.Error(), "before its parameter values") {
		t.Errorf("too-long parameters = %v, want refusal", err)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
