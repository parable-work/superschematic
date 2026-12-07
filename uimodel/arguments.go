package uimodel

import (
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// ControlSearch is an operation's search argument's (SearchQuery, D62): a
// search box labeled Search, which no choices make a select.
const ControlSearch Control = "search"

// ArgumentField is the field of an operation's argument, beside its
// input's, in the form of the operation's other arguments. Its control
// and rules are those a field of the same type and rules gets
// (ValueControlOf), of a list's element for a list: an enum is a select,
// a list of an enum a group of checkboxes, any other list of values a
// control per row; a value no control holds (an object, a map, a list of
// lists or of booleans, a union, any JSON value) is its JSON text. The
// search argument is a search box. Required is an argument the operation
// requires with no default, and never a list, which may be empty.
func (b *Forms) ArgumentField(arg *ir.ArgumentDef) *Field {
	ref := arg.TypeRef
	f := &Field{
		Def:      &ir.FieldDef{Name: arg.Name, Description: arg.Description, TypeRef: ref, Required: arg.Required, Default: arg.Default, ValueRules: arg.ValueRules},
		Label:    Humanize(arg.Name),
		Hint:     FirstLine(arg.Description),
		Required: arg.Required && arg.Default == nil && !ref.IsArray,
	}
	// A list's control is its element's: no list rule has an attribute,
	// and an element is never required.
	element := &ir.FieldDef{Name: arg.Name, TypeRef: ir.TypeRef{Name: ref.Name}, Required: f.Required, ValueRules: arg.Element()}
	enum := b.schemas.Enum(ref.Name)
	switch {
	case ref.IsMap || ref.IsArrayOfArrays || b.schemas.ObjectType(ref.Name) != nil:
		b.jsonText(f, f.Def)
		f.Label = Humanize(arg.Name) + " (JSON)"
		return f
	case enum != nil:
		f.Options, f.Enum = EnumOptions(enum), enum
		f.Kind, f.Control, f.Read = KindValue, ControlSelect, ReadText
		if ref.IsArray {
			f.Kind = KindGroup
		}
		if arg.Default != nil && !ref.IsArray {
			for _, value := range enum.Values {
				if value.Name == *arg.Default || value.SerializedAs == *arg.Default {
					f.Default = &Default{Text: SerializedValue(value)}
				}
			}
		}
		return f
	}
	control, ok := b.schemas.ValueControlOf(element)
	if !ok || ref.IsArray && control.Control == ControlCheckbox {
		b.jsonText(f, f.Def)
		f.Label = Humanize(arg.Name) + " (JSON)"
		return f
	}
	f.Control, f.Read, f.Rules, f.Choosable = control.Control, control.Read, control.Rules, control.Choosable
	f.Label += control.LabelSuffix
	if ref.IsArray {
		f.Kind = KindValueRows
		bound(f, f.Def)
		f.Start, f.RowLabel, f.AddLabel = 0, f.Label, "Add"
		return f
	}
	f.Kind = KindValue
	if arg.Search && f.Read == ReadText {
		f.Control, f.Label, f.Choosable = ControlSearch, "Search", false
	}
	// A boolean's default is a checked checkbox, or none.
	if d := (&Default{Text: valueOr(arg.Default)}); arg.Default != nil && (f.Read != ReadBoolean || d.Checked()) {
		f.Default = d
	}
	return f
}

func valueOr(text *string) string {
	if text == nil {
		return ""
	}
	return *text
}

// File is the control of a field that holds an uploaded file (D81): a
// file input that takes the media types and extensions the upload allows,
// up to its size.
type File struct {
	// Accept is the file input's accept attribute: each allowed media type
	// and extension, comma-separated; empty for any file.
	Accept string
	// MaxBytes is the largest file the API takes.
	MaxBytes int64
	// Category is the scalar's hint of what the file is: "image",
	// "document"; empty for none.
	Category string
	// Multiple reports whether the field is a list of files.
	Multiple bool
}

// FileOf is the file control of field, or nil when the field holds no
// upload (ir.FileUploadOf): its own FileUpload<C>, or its scalar's.
func (s Schemas) FileOf(field *ir.FieldDef) *File {
	upload := ir.FileUploadOf(field, func(name string) (*ir.ScalarDef, bool) {
		scalar := s.Scalar(name)
		return scalar, scalar != nil
	})
	if upload == nil {
		return nil
	}
	maxBytes := int64(upload.MaxSize)
	if field.ValidateUploadMaxBytes != nil {
		maxBytes = *field.ValidateUploadMaxBytes
	}
	if maxBytes <= 0 {
		maxBytes = ir.DefaultUploadMaxBytes
	}
	accept := append(append([]string(nil), upload.AllowedTypes...), upload.AllowedExtensions...)
	return &File{Accept: strings.Join(accept, ","), MaxBytes: maxBytes, Category: upload.Category, Multiple: field.TypeRef.IsArray}
}
