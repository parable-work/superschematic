// One search index per environment end to end in Go (#740), run by
// TestGoEnvironmentSearchEndToEnd: two source schemas of fixture-search-env-db
// (east and west) and one search database schema of fixture-search-index-db.
package orm_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/crosstable"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"

	orm "example.com/schemas/orm/fixture-search-env-db"
	indexorm "example.com/schemas/orm/fixture-search-index-db"
	types "example.com/schemas/types/go/fixture-search-env-db"
)

func uuidOf(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012x", n) }

var (
	alice = uuidOf(0xa1)
	bob   = uuidOf(0xb0)
	party = "3cKSm7Pv2EM8Wl4z4XvMh1"
)

func user(subject string) crosstable.Caller {
	return crosstable.Caller{Principal: access.Principal{Subject: subject, Kind: access.KindUser}}
}

func as(principal access.Principal) context.Context {
	return orm.WithPrincipal(context.Background(), principal)
}

var system = orm.AsSystem(context.Background())

func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

func must2[A, B any](a A, b B, err error) (A, B) {
	if err != nil {
		panic(err)
	}
	return a, b
}

func id(text string) types.IdentityUUID {
	return must(orm.ParseUserID(text))
}

func sorted(keys []string) []string {
	out := slices.Clone(keys)
	slices.Sort(out)
	return out
}

func equal(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s: %q, want %q", what, got, want)
	}
}

func wordsOf(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
}

func first[R any](rows []R, _ int, err error) ([]R, error) { return rows, err }

var schemaSeq int

func openSchemaPool(t *testing.T, prefix, ddlFile string) *pgxpool.Pool {
	t.Helper()
	target := os.Getenv("SEARCH_TEST_DATABASE_URL")
	if target == "" {
		t.Skip("set SEARCH_TEST_DATABASE_URL")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schemaSeq++
	schema := fmt.Sprintf("%s_%d_%d", prefix, time.Now().UnixNano(), schemaSeq)
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	cfg, err := pgxpool.ParseConfig(target)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ddl, err := os.ReadFile(ddlFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(ddl)); err != nil {
		t.Fatalf("apply %s: %v", ddlFile, err)
	}
	return pool
}

func TestEnvironmentSearch(t *testing.T) {
	ctx := context.Background()
	eastPool := openSchemaPool(t, "go_env_east", "testdata/create_source.sql")
	westPool := openSchemaPool(t, "go_env_west", "testdata/create_source.sql")
	searchPool := openSchemaPool(t, "go_env_index", "testdata/create_index.sql")

	eastDB := must(orm.ConnectWithPool(eastPool))
	westDB := must(orm.ConnectWithPool(westPool))
	searchDB := must(indexorm.ConnectWithPool(searchPool))

	index := crosstable.EnvironmentIndex{Host: searchDB.CrossTables()}
	sources := map[string]crosstable.Host{
		"east": eastDB.CrossTables(),
		"west": westDB.CrossTables(),
	}
	dbs := map[string]*orm.Database{"east": eastDB, "west": westDB}
	pools := map[string]*pgxpool.Pool{"east": eastPool, "west": westPool}

	copyOf := func(name string) crosstable.EnvironmentCopy {
		return crosstable.EnvironmentCopy{Database: name, Index: index}
	}

	drain := func(t *testing.T, name string) int {
		t.Helper()
		total := 0
		for {
			rows, err := pools[name].Query(ctx,
				`DELETE FROM search_indexing_queue WHERE id IN (SELECT id FROM search_indexing_queue WHERE state = 'ready' ORDER BY created_at LIMIT 100) RETURNING source_table, source_key`)
			if err != nil {
				t.Fatal(err)
			}
			var batch []crosstable.SearchIndexing
			for rows.Next() {
				var m crosstable.SearchIndexing
				if err := rows.Scan(&m.SourceTable, &m.SourceKey); err != nil {
					rows.Close()
					t.Fatal(err)
				}
				batch = append(batch, m)
			}
			rows.Close()
			if len(batch) == 0 {
				return total
			}
			for _, m := range batch {
				if _, err := crosstable.IndexEnvironmentSearch(ctx, dbs[name].CrossTables(), copyOf(name), m, crosstable.SearchOptions{}); err != nil {
					t.Fatalf("index %s %s:%s: %v", name, m.SourceTable, m.SourceKey, err)
				}
			}
			total += len(batch)
		}
	}

	listed := func(t *testing.T, principal access.Principal, word string) []string {
		t.Helper()
		c := as(principal)
		var out []string
		for _, name := range []string{"east", "west"} {
			db := dbs[name]
			add := func(table string, key *types.IdentityUUID, texts ...string) {
				for _, text := range texts {
					if slices.Contains(wordsOf(text), word) {
						out = append(out, name+":"+table+":"+key.String())
						return
					}
				}
			}
			for _, row := range must(first(db.GetFolderRepository().FindMany(c, nil, &orm.FolderFindOptions{Fields: orm.FolderFields{}.All(), Limit: 1000}))) {
				add("Folder", row.Id, row.Name)
			}
			for _, row := range must(first(db.GetDocumentRepository().FindMany(c, nil, &orm.DocumentFindOptions{Fields: orm.DocumentFields{}.All(), Limit: 1000}))) {
				add("Document", row.Id, row.Title, row.Text)
			}
			for _, row := range must(first(db.GetContractRepository().FindMany(c, nil, &orm.ContractFindOptions{Fields: orm.ContractFields{}.All(), Limit: 1000}))) {
				add("Contract", row.Id, row.Name, row.Summary)
			}
			for _, row := range must(first(db.GetUnitRepository().FindMany(c, nil, &orm.UnitFindOptions{Fields: orm.UnitFields{}.All(), Limit: 1000}))) {
				add("Unit", row.Id, row.Name, row.Notes)
			}
			for _, row := range must(first(db.GetNoteRepository().FindMany(c, nil, &orm.NoteFindOptions{Fields: orm.NoteFields{}.All(), Limit: 1000}))) {
				add("Note", row.Id, row.Title, row.Text)
			}
		}
		return sorted(out)
	}

	found := func(t *testing.T, caller crosstable.Caller, req crosstable.EnvironmentSearchRequest, opts crosstable.EnvironmentSearchOptions) (crosstable.EnvironmentSearchResult, []string) {
		t.Helper()
		if req.Limit == 0 {
			req.Limit = 100
		}
		res := must(crosstable.SearchEnvironment(ctx, index, sources, caller, req, opts))
		keys := make([]string, 0, len(res.Items))
		for _, hit := range res.Items {
			keys = append(keys, hit.Database+":"+hit.Table+":"+hit.Key)
		}
		return res, keys
	}

	// Seed east and west identically.
	asAlice := as(user(alice).Principal)
	now := types.TemporalDateTime(time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC))
	ids := map[string]*types.IdentityUUID{}
	for _, name := range []string{"east", "west"} {
		db := dbs[name]
		pf := must(db.GetFolderRepository().CreateOne(asAlice, &types.Folder{Name: "Walnut private " + name, Owner: id(alice), Audience: "private", AgentAccess: "followRole", CreatedAt: now}))
		sf := must(db.GetFolderRepository().CreateOne(asAlice, &types.Folder{Name: "Walnut shared " + name, Owner: id(alice), Audience: "everyone", AgentAccess: "followRole", CreatedAt: now}))
		pd := must(db.GetDocumentRepository().CreateOne(asAlice, &types.Document{Folder: &types.Folder{Id: pf.Id}, Title: "Walnut plan", Text: "The " + name + " plan.", Audience: "inherit", AgentAccess: "followRole", CreatedAt: now, CreatedBy: id(alice)}))
		sd := must(db.GetDocumentRepository().CreateOne(asAlice, &types.Document{Folder: &types.Folder{Id: sf.Id}, Title: "Memo", Text: "A walnut desk in the " + name + " hall.", Audience: "inherit", AgentAccess: "followRole", CreatedAt: now, CreatedBy: id(alice)}))
		c := must(db.GetContractRepository().CreateOne(system, &types.Contract{Name: "Walnut supply " + name, Summary: "Timber for the year."}))
		u := must(db.GetUnitRepository().CreateOne(system, &types.Unit{Name: "Walnut unit", Notes: "In " + name + ".", Contract: types.Contract{Id: c.Id}}))
		n := must(db.GetNoteRepository().CreateOne(system, &types.Note{Project: "p1", Title: "Walnut idea", Text: "Oil it twice."}))
		p := must(db.GetNoteRepository().CreateOne(system, &types.Note{Project: "p2", Title: "Pine idea", Text: "A walnut stain on pine."}))
		must(db.GetRoleRepository().CreateOne(system, &types.Role{Name: types.IdentitySlug("contract-party"), Permissions: []string{}, Reaches: []string{"Unit:contract"}}))
		ids[name+"PrivateFolder"] = pf.Id
		ids[name+"SharedFolder"] = sf.Id
		ids[name+"PrivateDoc"] = pd.Id
		ids[name+"SharedDoc"] = sd.Id
		ids[name+"Contract"] = c.Id
		ids[name+"Unit"] = u.Id
		ids[name+"Note"] = n.Id
		ids[name+"Pine"] = p.Id
	}
	if drain(t, "east") == 0 || drain(t, "west") == 0 {
		t.Fatal("creates enqueued nothing")
	}
	key := func(db, table string, uid *types.IdentityUUID) string { return db + ":" + table + ":" + uid.String() }

	t.Run("one search ranks the rows of both databases, and two principals each get exactly their rows, with right totals", func(t *testing.T) {
		for _, subject := range []string{alice, bob} {
			caller := user(subject)
			res, keys := found(t, caller, crosstable.EnvironmentSearchRequest{Q: "walnut"}, crosstable.EnvironmentSearchOptions{})
			equal(t, subject+"'s hits", sorted(keys), listed(t, caller.Principal, "walnut"))
			if res.Total != len(keys) {
				t.Errorf("total %d, want %d", res.Total, len(keys))
			}
			seenDB := map[string]bool{}
			for _, hit := range res.Items {
				seenDB[hit.Database] = true
			}
			if !seenDB["east"] || !seenDB["west"] {
				t.Errorf("expected hits from both east and west, got %v", seenDB)
			}
			var paged []string
			for offset := 0; ; offset += 3 {
				page, pageKeys := found(t, caller, crosstable.EnvironmentSearchRequest{Q: "walnut", Limit: 3, Offset: offset}, crosstable.EnvironmentSearchOptions{})
				if page.Total != res.Total {
					t.Errorf("page at %d: total %d, want %d", offset, page.Total, res.Total)
				}
				paged = append(paged, pageKeys...)
				if !page.More {
					break
				}
			}
			equal(t, "paged hits", paged, keys)
		}
		_, asAliceKeys := found(t, user(alice), crosstable.EnvironmentSearchRequest{Q: "walnut"}, crosstable.EnvironmentSearchOptions{})
		_, asBobKeys := found(t, user(bob), crosstable.EnvironmentSearchRequest{Q: "walnut"}, crosstable.EnvironmentSearchOptions{})
		if !slices.Contains(asAliceKeys, key("east", "Folder", ids["eastPrivateFolder"])) {
			t.Errorf("alice missing east private folder")
		}
		if slices.Contains(asBobKeys, key("west", "Document", ids["westPrivateDoc"])) {
			t.Errorf("bob saw west private document")
		}
		if len(asAliceKeys)-len(asBobKeys) != 4 {
			t.Errorf("alice (%d) - bob (%d) != 4", len(asAliceKeys), len(asBobKeys))
		}
		// Single-database parity with SearchTables.
		for _, name := range []string{"east", "west"} {
			for _, q := range []string{"walnut", "walnut OR pine", "idea -pine", `"walnut desk"`, "wal*"} {
				own := must(crosstable.SearchTables(ctx, dbs[name].CrossTables(), user(bob), crosstable.SearchRequest{Q: q, Limit: 100}, crosstable.SearchOptions{}))
				env, _ := found(t, user(bob), crosstable.EnvironmentSearchRequest{Q: q, Databases: []string{name}, Limit: 100}, crosstable.EnvironmentSearchOptions{})
				if env.Total != own.Total || len(env.Items) != len(own.Items) {
					t.Fatalf("%s %q: env total=%d len=%d, own total=%d len=%d", name, q, env.Total, len(env.Items), own.Total, len(own.Items))
				}
				for i := range own.Items {
					if env.Items[i].Table != own.Items[i].Table || env.Items[i].Key != own.Items[i].Key || env.Items[i].Title != own.Items[i].Title || env.Items[i].Matched != own.Items[i].Matched {
						t.Errorf("%s %q hit %d: env=%+v own=%+v", name, q, i, env.Items[i], own.Items[i])
					}
				}
			}
		}
		// Scope and tables filters.
		_, scopeKeys := found(t, user(bob), crosstable.EnvironmentSearchRequest{Q: "idea", Scope: []string{"p1"}}, crosstable.EnvironmentSearchOptions{})
		equal(t, "scope p1", sorted(scopeKeys), sorted([]string{key("east", "Note", ids["eastNote"]), key("west", "Note", ids["westNote"])}))
		_, tableKeys := found(t, user(bob), crosstable.EnvironmentSearchRequest{Q: "walnut", Tables: []string{"Contract"}}, crosstable.EnvironmentSearchOptions{})
		equal(t, "tables Contract", sorted(tableKeys), sorted([]string{key("east", "Contract", ids["eastContract"]), key("west", "Contract", ids["westContract"])}))
		var bad crosstable.Invalid
		if _, err := crosstable.SearchEnvironment(ctx, index, sources, user(bob), crosstable.EnvironmentSearchRequest{Q: "walnut", Databases: []string{"north"}}, crosstable.EnvironmentSearchOptions{}); !errors.As(err, &bad) {
			t.Errorf("unknown database: %v, want Invalid", err)
		}
		// Per-database permissions.
		held, _ := found(t, user(bob), crosstable.EnvironmentSearchRequest{Q: "walnut"}, crosstable.EnvironmentSearchOptions{
			Permissions: map[string]map[string]string{"west": {"Contract": "contracts.read"}},
		})
		var dbTables []string
		for _, h := range held.Items {
			dbTables = append(dbTables, h.Database+":"+h.Table)
		}
		if slices.Contains(dbTables, "west:Contract") || !slices.Contains(dbTables, "east:Contract") {
			t.Errorf("permissions filter failed: %v", dbTables)
		}
		// StaticSource + EnvironmentSearchRoutes + CallEnvironmentSearchTool.
		staticSources := map[string]crosstable.Host{
			"east": crosstable.StaticSource(orm.CrossTableDefinitions()),
			"west": crosstable.StaticSource(orm.CrossTableDefinitions()),
		}
		routeSrv := httptest.NewServer(crosstable.EnvironmentSearchRoutes(crosstable.EnvironmentSearchRoutesOptions{
			Index:   index,
			Sources: staticSources,
			Authenticate: func(r *http.Request) (*crosstable.Caller, error) {
				if r.Header.Get("Authorization") == "Bearer bob" {
					c := user(bob)
					return &c, nil
				}
				return nil, nil
			},
		}))
		defer routeSrv.Close()
		req := must(http.NewRequest(http.MethodGet, routeSrv.URL+"/api/search?q=walnut&databases=east&tables=Contract", nil))
		req.Header.Set("Authorization", "Bearer bob")
		resp := must(http.DefaultClient.Do(req))
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/search = %d", resp.StatusCode)
		}
		var envResp struct {
			Data crosstable.EnvironmentSearchResult `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&envResp); err != nil {
			t.Fatal(err)
		}
		if envResp.Data.Total != 1 || envResp.Data.Items[0].Database != "east" || envResp.Data.Items[0].Key != ids["eastContract"].String() {
			t.Errorf("route response: %+v", envResp.Data)
		}
		toolRes, toolProblem, err := crosstable.CallEnvironmentSearchTool(ctx, index, staticSources, user(bob), map[string]any{
			"q":         "walnut",
			"databases": []any{"west"},
			"tables":    []any{"Contract"},
		}, crosstable.EnvironmentSearchOptions{})
		if err != nil || toolProblem != nil || toolRes.Total != 1 || toolRes.Items[0].Database != "west" {
			t.Errorf("MCP tool call: res=%+v problem=%+v err=%v", toolRes, toolProblem, err)
		}
	})

	t.Run("a party's grant in one database reaches its rows there alone, and once revoked they stop showing after that database's worker drains", func(t *testing.T) {
		grant, token := must2(orm.IssueGrant(system, eastDB, access.IssueGrantInput{
			Holder:     party,
			HolderKind: "party",
			Role:       "contract-party",
			TargetType: "Contract",
			TargetID:   ids["eastContract"].String(),
		}))
		auth := must(eastDB.AuthenticateGrant(ctx, token, time.Now()))
		principal := crosstable.Caller{Principal: auth.Principal, Permissions: auth.Permissions}

		// Before east drains the grant message, its copy reaches nothing.
		if res, _ := found(t, principal, crosstable.EnvironmentSearchRequest{Q: "walnut"}, crosstable.EnvironmentSearchOptions{}); res.Total != 0 {
			t.Errorf("before grant drain: total=%d, want 0", res.Total)
		}
		if n := drain(t, "east"); n != 1 {
			t.Fatalf("grant drain = %d, want 1", n)
		}
		reached, reachedKeys := found(t, principal, crosstable.EnvironmentSearchRequest{Q: "walnut"}, crosstable.EnvironmentSearchOptions{})
		equal(t, "party hits", sorted(reachedKeys), sorted([]string{key("east", "Contract", ids["eastContract"]), key("east", "Unit", ids["eastUnit"])}))
		equal(t, "party listed parity", sorted(reachedKeys), listed(t, principal.Principal, "walnut"))
		if reached.Total != 2 {
			t.Errorf("party total = %d, want 2", reached.Total)
		}
		// Narrowed agent run reach sees only the narrowed path.
		narrowed := crosstable.Caller{
			Principal: access.Principal{
				Subject: "agent-run-1",
				Kind:    access.KindAgent,
				Grants: []access.GrantReach{{
					ID:      grant.Id.String(),
					Reaches: map[string][]string{"Unit": {"contract"}},
				}},
			},
		}
		_, narrowedKeys := found(t, narrowed, crosstable.EnvironmentSearchRequest{Q: "walnut"}, crosstable.EnvironmentSearchOptions{})
		if !slices.Contains(narrowedKeys, key("east", "Unit", ids["eastUnit"])) || !slices.Contains(narrowedKeys, key("east", "Contract", ids["eastContract"])) {
			t.Errorf("narrowed agent hits: %v", narrowedKeys)
		}
		// A unit written under the contract later is reached once copied.
		unit2 := must(eastDB.GetUnitRepository().CreateOne(system, &types.Unit{Name: "Walnut annex", Contract: types.Contract{Id: ids["eastContract"]}}))
		if n := drain(t, "east"); n != 1 {
			t.Fatalf("unit2 drain = %d, want 1", n)
		}
		_, afterUnit2 := found(t, principal, crosstable.EnvironmentSearchRequest{Q: "walnut"}, crosstable.EnvironmentSearchOptions{})
		if !slices.Contains(afterUnit2, key("east", "Unit", unit2.Id)) {
			t.Errorf("missing unit2 after drain: %v", afterUnit2)
		}
		// Revoke: holds until worker drains, then gone.
		if err := orm.RevokeGrant(system, eastDB, grant.Id.String(), time.Now()); err != nil {
			t.Fatal(err)
		}
		if res, _ := found(t, principal, crosstable.EnvironmentSearchRequest{Q: "walnut"}, crosstable.EnvironmentSearchOptions{}); res.Total != 3 {
			t.Errorf("before revoke drain: total=%d, want 3", res.Total)
		}
		if n := drain(t, "east"); n != 1 {
			t.Fatalf("revoke drain = %d, want 1", n)
		}
		afterRevoke, _ := found(t, principal, crosstable.EnvironmentSearchRequest{Q: "walnut"}, crosstable.EnvironmentSearchOptions{})
		if afterRevoke.Total != 0 || len(afterRevoke.Items) != 0 {
			t.Errorf("after revoke drain: %+v", afterRevoke)
		}
	})

	t.Run("a delete, a soft delete and an audience change leave the index once the worker drains, and a late write never overwrites a newer one", func(t *testing.T) {
		readRow := func(dbName, table, base62Key string) (bool, string, string, []string, *string) {
			var title, aud string
			var reach []string
			var hash *string
			err := searchPool.QueryRow(ctx,
				`SELECT title, audience::text, reach, text_hash FROM environment_search_index WHERE database = $1 AND source_table = $2 AND source_key = $3`,
				dbName, table, rowrefs.UUIDToDB(base62Key)).Scan(&title, &aud, &reach, &hash)
			if err != nil {
				return false, "", "", nil, nil
			}
			return true, title, aud, reach, hash
		}
		// Hard delete: visible until west drains, then tombstone.
		if err := westDB.GetUnitRepository().DeleteOne(system, *ids["westUnit"]); err != nil {
			t.Fatal(err)
		}
		if _, k := found(t, user(bob), crosstable.EnvironmentSearchRequest{Q: "walnut"}, crosstable.EnvironmentSearchOptions{}); !slices.Contains(k, key("west", "Unit", ids["westUnit"])) {
			t.Errorf("westUnit vanished before drain")
		}
		if n := drain(t, "west"); n != 1 {
			t.Fatalf("westUnit delete drain = %d, want 1", n)
		}
		if _, k := found(t, user(bob), crosstable.EnvironmentSearchRequest{Q: "walnut"}, crosstable.EnvironmentSearchOptions{}); slices.Contains(k, key("west", "Unit", ids["westUnit"])) {
			t.Errorf("westUnit still present after drain")
		}
		ok, title, aud, reach, hash := readRow("west", "Unit", ids["westUnit"].String())
		if !ok || title != "" || aud != "{}" || len(reach) != 0 || hash != nil {
			t.Errorf("tombstone mismatch: ok=%t title=%q aud=%q reach=%v hash=%v", ok, title, aud, reach, hash)
		}
		// Soft delete.
		if err := westDB.GetNoteRepository().DeleteOne(system, *ids["westNote"]); err != nil {
			t.Fatal(err)
		}
		if n := drain(t, "west"); n != 1 {
			t.Fatalf("westNote delete drain = %d, want 1", n)
		}
		if _, k := found(t, user(bob), crosstable.EnvironmentSearchRequest{Q: "idea"}, crosstable.EnvironmentSearchOptions{}); slices.Contains(k, key("west", "Note", ids["westNote"])) {
			t.Errorf("soft-deleted westNote still found")
		}
		// Audience change: alice makes eastSharedFolder private; eastSharedDoc inherits.
		privateAud := "private"
		if _, err := eastDB.GetFolderRepository().UpdateOne(asAlice, *ids["eastSharedFolder"], &orm.FolderUpdate{Audience: &privateAud}); err != nil {
			t.Fatal(err)
		}
		drain(t, "east")
		_, bobAfterAud := found(t, user(bob), crosstable.EnvironmentSearchRequest{Q: "walnut"}, crosstable.EnvironmentSearchOptions{})
		if slices.Contains(bobAfterAud, key("east", "Folder", ids["eastSharedFolder"])) || slices.Contains(bobAfterAud, key("east", "Document", ids["eastSharedDoc"])) {
			t.Errorf("bob still saw private folder/doc: %v", bobAfterAud)
		}
		equal(t, "bob after audience change", sorted(bobAfterAud), listed(t, user(bob).Principal, "walnut"))
		// Version guard: bump version past sequence; update does not overwrite.
		if _, err := searchPool.Exec(ctx,
			`UPDATE environment_search_index SET version = version + 1000000 WHERE database = 'east' AND source_table = 'Note' AND source_key = $1`,
			rowrefs.UUIDToDB(ids["eastNote"].String())); err != nil {
			t.Fatal(err)
		}
		chestnut := "Chestnut idea"
		if _, err := eastDB.GetNoteRepository().UpdateOne(system, *ids["eastNote"], &orm.NoteUpdate{Title: &chestnut}); err != nil {
			t.Fatal(err)
		}
		if n := drain(t, "east"); n != 1 {
			t.Fatalf("chestnut drain = %d, want 1", n)
		}
		if res, _ := found(t, user(bob), crosstable.EnvironmentSearchRequest{Q: "chestnut"}, crosstable.EnvironmentSearchOptions{}); res.Total != 0 {
			t.Errorf("version guard failed: chestnut total=%d, want 0", res.Total)
		}
		// ReindexEnvironmentSearch refreshes rows and prunes tombstones.
		if _, err := searchPool.Exec(ctx, `UPDATE environment_search_index SET version = 0 WHERE database = 'east'`); err != nil {
			t.Fatal(err)
		}
		copied := must(crosstable.ReindexEnvironmentSearch(ctx, eastDB.CrossTables(), copyOf("east"), crosstable.EnvironmentReindexOptions{}))
		if copied == 0 {
			t.Fatal("ReindexEnvironmentSearch copied 0 rows")
		}
		_, chestnutKeys := found(t, user(bob), crosstable.EnvironmentSearchRequest{Q: "chestnut"}, crosstable.EnvironmentSearchOptions{})
		equal(t, "chestnut after reindex", chestnutKeys, []string{key("east", "Note", ids["eastNote"])})
		_ = must(crosstable.ReindexEnvironmentSearch(ctx, westDB.CrossTables(), copyOf("west"), crosstable.EnvironmentReindexOptions{}))
		if ok, _, _, _, _ := readRow("west", "Unit", ids["westUnit"].String()); ok {
			t.Errorf("tombstone was not pruned by ReindexEnvironmentSearch")
		}
	})

	t.Run("the parity file's searches answer the same titles over the environment's index as over a database's (#740)", func(t *testing.T) {
		raw, err := os.ReadFile("testdata/search_tables_parity.json")
		if err != nil {
			t.Fatal(err)
		}
		var file struct {
			Corpus []struct {
				Table     string    `json:"table"`
				Key       string    `json:"key"`
				Title     string    `json:"title"`
				Body      *string   `json:"body"`
				Comments  *string   `json:"comments"`
				Files     *string   `json:"files"`
				Embedding []float64 `json:"embedding"`
			} `json:"corpus"`
			Searches []struct {
				Name     string    `json:"name"`
				Q        string    `json:"q"`
				Tables   []string  `json:"tables"`
				Vector   []float64 `json:"vector"`
				Limit    int       `json:"limit"`
				Offset   int       `json:"offset"`
				Postgres *struct {
					Titles []string `json:"titles"`
					Total  int      `json:"total"`
				} `json:"postgres"`
			} `json:"searches"`
		}
		if err := json.Unmarshal(raw, &file); err != nil {
			t.Fatal(err)
		}
		for _, row := range file.Corpus {
			var model *string
			if len(row.Embedding) > 0 {
				m := "parity-model"
				model = &m
			}
			if _, err := searchPool.Exec(ctx,
				`INSERT INTO environment_search_index (database, source_table, source_key, title, body, comments, files, scope, embedding, embedding_model, version) VALUES ($1, $2, $3, $4, $5, $6, $7, 'search-parity', $8::float8[], $9, 0)`,
				"east", row.Table, row.Key, row.Title, row.Body, row.Comments, row.Files, row.Embedding, model); err != nil {
				t.Fatalf("insert parity row %s: %v", row.Key, err)
			}
		}
		for _, s := range file.Searches {
			req := crosstable.EnvironmentSearchRequest{
				Q:         s.Q,
				Databases: []string{"east"},
				Tables:    s.Tables,
				Scope:     []string{"search-parity"},
				Limit:     s.Limit,
				Offset:    s.Offset,
				Vector:    s.Vector,
			}
			var opts crosstable.EnvironmentSearchOptions
			if len(s.Vector) > 0 {
				opts.Embeddings = &crosstable.Embeddings{Model: "parity-model"}
			}
			res, err := crosstable.SearchEnvironment(ctx, index, sources, user(alice), req, opts)
			var bad crosstable.Invalid
			if s.Postgres == nil {
				if !errors.As(err, &bad) {
					t.Errorf("parity %q: err=%v, want Invalid", s.Name, err)
				}
				continue
			}
			if err != nil {
				t.Fatalf("parity %q: %v", s.Name, err)
			}
			gotTitles := make([]string, 0, len(res.Items))
			for _, hit := range res.Items {
				gotTitles = append(gotTitles, hit.Title)
			}
			if !slices.Equal(gotTitles, s.Postgres.Titles) || res.Total != s.Postgres.Total {
				t.Errorf("parity %q: got titles=%q total=%d, want titles=%q total=%d",
					s.Name, gotTitles, res.Total, s.Postgres.Titles, s.Postgres.Total)
			}
		}
	})
}
