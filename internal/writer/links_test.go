package writer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/loader"
)

// TestWritersRoundTripLinks: every writer writes what a link says beyond its
// target, a plain ID's too, and the reader reads it back.
func TestWritersRoundTripLinks(t *testing.T) {
	schema, err := loader.LoadService(tsFixtures + "/fixture-links-db")
	if err != nil {
		t.Fatalf("loading fixture: %v", err)
	}
	want := normalizeIR(t, schema)
	for _, target := range []Format{FormatTS, FormatJSON, FormatYAML} {
		if got := normalizeIR(t, writeAndReload(t, schema, target)); got != want {
			t.Errorf("IR mismatch after TS -> %s round trip\nwant:\n%s\ngot:\n%s", target, want, got)
		}
	}
	dir := t.TempDir()
	if _, err := WriteService(schema, FormatTS, dir); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "src", "albums.schema.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		`createdBy: ForeignKey<Identity.UserID, Member, { onDelete: "NO ACTION" }>;`,
		`original: Nullable<Relation<Photo, { onDelete: "SET NULL", within: { album: "album" } }>>;`,
		`photo: Relation<Photo, { within: { album: "album" } }>;`,
		`replyTo: Nullable<ForeignKey<Identity.UUID, Comment, { onDelete: "SET NULL", within: { album: "album" } }>>;`,
		`reviewer: Nullable<ForeignKey<Contact.Email, Member, { onDelete: "SET NULL", value: "email" }>>;`,
		`place: ForeignKey<string, Frame, { onDelete: "CASCADE", value: "place", within: { wall: "wall" } }>;`,
	} {
		if !strings.Contains(string(data), line) {
			t.Errorf("written TypeScript lacks %q:\n%s", line, data)
		}
	}
}
