package ormgen

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// TestVectorsOnSQLite generates the ORM of fixture-vectors-db for SQLite
// and runs vectorsSQLiteTest in the generated module against the SQLite DDL
// (#662): a vector is TEXT that holds its JSON array, which a repository
// writes and reads back, a list of vectors a JSON array of them, and
// Nearest scans the rows a filter keeps and orders them by the distance it
// computes, by each metric, as pgvector does.
func TestVectorsOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping SQLite vectors compile and run check in -short mode")
	}
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, vectorsFixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", vectorsFixture, err)
	}
	ormDir := generateORMModuleOf(t, schema, vectorsFixture, func(o *Options) { o.SQLite = true })
	out := runSQLiteTestIn(t, ormDir, schema, vectorsFixture, vectorsSQLiteTest, "TestVectorsOnSQLite")
	for _, test := range []string{"TestVectorsOnSQLite/passages", "TestVectorsOnSQLite/named_sealed_table", "TestVectorsOnSQLite/halfvecs", "TestVectorsOnSQLite/zero_vector"} {
		if !strings.Contains(out, "--- PASS: "+test) {
			t.Fatalf("the generated ORM module did not run %s:\n%s", test, out)
		}
	}
}

const vectorsSQLiteTest = `package orm

import (
	"context"
	"database/sql"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	types "example.com/schemas/types/go/fixture-vectors-db"
	_ "modernc.org/sqlite"
)

// fieldKeys is the key of Chunk's Encrypted<T> note (D85).
const fieldKeys = "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA="

func openVectors(t *testing.T) (context.Context, *sql.DB, *SQLiteDatabase) {
	t.Helper()
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "vectors.sqlite")))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	ddl, err := os.ReadFile(filepath.Join("testdata", "sqlite.sql"))
	if err != nil {
		t.Fatalf("read sqlite ddl: %v", err)
	}
	if _, err := raw.Exec(string(ddl)); err != nil {
		t.Fatalf("exec ddl: %v", err)
	}
	ctx := WithUserID(context.Background(), types.NewUUID())
	db, err := OpenSQLite(ctx, raw, WithFieldKeys(fieldKeys))
	if err != nil {
		t.Fatalf("open sqlite orm: %v", err)
	}
	return ctx, raw, db
}

func TestVectorsOnSQLite(t *testing.T) {
	t.Run("passages", testPassages)
	t.Run("named_sealed_table", testNamedSealedTable)
	t.Run("halfvecs", testHalfvecs)
	t.Run("zero_vector", testZeroVector)
}

// testPassages writes vectors, reads them back, and finds neighbours by
// each metric, through a filter, around a soft-deleted row and an excluded
// key, and by a vector that may be null.
func testPassages(t *testing.T) {
	ctx, raw, db := openVectors(t)
	passages := []struct {
		title, topic string
		embedding    types.EmbeddingVector
	}{
		{"east", "maps", types.EmbeddingVector{1, 0, 0}},
		{"north-east", "maps", types.EmbeddingVector{0.7, 0.7, 0}},
		{"north", "maps", types.EmbeddingVector{0, 1, 0}},
		{"up", "sky", types.EmbeddingVector{0, 0, 1}},
		{"far east", "maps", types.EmbeddingVector{10, 0.5, 0}},
	}
	ids := map[string]types.IdentityUUID{}
	for _, p := range passages {
		created, err := db.Passage.CreateOne(ctx, &types.Passage{Title: p.title, Topic: p.topic, Embedding: p.embedding})
		if err != nil {
			t.Fatalf("CreateOne %s: %v", p.title, err)
		}
		if !reflect.DeepEqual(created.Embedding, p.embedding) || created.TitleEmbedding != nil {
			t.Fatalf("CreateOne %s = embedding %v title embedding %v", p.title, created.Embedding, created.TitleEmbedding)
		}
		ids[p.title] = *created.Id
	}
	// The column holds the vector's JSON array.
	var text string
	if err := raw.QueryRow("SELECT embedding FROM passage WHERE title = 'north-east'").Scan(&text); err != nil || text != "[0.7,0.7,0]" {
		t.Fatalf("embedding is stored as %q, %v", text, err)
	}
	// The CHECK holds a vector to its dimensions.
	if _, err := raw.Exec("UPDATE passage SET embedding = '[1,2]' WHERE title = 'east'"); err == nil {
		t.Fatal("the column took a vector of 2 dimensions")
	}
	title := types.EmbeddingVector{0.25, -0.5, 1e-07}
	updated, err := db.Passage.UpdateOne(ctx, ids["up"], &PassageUpdate{TitleEmbedding: &title})
	if err != nil {
		t.Fatalf("UpdateOne: %v", err)
	}
	if updated.TitleEmbedding == nil || !reflect.DeepEqual(*updated.TitleEmbedding, title) {
		t.Fatalf("UpdateOne = title embedding %v", updated.TitleEmbedding)
	}
	read, err := db.Passage.GetOne(ctx, ids["up"], nil)
	if err != nil || read.TitleEmbedding == nil || !reflect.DeepEqual(*read.TitleEmbedding, title) || !reflect.DeepEqual(read.Embedding, types.EmbeddingVector{0, 0, 1}) {
		t.Fatalf("GetOne = %+v, %v", read, err)
	}

	names := func(neighbours []PassageNeighbour) []string {
		var out []string
		for _, n := range neighbours {
			out = append(out, n.Row.Title)
		}
		return out
	}
	query := types.EmbeddingVector{1, 0.1, 0}
	cosine, err := db.Passage.Nearest(ctx, PassageVectorEmbedding, query, &PassageNearestOptions{K: 3})
	if err != nil {
		t.Fatalf("Nearest: %v", err)
	}
	// By cosine, far east (10, 0.5, 0) points nearer the query's way than
	// east does, however far it is.
	if got := names(cosine); !reflect.DeepEqual(got, []string{"far east", "east", "north-east"}) {
		t.Fatalf("Nearest by cosine = %v", got)
	}
	for i := 1; i < len(cosine); i++ {
		if cosine[i].Distance < cosine[i-1].Distance {
			t.Fatalf("Nearest is not in order of distance: %+v", cosine)
		}
	}
	norm := math.Sqrt(1.01)
	if want := 1 - 1/norm; math.Abs(cosine[1].Distance-want) > 1e-6 {
		t.Fatalf("the cosine distance of east is %v, want %v", cosine[1].Distance, want)
	}
	l2, err := db.Passage.Nearest(ctx, PassageVectorEmbedding, query, &PassageNearestOptions{K: 2, Metric: VectorL2})
	if err != nil {
		t.Fatalf("Nearest by L2: %v", err)
	}
	if got := names(l2); !reflect.DeepEqual(got, []string{"east", "north-east"}) {
		t.Fatalf("Nearest by L2 = %v", got)
	}
	if want := math.Sqrt(0.01); math.Abs(l2[0].Distance-want) > 1e-6 {
		t.Fatalf("the L2 distance of east is %v, want %v", l2[0].Distance, want)
	}
	ip, err := db.Passage.Nearest(ctx, PassageVectorEmbedding, query, &PassageNearestOptions{K: 2, Metric: VectorInnerProduct})
	if err != nil {
		t.Fatalf("Nearest by inner product: %v", err)
	}
	if got := names(ip); !reflect.DeepEqual(got, []string{"far east", "east"}) || math.Abs(ip[0].Distance+10.05) > 1e-6 {
		t.Fatalf("Nearest by inner product = %v, distance %v", got, ip[0].Distance)
	}
	// K unset reads every row there is, up to the default.
	every, err := db.Passage.Nearest(ctx, PassageVectorEmbedding, query, nil)
	if err != nil || len(every) != len(passages) {
		t.Fatalf("Nearest with no options = %v, %v", names(every), err)
	}
	// A filter keeps its rows.
	sky := "sky"
	filtered, err := db.Passage.Nearest(ctx, PassageVectorEmbedding, query, &PassageNearestOptions{Filter: &PassageFilter{Topic: &StringFilter{Eq: &sky}}})
	if err != nil || !reflect.DeepEqual(names(filtered), []string{"up"}) {
		t.Fatalf("Nearest with a filter = %v, %v", names(filtered), err)
	}
	// ExcludeIDs leaves a row out.
	excluded, err := db.Passage.Nearest(ctx, PassageVectorEmbedding, query, &PassageNearestOptions{K: 1, Metric: VectorL2, ExcludeIDs: []types.IdentityUUID{ids["east"]}})
	if err != nil || !reflect.DeepEqual(names(excluded), []string{"north-east"}) {
		t.Fatalf("Nearest without east = %v, %v", names(excluded), err)
	}
	// Fields keeps the read to the fields it selects.
	slim, err := db.Passage.Nearest(ctx, PassageVectorEmbedding, query, &PassageNearestOptions{K: 1, Fields: PassageFields{Title: true}})
	if err != nil || len(slim) != 1 || slim[0].Row.Title != "far east" || slim[0].Row.Embedding != nil {
		t.Fatalf("Nearest of the title alone = %+v, %v", slim, err)
	}
	// A soft-deleted row is left out unless asked for.
	if err := db.Passage.DeleteOne(ctx, ids["east"]); err != nil {
		t.Fatalf("DeleteOne: %v", err)
	}
	live, err := db.Passage.Nearest(ctx, PassageVectorEmbedding, query, &PassageNearestOptions{K: 1, Metric: VectorL2})
	if err != nil || !reflect.DeepEqual(names(live), []string{"north-east"}) {
		t.Fatalf("Nearest after a delete = %v, %v", names(live), err)
	}
	all, err := db.Passage.Nearest(ctx, PassageVectorEmbedding, query, &PassageNearestOptions{K: 1, Metric: VectorL2, IncludeDeleted: true})
	if err != nil || !reflect.DeepEqual(names(all), []string{"east"}) {
		t.Fatalf("Nearest with deleted rows = %v, %v", names(all), err)
	}
	// The optional vector field: only the row that holds one has a
	// distance.
	byTitle, err := db.Passage.Nearest(ctx, PassageVectorTitleEmbedding, title, nil)
	if err != nil || !reflect.DeepEqual(names(byTitle), []string{"up"}) || byTitle[0].Distance > 1e-9 {
		t.Fatalf("Nearest by title embedding = %v, %v", names(byTitle), err)
	}
	if _, err := db.Passage.Nearest(ctx, PassageVectorEmbedding, types.EmbeddingVector{1, 2}, nil); err == nil || !strings.Contains(err.Error(), "3 dimensions") {
		t.Fatalf("Nearest with a vector of 2 dimensions: %v", err)
	}
	if _, err := db.Passage.Nearest(ctx, PassageVectorEmbedding, query, &PassageNearestOptions{Metric: "manhattan"}); err == nil {
		t.Fatal("Nearest ordered by manhattan")
	}

	// 1024 dimensions.
	wide := make(types.EmbeddingVector, 1024)
	wide[7] = 1
	created, err := db.TextEmbedding.CreateOne(ctx, &types.TextEmbedding{Text: "seven", Embedding: wide})
	if err != nil {
		t.Fatalf("CreateOne text embedding: %v", err)
	}
	got, err := db.TextEmbedding.GetOne(ctx, *created.Id, nil)
	if err != nil || len(got.Embedding) != 1024 || got.Embedding[7] != 1 {
		t.Fatalf("GetOne text embedding: %v", err)
	}
	near, err := db.TextEmbedding.Nearest(ctx, TextEmbeddingVectorEmbedding, wide, &TextEmbeddingNearestOptions{K: 1})
	if err != nil || len(near) != 1 || near[0].Row.Text != "seven" {
		t.Fatalf("Nearest text embedding = %+v, %v", near, err)
	}
}

// testNamedSealedTable: Chunk's table and columns are the names @table and
// @column give them (D85), and its note is sealed: Nearest scans the
// renamed column, keeps the live rows by the renamed soft-delete column,
// and opens each row's note.
func testNamedSealedTable(t *testing.T) {
	ctx, raw, db := openVectors(t)
	north, err := db.Chunk.CreateOne(ctx, &types.Chunk{Text: "north", Embedding: types.EmbeddingVector{0, 1, 0}, Note: "private"})
	if err != nil {
		t.Fatalf("CreateOne north: %v", err)
	}
	east, err := db.Chunk.CreateOne(ctx, &types.Chunk{Text: "east", Embedding: types.EmbeddingVector{1, 0, 0}})
	if err != nil {
		t.Fatalf("CreateOne east: %v", err)
	}
	var vector, note string
	if err := raw.QueryRow(` + "`" + `SELECT "chunkVector", note FROM "NoteChunk" WHERE "chunkText" = 'north'` + "`" + `).Scan(&vector, &note); err != nil {
		t.Fatalf("read the row: %v", err)
	}
	if vector != "[0,1,0]" || strings.Contains(note, "private") {
		t.Fatalf("the row holds vector %q and note %q; want the vector and an envelope", vector, note)
	}
	texts := func(neighbours []ChunkNeighbour) []string {
		var out []string
		for _, n := range neighbours {
			out = append(out, n.Row.Text)
		}
		return out
	}
	query := types.EmbeddingVector{1, 0.1, 0}
	near, err := db.Chunk.Nearest(ctx, ChunkVectorEmbedding, query, &ChunkNearestOptions{K: 2, Metric: VectorL2})
	if err != nil || !reflect.DeepEqual(texts(near), []string{"east", "north"}) {
		t.Fatalf("Nearest = %v, %v", texts(near), err)
	}
	if near[1].Row.Note != "private" || near[0].Row.Note != "" {
		t.Fatalf("Nearest opened the notes %q and %q", near[0].Row.Note, near[1].Row.Note)
	}
	kept, err := db.Chunk.Nearest(ctx, ChunkVectorEmbedding, query, &ChunkNearestOptions{Filter: &ChunkFilter{Text: &StringFilter{In: []string{"north"}}}})
	if err != nil || !reflect.DeepEqual(texts(kept), []string{"north"}) {
		t.Fatalf("Nearest with a filter = %v, %v", texts(kept), err)
	}
	if err := db.Chunk.DeleteOne(ctx, *east.Id); err != nil {
		t.Fatalf("DeleteOne: %v", err)
	}
	live, err := db.Chunk.Nearest(ctx, ChunkVectorEmbedding, query, &ChunkNearestOptions{K: 1, Metric: VectorL2})
	if err != nil || !reflect.DeepEqual(texts(live), []string{"north"}) {
		t.Fatalf("Nearest after a delete = %v, %v", texts(live), err)
	}
	all, err := db.Chunk.Nearest(ctx, ChunkVectorEmbedding, query, &ChunkNearestOptions{K: 1, Metric: VectorL2, IncludeDeleted: true})
	if err != nil || !reflect.DeepEqual(texts(all), []string{"east"}) {
		t.Fatalf("Nearest with deleted rows = %v, %v", texts(all), err)
	}
	_ = north
}

// testHalfvecs: a @halfvec vector and list of vectors are JSON text on
// SQLite, at full precision, and Nearest orders the rows by them.
func testHalfvecs(t *testing.T) {
	ctx, raw, db := openVectors(t)
	chunks := []types.EmbeddingVector{{0.5, -1, 2}, {0.25, 0, -0.125}}
	east, err := db.Summary.CreateOne(ctx, &types.Summary{Text: "east", Embedding: types.EmbeddingVector{1, 0, 0}, Chunks: chunks})
	if err != nil {
		t.Fatalf("CreateOne east: %v", err)
	}
	if !reflect.DeepEqual(east.Chunks, chunks) {
		t.Fatalf("CreateOne east = chunks %v", east.Chunks)
	}
	var text string
	if err := raw.QueryRow("SELECT chunks FROM summary WHERE text = 'east'").Scan(&text); err != nil || text != "[[0.5,-1,2],[0.25,0,-0.125]]" {
		t.Fatalf("chunks are stored as %q, %v", text, err)
	}
	north, err := db.Summary.CreateOne(ctx, &types.Summary{Text: "north", Embedding: types.EmbeddingVector{0.1, 1, 0}})
	if err != nil {
		t.Fatalf("CreateOne north: %v", err)
	}
	read, err := db.Summary.GetOne(ctx, *north.Id, nil)
	if err != nil || !reflect.DeepEqual(read.Embedding, types.EmbeddingVector{0.1, 1, 0}) || read.Chunks != nil {
		t.Fatalf("GetOne north = %+v, %v", read, err)
	}
	near, err := db.Summary.Nearest(ctx, SummaryVectorEmbedding, types.EmbeddingVector{0, 1, 0}, &SummaryNearestOptions{K: 2})
	if err != nil || len(near) != 2 || near[0].Row.Text != "north" || near[1].Row.Text != "east" {
		t.Fatalf("Nearest = %+v, %v", near, err)
	}
	l2, err := db.Summary.Nearest(ctx, SummaryVectorEmbedding, types.EmbeddingVector{1, 0, 0}, &SummaryNearestOptions{K: 1, Metric: VectorL2})
	if err != nil || len(l2) != 1 || l2[0].Row.Text != "east" || l2[0].Distance != 0 {
		t.Fatalf("Nearest by L2 = %+v, %v", l2, err)
	}
	updated, err := db.Summary.UpdateOne(ctx, *north.Id, &SummaryUpdate{Chunks: &[]types.EmbeddingVector{{1, 2, 3}}})
	if err != nil || !reflect.DeepEqual(updated.Chunks, []types.EmbeddingVector{{1, 2, 3}}) {
		t.Fatalf("UpdateOne = %+v, %v", updated, err)
	}
}

// testZeroVector: the cosine distance from a vector of zeros is NaN, as
// pgvector's is, and such a row orders last, as Postgres orders NaN.
func testZeroVector(t *testing.T) {
	ctx, _, db := openVectors(t)
	for _, p := range []struct {
		title     string
		embedding types.EmbeddingVector
	}{
		{"zero", types.EmbeddingVector{0, 0, 0}},
		{"north", types.EmbeddingVector{0, 1, 0}},
		{"east", types.EmbeddingVector{1, 0, 0}},
	} {
		if _, err := db.Passage.CreateOne(ctx, &types.Passage{Title: p.title, Embedding: p.embedding}); err != nil {
			t.Fatalf("CreateOne %s: %v", p.title, err)
		}
	}
	near, err := db.Passage.Nearest(ctx, PassageVectorEmbedding, types.EmbeddingVector{1, 0.1, 0}, nil)
	if err != nil || len(near) != 3 {
		t.Fatalf("Nearest = %+v, %v", near, err)
	}
	if near[0].Row.Title != "east" || near[1].Row.Title != "north" || near[2].Row.Title != "zero" || !math.IsNaN(near[2].Distance) {
		t.Fatalf("Nearest by cosine = %s %v, %s %v, %s %v", near[0].Row.Title, near[0].Distance, near[1].Row.Title, near[1].Distance, near[2].Row.Title, near[2].Distance)
	}
	l2, err := db.Passage.Nearest(ctx, PassageVectorEmbedding, types.EmbeddingVector{0, 0, 0}, &PassageNearestOptions{K: 1, Metric: VectorL2})
	if err != nil || len(l2) != 1 || l2[0].Row.Title != "zero" || l2[0].Distance != 0 {
		t.Fatalf("Nearest by L2 from zero = %+v, %v", l2, err)
	}
}
`
