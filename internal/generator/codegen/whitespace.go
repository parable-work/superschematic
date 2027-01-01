package codegen

import "bytes"

// NormalizeWhitespace removes blank lines left by template actions at
// either end, collapses internal runs to one blank line and trims trailing
// spaces and tabs. Even an empty file gets one final newline.
func NormalizeWhitespace(src []byte) ([]byte, error) {
	out := make([]byte, 0, len(src)+1)
	blank := false
	for line := range bytes.Lines(src) {
		line = bytes.TrimRight(line, " \t\n")
		if len(line) == 0 {
			blank = true
			continue
		}
		if blank && len(out) > 0 {
			out = append(out, '\n')
		}
		blank = false
		out = append(out, line...)
		out = append(out, '\n')
	}
	if len(out) == 0 {
		out = append(out, '\n')
	}
	return out, nil
}
