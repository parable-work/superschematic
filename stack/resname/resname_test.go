package resname_test

import (
	"reflect"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/resname"
)

func TestJoinMergesStringsAndKeepsReferences(t *testing.T) {
	for _, tc := range []struct {
		name  string
		parts []any
		want  any
	}{
		{"nothing", nil, ""},
		{"strings", []any{"shop", "-", "api"}, "shop-api"},
		{"a reference", []any{ir.Parameter("pr")}, ir.Concat{ir.Parameter("pr")}},
		{"strings around a reference", []any{"a", "-", ir.Parameter("pr"), ".", "b"}, ir.Concat{"a-", ir.Parameter("pr"), ".b"}},
		{"a concat inside", []any{"x-", ir.Concat{"y-", ir.Parameter("pr")}, "-z"}, ir.Concat{"x-y-", ir.Parameter("pr"), "-z"}},
		{"a concat of strings", []any{ir.Concat{"a", "b"}, "c"}, "abc"},
	} {
		if got := resname.Join(tc.parts...); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: Join = %#v, want %#v", tc.name, got, tc.want)
		}
	}
}

func TestSuffixedAppendsEachParameter(t *testing.T) {
	plain := registry.StackEnvironment{Name: "prod"}
	if got := resname.Suffixed(plain, "shop-api", "-"); got != "shop-api" {
		t.Errorf("Suffixed without parameters = %#v, want shop-api", got)
	}
	pr := registry.StackEnvironment{Name: "preview", Parameters: []string{"pr"}}
	want := ir.Concat{"shop_db_pr", ir.Parameter("pr")}
	if got := resname.Suffixed(pr, "shop_db", "_"); !reflect.DeepEqual(got, want) {
		t.Errorf("Suffixed = %#v, want %#v", got, want)
	}
}

func TestShortenKeepsAPrefixAndHashesTheWhole(t *testing.T) {
	if got := resname.Shorten("fits", 10, "-"); got != "fits" {
		t.Errorf("a name that fits = %q, want it unchanged", got)
	}
	name := "finances-api-sync-all-plaid-items"
	got := resname.Shorten(name, 30, "-")
	if len(got) > 30 || !strings.HasPrefix(got, "finances-api-sync-all-") || len(got) != len("finances-api-sync-all-")+resname.HashDigits {
		t.Errorf("Shorten(%q, 30) = %q", name, got)
	}
	if again := resname.Shorten(name, 30, "-"); again != got {
		t.Errorf("Shorten is not stable: %q then %q", got, again)
	}
	if other := resname.Shorten(name+"-x", 30, "-"); other == got {
		t.Errorf("two names shortened alike: %q", other)
	}
	if got := resname.Shorten("abcdef-ghijklmnop", 15, "-"); !strings.HasPrefix(got, "abcdef-") || strings.Contains(got, "--") {
		t.Errorf("Shorten kept the prefix's trailing hyphen: %q", got)
	}
	if got := resname.Shorten("--------------", 8, "-"); len(got) != resname.HashDigits {
		t.Errorf("a name with no prefix left = %q, want the hash alone", got)
	}
}

func TestFitLeavesRoomForParameters(t *testing.T) {
	long := strings.Repeat("a", 40)
	if part, short := resname.Fit(long, long, "-", 40); short || part != long {
		t.Errorf("a name that fits was shortened: %q", part)
	}
	env := registry.StackEnvironment{Parameters: []string{"pr"}}
	name, short := resname.Fitted(env, long, "-", 30)
	n, refs := resname.LiteralLength(name)
	if !short || !refs || n+resname.ParameterRoom > 30 {
		t.Errorf("Fitted = %#v (%d literal, refs %v, short %v), want room for the value", name, n, refs, short)
	}
	if part, short := resname.Fit(resname.Suffixed(env, "abc", "-"), "abc", "-", 5); short || part != "abc" {
		t.Errorf("a part too short to shorten was shortened: %q", part)
	}
}

func TestLiteralLength(t *testing.T) {
	for _, tc := range []struct {
		name any
		n    int
		refs bool
	}{
		{"abc", 3, false},
		{ir.Concat{"ab", ir.Parameter("pr"), "c"}, 3, true},
		{ir.Parameter("pr"), 0, true},
	} {
		if n, refs := resname.LiteralLength(tc.name); n != tc.n || refs != tc.refs {
			t.Errorf("LiteralLength(%#v) = %d, %v, want %d, %v", tc.name, n, refs, tc.n, tc.refs)
		}
	}
}

func TestNetworkSlug(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"macMini", "mac-mini"}, {"HTTPRelay2API", "httprelay2-api"},
		{"---Shop__Stage.API", "shop-stage-api"}, {"edge7Peer", "edge7-peer"},
		{"alpha/Beta Server", "alpha-beta-server"}, {"AéB", "a-b"}, {"--", ""},
	} {
		if got := resname.NetworkSlug(tc.input); got != tc.want {
			t.Errorf("NetworkSlug(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}
