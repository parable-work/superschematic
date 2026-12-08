package memorystore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

// members reads set's live members, failing the test on an error.
func members(t *testing.T, set MemberSet, s Store) []string {
	t.Helper()
	got, err := set.Members(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// TestSetParity: MemberSet over the in-process store answers every read
// of the shared vectors' sets, refuses each member they refuse, and never
// holds more than maxMembers (#1036).
func TestSetParity(t *testing.T) {
	data, err := os.ReadFile(parityPath)
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Sets []struct {
			Name       string `json:"name"`
			TTLMs      int64  `json:"ttlMs"`
			MaxMembers int    `json:"maxMembers"`
			Steps      []struct {
				AtMs       int64     `json:"atMs"`
				Op         string    `json:"op"`
				Member     *string   `json:"member"`
				MaxMembers int       `json:"maxMembers"`
				Refused    bool      `json:"refused"`
				Want       *[]string `json:"want"`
			} `json:"steps"`
		} `json:"sets"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Sets) == 0 {
		t.Fatal("the parity file has no sets")
	}
	ctx := context.Background()
	for _, v := range file.Sets {
		t.Run(v.Name, func(t *testing.T) {
			var now time.Time
			s := NewInProcess("shop-cache", WithClock(func() time.Time { return now }))
			defer s.Close()
			name := mustName(t, "page-viewers", "p1")
			ttl := time.Duration(v.TTLMs) * time.Millisecond
			set := NewMemberSet("page-viewers", name, ttl, v.MaxMembers)
			for i, step := range v.Steps {
				now = time.UnixMilli(step.AtMs)
				where := fmt.Sprintf("step %d, %s", i, step.Op)
				switch step.Op {
				case "add", "remove":
					call := set.Add
					if step.Op == "remove" {
						call = set.Remove
					}
					err := call(ctx, s, *step.Member)
					if step.Refused != (err != nil) || errors.Is(err, ErrUnavailable) {
						t.Fatalf("%s: err = %v, refused in the vectors %v", where, err, step.Refused)
					}
					if held := len(s.sets[FullName("shop-cache", set.Ref())]); held > v.MaxMembers {
						t.Fatalf("%s: the set holds %d members, over its %d", where, held, v.MaxMembers)
					}
				case "delete":
					if err := set.Delete(ctx, s); err != nil {
						t.Fatalf("%s: %v", where, err)
					}
				case "members":
					reader := set
					if step.MaxMembers != 0 {
						reader = NewMemberSet("page-viewers", name, ttl, step.MaxMembers)
					}
					if got := members(t, reader, s); step.Want == nil || !slices.Equal(got, *step.Want) || got == nil {
						t.Fatalf("%s: members = %q, want %q", where, got, step.Want)
					}
				default:
					t.Fatalf("%s: an op this runtime does not run", where)
				}
			}
		})
	}
}

// TestInProcessSets: a member lives its TTL from the add that wrote it and
// an add renews it; a full set drops the member that expires soonest;
// Remove takes one member out and Delete the whole set; sets of two names,
// two prefixes and two tenants do not meet.
func TestInProcessSets(t *testing.T) {
	ctx := context.Background()
	c := newClock()
	s := NewInProcess("shop-cache", WithClock(c.Now))
	defer s.Close()
	viewers := NewMemberSet("page-viewers", mustName(t, "page-viewers", "p1"), 30*time.Second, 3)
	if viewers.TTL() != 30*time.Second || viewers.MaxMembers() != 3 || viewers.Declaration() != "page-viewers" || viewers.Name() != "page-viewers:p1" {
		t.Errorf("the set = %+v", viewers)
	}
	if got := members(t, viewers, s); len(got) != 0 || got == nil {
		t.Errorf("members of an absent set = %#v, want an empty list", got)
	}
	for _, member := range []string{"ada", "bob"} {
		if err := viewers.Add(ctx, s, member); err != nil {
			t.Fatal(err)
		}
		c.Add(10 * time.Second)
	}
	// ada expires at 30s, bob at 40s; ada is renewed at 20s, to 50s.
	if err := viewers.Add(ctx, s, "ada"); err != nil {
		t.Fatal(err)
	}
	c.Add(20*time.Second - time.Millisecond)
	if got := members(t, viewers, s); !slices.Equal(got, []string{"ada", "bob"}) {
		t.Errorf("a millisecond before bob expires = %q", got)
	}
	c.Add(time.Millisecond)
	if got := members(t, viewers, s); !slices.Equal(got, []string{"ada"}) {
		t.Errorf("at bob's expiry = %q", got)
	}
	c.Add(10 * time.Second)
	if got := members(t, viewers, s); len(got) != 0 {
		t.Errorf("at ada's renewed expiry = %q", got)
	}
	if _, held := s.sets[FullName("shop-cache", viewers.Ref())]; held {
		t.Error("the store holds a set with no live member")
	}

	// A full set drops the one that expires soonest.
	for _, member := range []string{"a", "b", "c", "a", "d"} {
		if err := viewers.Add(ctx, s, member); err != nil {
			t.Fatal(err)
		}
		c.Add(time.Second)
	}
	if got := members(t, viewers, s); !slices.Equal(got, []string{"a", "c", "d"}) {
		t.Errorf("after a fourth member = %q, want b, the soonest to expire, dropped", got)
	}

	other := NewMemberSet("page-viewers", mustName(t, "page-viewers", "p2"), 30*time.Second, 3)
	if err := other.Add(ctx, s, "zed"); err != nil {
		t.Fatal(err)
	}
	if err := viewers.Remove(ctx, s, "c"); err != nil {
		t.Fatal(err)
	}
	if err := viewers.Remove(ctx, s, "nobody"); err != nil {
		t.Errorf("removing an absent member = %v", err)
	}
	if got := members(t, viewers, s); !slices.Equal(got, []string{"a", "d"}) {
		t.Errorf("after a remove = %q", got)
	}
	preview := s.WithPrefix("shop-cache@pr-12")
	if got := members(t, viewers, preview); len(got) != 0 {
		t.Errorf("another prefix reads %q", got)
	}
	if err := viewers.Add(ctx, preview, "cy"); err != nil {
		t.Fatal(err)
	}
	if err := viewers.Delete(ctx, s); err != nil {
		t.Fatal(err)
	}
	if got := members(t, viewers, s); len(got) != 0 {
		t.Errorf("after Delete = %q", got)
	}
	if got := members(t, other, s); !slices.Equal(got, []string{"zed"}) {
		t.Errorf("another set after Delete = %q", got)
	}
	if got := members(t, viewers, preview); !slices.Equal(got, []string{"cy"}) {
		t.Errorf("another prefix after Delete = %q", got)
	}
}

// TestSetRefusals: a member that is no segment, a TTL and a maxMembers out
// of range, a set no definition built and a nil store are each refused,
// by the typed set and by the store, and a refusal names the declaration
// and never the member.
func TestSetRefusals(t *testing.T) {
	ctx := context.Background()
	s := NewInProcess("shop-cache")
	defer s.Close()
	viewers := NewMemberSet("page-viewers", mustName(t, "page-viewers", "p1"), 30*time.Second, 8)
	for _, member := range []string{"", "a:b", "a*b", "a?b", "a[b", "a]b", "a@b", `a\b`, "a\nb", "a\x7fb", strings.Repeat("m", 129)} {
		for call, err := range map[string]error{
			"Add":          viewers.Add(ctx, s, member),
			"Remove":       viewers.Remove(ctx, s, member),
			"store.Add":    s.Add(ctx, viewers.Ref(), member, time.Minute, 8),
			"store.Remove": s.Remove(ctx, viewers.Ref(), member),
		} {
			if err == nil || errors.Is(err, ErrUnavailable) {
				t.Errorf("%s(%q) = %v, want a refusal", call, member, err)
			}
		}
	}
	if err := viewers.Add(ctx, s, "ada:secret"); err == nil || !strings.Contains(err.Error(), "set page-viewers member") || strings.Contains(err.Error(), "secret") {
		t.Errorf("the refusal = %v, want the declaration and no member", err)
	}
	if got := members(t, viewers, s); len(got) != 0 {
		t.Errorf("a refused member was added: %q", got)
	}
	if err := viewers.Add(ctx, s, strings.Repeat("m", 128)); err != nil {
		t.Errorf("a member of 128 bytes = %v", err)
	}
	for _, maxMembers := range []int{0, -1, MaxSetMembers + 1} {
		if err := s.Add(ctx, viewers.Ref(), "ada", time.Minute, maxMembers); err == nil {
			t.Errorf("Add with maxMembers %d was taken", maxMembers)
		}
		if _, err := s.Members(ctx, viewers.Ref(), maxMembers); err == nil {
			t.Errorf("Members with maxMembers %d was taken", maxMembers)
		}
	}
	if err := s.Add(ctx, viewers.Ref(), "ada", time.Minute, MaxSetMembers); err != nil {
		t.Errorf("Add with the most members = %v", err)
	}
	for _, ttl := range []time.Duration{0, time.Microsecond, MaxTTL + time.Second} {
		if err := s.Add(ctx, viewers.Ref(), "ada", ttl, 8); err == nil {
			t.Errorf("Add with the TTL %s was taken", ttl)
		}
	}
	var unbuilt MemberSet
	if err := unbuilt.Add(ctx, s, "ada"); err == nil || errors.Is(err, ErrUnavailable) {
		t.Errorf("a set no definition built = %v", err)
	}
	if err := viewers.Add(ctx, nil, "ada"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("a nil store = %v, want ErrUnavailable", err)
	}
}

// TestSetUnavailableAndMetrics: a store that is down, Disabled or closed
// refuses every set call at once with ErrUnavailable, a store that comes
// back still holds the set, and the metrics count add, remove and members
// by declaration alone, never a part or a member.
func TestSetUnavailableAndMetrics(t *testing.T) {
	ctx := context.Background()
	reader := sdkmetric.NewManualReader()
	s := NewInProcess("shop-cache", WithMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))))
	defer s.Close()
	viewers := NewMemberSet("page-viewers", mustName(t, "page-viewers", "product-7f3a"), time.Minute, 8)
	for _, member := range []string{"ada-91c2", "bob-5d0e"} {
		if err := viewers.Add(ctx, s, member); err != nil {
			t.Fatal(err)
		}
	}
	if err := viewers.Remove(ctx, s, "bob-5d0e"); err != nil {
		t.Fatal(err)
	}
	if got := members(t, viewers, s); !slices.Equal(got, []string{"ada-91c2"}) {
		t.Fatalf("members = %q", got)
	}
	if n := counterValue(t, reader, MetricKey, "page-viewers", OutcomeOK); n != 4 {
		t.Errorf("ok key operations = %d, want 4: two adds, a remove and a read", n)
	}
	closed := NewInProcess("closed")
	_ = closed.Close()
	s.SetAvailable(false)
	for name, store := range map[string]Store{"down": s, "disabled": Disabled("shop-cache"), "closed": closed} {
		_, readErr := viewers.Members(ctx, store)
		for call, err := range map[string]error{
			"Add":     viewers.Add(ctx, store, "cy"),
			"Remove":  viewers.Remove(ctx, store, "ada-91c2"),
			"Members": readErr,
			"Delete":  viewers.Delete(ctx, store),
		} {
			if !errors.Is(err, ErrUnavailable) {
				t.Errorf("%s on a store that is %s = %v, want ErrUnavailable", call, name, err)
			}
		}
	}
	if n := counterValue(t, reader, MetricKey, "page-viewers", OutcomeUnavailable); n != 4 {
		t.Errorf("unavailable key operations of the store that is down = %d, want 4", n)
	}
	s.SetAvailable(true)
	if got := members(t, viewers, s); !slices.Equal(got, []string{"ada-91c2"}) {
		t.Errorf("after the store came back = %q", got)
	}
	for _, value := range []string{"product-7f3a", "ada-91c2", "bob-5d0e"} {
		assertNoPart(t, reader, value)
	}
}

// TestSetsAreListedAndDeletedByFullName: a set with a live member is among
// the keys ListKeysWithPrefix names, which erasure reads, one with none is
// not, and DeleteRawKeys drops it (#926).
func TestSetsAreListedAndDeletedByFullName(t *testing.T) {
	ctx := context.Background()
	c := newClock()
	s := NewInProcess("shop-cache", WithClock(c.Now))
	defer s.Close()
	tenant := s.WithPrefix("shop-cache@acme")
	viewers := NewMemberSet("page-viewers", mustName(t, "page-viewers", "p1"), time.Minute, 8)
	brief := NewMemberSet("page-viewers", mustName(t, "page-viewers", "p2"), time.Second, 8)
	views := NewKey("views", mustName(t, "views", "p1"), time.Minute)
	for _, set := range []MemberSet{viewers, brief} {
		if err := set.Add(ctx, tenant, "ada"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := views.Increment(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	if err := viewers.Add(ctx, s, "bob"); err != nil {
		t.Fatal(err)
	}
	c.Add(2 * time.Second)
	keys, err := s.ListKeysWithPrefix(ctx, "shop-cache@acme:")
	if err != nil || !slices.Equal(keys, []string{"shop-cache@acme:page-viewers:p1", "shop-cache@acme:views:p1"}) {
		t.Fatalf("keys = %q, %v", keys, err)
	}
	if err := s.DeleteRawKeys(ctx, keys); err != nil {
		t.Fatal(err)
	}
	if got := members(t, viewers, tenant); len(got) != 0 {
		t.Errorf("the tenant's set after DeleteRawKeys = %q", got)
	}
	if got := members(t, viewers, s); !slices.Equal(got, []string{"bob"}) {
		t.Errorf("the store's own set after DeleteRawKeys = %q", got)
	}
}
