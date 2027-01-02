package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommittedVocabulary(t *testing.T) {
	if err := generate("../../..", true); err != nil {
		t.Fatal(err)
	}
}

func TestVocabularyCheckDetectsAllStaleOutputsWithoutWriting(t *testing.T) {
	root := t.TempDir()
	read := func(path string) []byte {
		t.Helper()
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	write := func(path string, body []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files := []string{goFile, rustFile, pythonFile, schemaFile, editorFile}
	for _, file := range files {
		write(filepath.Join(root, file), read(filepath.Join("../../..", file)))
	}
	// Change one existing rule without editing a separate checker or case.
	input := read(filepath.Join("../../..", source))
	input = bytes.Replace(input, []byte(`"name": "icon"`), []byte(`"name": "newIcon"`), 1)
	write(filepath.Join(root, source), input)
	err := generate(root, true)
	for _, file := range files {
		if err == nil || !strings.Contains(err.Error(), file) {
			t.Fatalf("check missed %s: %v", file, err)
		}
		if !bytes.Equal(read(filepath.Join(root, file)), read(filepath.Join("../../..", file))) {
			t.Errorf("check modified %s", file)
		}
	}
	if err := generate(root, false); err != nil {
		t.Fatal(err)
	}
	if err := generate(root, true); err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if !bytes.Contains(read(filepath.Join(root, file)), []byte("newIcon")) {
			t.Errorf("missing attribute in %s", file)
		}
	}
}

func TestRejectsInvalidRuleBeforeWriting(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, source)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	input, err := os.ReadFile(filepath.Join("../../..", source))
	if err != nil {
		t.Fatal(err)
	}
	input = bytes.Replace(input, []byte(`"rule": "between"`), []byte(`"rule": "betwen"`), 1)
	if err := os.WriteFile(path, input, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := generate(root, false); err == nil || !strings.Contains(err.Error(), "betwen") {
		t.Fatalf("bad rule: %v", err)
	}
}
