package loader

import (
	"github.com/parable-work/superschematic/internal/loader/tsreader"
	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
)

// formulaSources says which check a load runs of the sources its formulas
// give (#1314).
type formulaSources int

const (
	// generatedFormulas checks each source against the values a server
	// generated from the schema hands it: a build's check.
	generatedFormulas formulaSources = iota

	// runtimeFormulas checks each against the values runtime mode hands
	// it (WithRuntimeFormulas).
	runtimeFormulas

	// uncheckedFormulas checks none (WithUncheckedFormulas).
	uncheckedFormulas
)

// WithRuntimeFormulas type-checks the sources of the schema's formulas
// (#1314) against the values runtime mode hands them, which holds a
// date-time and a decimal in another form than a generated server does.
// Without it they are checked as a build checks them.
func WithRuntimeFormulas() Option {
	return func(o *loadOptions) {
		o.formulaSources = runtimeFormulas
	}
}

// WithUncheckedFormulas leaves the sources of the schema's formulas (#1314)
// unchecked: for a schema that is already served, which a check that came
// after it, or that learned to find more, does not refuse, and for one its
// own load checks.
func WithUncheckedFormulas() Option {
	return func(o *loadOptions) {
		o.formulaSources = uncheckedFormulas
	}
}

// checkFormulaSources type-checks the source each formula of schema gives
// (#1314), and reports what the checker finds as the verification pass
// reports its findings: the table, the field, and the place in the source.
// It runs on a schema that passed that pass, so the types it reads are
// sound. A schema with no source starts no checker.
func (o *loadOptions) checkFormulaSources(schema *ir.Schema, vin verify.Input) error {
	var host verify.FormulaHost
	switch o.formulaSources {
	case generatedFormulas:
		host = verify.GeneratedHost
	case runtimeFormulas:
		host = verify.RuntimeHost
	case uncheckedFormulas:
		return nil
	}
	sources := verify.FormulaSources(schema, vin.ExternalEnums, host)
	if len(sources) == 0 {
		return nil
	}
	id := func(source verify.FormulaSource, field string) string { return source.Type + "." + field }
	functions := make([]tsreader.Function, len(sources))
	for i, source := range sources {
		functions[i] = tsreader.Function{ID: id(source, source.Field), Source: source.Source, Answer: source.Answer}
		for _, input := range source.Inputs {
			member := tsreader.FunctionInput{Name: input.Name, Type: input.Type, Optional: input.Optional}
			if input.Formula != "" {
				member.By = id(source, input.Formula)
			}
			functions[i].Inputs = append(functions[i].Inputs, member)
		}
	}
	return o.profile.Measure("loader.formula-sources", func() error {
		found, err := tsreader.CheckFunctions(functions)
		if err != nil {
			return err
		}
		var res verify.Result
		for i, errs := range found {
			for _, one := range errs {
				res.ReportFormulaSource(sources[i], one.Line, one.Col, one.Msg)
			}
		}
		return res.Err()
	})
}
