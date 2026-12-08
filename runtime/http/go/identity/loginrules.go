package identity

import (
	"errors"
	"fmt"
	"regexp"
	"unicode/utf8"
)

// LoginRules are the Validate rules the schema's login field declares
// (#1035), the descriptor's user.loginRules: the length of a login in
// characters and the pattern it matches. A store holds the scalar's parse
// of a login to them before it writes one, as the column's CHECK does in
// Postgres; a login it only looks up is not held to them, so a user whose
// login an earlier schema took still signs in.
type LoginRules struct {
	MinLength *int `json:"minLength,omitempty"`
	MaxLength *int `json:"maxLength,omitempty"`
	// Pattern is the schema's pattern, RE2 syntax.
	Pattern string `json:"pattern,omitempty"`
	// PatternJavaScript is Pattern as the TypeScript store compiles it.
	// This store reads Pattern.
	PatternJavaScript *JavaScriptPattern `json:"patternJavaScript,omitempty"`
}

// JavaScriptPattern is the source and the flags of a RegExp.
type JavaScriptPattern struct {
	Source string `json:"source"`
	Flags  string `json:"flags"`
}

// CompiledLoginRules are a descriptor's login rules ready to check a
// login. The zero value and nil hold a login to nothing.
type CompiledLoginRules struct {
	minLength, maxLength *int
	pattern              *regexp.Regexp
}

// CompileLoginRules reads rules, nil for none. It refuses a length below
// zero, a minimum above the maximum, a pattern without its JavaScript form
// or the other way round, and a pattern that does not compile.
func CompileLoginRules(rules *LoginRules) (*CompiledLoginRules, error) {
	if rules == nil {
		return nil, nil
	}
	if rules.MinLength != nil && *rules.MinLength < 0 {
		return nil, errors.New("user.loginRules.minLength is below 0")
	}
	if rules.MaxLength != nil && *rules.MaxLength < 0 {
		return nil, errors.New("user.loginRules.maxLength is below 0")
	}
	if rules.MinLength != nil && rules.MaxLength != nil && *rules.MinLength > *rules.MaxLength {
		return nil, errors.New("user.loginRules.minLength is above maxLength")
	}
	if (rules.Pattern == "") != (rules.PatternJavaScript == nil) {
		return nil, errors.New("user.loginRules.pattern and patternJavaScript are present together or not at all")
	}
	c := &CompiledLoginRules{minLength: rules.MinLength, maxLength: rules.MaxLength}
	if rules.Pattern != "" {
		if rules.PatternJavaScript.Source == "" {
			return nil, errors.New("user.loginRules.patternJavaScript.source is empty")
		}
		re, err := regexp.Compile(rules.Pattern)
		if err != nil {
			return nil, fmt.Errorf("user.loginRules.pattern: %w", err)
		}
		c.pattern = re
	}
	return c, nil
}

// Refusal is why the rules refuse login, the scalar's parse of one, or ""
// when they take it. A length counts characters, code points as every
// validator counts them, and the pattern matches anywhere unless it
// anchors itself.
func (c *CompiledLoginRules) Refusal(login string) string {
	if c == nil {
		return ""
	}
	length := utf8.RuneCountInString(login)
	switch {
	case c.minLength != nil && length < *c.minLength:
		return fmt.Sprintf("the login must be at least %d characters", *c.minLength)
	case c.maxLength != nil && length > *c.maxLength:
		return fmt.Sprintf("the login must be at most %d characters", *c.maxLength)
	case c.pattern != nil && !c.pattern.MatchString(login):
		return "the login does not match the pattern its schema declares"
	}
	return ""
}
