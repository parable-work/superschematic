package rustgen

import (
	"maps"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/ormdef"
	ir "github.com/parable-work/superschematic/ir"
)

// Rust places the tenant flag after the bounds in both holder documents.
// Embed the same fields in that order to keep generated literals stable.
type rustReferencesHolder struct {
	ormdef.RowTable
	ormdef.ReferenceLimits
	ormdef.RowScope
}

type rustAttachmentsHolder struct {
	ormdef.RowTable
	ormdef.AttachmentLimits
	ormdef.RowScope
	ormdef.AttachmentMedia
}

type rustRowReferences = ormdef.RowReferences[rustReferencesHolder]
type rustAttachments = ormdef.Attachments[rustAttachmentsHolder]

// rowFeaturesOf describes the references and attachments for this
// dialect's repositories, or the subset served in runtime mode.
func rowFeaturesOf(definitions *ormdef.Model, repository map[string]bool) (*rustRowReferences, *rustAttachments, error) {
	refs, atts, err := definitions.RowFeatures(func(name string) (string, bool) {
		return "", repository[name]
	})
	if err != nil {
		return nil, nil, err
	}
	var references *rustRowReferences
	if refs != nil {
		references = &rustRowReferences{
			Holders: make(map[string]rustReferencesHolder, len(refs.Holders)),
			Targets: refs.Targets, Comments: refs.Comments,
		}
		for name, holder := range refs.Holders {
			references.Holders[name] = rustReferencesHolder{holder.RowTable, holder.ReferenceLimits, holder.RowScope}
		}
		listOwnTargets(definitions.Schema, references)
	}
	var attachments *rustAttachments
	if atts != nil {
		attachments = &rustAttachments{Holders: make(map[string]rustAttachmentsHolder, len(atts.Holders))}
		for name, holder := range atts.Holders {
			attachments.Holders[name] = rustAttachmentsHolder{holder.RowTable, holder.AttachmentLimits, holder.RowScope, holder.AttachmentMedia}
		}
	}
	return references, attachments, nil
}

// listOwnTargets lists the tables a holder that lists none may point at,
// where the targets hold a borrowed one (#1325): those of its own service,
// since the plan writes a borrowed table a trigger that clears a
// reference to its rows only for a holder that lists it.
func listOwnTargets(schema *ir.Schema, refs *rustRowReferences) {
	var own []string
	borrows := false
	for _, name := range slices.Sorted(maps.Keys(refs.Targets)) {
		if schema.Types[name].Borrowed != "" {
			borrows = true
			continue
		}
		own = append(own, name)
	}
	if !borrows {
		return
	}
	for name, holder := range refs.Holders {
		if len(holder.Tables) == 0 {
			holder.Tables = own
			refs.Holders[name] = holder
		}
	}
}
