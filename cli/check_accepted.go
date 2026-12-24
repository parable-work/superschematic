package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/parable-work/superschematic/internal/loader/verify"
)

// acceptedWarningsFile is the file at the schemas root that names the
// warnings a project has read and keeps, each with its reason, so
// `check --strict` can fail on every other one.
const acceptedWarningsFile = "accepted-warnings.json"

// acceptedWarning accepts the warnings of one service whose message holds
// a text.
type acceptedWarning struct {
	// Service is the service the warning is of.
	Service string `json:"service"`
	// Message is a part of the warning's message, long enough to name it.
	Message string `json:"message"`
	// Reason says why the project keeps the warning.
	Reason string `json:"reason"`

	used bool
}

func (a *acceptedWarning) matches(d checkDiagnostic) bool {
	return d.Severity == string(verify.SeverityWarning) && d.Service == a.Service && strings.Contains(d.Message, a.Message)
}

// readAcceptedWarnings reads the schemas root's accepted-warnings.json,
// strictly. A root without the file accepts none.
func readAcceptedWarnings(schemasRoot string) ([]*acceptedWarning, error) {
	data, err := os.ReadFile(filepath.Join(schemasRoot, acceptedWarningsFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var file struct {
		Accepted []*acceptedWarning `json:"accepted"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return nil, fmt.Errorf("%s: %w; it holds {\"accepted\": [{\"service\", \"message\", \"reason\"}]}", acceptedWarningsFile, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s holds more than one JSON value", acceptedWarningsFile)
	}
	for i, a := range file.Accepted {
		if a == nil {
			return nil, fmt.Errorf("%s: accepted[%d] is null", acceptedWarningsFile, i)
		}
		for _, member := range []struct{ name, value string }{
			{"service", a.Service}, {"message", a.Message}, {"reason", a.Reason},
		} {
			if strings.TrimSpace(member.value) == "" {
				return nil, fmt.Errorf("%s: accepted[%d] has no %s", acceptedWarningsFile, i, member.name)
			}
		}
	}
	return file.Accepted, nil
}

// acceptWarnings marks each of the report's warnings an entry of the
// schemas root's accepted-warnings.json names with the entry's reason. An
// entry that names no warning is itself a warning, once every service of
// the root was checked and loaded, so the file holds no more than the
// project still needs; an unreadable file is an error.
func (c *checker) acceptWarnings(report *checkReport) {
	file := diagnosticPath(filepath.Join(c.schemasRoot, acceptedWarningsFile))
	accepted, err := readAcceptedWarnings(c.schemasRoot)
	if err != nil {
		report.Errors++
		report.Diagnostics = append(report.Diagnostics, checkDiagnostic{File: file, Severity: string(verify.SeverityError), Message: err.Error()})
		return
	}
	for i := range report.Diagnostics {
		d := &report.Diagnostics[i]
		for _, a := range accepted {
			if !a.matches(*d) {
				continue
			}
			a.used = true
			if d.Accepted == "" {
				d.Accepted = a.Reason
				report.Accepted++
			}
		}
	}
	if c.target != "" || report.Errors > 0 {
		return
	}
	for _, a := range accepted {
		if a.used {
			continue
		}
		report.Warnings++
		report.Diagnostics = append(report.Diagnostics, checkDiagnostic{
			File:     file,
			Severity: string(verify.SeverityWarning),
			Message:  fmt.Sprintf("service %s has no warning whose message holds %q; remove the entry", a.Service, a.Message),
		})
	}
}
