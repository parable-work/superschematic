package workerdconfig

import (
	"fmt"
	"strings"
)

// CapnpQuote writes s as a double-quoted string of Cap'n Proto's text
// format, as a workerd.capnp config holds one. Cap'n Proto reads the C
// escapes \a \b \f \n \r \t \v \' \" \\, \xHH and octal ones, and no \u:
// Go's strconv.Quote and JSON both write \u for a control character, a
// line separator or an HTML character, which the capnp parser refuses. So
// the backslash, the double quote and every ASCII control character are
// escaped, each control character as \xHH but a tab, a line feed and a
// carriage return, and every other character is written as it is, as the
// UTF-8 a capnp string holds.
func CapnpQuote(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == '"':
			b.WriteString(`\"`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
