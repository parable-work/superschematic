package goutil

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
)

// PatternVar is the name of the generated package variable that compiles
// pattern on its first use. It is made from the pattern's text, so every
// check of one pattern in a package shares one variable, and a pattern a
// schema adds renames no other.
func PatternVar(pattern string) string {
	sum := sha256.Sum256([]byte(pattern))
	return "validationPattern" + hex.EncodeToString(sum[:8])
}

// DistinctPatterns returns patterns sorted, each one once and the empty one
// left out: the variables a generated package declares.
func DistinctPatterns(patterns []string) []string {
	sorted := slices.DeleteFunc(slices.Clone(patterns), func(p string) bool { return p == "" })
	slices.Sort(sorted)
	return slices.Compact(sorted)
}
