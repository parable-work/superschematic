package console

import "encoding/json"

// The read documents the console writes, for the tests that check them
// against goldens the migration runner's tests run.

func indented(doc readDocument) ([]byte, error) {
	data, err := json.MarshalIndent(doc, "", "  ")
	return append(data, '\n'), err
}

// TableReadDocument is the read document of page of table.
func TableReadDocument(service, dialect string, table Table, page Page) ([]byte, error) {
	read, err := buildRead(service, dialect, table, page)
	if err != nil {
		return nil, err
	}
	return indented(read.doc)
}

// QueueCountsDocument is the read document of a queue's counts.
func QueueCountsDocument(service, dialect, table string) ([]byte, error) {
	doc, err := queueRead(service, dialect, table)
	if err != nil {
		return nil, err
	}
	return indented(doc)
}

// MessagesDocument is the read document of a page of a queue's messages
// in state.
func MessagesDocument(q Queue, dialect string, table Table, state string, page Page) ([]byte, error) {
	read, err := messagesRead(q, dialect, table, state, page)
	if err != nil {
		return nil, err
	}
	return indented(read.doc)
}
