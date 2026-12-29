package orm

// The repositories of fixture-links-db on Postgres and on SQLite, over the DDL
// the build writes for each, which one script takes through every link: plain
// IDs that a foreign key holds (ForeignKey), one of them by a value, and pairs
// of fields that hold the same value on both rows (within).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-links-db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "modernc.org/sqlite"
)

func TestLinks(t *testing.T) {
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
		if dsn == "" {
			t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the links on Postgres")
		}
		ddl, err := os.ReadFile("testdata/create.sql")
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		base, err := pgxpool.New(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer base.Close()
		schema := fmt.Sprintf("links_orm_%d", time.Now().UnixNano())
		if _, err := base.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = base.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") }()
		cfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(ddl)); err != nil {
			t.Fatalf("apply create.sql: %v", err)
		}
		db, err := ConnectWithPool(pool)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		linksScript(t, db)
	})
	t.Run("sqlite", func(t *testing.T) {
		ctx := context.Background()
		ddl, err := os.ReadFile("testdata/sqlite.sql")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "links.sqlite")))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
			t.Fatal(err)
		}
		db, err := OpenSQLite(ctx, raw)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		linksScript(t, db)
	})
}

// linksRows makes the rows of the script and reads them back.
type linksRows struct {
	*testing.T
	ctx context.Context
	db  DatabaseInterface
}

func (t linksRows) id(text string) types.IdentityUUID {
	t.Helper()
	id, err := types.ParseIdentityUUID(text)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// by is a member's key as a plain ID holds it.
func (t linksRows) by(member types.IdentityUUID) types.IdentityUserID {
	t.Helper()
	id, err := types.ParseIdentityUserID(member.ToUUID().String())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (t linksRows) email(text string) *types.ContactEmail {
	t.Helper()
	if text == "" {
		return nil
	}
	email, err := types.ParseContactEmail(text)
	if err != nil {
		t.Fatal(err)
	}
	return &email
}

func (t linksRows) member(name, email string, invitedBy ...types.IdentityUUID) types.IdentityUUID {
	t.Helper()
	input := &types.Member{Name: name, Email: t.email(email)}
	for _, inviter := range invitedBy {
		by := t.by(inviter)
		input.InvitedBy = &by
	}
	row, err := t.db.GetMemberRepository().CreateOne(t.ctx, input)
	if err != nil {
		t.Fatalf("member %s: %v", name, err)
	}
	return *row.Id
}

func (t linksRows) album(title string, by types.IdentityUUID) types.IdentityUUID {
	t.Helper()
	row, err := t.db.GetAlbumRepository().CreateOne(WithUserID(t.ctx, by), &types.Album{Title: title})
	if err != nil {
		t.Fatalf("album %s: %v", title, err)
	}
	return *row.Id
}

func (t linksRows) photo(album types.IdentityUUID, slot string, original *types.IdentityUUID) types.IdentityUUID {
	t.Helper()
	input := &types.Photo{Album: types.Album{Id: &album}, Slot: slot}
	if original != nil {
		input.Original = &types.Photo{Id: original}
	}
	row, err := t.db.GetPhotoRepository().CreateOne(t.ctx, input)
	if err != nil {
		t.Fatalf("photo %s: %v", slot, err)
	}
	return *row.Id
}

func (t linksRows) comment(album, photo, author types.IdentityUUID, more ...func(*types.Comment)) (types.IdentityUUID, error) {
	t.Helper()
	input := &types.Comment{Album: types.Album{Id: &album}, Photo: types.Photo{Id: &photo}, Text: "fine", Author: t.by(author)}
	for _, set := range more {
		set(input)
	}
	row, err := t.db.GetCommentRepository().CreateOne(t.ctx, input)
	if err != nil {
		return types.IdentityUUID{}, err
	}
	return *row.Id, nil
}

func (t linksRows) made(id types.IdentityUUID, err error) types.IdentityUUID {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// read is a comment's links: its album, its photo, the comment it answers, its
// author and its reviewer, "" for none.
func (t linksRows) read(id types.IdentityUUID) [5]string {
	t.Helper()
	row, err := t.db.GetCommentRepository().GetOne(t.ctx, id, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := [5]string{row.Album.Id.ToUUID().String(), row.Photo.Id.ToUUID().String(), "", row.Author.ToUUID().String(), ""}
	if row.ReplyTo != nil {
		out[2] = row.ReplyTo.ToUUID().String()
	}
	if row.Reviewer != nil {
		out[4] = string(*row.Reviewer)
	}
	return out
}

func (t linksRows) holds(step string, comment types.IdentityUUID, album, photo types.IdentityUUID, replyTo *types.IdentityUUID, author types.IdentityUUID, reviewer string) {
	t.Helper()
	want := [5]string{album.ToUUID().String(), photo.ToUUID().String(), "", author.ToUUID().String(), reviewer}
	if replyTo != nil {
		want[2] = replyTo.ToUUID().String()
	}
	if got := t.read(comment); got != want {
		t.Errorf("%s: the comment holds %v, want %v", step, got, want)
	}
}

// refused holds a write to the database's refusal of a foreign key, by its
// constraint; "" for one of another row's, which SQLite does not name.
func (t linksRows) refused(step string, err error, constraint string) {
	t.Helper()
	var refusal *pgconn.PgError
	switch {
	case !errors.As(err, &refusal) || refusal.Code != "23503" && refusal.Code != "23001":
		t.Errorf("%s: %v, want the refusal of a foreign key", step, err)
	case constraint != "" && refusal.ConstraintName != constraint:
		t.Errorf("%s is refused by %q, want %s: %v", step, refusal.ConstraintName, constraint, err)
	}
}

func linksScript(test *testing.T, db DatabaseInterface) {
	t := linksRows{test, context.Background(), db}
	comments, photos, albums, members := db.GetCommentRepository(), db.GetPhotoRepository(), db.GetAlbumRepository(), db.GetMemberRepository()
	nobody := t.id(uuid.NewString())

	ada, bea := t.member("Ada", "ada@example.com"), t.member("Bea", "bea@example.com")
	cyd := t.member("Cyd", "cyd@example.com", ada)
	trip, party := t.album("Trip", ada), t.album("Party", ada)
	pier, dune := t.photo(trip, "pier", nil), t.photo(trip, "dune", nil)
	cake := t.photo(party, "cake", nil)

	// A write that names nothing is refused at the link, whether it names a
	// key or a value.
	_, err := t.comment(trip, pier, nobody)
	t.refused("an author nobody is", err, "fk_comment_author")
	_, err = t.comment(trip, pier, ada, func(c *types.Comment) { c.Reviewer = t.email("nobody@example.com") })
	t.refused("a reviewer's address nobody has", err, "fk_comment_reviewer")
	_, err = t.comment(trip, pier, ada, func(c *types.Comment) { c.ReplyTo = &nobody })
	t.refused("an answer to no comment", err, "fk_comment_reply_to")
	_, err = db.GetFrameRepository().CreateOne(t.ctx, &types.Frame{Wall: "north", Place: "1", Photo: nobody})
	t.refused("a frame of no photo", err, "fk_frame_photo")

	// The fields of a pair are equal on both rows: a create and an update that
	// would part them are refused, on either side.
	first := t.made(t.comment(trip, pier, ada))
	answer := t.made(t.comment(trip, pier, bea, func(c *types.Comment) {
		c.ReplyTo, c.Reviewer = &first, t.email("cyd@example.com")
	}))
	_, err = t.comment(party, pier, ada)
	t.refused("a comment in another album than its photo", err, "fk_comment_photo_id")
	_, err = t.comment(party, cake, ada, func(c *types.Comment) { c.ReplyTo = &first })
	t.refused("an answer in another album than its comment", err, "fk_comment_reply_to")
	_, err = comments.UpdateOne(t.ctx, answer, &CommentUpdate{AlbumID: &party})
	t.refused("a comment that moves to another album alone", err, "fk_comment_photo_id")
	_, err = comments.UpdateOne(t.ctx, answer, &CommentUpdate{PhotoID: &cake})
	t.refused("a comment that moves to a photo of another album", err, "fk_comment_photo_id")
	_, err = photos.UpdateOne(t.ctx, pier, &PhotoUpdate{AlbumID: &party})
	t.refused("a photo that moves while comments name it", err, "")
	if _, err = photos.UpdateOne(t.ctx, dune, &PhotoUpdate{AlbumID: &party}); err != nil {
		t.Errorf("a photo no comment names moves: %v", err)
	}
	if _, err = photos.UpdateOne(t.ctx, dune, &PhotoUpdate{AlbumID: &trip}); err != nil {
		t.Errorf("and back: %v", err)
	}
	t.holds("no refused write is kept", answer, trip, pier, &first, bea, "cyd@example.com")

	// A pair beside a value: a label names a frame by its place, on its own
	// wall.
	if _, err = db.GetFrameRepository().CreateOne(t.ctx, &types.Frame{Wall: "north", Place: "1", Photo: pier}); err != nil {
		t.Fatal(err)
	}
	if _, err = db.GetLabelRepository().CreateOne(t.ctx, &types.Label{Wall: "north", Place: "1", Text: "Pier"}); err != nil {
		t.Fatal(err)
	}
	_, err = db.GetLabelRepository().CreateOne(t.ctx, &types.Label{Wall: "south", Place: "1", Text: "Pier"})
	t.refused("a label on a wall without that frame", err, "fk_label_place")

	// A plain ID is filtered and sorted as any other field is.
	found, _, err := comments.FindMany(t.ctx, &CommentFilter{Author: &UUIDFilter{Eq: &bea}, ReplyTo: &UUIDFilter{Eq: &first}}, &CommentFindOptions{Fields: CommentFields{}.All()})
	if err != nil || len(found) != 1 || *found[0].Id != answer {
		t.Errorf("the comment by its author and what it answers = %v, %v", found, err)
	}

	// A merge that would part a pair is refused before it writes, and one that
	// keeps it whole moves the links.
	if _, err = photos.MergeInto(t.ctx, pier, cake); !errors.Is(err, ErrMergeParted) {
		t.Errorf("a merge into a photo of another album = %v, want ErrMergeParted", err)
	}
	t.holds("the refused merge", answer, trip, pier, &first, bea, "cyd@example.com")
	crop := t.photo(trip, "crop", &pier)
	merged, err := photos.MergeInto(t.ctx, pier, dune)
	if want := (&MergeResult{Repointed: map[string]int{"Comment": 2, "Frame": 1, "Photo": 1}, Deleted: map[string]int{}}); err != nil || !reflect.DeepEqual(merged, want) {
		t.Errorf("a merge in one album = %+v, %v, want %+v", merged, err, want)
	}
	t.holds("the photo's merge", answer, trip, dune, &first, bea, "cyd@example.com")
	if row, err := photos.GetOne(t.ctx, crop, nil); err != nil || row.Original == nil || *row.Original.Id != dune {
		t.Errorf("the crop's original = %+v, %v, want the photo that stays", row, err)
	}

	// Both sides of the pairs move with their album, one statement after
	// another. In a caller's transaction the constraints hold after it:
	// Postgres refuses the statement that breaks one, and SQLite the commit.
	third := t.made(t.comment(party, cake, cyd))
	var after error
	err = db.Transaction(t.ctx, func(tx TxInterface) error {
		if _, err := tx.GetAlbumRepository().MergeInto(t.ctx, trip, party); err != nil {
			return fmt.Errorf("the merge: %w", err)
		}
		after = tx.GetMemberRepository().DeleteOne(t.ctx, ada)
		return after
	})
	t.refused("who made the albums goes after their merge", err, "")
	if _, sqlite := db.(*SQLiteDatabase); sqlite != (after == nil) {
		t.Errorf("the statement after the merge: %v", after)
	}
	t.holds("the refused transaction", answer, trip, dune, &first, bea, "cyd@example.com")
	if _, err = albums.MergeInto(t.ctx, trip, party); err != nil {
		t.Fatalf("a merge of two albums: %v", err)
	}
	t.holds("the album's merge", answer, party, dune, &first, bea, "cyd@example.com")
	t.holds("the album's merge", third, party, cake, nil, cyd, "")

	// A link by a value moves to the value of the row that stays, and is
	// refused when that has none.
	nameless := t.member("Dee", "")
	if _, err = members.MergeInto(t.ctx, cyd, nameless); !errors.Is(err, ErrMergeParted) {
		t.Errorf("a merge into a member with no address = %v, want ErrMergeParted", err)
	}
	if _, err = members.MergeInto(t.ctx, cyd, ada); err != nil {
		t.Fatalf("a merge of two members: %v", err)
	}
	t.holds("the member's merge", answer, party, dune, &first, bea, "ada@example.com")
	t.holds("the member's merge", third, party, cake, nil, ada, "")

	// A delete does what each link's onDelete says.
	if err = comments.DeleteOne(t.ctx, first); err != nil {
		t.Fatal(err)
	}
	t.holds("SET NULL empties the reference and leaves its pair", answer, party, dune, nil, bea, "ada@example.com")
	t.refused("NO ACTION keeps who made an album", members.DeleteOne(t.ctx, ada), "")
	t.refused("RESTRICT keeps a photo in a frame", photos.DeleteOne(t.ctx, dune), "")
	eve := t.member("Eve", "eve@example.com")
	fay := t.member("Fay", "", eve)
	late := t.made(t.comment(party, cake, eve, func(c *types.Comment) { c.Reviewer = t.email("bea@example.com") }))
	reviewed := t.made(t.comment(party, cake, bea, func(c *types.Comment) { c.Reviewer = t.email("eve@example.com") }))
	if err = members.DeleteOne(t.ctx, eve); err != nil {
		t.Fatal(err)
	}
	if _, err = comments.GetOne(t.ctx, late, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("CASCADE takes a comment along with its author: %v", err)
	}
	t.holds("SET NULL by a value", reviewed, party, cake, nil, bea, "")
	if row, err := members.GetOne(t.ctx, fay, nil); err != nil || row.InvitedBy != nil {
		t.Errorf("who invited Fay = %+v, %v, want nobody", row, err)
	}
	if err = photos.DeleteOne(t.ctx, cake); err != nil {
		t.Fatal(err)
	}
	if _, err = comments.GetOne(t.ctx, reviewed, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("a relation still deletes along when nothing is said: %v", err)
	}
}
