package main

import (
	"io"

	"github.com/parable-work/superschematic/ir/secretinput"
)

type prompter = secretinput.Prompter

// terminalPrompter returns nil when stdin is not a terminal.
func terminalPrompter(stdin io.Reader, prompts io.Writer) prompter {
	return secretinput.New(stdin, prompts)
}
