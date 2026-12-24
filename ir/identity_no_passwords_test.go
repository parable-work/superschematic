package ir

import "testing"

// TestValidOAuthSignInPath: a path on the API's own origin, and nothing a
// browser would read as another one.
func TestValidOAuthSignInPath(t *testing.T) {
	for _, path := range []string{"/", "/auth/login", "/sign-in/okta", "/a//b", "/%2F"} {
		if !ValidOAuthSignInPath(path) {
			t.Errorf("%q is refused", path)
		}
	}
	for _, path := range []string{"", "sign-in", "//example.com", `/\example.com`, "https://example.com", "/a?b=c", "/a#b", "/a b", "/a\n", "/é"} {
		if ValidOAuthSignInPath(path) {
			t.Errorf("%q is taken", path)
		}
	}
}
