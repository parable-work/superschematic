// Package migraterunner finds superschematic-migrate, the migration
// runner. It runs as a binary of its own because it holds the database
// drivers, which stay out of the compiler's module (D27): the local,
// cloudflare and workerd targets apply migrations and run queue commands
// with it, and the CLI prepares and verifies queries and reads databases
// with it.
package migraterunner

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

const (
	// Binary is the runner's name on PATH.
	Binary = "superschematic-migrate"

	// Env names the environment variable that locates the runner when it
	// is not on PATH as Binary.
	Env = "SUPERSCHEMATIC_MIGRATE"
)

// Find returns the runner's path from the process's environment: where
// Env names it, else Binary on PATH. why says what the caller runs it for,
// and completes the refusal when there is none (`the local target applies
// migrations with it`).
func Find(why string) (string, error) {
	return FindWith(nil, nil, why)
}

// FindWith is Find with the environment read by getenv and PATH searched
// by lookPath, which tests and a target's seams set; nil is os.Getenv or
// exec.LookPath.
func FindWith(getenv func(string) string, lookPath func(string) (string, error), why string) (string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if path := strings.TrimSpace(getenv(Env)); path != "" {
		return path, nil
	}
	path, err := lookPath(Binary)
	if err != nil {
		if why != "" {
			why = "; " + why
		}
		return "", fmt.Errorf("%s is not on PATH, and %s names no runner%s: "+
			"install it from a release, checked against SHA256SUMS, or build it (cd runtime/migrate/go && go build -o \"$(go env GOPATH)/bin/%s\" ./cmd/%s), "+
			"as runtime/migrate/README.md says: %w", Binary, Env, why, Binary, Binary, err)
	}
	return path, nil
}
