package identity

import "strings"

// LoginAddress returns a login as the email channel identity a store writes
// for it holds its address (#815): trimmed of white space and in lower
// case, as the notifier normalises an email address. It reports false for
// a login that is no email address, one without an @, which has no
// identity.
func LoginAddress(login string) (string, bool) {
	address := strings.ToLower(strings.TrimSpace(login))
	if !strings.Contains(address, "@") {
		return "", false
	}
	return address, true
}
