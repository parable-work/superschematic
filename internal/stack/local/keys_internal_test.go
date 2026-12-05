package local

import (
	"os"
	"testing"
	"time"
)

// TestKeySlotsRotate: an edge's two key slots (docs/stack-model.md, section
// 9.2) are made at once, a's to rotate a period later and b's half a
// period; each is replaced once its time passes, a period from then, so
// the slots rotate half a period apart; and the younger slot, the one that
// rotates later, changes hands at each rotation, never to a slot about to
// rotate.
func TestKeySlotsRotate(t *testing.T) {
	dir := t.TempDir()
	a := &KeyPair{ID: "Orders.calls.shop-api.key.a", Caller: "Orders", Callee: "shop-api", Slot: "a", RotationDays: 180}
	b := &KeyPair{ID: "Orders.calls.shop-api.key.b", Caller: "Orders", Callee: "shop-api", Slot: "b", RotationDays: 180, FirstRotationDays: 90}
	start := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	day := func(n int) time.Time { return start.AddDate(0, 0, n) }

	type state struct {
		kid     string
		rotates time.Time
	}
	keys := map[string]state{}
	ensure := func(at time.Time, k *KeyPair, want string) {
		t.Helper()
		if action, err := keyAction(dir, k, at); err != nil || action != want {
			t.Fatalf("%s at %s: keyAction = %q, %v; want %q", k.Slot, FormatRotates(at), action, err, want)
		}
		key, rotates, action, err := ensureKey(dir, k, at, nil)
		if err != nil || action != want {
			t.Fatalf("%s at %s: ensureKey = %q, %v; want %q", k.Slot, FormatRotates(at), action, err, want)
		}
		prev, seen := keys[k.Slot]
		if changed := seen && prev.kid != key.Kid; want != keyCreated && changed != (want == keyRotated) {
			t.Errorf("%s at %s: the key changed = %v, want %v", k.Slot, FormatRotates(at), changed, want == keyRotated)
		}
		keys[k.Slot] = state{key.Kid, rotates}
	}
	younger := func() string {
		if keys["b"].rotates.After(keys["a"].rotates) {
			return "b"
		}
		return "a"
	}

	ensure(day(0), a, keyCreated)
	ensure(day(0), b, keyCreated)
	if keys["a"].rotates != day(180) || keys["b"].rotates != day(90) || younger() != "a" {
		t.Fatalf("made at day 0: a rotates %s, b %s; younger %s", FormatRotates(keys["a"].rotates), FormatRotates(keys["b"].rotates), younger())
	}
	ensure(day(89), a, keyKept)
	ensure(day(89), b, keyKept)
	// b rotates first, and becomes the younger: a, which the caller
	// signed with, stays until day 180.
	ensure(day(90), a, keyKept)
	ensure(day(90), b, keyRotated)
	if keys["b"].rotates != day(270) || younger() != "b" {
		t.Fatalf("at day 90: b rotates %s; younger %s", FormatRotates(keys["b"].rotates), younger())
	}
	ensure(day(180), a, keyRotated)
	ensure(day(180), b, keyKept)
	if keys["a"].rotates != day(360) || younger() != "a" {
		t.Fatalf("at day 180: a rotates %s; younger %s", FormatRotates(keys["a"].rotates), younger())
	}
	ensure(day(270), b, keyRotated)
	if keys["b"].rotates != day(450) || younger() != "b" {
		t.Fatalf("at day 270: b rotates %s; younger %s", FormatRotates(keys["b"].rotates), younger())
	}

	// A key made before key slots, with no rotation time, is made again.
	if err := os.Remove(rotatesPath(dir, a.ID)); err != nil {
		t.Fatal(err)
	}
	ensure(day(271), a, keyCreated)
}
