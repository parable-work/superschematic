package memorystore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/parable-work/superschematic/ir"
)

// MaxSetMembers is the most members a set may declare.
const MaxSetMembers = ir.MemoryStoreSetMaxMembers

// MemberSet is one set of a store, with each member's TTL and the most
// members it holds: a definition's For builds it from the declaration's
// parts. It is for presence, such as who has a page open: a caller adds
// its member on a heartbeat shorter than the TTL, removes it when it
// leaves, and a member whose caller stops expires on its own. The set
// holds no fact, and a member the store loses is added again by its next
// heartbeat.
//
// A member is one segment, as a part is: 1 to 128 bytes with no ':', '*',
// '?', '[', ']', '@', '\' or control byte, refused, never escaped. A
// member's expiry is read by the clock of the caller that adds or reads
// it, so replicas' clocks agree to well within the TTL.
type MemberSet struct {
	ref        Ref
	ttl        time.Duration
	maxMembers int
}

// NewMemberSet is the set of declaration named name, without the store's
// prefix, which Name built, whose members each live ttl from the add that
// wrote them, at most maxMembers of them. The generated definitions call
// it.
func NewMemberSet(declaration, name string, ttl time.Duration, maxMembers int) MemberSet {
	return MemberSet{ref: Ref{Declaration: declaration, Name: name}, ttl: ttl.Truncate(time.Millisecond), maxMembers: maxMembers}
}

// Ref is the set's ref: its declaration and its name without the store's
// prefix.
func (m MemberSet) Ref() Ref { return m.ref }

// Name is the set's name without the store's prefix. It holds the parts:
// it is no metric attribute and no log field.
func (m MemberSet) Name() string { return m.ref.Name }

// Declaration is the set's declaration's name.
func (m MemberSet) Declaration() string { return m.ref.Declaration }

// TTL is how long a member lives after the add that wrote it.
func (m MemberSet) TTL() time.Duration { return m.ttl }

// MaxMembers is the most members the set holds.
func (m MemberSet) MaxMembers() int { return m.maxMembers }

// Add adds member for the TTL, or renews it when the set holds it. Adding
// a new member to a full set drops the member that expires soonest, of
// those the lowest in byte order. It refuses a member that is no segment.
func (m MemberSet) Add(ctx context.Context, s Store, member string) error {
	if err := m.check(s); err != nil {
		return err
	}
	if err := CheckMember(m.ref, member); err != nil {
		return err
	}
	return s.Add(ctx, m.ref, member, m.ttl, m.maxMembers)
}

// Remove takes member out of the set; an absent one is no error. It
// refuses a member that is no segment.
func (m MemberSet) Remove(ctx context.Context, s Store, member string) error {
	if err := m.check(s); err != nil {
		return err
	}
	if err := CheckMember(m.ref, member); err != nil {
		return err
	}
	return s.Remove(ctx, m.ref, member)
}

// Members returns the live members, those whose expiry is after now, in
// byte order: at most MaxMembers of them.
func (m MemberSet) Members(ctx context.Context, s Store) ([]string, error) {
	if err := m.check(s); err != nil {
		return nil, err
	}
	return s.Members(ctx, m.ref, m.maxMembers)
}

// Delete removes the set, every member with it.
func (m MemberSet) Delete(ctx context.Context, s Store) error {
	if err := m.check(s); err != nil {
		return err
	}
	return s.Delete(ctx, m.ref)
}

func (m MemberSet) check(s Store) error {
	if m.ref.Name == "" {
		return errors.New("memorystore: the set is not built; build it with its definition's For")
	}
	if s == nil {
		return ErrUnavailable
	}
	return nil
}

// CheckMember refuses a set's member that is no segment. The error names
// the set's declaration, never the member.
func CheckMember(ref Ref, member string) error {
	if err := ir.CheckMemoryStoreSegment(member); err != nil {
		return fmt.Errorf("memorystore: set %s member: %w", ref.Declaration, err)
	}
	return nil
}

// CheckMaxMembers refuses a set's maxMembers below one or above
// MaxSetMembers.
func CheckMaxMembers(maxMembers int) error {
	if maxMembers < 1 || maxMembers > MaxSetMembers {
		return fmt.Errorf("memorystore: a set holds from 1 to %d members, not %d", MaxSetMembers, maxMembers)
	}
	return nil
}

// setExpiries is a set's members with each one's expiry in Unix
// milliseconds, as the in-process store keeps a set, with the rule every
// implementation follows.
type setExpiries map[string]int64

// soonest orders two members by expiry, then by byte order.
func (e setExpiries) soonest(a, b string) int {
	if e[a] != e[b] {
		if e[a] < e[b] {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

// add drops every member whose expiry is at or before nowMs, sets
// member's expiry to nowMs + ttlMs, and then, while the set holds more
// than maxMembers, drops the member that expires soonest, of those the
// lowest in byte order.
func (e setExpiries) add(nowMs, ttlMs int64, maxMembers int, member string) {
	for other, expiry := range e {
		if expiry <= nowMs {
			delete(e, other)
		}
	}
	e[member] = nowMs + ttlMs
	for len(e) > maxMembers {
		members := make([]string, 0, len(e))
		for other := range e {
			members = append(members, other)
		}
		delete(e, slices.MinFunc(members, e.soonest))
	}
}

// members drops every member whose expiry is at or before nowMs and
// returns the rest in byte order: at most maxMembers, the ones that expire
// last when the set holds more.
func (e setExpiries) members(nowMs int64, maxMembers int) []string {
	live := make([]string, 0, len(e))
	for member, expiry := range e {
		if expiry <= nowMs {
			delete(e, member)
			continue
		}
		live = append(live, member)
	}
	if len(live) > maxMembers {
		slices.SortFunc(live, func(a, b string) int { return e.soonest(b, a) })
		live = live[:maxMembers]
	}
	slices.Sort(live)
	return live
}
