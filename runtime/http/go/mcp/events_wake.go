package mcp

import "github.com/parable-work/superschematic/runtime/http/go/subscribe"

// EventWake is SQLEventStoreOptions.Wake over hub, the change notices the
// runtime already carries (#696, #1106): on Postgres a hub that a LISTEN
// on EventsNotifyChannel feeds (subscribe.ListenPostgresConfig with
// subscribe.WithChannel(EventsNotifyChannel) and
// subscribe.WithRawPayloads()), and on SQLite the hub the database's
// commit hook feeds (subscribe.OpenSQLite), whose notices name the table
// a commit wrote, logTable among them. A hub-wide wake, which a LISTEN
// that reconnected sends, wakes too.
func EventWake(hub subscribe.Hub, logTable string) func(listener func()) func() {
	return func(listener func()) func() {
		if hub == nil {
			return func() {}
		}
		return hub.Subscribe(func(notice *subscribe.Notice) {
			if notice == nil || notice.Table == EventsNotifyChannel || notice.Table == logTable {
				listener()
			}
		})
	}
}
