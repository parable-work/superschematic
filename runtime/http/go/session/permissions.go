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

// ExpandPermissions resolves a caller's effective permission list against
// catalog using matcher so the behaviors' core (whose default matcher uses
// dotted-path coverage) sees the same decisions as the project's custom
// permission matcher. Every catalog permission matcher accepts is included,
// and any raw permission that would falsely cover a catalog permission
// matcher rejected is omitted while preserving uncataloged permissions.
func ExpandPermissions(roles []Role, permissions, catalog []string, matcher Matcher) []string {
	if matcher == nil || len(catalog) == 0 {
		return permissions
	}
	var matched, denied []string
	for _, perm := range catalog {
		if matcher(roles, []string{perm}) {
			matched = append(matched, perm)
		} else {
			denied = append(denied, perm)
		}
	}
	out := make([]string, 0, len(permissions)+len(matched))
	for _, held := range permissions {
		blocked := false
		for _, d := range denied {
			if Covers(held, d) {
				blocked = true
				break
			}
		}
		if !blocked && !slices.Contains(out, held) {
			out = append(out, held)
		}
	}
	for _, perm := range matched {
		if !slices.Contains(out, perm) {
			out = append(out, perm)
		}
	}
	return out
}
