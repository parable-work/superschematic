package servergen

import (
	"fmt"
	"regexp"
)

// dockerPathPattern is a path a generated Dockerfile and .dockerignore
// write as they are: in a COPY, WORKDIR or ADD, as a word of a RUN's shell
// command, on a comment line, and as a .dockerignore pattern. Each reads a
// space, a quote, a shell or glob character, or a line break otherwise,
// and none of them has an escape every one of the others reads alike.
var dockerPathPattern = regexp.MustCompile(`^[A-Za-z0-9._/@+~-]+$`)

// dockerPath is path as a Dockerfile or .dockerignore writes it, or an
// error for a path no such file holds as it is: one with a space, a
// quote, a line break, or a character a shell or a .dockerignore pattern
// reads as more than itself (#1223). The paths are the project's
// directories and files the image builds from, which the project names.
func dockerPath(path string) (string, error) {
	if !dockerPathPattern.MatchString(path) {
		return "", fmt.Errorf("the path %q is not one a Dockerfile and its .dockerignore hold as it is: name it with letters, digits and . _ / @ + ~ -", path)
	}
	return path, nil
}

// dockerignorePatternPattern is a .dockerignore line the generator writes
// for a path, which may end in a glob: a path's characters and *.
var dockerignorePatternPattern = regexp.MustCompile(`^[A-Za-z0-9._/@+~*-]+$`)

// dockerignorePattern is pattern as a .dockerignore line writes it, or an
// error for one that holds more than a path's characters and *: a line
// break would start another pattern, and a leading # or ! or a space
// would change what it matches.
func dockerignorePattern(pattern string) (string, error) {
	if !dockerignorePatternPattern.MatchString(pattern) {
		return "", fmt.Errorf("the path %q is not one a .dockerignore holds as it is: name it with letters, digits and . _ / @ + ~ -", pattern)
	}
	return pattern, nil
}
