package pygen

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/patterndialect"
	schemaruntime "github.com/parable-work/superschematic/runtime/schema"
)

// HasRichText reports whether a model holds a document.
func (o *ModuleOutput) HasRichText() bool {
	for i := range o.Types {
		for _, f := range o.Types[i].Fields {
			if f.RichText != nil {
				return true
			}
		}
	}
	return false
}

// richTextConst names the spec of a type's RichText field in types.py.
func richTextConst(typeName, field string) string {
	return strings.ToUpper(codegen.ToSnakeCase(typeName)+"_"+codegen.ToSnakeCase(field)) + "_RICH_TEXT"
}

// richTextSpec is a field's JSON Schema as a Python string literal of its
// JSON, with the patterns in Python's dialect.
func richTextSpec(info *codegen.RichTextInfo) string {
	return pythonQuote(info.SpecWith(patterndialect.Python))
}

func writeRichText(output *ModuleOutput, moduleDir string) error {
	if !output.HasRichText() {
		return nil
	}
	path := filepath.Join(moduleDir, "richtext.py")
	if err := os.WriteFile(path, []byte(schemaruntime.RichTextPython), 0o644); err != nil {
		return fmt.Errorf("failed to write %s: %w", path, err)
	}
	return nil
}
