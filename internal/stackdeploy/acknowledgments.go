package stackdeploy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/sqlmigrate"
)

// A pull request keeps the migration hazards it acknowledges in the
// repository, beside the Stack service it deploys (#636): one file
// per environment, AcknowledgmentsDir/<environment>.json, which the pull
// request edits and its review reads, as it reads the plan the CI's plan
// job prints. The generated workflow's plan, preview and deploy jobs pass
// the directory to `stack plan` and `stack deploy` with --acknowledgments.
//
// Each acknowledgment is bound to the move it was reviewed for: the DB
// service, the hazard's id and the hash of the model the plan moves the
// service to. An acknowledgment of another move acknowledges nothing, and
// the gate refuses it rather than leave it in the file to acknowledge a
// later hazard of the same id unread.

// AcknowledgmentsDir is the directory of a Stack service that holds the
// acknowledgments of its environments.
const AcknowledgmentsDir = "acknowledgments"

// Acknowledgment is one hazard a pull request acknowledges for an
// environment.
type Acknowledgment struct {
	// Service is the DB service whose plan has the hazard.
	Service string `json:"service"`
	// Hazard is the hazard's id, as the plan lists it and --allow takes it.
	Hazard string `json:"hazard"`
	// To is the hash of the model the plan moves Service to: the
	// acknowledgment holds for that move only.
	To string `json:"to"`
	// Reason says why the hazard is safe to run, for the review.
	Reason string `json:"reason"`
}

// AcknowledgmentsFile is the document of one environment's
// acknowledgments.
type AcknowledgmentsFile struct {
	Acknowledgments []Acknowledgment `json:"acknowledgments"`
}

// ReadAcknowledgments reads environment's acknowledgments from dir, an
// acknowledgments directory: dir/<environment>.json, or none when the
// file or the directory does not exist. It refuses a directory with any
// other entry than a JSON file of one of environments, the stack's, so a
// file that names no environment, or a misspelt one, fails rather than
// acknowledging nothing unseen. It returns the file's path, which a
// refusal names, whether or not the file exists.
func ReadAcknowledgments(dir, environment string, environments []string) ([]Acknowledgment, string, error) {
	path := filepath.Join(dir, environment+".json")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, path, nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("--acknowledgments: %w", err)
	}
	var unknown []string
	for _, e := range entries {
		name := strings.TrimSuffix(e.Name(), ".json")
		if !e.Type().IsRegular() || name == e.Name() || !slices.Contains(environments, name) {
			unknown = append(unknown, e.Name())
		}
	}
	if len(unknown) > 0 {
		return nil, "", fmt.Errorf("%s holds %s, and holds only <environment>.json for an environment of the stack (its environments: %s)",
			dir, strings.Join(unknown, ", "), strings.Join(environments, ", "))
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, path, nil
	}
	if err != nil {
		return nil, "", err
	}
	acks, err := ParseAcknowledgments(data)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", path, err)
	}
	return acks, path, nil
}

// ParseAcknowledgments reads an acknowledgments file. It refuses a member
// it does not know, an acknowledgment with an empty field or a hazard id
// of no class, and two acknowledgments of one service's hazard.
func ParseAcknowledgments(data []byte) ([]Acknowledgment, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var file AcknowledgmentsFile
	if err := dec.Decode(&file); err != nil {
		return nil, fmt.Errorf("not an acknowledgments file: %w", err)
	}
	if dec.More() {
		return nil, fmt.Errorf("not an acknowledgments file: more than one JSON value")
	}
	seen := map[[2]string]bool{}
	for i, a := range file.Acknowledgments {
		var missing []string
		for _, f := range [][2]string{{"service", a.Service}, {"hazard", a.Hazard}, {"to", a.To}, {"reason", a.Reason}} {
			if strings.TrimSpace(f[1]) == "" {
				missing = append(missing, f[0])
			}
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("acknowledgment %d has no %s", i+1, strings.Join(missing, ", "))
		}
		if !knownHazardClass(a.Hazard) {
			return nil, fmt.Errorf("acknowledgment %d: %q is no hazard id: an id is <class>:<subject>, with a class of %s", i+1, a.Hazard, hazardClassList())
		}
		key := [2]string{a.Service, a.Hazard}
		if seen[key] {
			return nil, fmt.Errorf("acknowledgment %d: %s's %s is acknowledged twice", i+1, a.Service, a.Hazard)
		}
		seen[key] = true
	}
	return file.Acknowledgments, nil
}

func knownHazardClass(id string) bool {
	class, subject, ok := strings.Cut(id, ":")
	return ok && subject != "" && slices.Contains(sqlmigrate.HazardClasses, sqlmigrate.HazardClass(class))
}

func hazardClassList() string {
	var classes []string
	for _, c := range sqlmigrate.HazardClasses {
		classes = append(classes, string(c))
	}
	return strings.Join(classes, ", ")
}

// acknowledgments checks each acknowledgment against plans, and returns
// the ids of the hazards each service's acknowledgments acknowledge. An
// acknowledgment problem is one of:
//
//   - a service the run migrates no plan of;
//   - a move other than the plan's: its To is not the plan's, since the
//     schema changed after the review;
//   - a hazard the plan has no step of, when the plan has steps. A plan
//     with none has run: the run holds To already, and its
//     acknowledgments, spent, acknowledge nothing and stay until the
//     service's schema next changes.
func (g Gate) acknowledgments(plans []*DatabasePlan) (map[string][]string, []string) {
	byService := map[string]*DatabasePlan{}
	for _, p := range plans {
		byService[p.Service] = p
	}
	acked := map[string][]string{}
	var problems []string
	for _, a := range g.Acknowledged {
		plan := byService[a.Service]
		switch {
		case plan == nil:
			problems = append(problems, fmt.Sprintf("%s: this environment migrates no DB service %s", a.Hazard, a.Service))
		case plan.To != a.To:
			problems = append(problems, fmt.Sprintf("%s of %s acknowledges the move to model %s, and this plan moves %s to %s: the schema changed since it was acknowledged; review the new plan, then acknowledge its hazards for %s or remove this one",
				a.Hazard, a.Service, a.To, a.Service, plan.To, plan.To))
		case slices.ContainsFunc(plan.Hazards, func(h Hazard) bool { return h.ID == a.Hazard }):
			acked[a.Service] = append(acked[a.Service], a.Hazard)
		case plan.ExpandSteps+plan.ContractSteps > 0:
			problems = append(problems, fmt.Sprintf("%s of %s: the plan to %s has no such hazard", a.Hazard, a.Service, a.To))
		}
	}
	return acked, problems
}

// AcknowledgmentsError is a gate whose acknowledgments do not match the
// plans: each problem names one acknowledgment.
type AcknowledgmentsError struct {
	// File is the file the acknowledgments were read from.
	File     string
	Problems []string
}

func (e *AcknowledgmentsError) Error() string {
	var b strings.Builder
	where := "the acknowledgments"
	if e.File != "" {
		where = e.File
	}
	fmt.Fprintf(&b, "%s holds %d acknowledgment(s) that do not match the migration plans:", where, len(e.Problems))
	for _, p := range e.Problems {
		fmt.Fprintf(&b, "\n  %s", p)
	}
	return b.String()
}

// suggest is the acknowledgment of h, for a refusal to print: its Reason
// is for the pull request to fill in.
func (h Hazard) suggest() Acknowledgment {
	return Acknowledgment{Service: h.Service, Hazard: h.ID, To: h.To, Reason: "<why it is safe>"}
}
