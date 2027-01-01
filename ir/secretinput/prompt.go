// Package secretinput reads hidden values for the stack and identity CLIs.
// It is shared by the compiler and runtime without linking either to the other.
package secretinput

import (
	"io"
	"os"
)

// Prompter reads one line without echoing it or returning its line ending.
type Prompter interface {
	Secret(prompt string) ([]byte, error)
}

type terminal struct {
	in  *os.File
	out io.Writer
}

// IsTerminal reports whether input supports hidden terminal prompts.
func IsTerminal(input io.Reader) bool { return terminalFile(input) != nil }

func terminalFile(input io.Reader) *os.File {
	in, ok := input.(*os.File)
	if !ok || in == nil || !isTerminal(in) {
		return nil
	}
	return in
}

// New returns nil when input cannot be read with echo disabled.
func New(input io.Reader, out io.Writer) Prompter {
	if in := terminalFile(input); in != nil {
		return terminal{in, out}
	}
	return nil
}
