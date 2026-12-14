package migraterunner_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/stack/migraterunner"
)

func TestFindWithPrefersTheEnvironment(t *testing.T) {
	getenv := func(key string) string {
		if key == migraterunner.Env {
			return "  /opt/bin/superschematic-migrate \n"
		}
		return ""
	}
	lookPath := func(string) (string, error) {
		t.Fatal("PATH was searched although the environment names the runner")
		return "", nil
	}
	got, err := migraterunner.FindWith(getenv, lookPath, "")
	if err != nil || got != "/opt/bin/superschematic-migrate" {
		t.Errorf("FindWith = %q, %v, want the environment's path, trimmed", got, err)
	}
}

func TestFindWithSearchesPath(t *testing.T) {
	getenv := func(string) string { return "" }
	var searched string
	lookPath := func(name string) (string, error) { searched = name; return "/usr/bin/" + name, nil }
	got, err := migraterunner.FindWith(getenv, lookPath, "")
	if err != nil || got != "/usr/bin/superschematic-migrate" || searched != migraterunner.Binary {
		t.Errorf("FindWith = %q, %v (searched %q), want the runner on PATH", got, err, searched)
	}
}

func TestFindWithRefusesWithWhatTheRunnerIsFor(t *testing.T) {
	missing := errors.New("not found")
	getenv := func(string) string { return "" }
	lookPath := func(string) (string, error) { return "", missing }
	_, err := migraterunner.FindWith(getenv, lookPath, "it prepares the queries")
	if !errors.Is(err, missing) {
		t.Fatalf("FindWith = %v, want it to wrap the PATH search's error", err)
	}
	for _, want := range []string{
		"superschematic-migrate is not on PATH, and SUPERSCHEMATIC_MIGRATE names no runner; it prepares the queries: ",
		"go build -o \"$(go env GOPATH)/bin/superschematic-migrate\" ./cmd/superschematic-migrate",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("FindWith's refusal %q does not say %q", err, want)
		}
	}
	if _, err := migraterunner.FindWith(getenv, lookPath, ""); err == nil || strings.Contains(err.Error(), "runner; ") {
		t.Errorf("FindWith without a reason = %v, want no empty clause", err)
	}
}
