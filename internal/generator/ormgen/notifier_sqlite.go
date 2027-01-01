package ormgen

import "fmt"

// The notifier, the parties and the agent dispatcher on SQLite in the Go
// ORM (#618, as D189): for a database that lists sqlite, notifications_sqlite.go
// makes the notifier's host of notifications.go run over the SQLite
// database, its statements on the database's connection and its dispatch
// queue's enqueue and claims on SQLite (queues_sqlite.go), and
// orchestration_sqlite.go does the same for orchestration.go's, a
// behavior's operation run through the core in a SQLite repository's
// transaction. Each part's columns carry how a SQLite column holds them
// (notifierColumnOf), which the runtime reads a cell by.

// checkNotifierQueuesOnSQLite refuses a database that lists sqlite whose
// notifier or orchestration enqueues on a queue SQLite's clients cannot
// claim (Queue.SQLiteUnsupported), which the SQLite host could not drain.
func checkNotifierQueuesOnSQLite(output *ORMOutput) error {
	if !output.SQLite || output.Notifications == nil {
		return nil
	}
	names := []string{output.Notifications.Dispatch}
	if o := output.Orchestration; o != nil {
		names = append(names, o.RunRequests, o.Requests)
	}
	for _, name := range names {
		if name == "" {
			continue
		}
		for _, q := range output.SQLiteLeftOut() {
			if q.Name == name {
				return fmt.Errorf("ormgen: the notifier's queue %s has no claims on SQLite (its %s), so the Go notifier cannot run on SQLite; list postgres alone in the DB service's outputs.sql.dialects", name, q.SQLiteUnsupported)
			}
		}
	}
	return nil
}
