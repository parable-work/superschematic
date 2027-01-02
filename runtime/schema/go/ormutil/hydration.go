package ormutil

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
)

// Relation hydration is recursive, and the guard below is what stops it running
// away.
//
// A repository hydrates a to-one relation by loading the related row through
// the target repository, which hydrates ITS relations, and so on. When the
// caller names no nested selection, the default used to be the target's own
// Fields{}.All(). On a type that references itself that default re-selects the
// same relation at every level, so the recursion only ended when a foreign key
// came back null.
//
// One populated self-FK made that walk linear in the chain's length. TWO made it
// EXPONENTIAL: each level fans out along both edges and both edges lead back
// into the same chain. Measured on a commit table that self-references three
// times: a 50-commit line took 51s to revert with one edge populated and had not
// finished at 600s with two.
//
// The guard has two parts, and only the second one is a cap:
//
//  1. A DEFAULT selection never re-expands a type that is already being expanded
//     further up the same load. `commit.parentCommit` still comes back with all
//     of its own columns and its non-commit relations; it just does not carry
//     another commit. This is what removes the fan-out, and it is deterministic:
//     the shape depends on the type path, not on which branch of a load happened
//     to reach a row first. An EXPLICIT `...Nested` selection is never pruned --
//     a caller that means to read two commits deep still gets two.
//
//  2. An absolute cap (MaxRelationHydrationDepth) on how many DISTINCT types one
//     load may descend through. Part 1 already terminates every default -- the
//     type path only grows, and there are finitely many types -- so this is a
//     backstop against a schema whose type graph is deep enough for that bound to
//     be useless. It is set well above real usage, so it firing means something.
//
// Neither part bounds an EXPLICIT nested selection that repeats one type (asking
// for parentCommit ten deep by hand). That does not need bounding: a Fields
// struct is written out by hand and so is finite by construction. The runaway
// this guard exists for came from a DEFAULT that regenerated itself at every
// level, and that is what part 1 removes.
//
// Both parts report themselves. A guarded relation comes back as an id-only
// stub, and a stub that nobody announced is indistinguishable from a null FK --
// which is the failure this comment exists to prevent. See
// SetRelationHydrationObserver.

// MaxRelationHydrationDepth bounds how many distinct types one load may descend
// through. The deepest chain measured in practice is three
// (row -> ref -> deployment -> owner), so the cap is not reachable by accident.
const MaxRelationHydrationDepth = 8

// RelationHydrationGuardReason says which half of the guard stopped an
// expansion.
type RelationHydrationGuardReason string

const (
	// RelationHydrationCycle means the target type is already being expanded
	// further up this load and the selection was the default rather than an
	// explicit nested one. This is the ordinary steady state on any
	// self-referencing type; it is reported, not logged, because logging it
	// would bury the reason below.
	RelationHydrationCycle RelationHydrationGuardReason = "type-already-on-path"
	// RelationHydrationDepth means MaxRelationHydrationDepth was reached: an
	// explicit nested selection went deeper than the cap, or a default
	// selection crossed more distinct types than the cap allows (the cycle
	// half only prunes a type already on the path, not a deep chain of new
	// ones). The default observer logs this one at WARN because the caller
	// did not get what the selection asked for.
	RelationHydrationDepth RelationHydrationGuardReason = "depth-limit"
)

// RelationHydrationGuardEvent describes one refused expansion.
type RelationHydrationGuardEvent struct {
	// OwnerType is the type whose relation was being expanded.
	OwnerType string
	// Relation is the schema field name of that relation.
	Relation string
	// TargetType is the type the relation points at.
	TargetType string
	// Path is the chain of types already being expanded, outermost first.
	Path []string
	// Reason says which half of the guard engaged.
	Reason RelationHydrationGuardReason
}

// String renders the event as "A -> B -> C: A.rel (Target): reason".
func (e RelationHydrationGuardEvent) String() string {
	return fmt.Sprintf(
		"%s: %s.%s (%s): %s",
		strings.Join(e.Path, " -> "),
		e.OwnerType,
		e.Relation,
		e.TargetType,
		e.Reason,
	)
}

// HydrationGuard belongs to one generated ORM. Distinct guards use
// separate observers, warning suppression and context keys.
type HydrationGuard struct {
	mu       sync.RWMutex
	observer func(RelationHydrationGuardEvent)
	warned   map[string]bool
}

// SetRelationHydrationObserver installs a callback that receives EVERY refused
// expansion, both reasons, unsuppressed. Pass nil to restore the default, which
// logs a depth-limit refusal once per distinct site and stays quiet about the
// cycle guard.
//
// This is the seam a test uses to prove the guard engaged rather than assuming
// it did.
func (g *HydrationGuard) SetRelationHydrationObserver(observer func(RelationHydrationGuardEvent)) {
	g.mu.Lock()
	g.observer = observer
	g.mu.Unlock()
}

func (g *HydrationGuard) report(event RelationHydrationGuardEvent) {
	g.mu.RLock()
	observer := g.observer
	g.mu.RUnlock()
	if observer != nil {
		observer(event)
		return
	}
	if event.Reason != RelationHydrationDepth {
		return
	}
	// Once per site: the caller repeats the same read, and a log line per row
	// would bury the one that matters.
	key := event.String()
	g.mu.Lock()
	if g.warned == nil {
		g.warned = map[string]bool{}
	}
	seen := g.warned[key]
	g.warned[key] = true
	g.mu.Unlock()
	if seen {
		return
	}
	slog.Warn(
		"orm: relation hydration stopped at the depth limit; the relation is an id-only stub",
		"ownerType", event.OwnerType,
		"relation", event.Relation,
		"targetType", event.TargetType,
		"path", strings.Join(event.Path, " -> "),
		"limit", MaxRelationHydrationDepth,
	)
}

type relationHydrationPathKey struct{ guard *HydrationGuard }

// relationHydrationPath is the chain of types this load is already expanding,
// outermost first. It is copied on push so a sibling branch cannot see a type
// another branch entered.
type relationHydrationPath []string

func (g *HydrationGuard) pathFrom(ctx context.Context) relationHydrationPath {
	if ctx == nil {
		return nil
	}
	path, _ := ctx.Value(relationHydrationPathKey{g}).(relationHydrationPath)
	return path
}

func (p relationHydrationPath) has(typeName string) bool {
	for _, entry := range p {
		if entry == typeName {
			return true
		}
	}
	return false
}

// Enter records that ownerType is expanding one of its
// relations and reports whether the expansion may proceed. A false return means
// the caller leaves the relation as an id-only stub; the refusal has already
// been reported.
func (g *HydrationGuard) Enter(
	ctx context.Context,
	ownerType, relation, targetType string,
	defaultSelection bool,
) (context.Context, bool) {
	path := g.pathFrom(ctx)
	if len(path) >= MaxRelationHydrationDepth {
		g.report(RelationHydrationGuardEvent{
			OwnerType:  ownerType,
			Relation:   relation,
			TargetType: targetType,
			Path:       path,
			Reason:     RelationHydrationDepth,
		})
		return ctx, false
	}
	// Only a DEFAULT selection is pruned. An explicit nested selection is the
	// caller saying how deep they want to go, and the depth cap above is the only
	// thing that overrides it.
	if defaultSelection && path.has(targetType) {
		g.report(RelationHydrationGuardEvent{
			OwnerType:  ownerType,
			Relation:   relation,
			TargetType: targetType,
			Path:       path,
			Reason:     RelationHydrationCycle,
		})
		return ctx, false
	}
	next := make(relationHydrationPath, len(path), len(path)+1)
	copy(next, path)
	if !next.has(ownerType) {
		next = append(next, ownerType)
	}
	return context.WithValue(ctx, relationHydrationPathKey{g}, next), true
}
