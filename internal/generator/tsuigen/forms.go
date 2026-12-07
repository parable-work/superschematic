package tsuigen

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/uimodel"
)

// Form is the form model of one object type: an operation's input, or a
// type an input nests.
type Form struct {
	// Const is the model's name, <Type>Form, and TSType the type's name in
	// the types package.
	Const  string
	Type   string
	TSType string
	// Validator is the types package's validate<Type>, which the SDK's
	// method runs on an input, set on an operation's input type; empty for
	// a type only an input nests, which its input's validator checks.
	Validator string
	// Fields are the TypeScript literals of its fields.
	Fields []string
	// files marks an input whose upload fields are files (D81).
	files bool
}

// formOf is the form of the object type named name, built once, after the
// forms it nests. upload reports whether its top-level upload fields are
// files, which an operation's SDK method sends as parts of their own.
func (g *generator) formOf(typeDef *ir.TypeDef, upload bool) (*Form, error) {
	if f, ok := g.forms[typeDef.Name]; ok {
		if upload && !f.files {
			g.note(fmt.Sprintf("%s: its upload fields are not files in its form, as another input nests it", typeDef.Name))
		}
		return f, nil
	}
	st := g.formBuilder.StructOf(typeDef)
	f := &Form{Const: typeIdent(typeDef.Name) + "Form", Type: typeDef.Name, TSType: typeIdent(typeDef.Name), files: upload}
	if err := g.claim(f.Const, "the form of "+typeDef.Name); err != nil {
		return nil, err
	}
	g.forms[typeDef.Name] = f
	for _, field := range st.Fields {
		if field.Child != nil {
			if _, err := g.formOf(field.Child.Type, false); err != nil {
				return nil, err
			}
		}
		literal, err := g.fieldLiteral(field, site{owner: typeDef, upload: upload})
		if err != nil {
			return nil, err
		}
		f.Fields = append(f.Fields, literal)
	}
	g.pkg.Forms = append(g.pkg.Forms, f)
	return f, nil
}

// site is where a form holds a field: owner, the type that declares it,
// whose reference it may hold, or arg, the operation's argument it is;
// upload makes an upload field a file; location is an argument's.
type site struct {
	owner    *ir.TypeDef
	arg      *ir.ArgumentDef
	upload   bool
	location string
}

// fieldLiteral writes one field of a form as its TypeScript literal.
func (g *generator) fieldLiteral(f *uimodel.Field, at site) (string, error) {
	owner, location := at.owner, at.location
	var props []string
	add := func(key, value string) { props = append(props, key+": "+value) }
	if at.upload {
		if file := g.schemas.FileOf(f.Def); file != nil {
			add("kind", tsutil.Quote("file"))
			g.base(add, f, location)
			if file.Accept != "" {
				add("accept", tsutil.Quote(file.Accept))
			}
			add("maxBytes", strconv.FormatInt(file.MaxBytes, 10))
			if file.Category != "" {
				add("category", tsutil.Quote(file.Category))
			}
			if file.Multiple {
				g.note(fmt.Sprintf("%s.%s: a list of files has one file control, as the SDK's method sends one file", owner.Name, f.Def.Name))
			}
			return "{ " + strings.Join(props, ", ") + " }", nil
		}
	}
	add("kind", tsutil.Quote(string(f.Kind)))
	g.base(add, f, location)
	switch f.Kind {
	case uimodel.KindValue, uimodel.KindValueRows:
		add("control", tsutil.Quote(string(f.Control)))
		add("read", tsutil.Quote(string(f.Read)))
		add("rules", rulesLiteral(f.Rules))
		if f.Enum != nil {
			add("options", g.enum(f.Enum).Const)
		}
		if f.Choosable {
			add("choosable", "true")
			choice, err := g.reference(at, f)
			if err != nil {
				return "", err
			}
			if choice != nil {
				add("choices", choice.Const)
			}
		}
		if f.Currency != "" {
			add("currency", tsutil.Quote(f.Currency))
			add("signed", strconv.FormatBool(f.Signed))
		}
		if f.Kind == uimodel.KindValue && f.Default != nil {
			add("default", tsutil.Quote(f.Default.Text))
			if f.Default.Minor != nil {
				add("minor", strconv.FormatInt(*f.Default.Minor, 10))
			}
		}
	case uimodel.KindObject:
		add("form", "() => "+g.forms[f.Child.Type.Name].Const)
	case uimodel.KindGroup:
		add("options", g.enum(f.Enum).Const)
	}
	switch f.Kind {
	case uimodel.KindObjectRows:
		add("form", "() => "+g.forms[f.Child.Type.Name].Const)
		g.rows(add, f)
	case uimodel.KindValueRows:
		g.rows(add, f)
	}
	return "{ " + strings.Join(props, ", ") + " }", nil
}

// base adds the members every field has.
func (g *generator) base(add func(key, value string), f *uimodel.Field, location string) {
	add("name", tsutil.Quote(f.Def.Name))
	add("label", tsutil.Quote(f.Label))
	if f.Hint != "" {
		add("hint", tsutil.Quote(f.Hint))
	}
	add("required", strconv.FormatBool(f.Required))
	if f.Hidden {
		add("hidden", "true")
	}
	if location != "" {
		add("location", tsutil.Quote(location))
	}
}

// rows adds a list's bounds and labels.
func (g *generator) rows(add func(key, value string), f *uimodel.Field) {
	add("min", strconv.Itoa(f.Min))
	if f.Max != nil {
		add("max", strconv.Itoa(*f.Max))
	}
	add("limit", strconv.Itoa(f.Limit()))
	add("start", strconv.Itoa(f.Start))
	add("rowLabel", tsutil.Quote(f.RowLabel))
	add("addLabel", tsutil.Quote(f.AddLabel))
}

// rulesLiteral is a control's rules as a TypeScript literal.
func rulesLiteral(r uimodel.Rules) string {
	var props []string
	if r.MinLength != nil {
		props = append(props, "minLength: "+strconv.Itoa(*r.MinLength))
	}
	if r.MaxLength != nil {
		props = append(props, "maxLength: "+strconv.Itoa(*r.MaxLength))
	}
	if r.Pattern != "" {
		props = append(props, "pattern: "+tsutil.Quote(r.Pattern))
	}
	if r.Step != "" {
		props = append(props, "step: "+tsutil.Quote(r.Step))
	}
	if r.Min != nil {
		props = append(props, "min: "+strconv.FormatFloat(*r.Min, 'f', -1, 64))
	}
	if r.Max != nil {
		props = append(props, "max: "+strconv.FormatFloat(*r.Max, 'f', -1, 64))
	}
	if r.Placeholder != "" {
		props = append(props, "placeholder: "+tsutil.Quote(r.Placeholder))
	}
	if len(props) == 0 {
		return "{}"
	}
	return "{ " + strings.Join(props, ", ") + " }"
}
