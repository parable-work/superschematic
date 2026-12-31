package orm

// The Go repositories of fixture-merge-access-db on a SQLite file (D147,
// D156, D186): MergeInto keeps to its caller as on Postgres
// (merge_access_test.go, ormgen's TestMergeIntoKeepsToTheCallerOnPostgres),
// each row's reach read in SQLite's words.

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	types "example.com/schemas/types/go/fixture-merge-access-db"
	"github.com/google/uuid"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	_ "modernc.org/sqlite"
)

func TestMergeIntoKeepsToTheCallerOnSQLite(t *testing.T) {
	background := context.Background()
	sqliteDDL, err := os.ReadFile("testdata/sqlite.sql")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "merge_access.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(background, string(sqliteDDL)); err != nil {
		t.Fatalf("the SQLite DDL: %v", err)
	}
	db, err := OpenSQLite(background, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	id := func(t *testing.T, u uuid.UUID) types.IdentityUUID {
		t.Helper()
		parsed, err := types.ParseIdentityUUID(u.String())
		if err != nil {
			t.Fatalf("an id: %v", err)
		}
		return parsed
	}
	text := func(key types.IdentityUUID) string { return key.ToUUID().String() }
	ada, bob, party := uuid.New(), uuid.New(), uuid.New()
	// No principal: the writes that set the rows up read and write every
	// row, as a job's do.
	ctx := WithUserID(background, id(t, ada))
	asUser := func(who uuid.UUID) context.Context {
		return WithPrincipal(ctx, access.Principal{Subject: who.String(), Kind: access.KindUser})
	}
	asParty := func(grants ...access.GrantReach) context.Context {
		return WithPrincipal(ctx, access.Principal{Subject: party.String(), Kind: access.KindParty, Grants: grants})
	}
	grant := func(target string, on types.IdentityUUID, reaches map[string][]string) access.GrantReach {
		return access.GrantReach{ID: uuid.NewString(), TargetType: target, TargetID: on.String(), Reaches: reaches}
	}
	label := func(t *testing.T, name string, owner uuid.UUID, audience string) types.IdentityUUID {
		t.Helper()
		row, err := db.Label.CreateOne(ctx, &types.Label{Name: name, Owner: id(t, owner), Audience: audience, AgentAccess: "readOnly"})
		if err != nil {
			t.Fatalf("create the label %s: %v", name, err)
		}
		return *row.Id
	}
	// note is a note on a label by author, private to its author or seen
	// by everyone.
	note := func(t *testing.T, on types.IdentityUUID, author uuid.UUID, audience string) types.IdentityUUID {
		t.Helper()
		row, err := db.LabelNote.CreateOne(ctx, &types.LabelNote{Label: types.Label{Id: &on}, Author: id(t, author), Text: "a note", Audience: audience, AgentAccess: "readOnly"})
		if err != nil {
			t.Fatalf("a note: %v", err)
		}
		return *row.Id
	}
	count := func(t *testing.T, query string, key types.IdentityUUID) int {
		t.Helper()
		var n int
		if err := raw.QueryRowContext(background, query, text(key)).Scan(&n); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return n
	}
	notes := func(t *testing.T, on types.IdentityUUID) int {
		t.Helper()
		return count(t, "SELECT count(*) FROM label_note WHERE label_id = ?1", on)
	}
	// board is a board of owner's holding the labels, private to its owner.
	board := func(t *testing.T, owner uuid.UUID, labels ...types.IdentityUUID) types.IdentityUUID {
		t.Helper()
		row, err := db.Board.CreateOne(ctx, &types.Board{Owner: id(t, owner), Audience: "private", AgentAccess: "readOnly"})
		if err != nil {
			t.Fatalf("a board: %v", err)
		}
		for _, l := range labels {
			if _, err := raw.ExecContext(background, "INSERT INTO board_label (board_id, label_id) VALUES (?1, ?2)", text(*row.Id), text(l)); err != nil {
				t.Fatalf("a board's label: %v", err)
			}
		}
		return *row.Id
	}
	pairs := func(t *testing.T, on types.IdentityUUID) int {
		t.Helper()
		return count(t, "SELECT count(*) FROM board_label WHERE label_id = ?1", on)
	}
	held := func(t *testing.T, of types.IdentityUUID) bool {
		t.Helper()
		return count(t, "SELECT count(*) FROM label WHERE id = ?1", of) == 1
	}
	refused := func(t *testing.T, caller context.Context, from, into types.IdentityUUID) {
		t.Helper()
		if _, err := db.Label.MergeInto(caller, from, into); !errors.Is(err, ErrNotFound) {
			t.Fatalf("merge %v into %v: %v, want ErrNotFound", from, into, err)
		}
	}
	// beyond holds a merge to ErrMergeOutOfReach naming table, and naming
	// no key of the row beyond the caller.
	beyond := func(t *testing.T, caller context.Context, from, into types.IdentityUUID, table string, hidden types.IdentityUUID) {
		t.Helper()
		_, err := db.Label.MergeInto(caller, from, into)
		if !errors.Is(err, ErrMergeOutOfReach) || !strings.Contains(err.Error(), table) {
			t.Fatalf("merge %v into %v: %v, want ErrMergeOutOfReach naming %s", from, into, err, table)
		}
		if strings.Contains(err.Error(), text(hidden)) {
			t.Fatalf("the refusal names the row the caller may not write: %v", err)
		}
	}

	t.Run("a user who may not write one of the two labels merges neither into the other, and writes nothing", func(t *testing.T) {
		mine, theirs := label(t, "bug", ada, "private"), label(t, "defect", bob, "private")
		note(t, theirs, bob, "private")
		refused(t, asUser(ada), theirs, mine)
		refused(t, asUser(ada), mine, theirs)
		if !held(t, mine) || !held(t, theirs) || notes(t, theirs) != 1 || notes(t, mine) != 0 {
			t.Fatal("a merge the caller may not make wrote")
		}
	})

	t.Run("a party whose grant reaches one of the two labels merges neither into the other, and writes nothing", func(t *testing.T) {
		reached, other := label(t, "open", ada, "everyone"), label(t, "shut", ada, "everyone")
		note(t, reached, ada, "everyone")
		caller := asParty(grant("Label", reached, nil))
		refused(t, caller, reached, other)
		refused(t, caller, other, reached)
		if !held(t, reached) || !held(t, other) || notes(t, reached) != 1 || notes(t, other) != 0 {
			t.Fatal("a merge the caller may not make wrote")
		}
	})

	t.Run("a user who may write both labels merges one into the other", func(t *testing.T) {
		stays, goes := label(t, "crash", ada, "private"), label(t, "fault", ada, "private")
		note(t, goes, ada, "private")
		note(t, goes, bob, "everyone")
		board(t, ada, goes)
		result, err := db.Label.MergeInto(asUser(ada), goes, stays)
		if err != nil {
			t.Fatalf("merge: %v", err)
		}
		if result.Repointed["LabelNote"] != 2 || result.Repointed["Board.labels"] != 1 || held(t, goes) || notes(t, stays) != 2 || pairs(t, stays) != 1 {
			t.Fatalf("the merge repointed %v, and left the label merged away: %v", result.Repointed, held(t, goes))
		}
	})

	t.Run("a user who may not write a note on the label merged away merges neither, naming the notes, and writes nothing", func(t *testing.T) {
		stays, goes := label(t, "hang", ada, "private"), label(t, "freeze", ada, "private")
		note(t, goes, ada, "private")
		hidden := note(t, goes, bob, "private")
		board(t, ada, goes)
		beyond(t, asUser(ada), goes, stays, "LabelNote", hidden)
		if !held(t, goes) || !held(t, stays) || notes(t, goes) != 2 || notes(t, stays) != 0 || pairs(t, goes) != 1 {
			t.Fatal("a merge the caller may not make wrote")
		}
	})

	t.Run("a user who may not write a board that holds the label merged away merges neither, naming the boards, and writes nothing", func(t *testing.T) {
		stays, goes := label(t, "leak", ada, "private"), label(t, "drip", ada, "private")
		note(t, goes, ada, "private")
		hidden := board(t, bob, goes)
		beyond(t, asUser(ada), goes, stays, "Board", hidden)
		if !held(t, goes) || notes(t, goes) != 1 || pairs(t, goes) != 1 || pairs(t, stays) != 0 {
			t.Fatal("a merge the caller may not make wrote")
		}
	})

	t.Run("a merge outside any operation repoints the rows no caller is held to", func(t *testing.T) {
		stays, goes := label(t, "slow", ada, "private"), label(t, "laggy", ada, "private")
		note(t, goes, bob, "private")
		board(t, bob, goes)
		result, err := db.Label.MergeInto(ctx, goes, stays)
		if err != nil {
			t.Fatalf("merge: %v", err)
		}
		if result.Repointed["LabelNote"] != 1 || result.Repointed["Board.labels"] != 1 || held(t, goes) || notes(t, stays) != 1 || pairs(t, stays) != 1 {
			t.Fatalf("the merge repointed %v", result.Repointed)
		}
	})

	// pin pins a label at a place, private to its author.
	pin := func(t *testing.T, on types.IdentityUUID, author uuid.UUID, place string) types.IdentityUUID {
		t.Helper()
		row, err := db.LabelPin.CreateOne(ctx, &types.LabelPin{Label: types.Label{Id: &on}, Author: id(t, author), Place: place, Audience: "private", AgentAccess: "readOnly"})
		if err != nil {
			t.Fatalf("a pin: %v", err)
		}
		return *row.Id
	}
	// takenOff is a pin of bob's that was taken off the label.
	takenOff := func(t *testing.T, on types.IdentityUUID, place string) types.IdentityUUID {
		t.Helper()
		key := pin(t, on, bob, place)
		if err := db.LabelPin.DeleteOne(ctx, key); err != nil {
			t.Fatalf("take a pin off: %v", err)
		}
		return key
	}
	// pins counts the pins on a label and those that were taken off it.
	pins := func(t *testing.T, on types.IdentityUUID) [2]int {
		t.Helper()
		var n [2]int
		if err := raw.QueryRowContext(background, "SELECT count(*) FILTER (WHERE deleted_at IS NULL), count(*) FILTER (WHERE deleted_at IS NOT NULL) FROM label_pin WHERE label_id = ?1", text(on)).Scan(&n[0], &n[1]); err != nil {
			t.Fatalf("count the pins: %v", err)
		}
		return n
	}

	t.Run("a user who may not write a pin that was taken off the label that stays merges neither, naming the pins, and writes nothing", func(t *testing.T) {
		stays, goes := label(t, "stuck", ada, "private"), label(t, "jammed", ada, "private")
		hidden := takenOff(t, stays, "shelf")
		pin(t, goes, ada, "shelf")
		beyond(t, asUser(ada), goes, stays, "LabelPin", hidden)
		if !held(t, goes) || pins(t, goes) != [2]int{1, 0} || pins(t, stays) != [2]int{0, 1} {
			t.Fatal("a merge the caller may not make wrote")
		}
		// Outside any operation the merge removes it for the pin that moves.
		result, err := db.Label.MergeInto(ctx, goes, stays)
		if err != nil {
			t.Fatalf("merge: %v", err)
		}
		if result.Repointed["LabelPin"] != 1 || result.Deleted["LabelPin"] != 1 || pins(t, stays) != [2]int{1, 0} {
			t.Fatalf("the merge repointed %v and deleted %v, and the label holds %v pins", result.Repointed, result.Deleted, pins(t, stays))
		}
	})

	t.Run("a pin that was taken off the label that stays asks nothing of the caller when no pin meets it", func(t *testing.T) {
		stays, goes := label(t, "loud", ada, "private"), label(t, "noisy", ada, "private")
		takenOff(t, stays, "wall")
		pin(t, goes, ada, "shelf")
		result, err := db.Label.MergeInto(asUser(ada), goes, stays)
		if err != nil {
			t.Fatalf("merge: %v", err)
		}
		if result.Repointed["LabelPin"] != 1 || result.Deleted["LabelPin"] != 0 || pins(t, stays) != [2]int{1, 1} {
			t.Fatalf("the merge repointed %v and deleted %v, and the label holds %v pins", result.Repointed, result.Deleted, pins(t, stays))
		}
	})

	t.Run("a party merges two labels only when its grants reach the notes on the one merged away", func(t *testing.T) {
		stays, goes := label(t, "tidy", ada, "everyone"), label(t, "neat", ada, "everyone")
		hidden := note(t, goes, ada, "everyone")
		// Its grants reach both labels and no note.
		beyond(t, asParty(grant("Label", stays, nil), grant("Label", goes, nil)), goes, stays, "LabelNote", hidden)
		if !held(t, goes) || notes(t, goes) != 1 {
			t.Fatal("a merge the caller may not make wrote")
		}
		// Its role's path from a note to its label reaches the notes on each.
		notesOf := map[string][]string{"LabelNote": {"label"}}
		result, err := db.Label.MergeInto(asParty(grant("Label", stays, notesOf), grant("Label", goes, notesOf)), goes, stays)
		if err != nil {
			t.Fatalf("merge: %v", err)
		}
		if result.Repointed["LabelNote"] != 1 || held(t, goes) || notes(t, stays) != 1 {
			t.Fatalf("the merge repointed %v", result.Repointed)
		}
	})

	brand := func(t *testing.T, name string, audience string) types.IdentityUUID {
		t.Helper()
		row, err := db.Brand.CreateOne(ctx, &BrandCreate{Name: name, Owner: id(t, ada), Audience: audience})
		if err != nil {
			t.Fatalf("create the brand %s: %v", name, err)
		}
		return *row.Id
	}
	// aliasOf answers whether name is an alias of the brand that holds it,
	// read past the repositories.
	aliasOf := func(t *testing.T, of types.IdentityUUID, name string) bool {
		t.Helper()
		var n int
		if err := raw.QueryRowContext(background, "SELECT count(*) FROM brand_name_aliases WHERE brand_id = ?1 AND lower(alias) = lower(?2)", text(of), name).Scan(&n); err != nil {
			t.Fatalf("read the aliases: %v", err)
		}
		return n > 0
	}

	t.Run("a party whose grants reach both brands merges one into the other", func(t *testing.T) {
		stays, goes := brand(t, "Pied Piper", "everyone"), brand(t, "Piper Net", "everyone")
		if _, err := db.Brand.MergeInto(asParty(grant("Brand", stays, nil)), goes, stays); !errors.Is(err, ErrNotFound) {
			t.Fatalf("a merge by a party whose grants reach one brand: %v, want ErrNotFound", err)
		}
		result, err := db.Brand.MergeInto(asParty(grant("Brand", stays, nil), grant("Brand", goes, nil)), goes, stays)
		if err != nil {
			t.Fatalf("merge: %v (%+v)", err, result)
		}
		if !aliasOf(t, stays, "piper net") {
			t.Fatal("the name of the brand merged away is no alias of the brand that stays")
		}
	})

	t.Run("a user who may write both private brands merges one into the other", func(t *testing.T) {
		stays, goes := brand(t, "Cyberdyne", "private"), brand(t, "Cyberdyne Systems", "private")
		if _, err := db.Brand.MergeInto(asUser(bob), goes, stays); !errors.Is(err, ErrNotFound) {
			t.Fatalf("a merge by a user outside both brands' audience: %v, want ErrNotFound", err)
		}
		if _, err := db.Brand.MergeInto(asUser(ada), goes, stays); err != nil {
			t.Fatalf("merge: %v", err)
		}
		if !aliasOf(t, stays, "cyberdyne systems") {
			t.Fatal("the name of the brand merged away is no alias of the brand that stays")
		}
	})
}
