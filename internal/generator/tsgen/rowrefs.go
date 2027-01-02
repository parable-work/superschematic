package tsgen

import "github.com/parable-work/superschematic/internal/generator/ormdef"

// rowFeaturesOf describes the references and attachments of orm.ts. The
// TypeScript runtime opens the holder's repository by its member name.
func rowFeaturesOf(definitions *ormdef.Model, members map[string]string) (string, string, error) {
	return definitions.RowFeaturesJSON(func(name string) (string, bool) {
		member := members[name]
		return member, member != ""
	})
}
