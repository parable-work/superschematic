package rustgen

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// RuntimeFeatures is what runtime mode's handler reads of the features
// whose tables, triggers and queues a plan writes and a worker or a
// repository of a build serves (D117, #1325): a queued @audience. Each part
// is the definition the generated Rust ORM or worker reads, written by the
// functions that write those, so a build and a runtime environment serve
// one table alike. It is a member of the layout document a publish records
// (behaviorlayout.Layout.Features).
type RuntimeFeatures struct {
	// Queues are the queues runtime mode's background pass takes messages
	// from, by their classes' names, each with the statements of the
	// database's dialect alone.
	Queues map[string]QueueDescriptor `json:"queues,omitempty"`

	// Audiences are the tables whose audience a queue passes down, by
	// their types' names.
	Audiences map[string]RuntimeAudience `json:"audiences,omitempty"`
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
	features := &RuntimeFeatures{
		Queues: map[string]QueueDescriptor{}, Audiences: map[string]RuntimeAudience{},
	}
	read := map[string]bool{}
	for i := range tables {
		table := &tables[i]
		td := schema.Types[table.Type]
		if td == nil {
			continue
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
	if len(read) == 0 {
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
