package crosstable

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

// envRecordHost is a mock Host + EnvironmentSource that records every
// statement and returns configurable responses for environment search tests.
type envRecordHost struct {
	*recordHost
	grantsTable string
	grants      []CopiedGrant
	present     bool
	version     int64
	sourceRows  map[string][]Row
	reachMatch  bool
	reachRows   []Row
	reachErr    error
	searchRows  []Row
	copiedErr   error
}

func (h *envRecordHost) GrantsTable() string { return h.grantsTable }

func (h *envRecordHost) CopiedGrants(_ context.Context, id string) ([]CopiedGrant, error) {
	if h.copiedErr != nil {
		return nil, h.copiedErr
	}
	if id == "" {
		return h.grants, nil
	}
	var out []CopiedGrant
	for _, g := range h.grants {
		if g.ID == id {
			out = append(out, g)
		}
	}
	return out, nil
}

func (h *envRecordHost) ReachCondition(table, path, targetType, targetID string, args *[]any, offset int) (string, bool) {
	if table == "Note" && path == "project" && targetType == "Project" {
		*args = append(*args, targetID)
		return fmt.Sprintf("note.project_id = $%d::uuid", offset+1), true
	}
	return "", false
}

func (h *envRecordHost) Transaction(_ context.Context, fn func(Host) error) error {
	return fn(h)
}

func (h *envRecordHost) Query(ctx context.Context, sql string, args ...any) ([]Row, error) {
	h.statements = append(h.statements, sql)
	h.args = append(h.args, args)
	switch {
	case strings.Contains(sql, "pg_advisory_xact_lock"):
		return []Row{{}}, nil
	case strings.Contains(sql, "nextval('search_environment_version')"):
		h.version++
		if !h.present {
			return []Row{{"version": h.version, "present": false}}, nil
		}
		return []Row{{
			"version":         h.version,
			"present":         true,
			"title":           "Walnut desk",
			"body":            "Handcrafted walnut",
			"comments":        nil,
			"files":           nil,
			"scope":           "ws-1",
			"audience":        []string{"00000000-0000-4000-8000-0000000000a1"},
			"agents":          "all",
			"text_hash":       "abc123",
			"embedding":       []float64{0.6, 0.8},
			"embedding_model": "m1",
		}}, nil
	case strings.Contains(sql, " AS reach0"):
		if h.reachRows != nil || h.reachErr != nil {
			return h.reachRows, h.reachErr
		}
		return []Row{{"reach0": h.reachMatch}}, nil
	case strings.HasPrefix(sql, "SELECT ") && strings.Contains(sql, " AS key FROM "):
		return []Row{{"key": "00000000-0000-4000-8000-000000000002"}}, nil
	case strings.HasPrefix(sql, "SELECT source_key FROM "):
		if rows, ok := h.sourceRows[args[0].(string)]; ok {
			return rows, nil
		}
		return nil, nil
	case strings.HasPrefix(sql, "SELECT given.key AS given"):
		if !h.present {
			return nil, nil
		}
		return []Row{{
			"given":   "00000000-0000-4000-8000-000000000002",
			"key":     "00000000-0000-4000-8000-000000000002",
			"title":   "Walnut desk",
			"b0":      "Handcrafted walnut",
			"deleted": false,
		}}, nil
	case strings.Contains(sql, "ts_rank_cd") || strings.Contains(sql, "similarity"):
		return h.searchRows, nil
	default:
		// Delegate to recordHost for IndexSearch queries (SELECT ... AS deleted, etc.)
		h.statements = h.statements[:len(h.statements)-1]
		h.args = h.args[:len(h.args)-1]
		return h.recordHost.Query(ctx, sql, args...)
	}
}

var envIndexDefs = (&Definitions{}).WithEnvironment(`{"index":"\"environment_search_index\"","document":"to_tsvector('simple'::regconfig, coalesce(si.title, ''))","config":"simple"}`)

func TestRowReachBatchesSharedPaths(t *testing.T) {
	h := &envRecordHost{recordHost: &recordHost{}, reachRows: []Row{{"reach0": true, "reach1": false}}}
	d := Searchable{Table: "note", Key: "id", KeyType: "uuid", DeletedAt: "deleted_at"}
	grants := []CopiedGrant{
		{ID: "ga", TargetType: "Project", TargetID: "p1", Reaches: map[string][]string{"Note": {"project", "project", "*"}}},
		{ID: "gb", TargetType: "Project", TargetID: "p1", Reaches: map[string][]string{"Note": {"project", "unknown"}}},
		{ID: "gc", TargetType: "Project", TargetID: "p2", Reaches: map[string][]string{"Note": {"project"}}},
		{ID: "gd", TargetType: "Note", TargetID: "n1"},
	}
	plan := planRowReach(h, grants, "Note", d)
	check := func(key string, want []string) {
		t.Helper()
		got, err := plan.forRow(t.Context(), h, d, key)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("reach(%s) = %v, %v; want %v", key, got, err, want)
		}
	}
	check("n1", []string{"ga:Note:*", "ga:Note:project", "gb:Note:project", "gd"})
	h.reachRows = []Row{{"reach0": nil, "reach1": true}}
	check("n2", []string{"ga:Note:*", "gc:Note:project"})
	h.reachRows = []Row{}
	check("n3", []string{"ga:Note:*"})
	if len(h.statements) != 3 {
		t.Fatalf("expected one query per row, got %v", h.statements)
	}
	for i, key := range []string{"n1", "n2", "n3"} {
		if !reflect.DeepEqual(h.args[i], []any{key, "p1", "p2"}) {
			t.Fatalf("bindings for %s = %v", key, h.args[i])
		}
		holdsWords(t, "path predicates", h.statements[i:i+1], []string{
			"(note.project_id = $2::uuid) AS reach0", "(note.project_id = $3::uuid) AS reach1",
			"FROM note WHERE note.id = $1::uuid AND note.deleted_at IS NULL",
		}, []string{"reach2"})
	}
	h.reachErr = errors.New("read failed")
	if got, err := plan.forRow(t.Context(), h, d, "n1"); !errors.Is(err, h.reachErr) || got != nil {
		t.Fatalf("failed read returned partial reach %v, %v", got, err)
	}

	h.statements = nil
	plan = planRowReach(h, grants[3:], "Note", d)
	check("n1", []string{"gd"})
	check("n2", []string{})
	if len(h.statements) != 0 {
		t.Fatalf("direct grant probed source: %v", h.statements)
	}
}

func TestRowReachBoundsBatchSize(t *testing.T) {
	h := &envRecordHost{recordHost: &recordHost{}, reachMatch: true}
	d := Searchable{Table: "note", Key: "id", KeyType: "uuid"}
	grants := make([]CopiedGrant, reachBatchSize+1)
	for i := range grants {
		grants[i] = CopiedGrant{ID: fmt.Sprintf("g%03d", i), TargetType: "Project", TargetID: fmt.Sprintf("p%d", i), Reaches: map[string][]string{"Note": {"project"}}}
	}
	// The host matches only the first path of each batch.
	got, err := planRowReach(h, grants, "Note", d).forRow(t.Context(), h, d, "n1")
	want := []string{"g000:Note:project", grants[reachBatchSize].ID + ":Note:project"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("reach = %v, %v; want %v", got, err, want)
	}
	if len(h.args) != 2 || len(h.args[0]) != reachBatchSize+1 || !reflect.DeepEqual(h.args[1], []any{"n1", grants[reachBatchSize].TargetID}) {
		t.Fatalf("expected two bounded probes, got %v", h.args)
	}
	if !strings.Contains(h.statements[1], "note.project_id = $2::uuid") {
		t.Errorf("second batch did not restart parameter numbering: %s", h.statements[1])
	}
}

func TestIndexEnvironmentSearchRowAndTombstone(t *testing.T) {
	indexRec := &recordHost{defs: envIndexDefs}
	source := &envRecordHost{
		recordHost:  &recordHost{defs: dialectDefinitions},
		grantsTable: "AccessGrant",
		present:     true,
		reachMatch:  true,
		grants: []CopiedGrant{{
			ID:         "00000000-0000-4000-8000-0000000000g1",
			TargetType: "Project",
			TargetID:   "00000000-0000-4000-8000-0000000000p1",
			Reaches:    map[string][]string{"Note": {"project"}},
		}},
	}
	copyTarget := EnvironmentCopy{Database: "east-db", Index: EnvironmentIndex{Host: indexRec}}

	got, err := IndexEnvironmentSearch(context.Background(), source, copyTarget, SearchIndexing{
		SourceTable: "Note",
		SourceKey:   "00000000-0000-4000-8000-000000000002",
	}, SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got != IndexedRow {
		t.Fatalf("IndexEnvironmentSearch = %q, want %q", got, IndexedRow)
	}
	holdsWords(t, "source lock + sequence read", source.statements, []string{
		"pg_advisory_xact_lock_shared(hashtextextended($1, 0))",
		"pg_advisory_xact_lock(hashtextextended($1, 0))",
		"nextval('search_environment_version')",
	}, nil)
	holdsWords(t, "environment upsert", indexRec.statements, []string{
		`INSERT INTO "environment_search_index" AS e`,
		"ON CONFLICT (database, source_table, source_key, object) DO UPDATE SET",
		"WHERE e.version < EXCLUDED.version",
	}, nil)
	if len(indexRec.args) != 1 {
		t.Fatalf("expected 1 index write, got %d", len(indexRec.args))
	}
	upsertArgs := indexRec.args[0]
	if upsertArgs[0] != "east-db" || upsertArgs[1] != "Note" || upsertArgs[3] != EnvironmentObjectRow {
		t.Errorf("unexpected upsert identity args: %v", upsertArgs[:4])
	}
	wantReach := []string{"00000000-0000-4000-8000-0000000000g1:Note:project"}
	if !reflect.DeepEqual(upsertArgs[11], wantReach) {
		t.Errorf("reach = %v, want %v", upsertArgs[11], wantReach)
	}

	// Tombstone when row is gone from local search_index.
	indexRec.statements, indexRec.args = nil, nil
	source.present = false
	if _, err := IndexEnvironmentSearch(context.Background(), source, copyTarget, SearchIndexing{
		SourceTable: "Note",
		SourceKey:   "00000000-0000-4000-8000-000000000002",
	}, SearchOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(indexRec.args) != 1 {
		t.Fatalf("expected 1 tombstone write, got %d", len(indexRec.args))
	}
	tombstone := indexRec.args[0]
	if tombstone[4] != "" || !reflect.DeepEqual(tombstone[9], []string{}) || tombstone[10] != "none" || !reflect.DeepEqual(tombstone[11], []string{}) || tombstone[12] != nil {
		t.Errorf("unexpected tombstone args: title=%v audience=%v agents=%v reach=%v hash=%v",
			tombstone[4], tombstone[9], tombstone[10], tombstone[11], tombstone[12])
	}
}

func TestIndexEnvironmentSearchGrantAndReindex(t *testing.T) {
	indexRec := &recordHost{defs: envIndexDefs}
	grantID := "00000000-0000-4000-8000-000000000011"
	source := &envRecordHost{
		recordHost:  &recordHost{defs: dialectDefinitions},
		grantsTable: "AccessGrant",
		present:     true,
		reachMatch:  true,
		grants: []CopiedGrant{{
			ID:         grantID,
			TargetType: "Project",
			TargetID:   "00000000-0000-4000-8000-000000000022",
			Reaches:    map[string][]string{"Note": {"project", "*"}},
		}},
		sourceRows: map[string][]Row{
			"Note": {{"source_key": "00000000-0000-4000-8000-000000000002"}},
		},
	}
	copyTarget := EnvironmentCopy{Database: "east-db", Index: EnvironmentIndex{Host: indexRec}}

	got, err := IndexEnvironmentSearch(context.Background(), source, copyTarget, SearchIndexing{
		SourceTable: "AccessGrant",
		SourceKey:   grantID,
	}, SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got != IndexedGrant {
		t.Fatalf("IndexEnvironmentSearch(grant) = %q, want %q", got, IndexedGrant)
	}
	holdsWords(t, "grant lock", source.statements, []string{
		"pg_advisory_xact_lock(hashtextextended($1, 0))",
	}, nil)
	holdsWords(t, "grant clear and add", indexRec.statements, []string{
		"left(e, length($2) + 1)",
		"array_append(COALESCE(reach, '{}'), $3)",
	}, nil)

	indexRec.statements, indexRec.args = nil, nil
	copied, err := ReindexEnvironmentSearch(context.Background(), source, copyTarget, EnvironmentReindexOptions{Batch: 10})
	if err != nil {
		t.Fatal(err)
	}
	if copied != 1 {
		t.Fatalf("ReindexEnvironmentSearch copied %d, want 1", copied)
	}
	holdsWords(t, "reindex prune tombstones", indexRec.statements, []string{
		`INSERT INTO "environment_search_index"`,
		`DELETE FROM "environment_search_index" WHERE database = $1 AND source_table = $2 AND (text_hash IS NULL OR NOT (source_key = ANY($3::text[])))`,
	}, nil)
}

func TestSearchEnvironmentQueryGrantsPermissionsAndSQLiteRefusal(t *testing.T) {
	indexRec := &envRecordHost{
		recordHost: &recordHost{defs: envIndexDefs},
		searchRows: []Row{{
			"database":     "east-db",
			"source_table": "Note",
			"source_key":   "00000000-0000-4000-8000-000000000002",
			"title":        "Walnut desk",
			"matched":      "title",
			"snippet":      "\u0002Walnut\u0003 desk",
			"place":        int64(1),
			"total":        int64(1),
		}},
	}
	east := &recordHost{defs: dialectDefinitions}
	west := &recordHost{defs: dialectDefinitions}
	sources := map[string]Host{"east-db": east, "west-db": west}
	index := EnvironmentIndex{Host: indexRec}

	caller := Caller{
		Principal: access.Principal{
			Subject: "00000000-0000-4000-8000-0000000000a1",
			Kind:    access.KindAgent,
			ActingFor: &access.ActingFor{
				Subject: "00000000-0000-4000-8000-0000000000a2",
			},
			Grants: []access.GrantReach{{
				ID:      "00000000-0000-4000-8000-000000000011",
				Reaches: map[string][]string{"Note": {"project"}},
			}},
		},
		Permissions: []string{"note.read"},
	}
	res, err := SearchEnvironment(context.Background(), index, sources, caller, EnvironmentSearchRequest{
		Q:         "walnut",
		Databases: []string{"east-db"},
		Scope:     []string{"ws-1"},
	}, EnvironmentSearchOptions{
		Permissions: map[string]map[string]string{
			"east-db": {"Note": "note.read"},
			"west-db": {"Note": "west.read"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != 1 || len(res.Items) != 1 || res.Items[0].Database != "east-db" || res.Items[0].Table != "Note" {
		t.Fatalf("unexpected search result: %+v", res)
	}
	holdsWords(t, "environment search query", indexRec.statements, []string{
		"ORDER BY h.rank DESC, h.database, h.source_table, h.source_key",
		"si.object = $",
		"si.database = $",
		"si.reach && $",
		"si.agents <> 'none'",
		"si.scope = ANY($",
	}, nil)

	// Unknown database or table returns Invalid.
	var bad Invalid
	if _, err := SearchEnvironment(context.Background(), index, sources, caller, EnvironmentSearchRequest{Q: "walnut", Databases: []string{"nope"}}, EnvironmentSearchOptions{}); !errors.As(err, &bad) {
		t.Errorf("unknown database: %v, want Invalid", err)
	}
	if _, err := SearchEnvironment(context.Background(), index, sources, caller, EnvironmentSearchRequest{Q: "walnut", Tables: []string{"Nope"}}, EnvironmentSearchOptions{}); !errors.As(err, &bad) {
		t.Errorf("unknown table: %v, want Invalid", err)
	}

	// SQLite is refused for SearchEnvironment, IndexEnvironmentSearch, and ReindexEnvironmentSearch.
	sqliteHost := (&recordHost{sqlite: true, defs: sqliteDefinitions}).host()
	if _, err := SearchEnvironment(context.Background(), EnvironmentIndex{Host: sqliteHost}, sources, caller, EnvironmentSearchRequest{Q: "walnut"}, EnvironmentSearchOptions{}); err == nil || !strings.Contains(err.Error(), "SQLite") {
		t.Errorf("SearchEnvironment on SQLite: %v", err)
	}
	if _, err := IndexEnvironmentSearch(context.Background(), sqliteHost, EnvironmentCopy{Database: "east-db", Index: index}, SearchIndexing{SourceTable: "Note", SourceKey: "k"}, SearchOptions{}); err == nil || !strings.Contains(err.Error(), "SQLite") {
		t.Errorf("IndexEnvironmentSearch on SQLite: %v", err)
	}
	if _, err := ReindexEnvironmentSearch(context.Background(), sqliteHost, EnvironmentCopy{Database: "east-db", Index: index}, EnvironmentReindexOptions{}); err == nil || !strings.Contains(err.Error(), "SQLite") {
		t.Errorf("ReindexEnvironmentSearch on SQLite: %v", err)
	}
}

func TestEnvironmentSearchRoutesAndMCPTool(t *testing.T) {
	indexRec := &envRecordHost{recordHost: &recordHost{defs: envIndexDefs}}
	sources := map[string]Host{"east-db": &recordHost{defs: dialectDefinitions}}
	handler := EnvironmentSearchRoutes(EnvironmentSearchRoutesOptions{
		Index:   EnvironmentIndex{Host: indexRec},
		Sources: sources,
		Authenticate: func(r *http.Request) (*Caller, error) {
			if r.Header.Get("Authorization") == "" {
				return nil, nil
			}
			return &Caller{Principal: access.Principal{Subject: "00000000-0000-4000-8000-0000000000a1"}}, nil
		},
	})

	// 405 on POST
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/search?q=walnut", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /api/search = %d, want 405", rec.Code)
	}

	// 401 without auth
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/search?q=walnut", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated GET /api/search = %d, want 401", rec.Code)
	}

	// 400 on unknown database
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/search?q=walnut&databases=unknown", nil)
	req.Header.Set("Authorization", "Bearer x")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("unknown database GET /api/search = %d, want 400", rec.Code)
	}

	// 200 on valid query
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/search?q=walnut&databases=east-db&limit=5", nil)
	req.Header.Set("Authorization", "Bearer x")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/search = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if _, ok := payload["data"]; !ok {
		t.Errorf("expected data envelope, got %v", payload)
	}

	// MCP tool definition + CallEnvironmentSearchTool
	tool := EnvironmentSearchMCPTool()
	if tool["name"] != "search" {
		t.Errorf("tool name = %v, want search", tool["name"])
	}
	props := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
	if _, ok := props["databases"]; !ok {
		t.Errorf("MCP tool inputSchema missing databases property")
	}
	caller := Caller{Principal: access.Principal{Subject: "00000000-0000-4000-8000-0000000000a1"}}
	if _, problem, err := CallEnvironmentSearchTool(context.Background(), EnvironmentIndex{Host: indexRec}, sources, caller, map[string]any{}, EnvironmentSearchOptions{}); err != nil || problem == nil || problem.Status != 400 {
		t.Errorf("missing q tool call: problem=%+v err=%v", problem, err)
	}
	got, problem, err := CallEnvironmentSearchTool(context.Background(), EnvironmentIndex{Host: indexRec}, sources, caller, map[string]any{
		"q":         "walnut",
		"databases": []any{"east-db"},
		"limit":     float64(5),
	}, EnvironmentSearchOptions{})
	if err != nil || problem != nil || got == nil {
		t.Fatalf("valid tool call: got=%+v problem=%+v err=%v", got, problem, err)
	}
}
