package generator

import (
	"testing"
)

// TestPlGoMentionsUnread holds applyUpdate and editDocument of a generated
// Go ORM to telling the writer whom an edit mentions that may not read the
// page (#1348), on both dialects: the people the edit added and nobody it
// left, in the write's transaction, and no such member when it added nobody.
func TestPlGoMentionsUnread(t *testing.T) {
	plGoORMTest(t, "fixture-pl-go-mentions-db", "TestMentionsUnread", plGoMentionsTest)
}

const plGoMentionsTest = `package orm

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	types "example.com/schemas/types/go/fixture-pl-go-mentions-db"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

func person(n int) string { return fmt.Sprintf("20000000-0000-4000-8000-%012d", n) }

func id(t *testing.T, text string) types.IdentityUUID {
	t.Helper()
	out, err := types.ParseIdentityUUID(text)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func mentioning(people ...string) json.RawMessage {
	content := []any{map[string]any{"type": "text", "text": "ask "}}
	for _, one := range people {
		content = append(content, map[string]any{"type": "mention", "attrs": map[string]any{"table": "Person", "key": access.UUIDWire(one)}})
	}
	out, _ := json.Marshal(map[string]any{"type": "paragraph", "content": content})
	return out
}

func TestMentionsUnread(t *testing.T) {
	db, exec := openMentions(t)
	owner, reader, stranger, disabled, late, unknown := person(1), person(2), person(3), person(4), person(5), person(6)
	for n := 1; n <= 5; n++ {
		exec(fmt.Sprintf("INSERT INTO person (id, email, name) VALUES ('%s', 'p%d@example.com', 'P%d')", person(n), n, n))
	}
	exec("INSERT INTO user_credential (user_id, password_hash, disabled_at) VALUES ('" + disabled + "', 'x', '2026-01-01T00:00:00Z')")
	ctx := WithPrincipal(context.Background(), access.Principal{Subject: owner, Kind: access.KindUser})
	page := func() types.IdentityUUID {
		t.Helper()
		create := NewPageCreate()
		create.Title, create.Audience = "A page", "named"
		create.AudienceNamed = []types.IdentityUUID{id(t, reader), id(t, disabled)}
		row, err := db.GetPageRepository().CreateOne(ctx, create)
		if err != nil {
			t.Fatal(err)
		}
		return *row.Id
	}
	at := "end"
	params := func(people ...string) PageCollaborativeEditDocumentParams {
		return PageCollaborativeEditDocumentParams{Field: "body", Edits: []PageCollaborativeEditDocumentParamsEditsItem{{Insert: mentioning(people...), At: &at}}}
	}
	wire := func(people ...string) []string {
		out := []string{}
		for _, one := range people {
			out = append(out, access.UUIDWire(one))
		}
		slices.Sort(out)
		return out
	}
	same := func(what string, got, want []string) {
		t.Helper()
		sorted := slices.Clone(got)
		slices.Sort(sorted)
		if (got == nil) != (want == nil) || !slices.Equal(sorted, want) {
			t.Errorf("%s: %v, want %v", what, got, want)
		}
	}
	first := page()
	edit := func(what string, want []string, people ...string) {
		t.Helper()
		out, err := db.GetPageRepository().Collaborative().EditDocument(ctx, first, params(people...))
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if !out.Committed {
			t.Fatalf("%s did not commit: %+v", what, out)
		}
		same(what, out.MentionsUnread, want)
		body, _ := json.Marshal(out)
		if strings.Contains(string(body), "mentionsUnread") != (want != nil) {
			t.Errorf("%s: its JSON is %s", what, body)
		}
	}
	edit("an edit that mentions nobody", nil)
	edit("an edit that mentions a reader, a stranger, a disabled user, an id of nobody and the writer", wire(stranger, disabled), reader, stranger, disabled, unknown, owner)
	edit("an edit that adds nobody to them", nil, stranger)
	edit("an edit with one more", wire(late), stranger, late)

	second := page()
	out, err := db.GetPageRepository().Collaborative().EditDocument(ctx, second, params(reader))
	if err != nil {
		t.Fatal(err)
	}
	same("an edit that mentions only a reader", out.MentionsUnread, []string{})

	// Another client's update, of the first page's whole draft, on a page
	// whose document is empty: applyUpdate says the same.
	draft, err := db.GetPageRepository().Collaborative().ReadDraft(ctx, first, PageCollaborativeReadDraftParams{})
	if err != nil {
		t.Fatal(err)
	}
	third := page()
	rolledBack := fmt.Errorf("undone")
	if err := db.Transaction(ctx, func(tx TxInterface) error {
		applied, err := tx.GetPageRepository().Collaborative().ApplyUpdate(ctx, third, PageCollaborativeApplyUpdateParams{Update: *draft.Snapshot})
		if err != nil {
			return err
		}
		same("an update in a transaction", applied.MentionsUnread, wire(stranger, disabled, late))
		return rolledBack
	}); err != rolledBack {
		t.Fatal(err)
	}
	applied, err := db.GetPageRepository().Collaborative().ApplyUpdate(ctx, third, PageCollaborativeApplyUpdateParams{Update: *draft.Snapshot})
	if err != nil {
		t.Fatal(err)
	}
	same("an update", applied.MentionsUnread, wire(stranger, disabled, late))
	again, err := db.GetPageRepository().Collaborative().ApplyUpdate(ctx, third, PageCollaborativeApplyUpdateParams{Update: *draft.Snapshot})
	if err != nil {
		t.Fatal(err)
	}
	same("the update again", again.MentionsUnread, nil)
}
`
