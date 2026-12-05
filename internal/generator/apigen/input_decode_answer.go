package apigen

import (
	"fmt"
	"go/token"
)

// InputDecodeAnswer names a Go function a generated route calls when its
// input type's decoder refuses the request body, in place of the refusal
// every generated server sends (bodyargs.DecodeRefusal). An extension
// registers one for an input type (registry.RegisterInputDecodeAnswer)
// when its clients know another server's answer to such a body: one that
// names the field the decoder refused, say, and never repeats the key or
// value it refused, which may be a secret.
//
// The function's signature is func(error) string: it takes the decoder's
// error and returns the message, and the route answers
//
//	RespondError(w, r, http.StatusBadRequest, PackageName.Func(err))
//
// in each place it decodes the input type from JSON: the JSON body of a
// route without file uploads, and the JSON body or the multipart "data"
// part of a route with them. The checks before the decode, and the type's
// rules after it, answer as they do for any other input.
type InputDecodeAnswer struct {
	// InputType is the name of the input type whose decode refusal Func
	// words.
	InputType string
	// Extension names the extension that registers the answer.
	Extension string
	// ImportPath is the Go import path of the package that declares Func.
	ImportPath string
	// PackageName is the name routes.go imports ImportPath under and
	// qualifies Func with.
	PackageName string
	// Func is the exported name of the function.
	Func string
	// Comment is written above the call as line comments, one per line of
	// it. Empty writes no comment.
	Comment string
}

// Validate reports what keeps a from rendering a call that compiles: no input
// type, an import path that cannot be quoted as one, a package name that
// is not an identifier or is one routes.go imports its own packages under,
// an unexported function, and a carriage return in the comment.
func (a InputDecodeAnswer) Validate() error {
	if !token.IsIdentifier(a.InputType) {
		return fmt.Errorf("input decode answer %s: input type %q is not a type name", a.Func, a.InputType)
	}
	check := RawBodyCheck{ImportPath: a.ImportPath, PackageName: a.PackageName, Func: a.Func, Comment: a.Comment}
	if err := check.Validate(); err != nil {
		return fmt.Errorf("input decode answer for %s: %w", a.InputType, err)
	}
	return nil
}
