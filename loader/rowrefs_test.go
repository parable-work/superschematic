package loader

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// TestRowFeaturesExpandIntoSubTables: fixture-references-db's @references
// and @attachments tables each gain a sub-table beside them, a child of
// the row with no repository, and the queues they name gain the fields the
// build fills (D154).
func TestRowFeaturesExpandIntoSubTables(t *testing.T) {
	schema, err := LoadService(filepath.Join("..", "internal", "loader", "tsreader", "testdata", "services", "fixture-references-db"))
	if err != nil {
		t.Fatal(err)
	}
	ticket := schema.Types["Ticket"]
	if ticket.RowReferences == nil || ticket.Attachments == nil {
		t.Fatalf("Ticket's declarations = %+v, %+v", ticket.RowReferences, ticket.Attachments)
	}
	if got := ticket.Attachments; got.Released != "AttachmentReleased" || got.MaxFileBytes != 1048576 || got.MaxRowBytes != 4194304 || got.MaxFiles != 10 {
		t.Errorf("Ticket's @attachments = %+v", got)
	}
	if got := schema.Types["Note"].RowReferences.Tables; !slices.Equal(got, []string{"Ticket", "Note"}) {
		t.Errorf("Note's @references tables = %v", got)
	}
	for _, tc := range []struct {
		name, feature string
		fields        []string
	}{
		{"TicketReferences", ir.OriginReferences, []string{"id", "ticket", "targetTable", "targetKey", "role", "addedBy", "addedAt"}},
		{"NoteReferences", ir.OriginReferences, []string{"id", "note", "targetTable", "targetKey", "role", "addedBy", "addedAt"}},
		{"TicketAttachments", ir.OriginAttachments, []string{"id", "ticket", "name", "mediaType", "size", "contentHash", "objectKey", "caption", "state", "uploadedBy", "uploadedAt", "expiresAt", "filedFrom", "extraction", "extractedText", "preview", "previewObject"}},
	} {
		sub := schema.Types[tc.name]
		if sub == nil {
			t.Errorf("no type %s", tc.name)
			continue
		}
		if sub.RowTable == nil || sub.RowTable.Feature != tc.feature || sub.Origin != tc.feature {
			t.Errorf("%s's marker = %+v, origin %q", tc.name, sub.RowTable, sub.Origin)
		}
		var names []string
		for _, fd := range sub.Fields {
			names = append(names, fd.Name)
		}
		if !slices.Equal(names, tc.fields) {
			t.Errorf("%s's fields = %v, want %v", tc.name, names, tc.fields)
		}
	}
	for queue, want := range map[string][]string{
		"ReferenceCleared":   ir.RowReferencesClearedFields,
		"AttachmentReleased": ir.AttachmentsReleasedFields,
	} {
		var names []string
		for _, fd := range schema.Types[queue].Fields {
			names = append(names, fd.Name)
		}
		if !slices.Equal(names, want) {
			t.Errorf("%s's fields = %v, want %v", queue, names, want)
		}
	}
	// Note has mediaTypes set, so NoteAttachments gains the 6 media columns while TicketAttachments does not (#933).
	var noteAttFields []string
	for _, fd := range schema.Types["NoteAttachments"].Fields {
		noteAttFields = append(noteAttFields, fd.Name)
	}
	wantNoteAtt := []string{"id", "note", "name", "mediaType", "size", "contentHash", "objectKey", "caption", "state", "uploadedBy", "uploadedAt", "expiresAt", "filedFrom", "extraction", "extractedText", "preview", "previewObject", "sniffedMediaType", "width", "height", "blurhash", "sanitized", "derivatives"}
	if !slices.Equal(noteAttFields, wantNoteAtt) {
		t.Errorf("NoteAttachments's fields = %v, want %v", noteAttFields, wantNoteAtt)
	}
}

// TestAttachmentsMediaOptionsExpand (#933): @attachments with sanitize and
// derivatives expands media columns on the attachments sub-table and
// auto-fills derivatives.queue with tableName, attachmentId, objectKey, and
// mediaType.
func TestAttachmentsMediaOptionsExpand(t *testing.T) {
	const src = `
import { Identity } from "superscalar";
import { AutoGenerate, attachments, key, queue } from "@superschematic/db";
@queue()
export abstract class MediaReleased {}
@queue()
export abstract class MediaProcess {}
@attachments<Photo>({
  mediaTypes: ["image/*"],
  verifyMagicBytes: true,
  released: MediaReleased,
  sanitize: { stripExif: true, rejectSvgScripts: true, maxImagePixels: 16_000_000 },
  derivatives: {
    queue: MediaProcess,
    blurhash: true,
    thumbnails: [
      { name: "thumb", maxWidth: 256, maxHeight: 256, format: "webp" },
      { name: "preview", maxWidth: 1024, maxHeight: 1024, format: "jpeg" },
    ],
  },
})
export abstract class Photo {
  @key
  id: AutoGenerate<Identity.UUID>;
}`
	base := filepath.ToSlash(filepath.Join(testpaths.RepoRoot(t), "internal", "loader", "tsreader", "testdata", "tsconfig.base.json"))
	dir := writeService(t, map[string]string{
		"schema.config.json":   `{"name": "photos-db", "kind": "DB", "outputs": {"sql": {"dialects": ["postgres", "sqlite"]}}}`,
		"tsconfig.json":        `{"extends": "` + base + `", "include": ["src/**/*.ts"]}`,
		"src/photos.schema.ts": src,
	})
	schema, err := LoadService(dir)
	if err != nil {
		t.Fatal(err)
	}
	photo := schema.Types["Photo"]
	if photo == nil || photo.Attachments == nil {
		t.Fatalf("Photo missing attachments: %+v", photo)
	}
	att := photo.Attachments
	if !att.VerifiesMagicBytes() || !att.HasMediaFeatures() || !att.NeedsFileProcessor() {
		t.Fatalf("Photo attachments flags = verify:%v media:%v proc:%v", att.VerifiesMagicBytes(), att.HasMediaFeatures(), att.NeedsFileProcessor())
	}
	if att.Sanitize == nil || !att.Sanitize.StripExif || att.Sanitize.ImagePixels() != 16_000_000 {
		t.Fatalf("Photo sanitize = %+v", att.Sanitize)
	}
	if att.Derivatives == nil || att.Derivatives.Queue != "MediaProcess" || !att.Derivatives.Blurhash || len(att.Derivatives.Thumbnails) != 2 {
		t.Fatalf("Photo derivatives = %+v", att.Derivatives)
	}
	var queueFields []string
	for _, fd := range schema.Types["MediaProcess"].Fields {
		queueFields = append(queueFields, fd.Name)
	}
	if !slices.Equal(queueFields, ir.AttachmentsProcessFields) {
		t.Errorf("MediaProcess fields = %v, want %v", queueFields, ir.AttachmentsProcessFields)
	}
	var subFields []string
	for _, fd := range schema.Types["PhotoAttachments"].Fields {
		subFields = append(subFields, fd.Name)
	}
	for _, col := range []string{"sniffedMediaType", "width", "height", "blurhash", "sanitized", "derivatives"} {
		if !slices.Contains(subFields, col) {
			t.Errorf("PhotoAttachments missing media column %q (got %v)", col, subFields)
		}
	}
}

// TestRowFeaturesRefuse: what the verification pass refuses of a
// declaration (D154), each in its words.
func TestRowFeaturesRefuse(t *testing.T) {
	for _, tc := range []struct {
		name, schema, want string
	}{
		{"a table that is not the database's", `
import { Identity } from "superscalar";
import { AutoGenerate, key, queue, references } from "@superschematic/db";
@queue()
export abstract class Cleared {}
@references<Ticket>({ tables: [Cleared], cleared: Cleared })
export abstract class Ticket {
  @key
  id: AutoGenerate<Identity.UUID>;
}`, "@references on Ticket: tables lists Cleared, which is no table of"},
		{"a queue that declares its own fields", `
import { Identity } from "superscalar";
import { AutoGenerate, attachments, key, queue } from "@superschematic/db";
@queue()
export abstract class Released {
  objectKey: string;
}
@attachments<Ticket>({ released: Released })
export abstract class Ticket {
  @key
  id: AutoGenerate<Identity.UUID>;
}`, "@attachments on Ticket: released names Released, which declares fields of its own"},
		{"a released queue that is no queue", `
import { Identity } from "superscalar";
import { AutoGenerate, attachments, key } from "@superschematic/db";
export abstract class Released {}
@attachments<Ticket>({ released: Released })
export abstract class Ticket {
  @key
  id: AutoGenerate<Identity.UUID>;
}`, "released names Released, which is no @queue class"},
		{"a derivatives queue that declares its own fields", `
import { Identity } from "superscalar";
import { AutoGenerate, attachments, key, queue } from "@superschematic/db";
@queue()
export abstract class Released {}
@queue()
export abstract class Process {
  attachmentId: string;
}
@attachments<Ticket>({ released: Released, derivatives: { queue: Process, blurhash: true } })
export abstract class Ticket {
  @key
  id: AutoGenerate<Identity.UUID>;
}`, "derivatives.queue names Process, which declares fields of its own"},
		{"derivatives queue reusing released queue", `
import { Identity } from "superscalar";
import { AutoGenerate, attachments, key, queue } from "@superschematic/db";
@queue()
export abstract class Released {}
@attachments<Ticket>({ released: Released, derivatives: { queue: Released, blurhash: true } })
export abstract class Ticket {
  @key
  id: AutoGenerate<Identity.UUID>;
}`, "derivatives.queue names Released, the same queue as released"},
		{"thumbnail dimension above 4096", `
import { Identity } from "superscalar";
import { AutoGenerate, attachments, key, queue } from "@superschematic/db";
@queue()
export abstract class Released {}
@attachments<Ticket>({
  released: Released,
  mediaTypes: ["image/*"],
  derivatives: { thumbnails: [{ name: "huge", maxWidth: 8192, maxHeight: 256, format: "webp" }] },
})
export abstract class Ticket {
  @key
  id: AutoGenerate<Identity.UUID>;
}`, "maxWidth must be a whole number in (0, 4096]"},
		{"unsupported thumbnail format", `
import { Identity } from "superscalar";
import { AutoGenerate, attachments, key, queue } from "@superschematic/db";
@queue()
export abstract class Released {}
@attachments<Ticket>({
  released: Released,
  mediaTypes: ["image/*"],
  derivatives: { thumbnails: [{ name: "thumb", maxWidth: 256, maxHeight: 256, format: "bmp" as any }] },
})
export abstract class Ticket {
  @key
  id: AutoGenerate<Identity.UUID>;
}`, "format"},
		{"duplicate thumbnail name", `
import { Identity } from "superscalar";
import { AutoGenerate, attachments, key, queue } from "@superschematic/db";
@queue()
export abstract class Released {}
@attachments<Ticket>({
  released: Released,
  mediaTypes: ["image/*"],
  derivatives: {
    thumbnails: [
      { name: "thumb", maxWidth: 256, maxHeight: 256, format: "webp" },
      { name: "thumb", maxWidth: 512, maxHeight: 512, format: "jpeg" },
    ],
  },
})
export abstract class Ticket {
  @key
  id: AutoGenerate<Identity.UUID>;
}`, `names "thumb" twice`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := filepath.ToSlash(filepath.Join(testpaths.RepoRoot(t), "internal", "loader", "tsreader", "testdata", "tsconfig.base.json"))
			dir := writeService(t, map[string]string{
				"schema.config.json":    `{"name": "tickets-db", "kind": "DB", "outputs": {"sql": {"dialects": ["postgres"]}}}`,
				"tsconfig.json":         `{"extends": "` + base + `", "include": ["src/**/*.ts"]}`,
				"src/tickets.schema.ts": tc.schema,
			})
			_, err := LoadService(dir)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("LoadService = %v, want it to hold %q", err, tc.want)
			}
		})
	}
}

// TestRowFeaturesOnSQLite: a service that lists the sqlite dialect keeps
// an audience, references and files whichever of TypeScript's, Go's and
// Rust's types read them, whose repositories serve them on SQLite (D182,
// #611).
func TestRowFeaturesOnSQLite(t *testing.T) {
	const schema = `
import { Identity } from "superscalar";
import { AutoGenerate, attachments, audience, key, queue, references } from "@superschematic/db";
@queue()
export abstract class Released {}
@audience<Ticket>({ owner: "owner" })
@references<Ticket>({})
@attachments<Ticket>({ released: Released })
export abstract class Ticket {
  @key
  id: AutoGenerate<Identity.UUID>;
  owner: Identity.UUID;
}`
	base := filepath.ToSlash(filepath.Join(testpaths.RepoRoot(t), "internal", "loader", "tsreader", "testdata", "tsconfig.base.json"))
	for _, tc := range []struct {
		name, types string
		want        []string
	}{
		{"TypeScript's types alone", `{"typescript": {"enabled": true}}`, nil},
		{"Go's types too", `{"typescript": {"enabled": true}, "go": {"enabled": true}}`, nil},
		{"Go's types alone", `{"go": {"enabled": true}}`, nil},
		{"Rust's types", `{"rust": {"enabled": true}}`, nil},
		{"every ORM's types", `{"typescript": {"enabled": true}, "go": {"enabled": true}, "rust": {"enabled": true}}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeService(t, map[string]string{
				"schema.config.json":    `{"name": "tickets-db", "kind": "DB", "outputs": {"types": ` + tc.types + `, "sql": {"dialects": ["sqlite", "postgres"]}}}`,
				"tsconfig.json":         `{"extends": "` + base + `", "include": ["src/**/*.ts"]}`,
				"src/tickets.schema.ts": schema,
			})
			_, err := LoadService(dir)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("LoadService: %v", err)
				}
				return
			}
			for _, want := range tc.want {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("LoadService = %v, want it to hold %q", err, want)
				}
			}
		})
	}
}
