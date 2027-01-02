package ormgen

import (
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/ormdef"
	ir "github.com/parable-work/superschematic/ir"
)

// References and attachments on any row in the Go ORM (D154, D184):
// rowrefs.go holds the database's References and Attachments, the
// schema runtime's rowrefs over the database or a transaction, as the
// TypeScript ORM's orm.references and orm.attachments are the HTTP
// runtime's rowfeatures.ts. It is written for a database with a
// @references table, an @attachments table, or a table whose Comments ref
// blocks reach rows. Its definitions are shared through ormdef,
// keyed by type, with no repository member, which a Go
// repository is named by its type; Visible reads a table's rows through
// its repository, which keeps them to the caller (D180).

// RowFeaturesModel is what rowrefs.go is generated from.
type RowFeaturesModel struct {
	// References and Attachments are the definitions, as the JSON
	// rowrefs.MustParse reads, each "" for none.
	References  string
	Attachments string

	// Tables are the tables a reference, a backlink or a file reads rows
	// of through their repositories, sorted by type.
	Tables []RowFeatureTable

	// UsesTypes reports a key of the types module's, which rowrefs.go
	// imports.
	UsesTypes bool
}

// RowFeatureTable is one table rowrefs.go reads rows of: its type, whose
// repository Visible reads, and its key's Go type and kind, json (a UUID
// or a text key, read from its quoted wire form) or number. UUID is
// whether a statement binds the key through its ToUUID.
type RowFeatureTable struct {
	Type    string
	KeyType string
	Number  bool
	UUID    bool
}

// rowFeaturesOf is the row features model of schema's tables, nil for a
// database with no @references or @attachments table and no Comments.
func rowFeaturesOf(definitions *ormdef.Model, repositories []Repository) (*RowFeaturesModel, error) {
	repos := map[string]*Repository{}
	for i := range repositories {
		repos[repositories[i].TypeName] = &repositories[i]
	}

	// Each repository the definitions read needs a Visible case in rowrefs.go.
	read := map[string]bool{}
	references, attachments, err := definitions.RowFeaturesJSON(func(name string) (string, bool) {
		if repos[name] == nil {
			return "", false
		}
		read[name] = true
		return "", true
	})
	if err != nil {
		return nil, err
	}
	model := &RowFeaturesModel{References: references, Attachments: attachments}
	if model.References == "" && model.Attachments == "" {
		return nil, nil
	}
	names := slices.Sorted(maps.Keys(read))
	for _, name := range names {
		repo := repos[name]
		number := strings.HasPrefix(repo.LookupKeyType, "int") || strings.HasPrefix(repo.LookupKeyType, "uint") || strings.HasPrefix(repo.LookupKeyType, "float")
		model.Tables = append(model.Tables, RowFeatureTable{Type: name, KeyType: repo.LookupKeyType, Number: number, UUID: repo.PrimaryKeyIsUUID})
		model.UsesTypes = model.UsesTypes || strings.HasPrefix(repo.LookupKeyType, "types.")
	}
	return model, nil
}

func sortedTypeNamesOf(schema *ir.Schema) []string {
	return slices.Sorted(maps.Keys(schema.Types))
}
