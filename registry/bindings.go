package registry

import (
	"fmt"

	ir "github.com/parable-work/superschematic/ir"
)

// VariableKind tells a target how to supply a binding's variable.
type VariableKind uint8

const (
	// VariableText carries ordinary environment text or a graph reference.
	VariableText VariableKind = iota
	// VariableSecret reads a stack secret by ID.
	VariableSecret
	// VariableSecretMember carries the reference of a derived secret, such
	// as a credential key. The target supplies it through its secret store.
	VariableSecretMember
)

// BindingVariable is one environment variable of a deployable. Binding
// retains the connector details a target needs to attach its resources.
// Last marks the final variable of each binding in declaration order.
type BindingVariable struct {
	Name     string
	Value    any
	Kind     VariableKind
	SecretID string
	Binding  *ir.Binding
	Last     bool
}

// DerivedVariable returns the member in the form an edge's connector uses.
func (v BindingVariable) DerivedVariable() ir.DerivedVariable {
	return ir.DerivedVariable{Name: v.Name, Value: v.Value, Secret: v.Kind == VariableSecretMember}
}

// BindingVariables expands a deployable's bindings in order, with the
// variables of each derived field in the order of ir.DerivedVariables.
func BindingVariables(d ir.ResolvedDeployable) ([]BindingVariable, error) {
	out := make([]BindingVariable, 0, len(d.Bindings))
	for _, b := range d.Bindings {
		var err error
		out, err = appendBindingVariables(out, b)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// VariablesForBinding expands one binding for targets that replace or
// omit specific connectors before emitting their variables.
func VariablesForBinding(b *ir.Binding) ([]BindingVariable, error) {
	return appendBindingVariables(nil, b)
}

func appendBindingVariables(out []BindingVariable, b *ir.Binding) ([]BindingVariable, error) {
	v := BindingVariable{Binding: b, Name: b.Field, Last: true}
	switch b.Source {
	case ir.BindingLiteral, ir.BindingPeer:
		value, err := ir.EnvText(b.Value)
		if err != nil {
			return nil, fmt.Errorf("binding %s: %w", b.Field, err)
		}
		v.Value = value
	case ir.BindingParameter:
		v.Value = ir.Parameter(b.Parameter)
	case ir.BindingSecret:
		v.Kind, v.SecretID = VariableSecret, b.Secret
	case ir.BindingDerived:
		members, err := ir.DerivedVariables(b.Field, b.Value)
		if err != nil {
			return nil, fmt.Errorf("binding %s: %w", b.Field, err)
		}
		for i, member := range members {
			kind := VariableText
			if member.Secret {
				kind = VariableSecretMember
			}
			out = append(out, BindingVariable{
				Binding: b, Name: member.Name, Value: member.Value,
				Kind: kind, Last: i == len(members)-1,
			})
		}
		return out, nil
	default:
		return nil, &BindingSourceError{Field: b.Field, Source: b.Source}
	}
	return append(out, v), nil
}

// BindingSourceError identifies an unrecognized binding source.
type BindingSourceError struct {
	Field  string
	Source ir.BindingSource
}

func (e *BindingSourceError) Error() string {
	return fmt.Sprintf("binding %s has source %q", e.Field, e.Source)
}
