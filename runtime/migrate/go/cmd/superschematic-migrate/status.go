package main

import (
	"encoding/json"
	"io"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
)

// StatusVersion is the version of what status --json prints.
const StatusVersion = 1

// statusJSON is what status --json prints (runtime/migrate/README.md,
// "status"): the status the text form prints, as one object, which the
// console of a stack reads for each database (#700).
type statusJSON struct {
	Version   int          `json:"version"`
	Service   string       `json:"service"`
	Recorded  bool         `json:"recorded"`
	Dialect   string       `json:"dialect,omitempty"`
	ModelHash string       `json:"modelHash,omitempty"`
	PlanHash  string       `json:"planHash,omitempty"`
	PlanPhase string       `json:"planPhase,omitempty"`
	UpdatedAt string       `json:"updatedAt,omitempty"`
	Steps     []statusStep `json:"steps,omitempty"`
}

// statusStep is one logged step of the plan in progress.
type statusStep struct {
	Step       int    `json:"step"`
	Phase      string `json:"phase"`
	Subject    string `json:"subject"`
	StartedAt  string `json:"startedAt"`
	FinishedAt string `json:"finishedAt,omitempty"`
}

// writeStatusJSON prints st as one JSON object and a newline.
func writeStatusJSON(w io.Writer, st *migrate.Status) error {
	out := statusJSON{
		Version:   StatusVersion,
		Service:   st.Service,
		Recorded:  st.Recorded,
		Dialect:   string(st.Dialect),
		ModelHash: st.ModelHash,
		PlanHash:  st.PlanHash,
		PlanPhase: st.PlanPhase,
		UpdatedAt: st.UpdatedAt,
	}
	if st.PlanHash != "" {
		for _, step := range st.Steps {
			out.Steps = append(out.Steps, statusStep{
				Step:       step.Step,
				Phase:      string(step.Phase),
				Subject:    step.Subject,
				StartedAt:  step.StartedAt,
				FinishedAt: step.FinishedAt,
			})
		}
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(out)
}
