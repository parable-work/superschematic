package rustgen

import (
	"fmt"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/ormdef"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// RuntimeFeatures is what runtime mode's handler reads of the features
// whose tables, triggers and queues a plan writes and a worker or a
// repository of a build serves (D117, #1325): a queued @audience, a
// @searchable's index, and the references and the files of a row. Each
// part is the definition the generated Rust ORM or worker reads, written
// by the functions that write those, so a build and a runtime environment
// serve one table alike. It is a member of the layout document a publish
// records (behaviorlayout.Layout.Features).
type RuntimeFeatures struct {
	// Queues are the queues runtime mode's background pass takes messages
	// from, by their classes' names, each with the statements of the
	// database's dialect alone.
	Queues map[string]QueueDescriptor `json:"queues,omitempty"`

	// Audiences are the tables whose audience a queue passes down, by
	// their types' names.
	Audiences map[string]RuntimeAudience `json:"audiences,omitempty"`

	// Searchables are the @searchable tables, by their types' names, each
	// the definition a search and an indexing read.
	Searchables map[string]*ormdef.Searchable `json:"searchables,omitempty"`

	// References are the sub-tables, the targets and the conversations the
	// references of a row and its backlinks read (D154).
	References *rustRowReferences `json:"references,omitempty"`

	// Cleared are the @references tables whose cleared queue tells of the
	// references a target's delete cleared, by their types' names, each
	// with its queue.
	Cleared map[string]string `json:"cleared,omitempty"`

	// Attachments are the sub-tables a row's files are kept in (D154).
	Attachments *rustAttachments `json:"attachments,omitempty"`

	// Released are the queues that name the objects no file may name any
	// more, each once.
	Released []string `json:"released,omitempty"`
}

// RuntimeAudience is a table whose @audience names a queue: the queue, and
// the statement in the database's dialect that resolves a batch of the
// rows below a parent (sqlutil.AudienceModel's Resolve).
type RuntimeAudience struct {
	Queue   string `json:"queue"`
	Resolve string `json:"resolve"`
}

// RuntimeFeaturesOf are the features of schema as runtime mode reads them
// in a database of the dialect, SQLite's or Postgres's; nil for a schema
// with none.
func RuntimeFeaturesOf(schema *ir.Schema, sqlite bool) (*RuntimeFeatures, error) {
	if schema == nil {
		return nil, nil
	}
	tables, err := sqlutil.TablesOf(schema, nil)
	if err != nil {
		return nil, err
	}
	definitions := ormdef.NewModel(schema, tables, ormdef.Rust)
	features := &RuntimeFeatures{
		Queues: map[string]QueueDescriptor{}, Audiences: map[string]RuntimeAudience{}, Searchables: map[string]*ormdef.Searchable{},
	}
	read := map[string]bool{}
	served := map[string]bool{}
	for i := range tables {
		table := &tables[i]
		td := schema.Types[table.Type]
		if td == nil {
			continue
		}
		// A borrowed type (#1325) has no feature of its own here: a reference
		// may point at its rows where its holder lists it.
		if td.Borrowed != "" {
			served[td.Name] = referencedByName(schema, td.Name)
			continue
		}
		served[td.Name] = true
		if err := runtimeRowFeatures(features, td, read); err != nil {
			return nil, err
		}
		if td.Searchable != nil {
			searchable, err := definitions.Searchable(td)
			if err != nil {
				return nil, err
			}
			if searchable.TenantScoped {
				return nil, fmt.Errorf("@searchable on %s: runtime mode searches no @tenantScoped table, since a caller of it names no tenant; a build serves one", td.Name)
			}
			if sqlite {
				body, err := sqlutil.SearchBody(td, table, true)
				if err != nil {
					return nil, err
				}
				searchable = searchable.SQLite(body, ormdef.Rust)
			}
			read[td.Searchable.Queue] = true
			features.Searchables[td.Name] = searchable
		}
		if td.Audience == nil || td.Audience.Queue == "" || table.Audience == nil {
			continue
		}
		resolve := table.Audience.Resolve
		if sqlite {
			resolve = table.Audience.SQLiteResolve
		}
		read[td.Audience.Queue] = true
		features.Audiences[td.Name] = RuntimeAudience{Queue: td.Audience.Queue, Resolve: resolve}
	}
	if features.References, features.Attachments, err = rowFeaturesOf(definitions, served); err != nil {
		return nil, err
	}
	slices.Sort(features.Released)
	features.Released = slices.Compact(features.Released)
	if len(read) == 0 && features.References == nil && features.Attachments == nil {
		return nil, nil
	}
	queues, err := RustQueues(schema, sqlite)
	if err != nil {
		return nil, err
	}
	for _, q := range queues {
		if !read[q.Name] {
			continue
		}
		descriptor := q.Descriptor
		if sqlite {
			if descriptor.SQLiteStatements == nil {
				return nil, fmt.Errorf("rustgen: queue %s has no statements on SQLite: %s", q.Name, q.SQLiteUnsupported)
			}
			descriptor.Statements = *descriptor.SQLiteStatements
		}
		descriptor.SQLiteStatements, descriptor.SQLiteAtStatements = nil, nil
		features.Queues[q.Name] = descriptor
	}
	return features, nil
}

// referencedByName reports whether a @references table of schema lists the
// type among those its references may point at.
func referencedByName(schema *ir.Schema, name string) bool {
	return slices.ContainsFunc(schema.RowReferencesTables(), func(td *ir.TypeDef) bool {
		return slices.Contains(td.RowReferences.Tables, name)
	})
}

// runtimeRowFeatures adds the queues of td's @references and @attachments
// to features and to read, and refuses what runtime mode serves neither of:
// a @tenantScoped table, since a caller names no tenant, and files a
// processor makes something of, since the server runs none.
func runtimeRowFeatures(features *RuntimeFeatures, td *ir.TypeDef, read map[string]bool) error {
	if td.TenantScoped && td.RowReferences != nil {
		return fmt.Errorf("@references on %s: runtime mode keeps no references of a @tenantScoped table, since a caller of it names no tenant; a build serves one", td.Name)
	}
	if refs := td.RowReferences; refs != nil && refs.Cleared != "" {
		read[refs.Cleared] = true
		if features.Cleared == nil {
			features.Cleared = map[string]string{}
		}
		features.Cleared[td.Name] = refs.Cleared
	}
	files := td.Attachments
	if files == nil {
		return nil
	}
	if td.TenantScoped {
		return fmt.Errorf("@attachments on %s: runtime mode keeps no files of a @tenantScoped table, since a caller of it names no tenant; a build serves one", td.Name)
	}
	if files.NeedsFileProcessor() || files.Derivatives != nil {
		return fmt.Errorf("@attachments on %s: runtime mode runs no file processor, so it takes no sanitize.stripExif, no sanitize.canonicalizeMp4 and no derivatives; a build serves them", td.Name)
	}
	read[files.Released] = true
	features.Released = append(features.Released, files.Released)
	return nil
}
