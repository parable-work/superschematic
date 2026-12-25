package notify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
)

// MentionsMessage is a message of a @mentions queue (#1348): the row, by its
// table's type name and its key, the people a write added to those its
// documents mention, and who wrote it, "" when the write named nobody.
type MentionsMessage struct {
	Table  string
	Key    string
	People []string
	Writer string
}

// MentionReaders says who of people are to hear that the row of typeName
// whose key is key mentions them, in tx, the notifier's transaction: each one
// its documents still mention, who is active, a member of the tenant, and
// reads the row now. A generated API gives its ORM's Sharing.
type MentionReaders func(ctx context.Context, tx any, typeName, key string, people []string) ([]string, error)

// Mentioned handles a message of a @mentions queue (#1348), whose id is id:
// it tells each person the message names, and readers keeps, that the row's
// documents mention them, as the event <table>.mentioned (page.mentioned)
// with the writer as its payload's author and the person as its subjects.
// Whoever readers leaves out is told nothing, then or later. A message
// handled twice tells each person once: the event's id is made of the
// message's and the person's, and an event holds one notice per recipient.
func (n *Notifier) Mentioned(ctx context.Context, id string, message MentionsMessage, readers MentionReaders) error {
	if id == "" || message.Table == "" || message.Key == "" {
		return refused("a message of a @mentions queue names no id, table and key")
	}
	return n.host.Transaction(ctx, func(h notifications.Host) error {
		people, err := readers(ctx, h.Tx(), message.Table, message.Key, message.People)
		if err != nil {
			return err
		}
		var author any
		if message.Writer != "" {
			author = SameID(message.Writer)
		}
		for _, person := range people {
			person = SameID(person)
			_, err := n.raiseIn(ctx, h, RaiseInput{
				Table: message.Table, Key: SameID(message.Key), Kind: mentionEventKind(message.Table),
				Payload: map[string]any{"author": author, "subjects": []string{person}},
				ID:      mentionEventID(id, person),
			}, true)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// mentionEventKind is the kind of the event a mention in a row of typeName
// raises, as ir.MentionEventKind writes it: page.mentioned.
func mentionEventKind(typeName string) string {
	return strings.ToLower(typeName[:1]) + typeName[1:] + ".mentioned"
}

// mentionEventID is the id of the event that tells person of the message, the
// same each time it is handled: a UUID of version 8 made of a hash of the two,
// as the other runtimes make it.
func mentionEventID(message, person string) string {
	sum := sha256.Sum256([]byte("mentioned:" + SameID(message) + ":" + SameID(person)))
	sum[6] = sum[6]&0x0f | 0x80
	sum[8] = sum[8]&0x3f | 0x80
	h := hex.EncodeToString(sum[:16])
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[:8], h[8:12], h[12:16], h[16:20], h[20:])
}
