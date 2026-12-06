package session

import (
	"slices"
	"strings"
)

// Covers reports whether a granted permission satisfies a required one:
// they are equal, or the required permission is nested under the granted
// one ("a.b" and "a.b.c" are covered by "a"; "ab" is not).
func Covers(granted, required string) bool {
	return granted == required || strings.HasPrefix(required, granted+".")
}

// HasAnyPermission reports whether any granted permission covers any
// required one. An empty required set is always satisfied.
func HasAnyPermission(granted, required []string) bool {
	if len(required) == 0 {
		return true
	}
	for _, req := range required {
		for _, have := range granted {
			if Covers(have, req) {
				return true
			}
		}
	}
	return false
}

// AnyRoleCovers reports whether any role carries a permission that covers
// required.
func AnyRoleCovers(roles []Role, required string) bool {
	for i := range roles {
		if HasAnyPermission(roles[i].Permissions, []string{required}) {
			return true
		}
	}
	return false
}

// AnyRoleCoversAny reports whether any role carries a permission that
// covers any of required. An empty required set is always satisfied.
func AnyRoleCoversAny(roles []Role, required []string) bool {
	if len(required) == 0 {
		return true
	}
	for _, req := range required {
		if AnyRoleCovers(roles, req) {
			return true
		}
	}
	return false
}

// MatchedPermissions are the permissions of catalog that matcher grants
// roles, each asked alone, in catalog's order and once each: the project's
// own decisions, for a host that hands them to the behaviors' core as a
// caller's exact permissions (D103). The core holds such a caller to these
// names by equality, so it admits a permission only when matcher was asked
// about that very permission and granted it. A permission the roles carry
// is not in the result unless catalog names it and matcher grants it, and a
// permission catalog does not name is one the core refuses: the result can
// only narrow what matcher says, never widen it.
func MatchedPermissions(roles []Role, catalog []string, matcher Matcher) []string {
	matched := make([]string, 0, len(catalog))
	for _, permission := range catalog {
		if permission == "" || slices.Contains(matched, permission) {
			continue
		}
		if matcher(roles, []string{permission}) {
			matched = append(matched, permission)
		}
	}
	return matched
}
