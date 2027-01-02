package resname

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// Resolve renders a string-valued property of a running graph. Outputs
// such as a port can be numbers. Raw numbers are not string properties.
func Resolve(value any, parameters map[string]string, outputs map[string]map[string]any) (string, error) {
	r := Resolver{
		Parameters:       parameters,
		MissingParameter: MissingRunParameter,
		Output: func(ref ir.Output) (string, error) {
			value, ok := outputs[ref.Resource][ref.Name]
			if !ok {
				return "", fmt.Errorf("resource %s has no output %s yet", ref.Resource, ref.Name)
			}
			switch v := value.(type) {
			case string:
				return v, nil
			case float64:
				return strconv.FormatFloat(v, 'f', -1, 64), nil
			case int:
				return strconv.Itoa(v), nil
			}
			return "", fmt.Errorf("output %s of resource %s is %v, not a string", ref.Name, ref.Resource, value)
		},
		Literal: func(value any) (string, error) {
			if value == nil {
				return "", errors.New("it has no value")
			}
			return "", fmt.Errorf("%v is not a string or a reference", value)
		},
	}
	return r.Resolve(value)
}

// MissingRunParameter is the diagnostic for a parameter missing from a run.
func MissingRunParameter(p ir.Parameter) error {
	return fmt.Errorf("the run gives no value for parameter %s", p)
}

// Resolver renders graph strings, parameters and concatenations. Without
// hooks it accepts only names known before provisioning. A deploy target
// can supply its own output lookup (including secret outputs), literal
// conversion and diagnostic for a missing parameter.
type Resolver struct {
	Parameters       map[string]string
	Output           func(ir.Output) (string, error)
	Literal          func(any) (string, error)
	MissingParameter func(ir.Parameter) error
	// RequireComplete makes an empty part suppress the entire string,
	// for exports whose addresses may not yet be available.
	RequireComplete bool
}

// Resolve renders a graph value with the same rules for every part.
func (r Resolver) Resolve(value any) (string, error) {
	switch v := value.(type) {
	case string:
		return v, nil
	case ir.Parameter:
		if param, ok := r.Parameters[string(v)]; ok {
			return param, nil
		}
		if r.MissingParameter != nil {
			return "", r.MissingParameter(v)
		}
		return "", fmt.Errorf("parameter %s has no value", v)
	case ir.Output:
		if r.Output != nil {
			return r.Output(v)
		}
	case ir.Concat:
		var out strings.Builder
		for _, part := range v {
			text, err := r.Resolve(part)
			if err != nil || (text == "" && r.RequireComplete) {
				return "", err
			}
			out.WriteString(text)
		}
		return out.String(), nil
	}
	if r.Literal != nil {
		return r.Literal(value)
	}
	return "", fmt.Errorf("%v is not a string", value)
}
