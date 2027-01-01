package ir

import (
	"reflect"
	"testing"
)

func TestScalarDefClone(t *testing.T) {
	if (*ScalarDef)(nil).Clone() != nil {
		t.Fatal("cloning a nil scalar returned a definition")
	}
	if got := (&ScalarDef{}).Clone(); !reflect.DeepEqual(got, &ScalarDef{}) {
		t.Fatalf("clone filled in absent metadata: %+v", got)
	}
	scalar := func() *ScalarDef {
		return &ScalarDef{
			Name: "Example", TypeMappings: map[string]string{"go": "string"}, ReservedWords: []string{"all"},
			Minimum: new(int64(1)), Maximum: new(int64(10)),
			FileUpload:       &FileUploadConfig{AllowedTypes: []string{"image/png"}, AllowedExtensions: []string{".png"}},
			ImageConstraints: &ImageConstraints{MinAspectRatio: new(0.5), MaxAspectRatio: new(2.0)},
		}
	}
	source := scalar()
	got := source.Clone()
	if !reflect.DeepEqual(got, source) {
		t.Fatalf("clone = %+v, want %+v", got, source)
	}
	got.Name = "Changed"
	got.TypeMappings["go"] = "int"
	got.ReservedWords[0] = "none"
	*got.Minimum, *got.Maximum = 2, 9
	got.FileUpload.AllowedTypes[0] = "image/jpeg"
	got.FileUpload.AllowedExtensions[0] = ".jpg"
	*got.ImageConstraints.MinAspectRatio, *got.ImageConstraints.MaxAspectRatio = 0.75, 1.5
	if !reflect.DeepEqual(source, scalar()) {
		t.Errorf("changing the clone changed its source: %+v", source)
	}
}
