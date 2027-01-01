package codegen

import "testing"

func TestNormalizeWhitespace(t *testing.T) {
	for _, tc := range []struct {
		name, src, want string
	}{
		{"empty", "", "\n"},
		{"only blank lines", "\n   \n\t\n", "\n"},
		{"missing final newline", "  value\t ", "  value\n"},
		{"interior spacing", "\tfirst  word\t\n  \tsecond \n", "\tfirst  word\n  \tsecond\n"},
		{"blank lines", "\n \nfirst\n\n\t\n \nsecond\n\n\n", "first\n\nsecond\n"},
		{"keep carriage returns", "first\r\nsecond\r\n", "first\r\nsecond\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeWhitespace([]byte(tc.src))
			if err != nil || string(got) != tc.want {
				t.Fatalf("NormalizeWhitespace(%q) = %q, %v, want %q", tc.src, got, err, tc.want)
			}
		})
	}
}
