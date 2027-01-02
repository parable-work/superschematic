package resname

import "strings"

// NetworkSlug converts an identifier (CamelCase, snake_case, or kebab-case) to
// a lowercase DNS-safe slug (e.g., "macMini" -> "mac-mini").
func NetworkSlug(name string) string {
	var b strings.Builder
	prevHyphen := false
	for i, r := range name {
		switch {
		case r >= 'A' && r <= 'Z':
			if i > 0 && !prevHyphen {
				prev := rune(name[i-1])
				if (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') {
					b.WriteByte('-')
				}
			}
			b.WriteRune(r - 'A' + 'a')
			prevHyphen = false
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevHyphen = false
		default:
			if !prevHyphen && b.Len() > 0 {
				b.WriteByte('-')
				prevHyphen = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}
