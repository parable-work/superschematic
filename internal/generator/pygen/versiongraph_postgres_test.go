package pygen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/loader"
)

// TestVersionGraphFacadeOnPostgres generates fixture-version-graph-db's
// Python types package, whose versiongraph_recipe.py is the Recipe graph's
// typed facade over the version graph's Python engine, and runs five pytest
// tests that import it against the Postgres
// SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL names, in the Python
// package's uv environment (runtime/versiongraph/python), which holds the
// engine, psycopg and pydantic. Each test creates a database of its own
// there and drops it after: the graph's sweep lock is an advisory lock,
// which Postgres keys to the database, and go test runs rustgen's, tsgen's
// and ormgen's facade tests, which sweep the same graph, beside this one.
// The variable's role must be able to create databases. The first saves a
// Tasting, whose columns hold a value of every class a descriptor names,
// commits it and reads it back from the save and from the commit: each
// field comes back as the typed value of its canonical form. The second
// arranges a kind ordered by a string key. The third merges, resolves a
// conflict, diffs, releases and rolls back, rebases and sweeps through the
// facade. The fourth branches a change set at an older commit and reads an
// entity's history with each entry's row. The fifth holds a merge's
// conflicts and resolutions to the models' field names: a field whose
// column has another name (Part.parentKey, the column parent_key), the
// group rating of a Tasting's score and verdict, and a Note, which is one
// unit.
func TestVersionGraphFacadeOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated facade in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL to run the Python version graph facade against Postgres")
	}
	uv, err := exec.LookPath("uv")
	if err != nil {
		t.Skip("uv not available; skipping the generated Python facade")
	}
	const service = "fixture-version-graph-db"
	schema, err := loader.LoadService(filepath.Join(fixturesDir, service))
	if err != nil {
		t.Fatalf("load %s: %v", service, err)
	}
	// The package is generated as a DB service that names an import
	// permission generates it (#1043), and once more, under another name,
	// as one that names none.
	clock := codegen.FixedClock(time.Unix(0, 0).UTC())
	output, err := Generate(schema, Options{SchemaName: service, ImportPermission: "recipes.import", Clock: clock})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	plain, err := Generate(schema, Options{SchemaName: "fixture-version-graph-plain-db", Clock: clock})
	if err != nil {
		t.Fatalf("generate with no import permission: %v", err)
	}
	root := t.TempDir()
	outDir := filepath.Join(root, output.PythonModuleName)
	plainDir := filepath.Join(root, plain.PythonModuleName)
	paths := testpaths.Local(t)
	for dir, out := range map[string]*ModuleOutput{outDir: output, plainDir: plain} {
		if err := SetVersionGraphPath(out, paths, dir); err != nil {
			t.Fatal(err)
		}
		if err := WriteTypes(out, dir); err != nil {
			t.Fatalf("write types: %v", err)
		}
	}
	ddl := filepath.Join(root, "create.sql")
	pgtest.WriteCreateSQL(t, filepath.Join(testpaths.RepoRoot(t), "runtime", "versiongraph", "testdata", "fixture", "create.sql"), ddl)
	test := filepath.Join(root, "test_graph_facade.py")
	source := strings.NewReplacer("MODULE", output.PythonModuleName, "PLAIN", plain.PythonModuleName).Replace(versionGraphFacadeTest)
	if err := os.WriteFile(test, []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(uv, "run", "--project", paths.VersionGraphPython, "python", "-m", "pytest", "-v", "-p", "no:cacheprovider", test)
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"PYTHONPATH="+outDir+string(os.PathListSeparator)+plainDir,
		"FACADE_DDL="+ddl,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the generated facade's tests: %v\n%s", err, out)
	}
	names := []string{
		"test_facade_keeps_every_class",
		"test_facade_arranges_a_kind_ordered_by_a_string_key",
		"test_facade_merges_releases_rebases_and_sweeps",
		"test_facade_branches_at_a_base_and_lists_an_entitys_rows",
		"test_facade_names_a_conflicts_unit_by_field",
		"test_facade_writes_at_the_time_a_caller_holding_the_import_permission_names",
		"test_a_facade_generated_with_no_import_permission_takes_no_time",
	}
	for _, name := range names {
		if !strings.Contains(string(out), name+" PASSED") {
			t.Fatalf("the generated package did not pass %s:\n%s", name, out)
		}
	}
	t.Logf("the generated package passed its %d facade tests against Postgres", len(names))
}

// versionGraphFacadeTest is the pytest file that imports the generated
// package; MODULE is its module name, and PLAIN the module name of the
// package generated with no import permission.
const versionGraphFacadeTest = `import json
import os
import time
from datetime import datetime, timedelta, timezone

import psycopg
import pytest
from psycopg.conninfo import make_conninfo

from MODULE.types import Note, Part, Step, Tasting
from MODULE.versiongraph_recipe import RECIPE_GRAPH_IMPORT_PERMISSION, RecipeEdits, RecipeGraph
from PLAIN import versiongraph_recipe as plain_recipe
from PLAIN.types import Step as PlainStep
from superschematic_versiongraph.facade import (
    CommitOptions,
    ImportForbiddenError,
    InvalidTimeError,
    NoParentError,
    NotTaggedError,
    Resolution,
    SweepOptions,
    TypedKindEdits,
    error_code,
    psycopg_client,
)

DSN = os.environ["SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL"]
COOK = "5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90"
JANITOR = "3c9a7e21-6b4d-4f8a-9e2c-5d1b7a3f6e08"
BREAD = "00000000-0000-4000-8000-00000000b0b0"
ROLLS = "00000000-0000-4000-8000-00000000c0c0"


@pytest.fixture
def graph():
    """A database of its own holding the fixture's DDL and a Bread recipe,
    the Recipe graph over a connection to it, and a connection for SQL.

    The graph's sweep lock is an advisory lock, which Postgres keys to the
    database, not to a schema; go test runs the other languages' facade
    tests beside this one, and in a database they shared, their sweeps
    would make this one's skip."""
    database = f"vg_py_facade_{os.getpid()}_{time.time_ns()}"
    with psycopg.connect(DSN, autocommit=True) as admin:
        admin.execute(f"CREATE DATABASE {database}")
    dsn = make_conninfo(DSN, dbname=database)
    sql = psycopg.connect(dsn, autocommit=True)
    engine_connection = psycopg.connect(dsn, autocommit=True)
    try:
        with open(os.environ["FACADE_DDL"], encoding="utf-8") as ddl:
            sql.execute(ddl.read())
        sql.execute("INSERT INTO recipe (id, title, created_by) VALUES (%s::uuid, 'Bread', %s::uuid)", [BREAD, COOK])
        yield RecipeGraph(psycopg_client(engine_connection), actor=COOK), sql
    finally:
        sql.close()
        engine_connection.close()
        with psycopg.connect(DSN, autocommit=True) as admin:
            admin.execute(f"DROP DATABASE IF EXISTS {database} WITH (FORCE)")


def base62(hyphenated):
    n = int(hyphenated.replace("-", ""), 16)
    alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
    out = ""
    while n:
        n, digit = divmod(n, 62)
        out = alphabet[digit] + out
    return out or "0"


def fields(model):
    return model.model_dump(mode="json", by_alias=True)


def test_facade_keeps_every_class(graph):
    g, _ = graph
    main = g.create_primary(BREAD, "main")
    draft = g.branch(main.id, "tastings")
    taster = base62("0e7d4b1a-3c2f-4a6e-8b9d-1f2e3d4c5b6a")
    tasting = Tasting.model_validate_json(json.dumps({
        "taster": taster,
        "salty": True,
        "score": 4.5,
        "servings": 9007199254740991,
        "tastedOn": "2026-09-01",
        "tastedAt": "2026-09-01T12:30:00.25+02:00",
        "servedAt": "18:30",
        "rested": "1.5ms",
        "verdict": "tweak",
        "remarks": {"crumb": "open", "crust": [1, 2.5]},
        "tags": ["sour", "a \"quoted\" tag"],
        "helpers": [COOK],
        "bites": [[1, 2], [3]],
    }))
    # Each field comes back as the typed value of its canonical form: an
    # instant in UTC, a time of day as HH:MM:SS, a duration in the scalar
    # core's form, a UUID in base62; the rest as it was.
    want = fields(tasting)
    want.update({
        "tastedAt": "2026-09-01T10:30:00.250000+00:00",
        "servedAt": "18:30:00",
        "rested": "1500us",
        "helpers": [base62(COOK)],
        "_version": 1,
    })
    saved = g.save(draft.id, draft.version, RecipeEdits(tasting=TypedKindEdits(upsert=[tasting])))
    committed = g.commit(draft.id, saved.ref.version)
    assert committed.commit is not None
    tree = g.materialize(committed.commit.id)
    assert tree.content_hash == committed.commit.content_hash
    assert tree.findings == []
    for what, got in (("saved", saved.saved.tasting), ("materialized", tree.tasting)):
        assert len(got) == 1, (what, got)
        have = fields(got[0])
        for field in ("taster", "salty", "score", "servings", "tastedOn", "tastedAt", "servedAt", "rested",
                      "verdict", "remarks", "tags", "helpers", "bites", "deletedOnRef", "_version"):
            assert have[field] == want[field], (what, field, have[field], want[field])
        assert isinstance(have["entityKey"], str) and have["entityKey"], (what, have)
        assert isinstance(have["id"], str) and have["id"], (what, have)
        assert have["recipe"] is None and have["ref"] is None, (what, have)


PLACEHOLDER = "2026-01-01T00:00:00Z"


def step(position, instruction, entity_key=None):
    value = {
        "position": position,
        "instruction": instruction,
        "timings": {},
        "createdAt": PLACEHOLDER,
        "createdBy": COOK,
        "updatedAt": PLACEHOLDER,
        "updatedBy": COOK,
    }
    if entity_key is not None:
        value["entityKey"] = entity_key
    return Step.model_validate_json(json.dumps(value))


def steps(*values):
    return RecipeEdits(step=TypedKindEdits(upsert=list(values)))


def version(g, ref):
    return g.engine.storage.transact(lambda tx: tx.read_ref(ref)).version


def land(g, main, name, edits, options=CommitOptions()):
    """Saves edits on a new change set of main, commits it and merges it into
    main, returning the merge."""
    draft = g.branch(main, name)
    saved = g.save(draft.id, draft.version, edits)
    g.commit(draft.id, saved.ref.version)
    return g.merge(draft.id, main, version(g, main), options=options)


def test_facade_arranges_a_kind_ordered_by_a_string_key(graph):
    """A kind ordered by a string key (D137): parts saved under the keys
    order_keys makes, and one moved with arrange, which writes that row
    alone."""
    g, sql = graph
    main = g.create_primary(BREAD, "main")
    draft = g.branch(main.id, "parts")
    keys = g.order_keys(None, None, 3)
    assert keys == ["F", "V", "k"]
    assert g.order_keys("V", "W", 1) == ["VV"]
    with pytest.raises(Exception) as none:
        g.order_keys("V", "V", 1)
    assert error_code(none.value) == "no_order_key"

    def part(heading, rank):
        return Part.model_validate_json(json.dumps({"heading": heading, "rank": rank}))

    saved = g.save(
        draft.id,
        draft.version,
        RecipeEdits(part=TypedKindEdits(upsert=[part("Mix", keys[0]), part("Knead", keys[1]), part("Bake", keys[2])])),
    )
    mix, knead, bake = (p.entity_key for p in saved.saved.part)
    arranged = g.arrange(draft.id, saved.ref.version, "part", None, [bake, mix, knead])
    assert [(p.heading, p.rank) for p in arranged.saved.part] == [("Bake", "7")]
    assert arranged.ref.version == saved.ref.version + 1
    assert [p.heading for p in g.compose(draft.id).part] == ["Bake", "Mix", "Knead"]
    with pytest.raises(Exception) as lacking:
        g.arrange(draft.id, arranged.ref.version, "part", None, [bake, mix])
    assert error_code(lacking.value) == "invalid_arrangement"
    with pytest.raises(Exception) as integer:
        g.arrange(draft.id, arranged.ref.version, "step", None, [])
    assert error_code(integer.value) == "order_not_a_key"
    with pytest.raises(Exception) as primary:
        g.arrange(main.id, main.version, "part", None, [])
    assert error_code(primary.value) == "primary_merge_only"

    # Part keeps its released rows (D139): a release writes them into
    # part_released, in its transaction.
    g.commit(draft.id, arranged.ref.version, CommitOptions("parts"))
    merged = g.merge(draft.id, main.id, main.version, options=CommitOptions("parts", True))

    def released():
        return sql.execute(
            "SELECT heading, rank, sequence, commit_id::text FROM recipe_part_released WHERE recipe_id = %s::uuid ORDER BY rank",
            [BREAD],
        ).fetchall()

    assert released() == []
    g.release(BREAD, merged.commit.id, 0)
    # An entity's history is the primary line's commits that changed it
    # (D138): the merge added Bake.
    history = g.entity_history(BREAD, "part", bake)
    assert [(change.commit.id, change.operation) for change in history] == [(merged.commit.id, "ADD")]
    assert g.entity_history(BREAD, "step", bake) == []
    commit = sql.execute("SELECT commit_id::text FROM recipe_release WHERE root_id = %s::uuid", [BREAD]).fetchone()[0]
    assert released() == [("Bake", "7", 1, commit), ("Mix", "F", 1, commit), ("Knead", "V", 1, commit)]


def test_facade_merges_releases_rebases_and_sweeps(graph):
    g, sql = graph
    main = g.create_primary(BREAD, "main").id
    one = land(g, main, "one", steps(step(1, "Mix")), CommitOptions("v1", True))
    v1 = one.commit
    assert (v1.sequence, v1.message) == (1, "v1")
    mix = g.compose(main).step[0].entity_key

    # Two change sets edit one step: the second merge conflicts until a
    # resolution settles it.
    a = g.branch(main, "a")
    b = g.branch(main, "b")
    for ref, instruction in ((a, "Mix well"), (b, "Mix fast")):
        saved = g.save(ref.id, ref.version, steps(step(1, instruction, mix)))
        g.commit(ref.id, saved.ref.version)
    g.merge(a.id, main, version(g, main))
    conflicted = g.merge(b.id, main, version(g, main))
    assert len(conflicted.conflicts) == 1, conflicted
    conflict = conflicted.conflicts[0]
    assert (conflict.kind, conflict.entity_key, conflict.path) == ("step", mix, "/instruction")
    assert (json.loads(conflict.ours), json.loads(conflict.theirs)) == ("Mix well", "Mix fast")
    settled = g.merge(b.id, main, version(g, main), [Resolution("step", mix, "/instruction", take="theirs")], CommitOptions("v2", True))
    v2 = settled.commit
    changes = g.diff(v1.id, v2.id)
    assert [(c.kind, c.entity_key, c.operation) for c in changes] == [("step", mix, "UPDATE")]

    # The release pointer names a tagged commit; a rollback moves it back.
    released = g.release(BREAD, v2.id, 0)
    read = g.released(BREAD)
    assert (read.release.version, read.tree.step[0].instruction) == (1, "Mix fast")
    g.release(BREAD, v1.id, released.version)
    assert g.released(BREAD).tree.content_hash == v1.content_hash
    untagged = land(g, main, "rest", steps(step(2, "Rest")))
    with pytest.raises(NotTaggedError) as refused:
        g.release(BREAD, untagged.commit.id, 2)
    assert error_code(refused.value) == "not_tagged"

    # A rebase moves a change set onto its parent's newer head.
    c = g.branch(main, "c")
    saved = g.save(c.id, c.version, steps(step(3, "Bake")))
    land(g, main, "cool", steps(step(4, "Cool")))
    rebased = g.rebase(c.id, saved.ref.version)
    assert rebased.conflicts == [] and rebased.commit is not None, rebased
    assert [s.instruction for s in g.compose(c.id).step] == ["Mix fast", "Rest", "Bake", "Cool"]
    with pytest.raises(NoParentError):
        g.rebase(main, version(g, main))

    # A sweep writes as its actor: the rows it collects record it.
    x = g.branch(main, "dropped")
    x_saved = g.save(x.id, x.version, steps(step(9, "Garnish")))
    # The adapter writes the audit columns, whatever the typed value holds.
    garnish = x_saved.saved.step[0]
    placeholder = datetime(2026, 1, 1, tzinfo=timezone.utc)
    assert garnish.created_at != placeholder and garnish.updated_at != placeholder, garnish
    g.discard(x.id, x_saved.ref.version)
    sql.execute("UPDATE recipe_ref SET deleted_at = now() - interval '8 days' WHERE id = (SELECT id FROM recipe_ref WHERE name = 'dropped')")
    report = g.sweep(SweepOptions(JANITOR, discard_grace=timedelta(0)))
    assert (report.skipped, report.collected_refs, report.collected_rows.get("step")) == (False, 1, 1), report
    row = sql.execute(
        "SELECT operation, data->>'updated_by' FROM step_history WHERE (data->>'ref_id')::uuid = "
        "(SELECT id FROM recipe_ref WHERE name = 'dropped') ORDER BY _version DESC LIMIT 1"
    ).fetchone()
    assert row == ("DELETE", JANITOR)


def model(cls, **values):
    return cls.model_validate_json(json.dumps(values))


def parts(*values):
    return RecipeEdits(part=TypedKindEdits(upsert=list(values)))


def test_facade_branches_at_a_base_and_lists_an_entitys_rows(graph):
    """branch takes a base commit (a change set that starts at an older
    commit of its root), and an entity's history holds its row as of each
    commit, as the commit's tree holds it."""
    g, sql = graph
    main = g.create_primary(BREAD, "main").id
    first = land(g, main, "write", parts(model(Part, heading="Mix", rank="F"), model(Part, heading="Bake", rank="V"))).commit
    mix, bake = (p.entity_key for p in g.materialize(first.id).part)
    second = land(g, main, "mix well", parts(model(Part, entityKey=mix, heading="Mix well", rank="F"))).commit

    # A change set at the older commit composes to that commit's tree, and
    # its merge is three-way against it: the line's later change stays.
    old = g.branch(main, "older copy", first.id)
    assert (old.parent, old.base, old.head) == (main, first.id, None)
    assert [p.heading for p in g.compose(old.id).part] == ["Mix", "Bake"]
    saved = g.save(old.id, old.version, parts(model(Part, entityKey=bake, heading="Bake hot", rank="V")))
    g.commit(old.id, saved.ref.version)
    third = g.merge(old.id, main, version(g, main)).commit
    assert [p.heading for p in g.materialize(third.id).part] == ["Mix well", "Bake hot"]
    # Without a base, a change set starts at the head.
    assert g.branch(main, "at head").base == third.id
    with pytest.raises(Exception) as missing:
        g.branch(main, "nowhere", "00000000-0000-4000-8000-0000000000ff")
    assert error_code(missing.value) == "not_found"
    sql.execute("INSERT INTO recipe (id, title, created_by) VALUES (%s::uuid, 'Rolls', %s::uuid)", [ROLLS, COOK])
    rolls = g.create_primary(ROLLS, "main").id
    foreign = land(g, rolls, "shape", parts(model(Part, heading="Shape", rank="F"))).commit
    with pytest.raises(Exception) as other:
        g.branch(main, "another root's", foreign.id)
    assert error_code(other.value) == "root_mismatch"

    # Each entry of the history holds the part as of its commit, a Part as
    # the commit's tree holds it.
    history = g.entity_history(BREAD, "part", mix)
    assert [(change.commit.id, change.operation) for change in history] == [(second.id, "UPDATE"), (first.id, "ADD")]
    assert [(type(change.row), change.row.heading) for change in history] == [(Part, "Mix well"), (Part, "Mix")]
    for change, commit in zip(history, (second, first)):
        assert [change.row] == [p for p in g.materialize(commit.id).part if p.entity_key == mix]
    # A commit that deleted the part lists without a row.
    drop = g.branch(main, "drop")
    dropped = g.save(drop.id, drop.version, RecipeEdits(part=TypedKindEdits(delete=[mix])))
    g.commit(drop.id, dropped.ref.version)
    g.merge(drop.id, main, version(g, main))
    assert [(change.operation, change.row is None) for change in g.entity_history(BREAD, "part", mix)] == [
        ("DELETE", True),
        ("UPDATE", False),
        ("ADD", False),
    ]


def test_facade_names_a_conflicts_unit_by_field(graph):
    """A conflict names its unit by the model's field, by its JSON name, as
    an edit and a tree's row do, and a resolution keyed by that name is
    applied: a field whose column has another name (parentKey, the column
    parent_key), a group of fields (rating), and a kind that is one unit
    (Note)."""
    g, _ = graph
    main = g.create_primary(BREAD, "main").id
    tasting = {
        "taster": base62("0e7d4b1a-3c2f-4a6e-8b9d-1f2e3d4c5b6a"),
        "salty": True,
        "score": 4.5,
        "servings": 4,
        "tastedOn": "2026-09-01",
        "tastedAt": "2026-09-01T10:00:00Z",
        "servedAt": "18:30:00",
        "rested": "1h30m0s",
        "verdict": "again",
        "remarks": {},
        "tags": [],
        "helpers": [],
        "bites": [],
    }
    seed = parts(model(Part, heading="Dough", rank="F"), model(Part, heading="Crust", rank="V"), model(Part, heading="Knead", rank="k"))
    seed.note = TypedKindEdits(upsert=[model(Note, body="More salt")])
    seed.tasting = TypedKindEdits(upsert=[model(Tasting, **tasting)])
    seeded = g.materialize(land(g, main, "seed", seed).commit.id)
    dough, crust, knead = (p.entity_key for p in seeded.part)
    note_key = seeded.note[0].entity_key
    tasting_key = seeded.tasting[0].entity_key

    # Two change sets of one base, which change the same three units.
    sides = []
    for name, parent, body, rating_change in (
        ("ours", dough, "Less salt", {"score": 5.0}),
        ("theirs", crust, "No salt", {"verdict": "tweak"}),
    ):
        draft = g.branch(main, name)
        edits = parts(model(Part, entityKey=knead, parentKey=parent, heading="Knead", rank="k"))
        edits.note = TypedKindEdits(upsert=[model(Note, entityKey=note_key, body=body)])
        edits.tasting = TypedKindEdits(upsert=[model(Tasting, **dict(tasting, entityKey=tasting_key, **rating_change))])
        saved = g.save(draft.id, draft.version, edits)
        g.commit(draft.id, saved.ref.version)
        sides.append(draft.id)
    g.merge(sides[0], main, version(g, main))

    conflicted = g.merge(sides[1], main, version(g, main))
    assert conflicted.commit is None
    assert [(c.kind, c.entity_key, c.path, c.fields) for c in conflicted.conflicts] == [
        ("note", note_key, "", ["body"]),
        ("part", knead, "/parentKey", None),
        ("tasting", tasting_key, "/rating", ["score", "verdict"]),
    ]
    note, part, rating = conflicted.conflicts
    # The whole entity's rows are keyed by field as a tree's row is, with
    # no to-one relation, so the kind's model reads them: ours is the row
    # the target composes to.
    assert [Note.model_validate_json(side).body for side in (note.base, note.ours, note.theirs)] == [
        "More salt",
        "Less salt",
        "No salt",
    ]
    assert Note.model_validate_json(note.ours) == g.compose(main).note[0]
    ours = json.loads(note.ours)
    assert (ours["entityKey"], ours["replyTo"], ours["deletedOnRef"]) == (note_key, None, False)
    assert not {"entity_key", "reply_to", "deleted_on_ref", "recipe_id", "recipe", "ref_id", "ref"} & set(ours)
    # A column's value is the column's, and a group's the object of its
    # fields.
    assert [side and json.loads(side) for side in (part.base, part.ours, part.theirs)] == [None, dough, crust]
    assert [json.loads(side) for side in (rating.base, rating.ours, rating.theirs)] == [
        {"score": 4.5, "verdict": "again"},
        {"score": 5, "verdict": "again"},
        {"score": 4.5, "verdict": "tweak"},
    ]

    # A resolution names a conflict's unit, not a field inside it.
    with pytest.raises(Exception) as inside:
        g.merge(sides[1], main, version(g, main), [Resolution("tasting", tasting_key, "/score", take="ours")])
    assert error_code(inside.value) == "unmatched_resolution"
    # Each resolution is keyed as its conflict was reported; the column's
    # name is read too, as the engine's conflicts name it.
    partial = g.merge(sides[1], main, version(g, main), [Resolution("part", knead, "/parent_key", take="ours")])
    assert [c.path for c in partial.conflicts] == ["", "/rating"]
    merged = g.merge(
        sides[1],
        main,
        version(g, main),
        [
            Resolution("note", note_key, note.path, take="theirs"),
            Resolution("part", knead, part.path, take="theirs"),
            Resolution("tasting", tasting_key, rating.path, value=json.dumps({"score": 5, "verdict": "tweak"})),
        ],
    )
    assert merged.conflicts == [] and merged.commit is not None
    tree = g.materialize(merged.commit.id)
    assert [n.body for n in tree.note] == ["No salt"]
    assert [p.parent_key for p in tree.part if p.entity_key == knead] == [crust]
    assert [(t.score, t.verdict) for t in tree.tasting] == [(5, "tweak")]

def test_facade_writes_at_the_time_a_caller_holding_the_import_permission_names(graph):
    """A save, a commit and a merge name the time they are written at only
    for a caller holding the graph's import permission (#1043), the DB
    service's outputs.sql.importPermission, which the facade was generated
    with. A write that names a time without it writes nothing."""
    g, sql = graph
    assert RECIPE_GRAPH_IMPORT_PERMISSION == "recipes.import"
    main = g.create_primary(BREAD, "main")
    draft = g.branch(main.id, "imported")
    edits = steps(step(1, "Mix"))
    # The time is kept to the microsecond, in UTC.
    at = "2019-03-04T07:06:07.123456+02:00"
    written = datetime(2019, 3, 4, 5, 6, 7, 123456, tzinfo=timezone.utc)

    for permissions in ((), ["recipes.importx"], ["recipesx"], ["recipe"], ["recipes.import.steps"], [""]):
        with pytest.raises(ImportForbiddenError) as refused:
            g.save(draft.id, draft.version, edits, at=at, permissions=permissions)
        assert error_code(refused.value) == "import_forbidden", permissions
    assert g.compose(draft.id).step == []

    saved = g.save(draft.id, draft.version, edits, at=at, permissions=["recipes.import"])
    assert sql.execute("SELECT created_at, updated_at FROM step").fetchall() == [(written, written)]

    with pytest.raises(ImportForbiddenError):
        g.commit(draft.id, saved.ref.version, CommitOptions(message="imported", at=at))
    # A time with no offset, and one after the clock, are no times to write at.
    for bad in ("2019-03-04T05:06:07", (datetime.now(timezone.utc) + timedelta(hours=1)).isoformat()):
        with pytest.raises(InvalidTimeError):
            g.commit(draft.id, saved.ref.version, CommitOptions(at=bad, permissions=["recipes"]))
    # A permission that covers the import permission grants.
    committed = g.commit(draft.id, saved.ref.version, CommitOptions(message="imported", at=at, permissions=["recipes"]))
    assert committed.commit.created_at == "2019-03-04T05:06:07.123456Z"
    assert sql.execute("SELECT created_at FROM recipe_commit").fetchall() == [(written,)]

    # A merge is not written before its source's head.
    with pytest.raises(ImportForbiddenError):
        g.merge(draft.id, main.id, main.version, (), CommitOptions(at="2019-03-05T00:00:00Z"))
    with pytest.raises(InvalidTimeError):
        g.merge(draft.id, main.id, main.version, (), CommitOptions(at="2019-03-01T00:00:00Z", permissions=["recipes.import"]))
    merged = g.merge(draft.id, main.id, main.version, (), CommitOptions(message="imported", tag=True, at="2019-03-05T00:00:00Z", permissions=["recipes.import"]))
    assert merged.commit is not None and merged.commit.sequence == 1
    assert sql.execute("SELECT count(*) FROM recipe_commit WHERE created_at = '2019-03-05T00:00:00Z'::timestamptz").fetchone() == (1,)

    # A write that names no time is at the database's clock, as before.
    later = g.branch(main.id, "later")
    now = g.save(later.id, later.version, steps(step(2, "Rest")))
    clock = g.commit(later.id, now.ref.version)
    assert sql.execute("SELECT count(*) FROM recipe_commit WHERE id = %s::uuid AND created_at > now() - interval '10 minutes'", [hyphenated(clock.commit.id)]).fetchone() == (1,)


def test_a_facade_generated_with_no_import_permission_takes_no_time(graph):
    """A database that names no import permission generates a facade with
    none (PLAIN is the same schema's package, generated so): no write takes
    a time, whatever permissions it passes."""
    _, sql = graph
    assert not hasattr(plain_recipe, "RECIPE_GRAPH_IMPORT_PERMISSION")
    g = plain_recipe.RecipeGraph(psycopg_client(sql), actor=COOK)
    main = g.create_primary(BREAD, "main")
    draft = g.branch(main.id, "imported")
    mix = PlainStep.model_validate_json(step(1, "Mix").model_dump_json(by_alias=True, exclude_none=True))
    edits = plain_recipe.RecipeEdits(step=TypedKindEdits(upsert=[mix]))
    at = "2019-03-04T05:06:07Z"
    for permissions in (["recipes.import"], ["recipes"], ()):
        with pytest.raises(ImportForbiddenError):
            g.save(draft.id, draft.version, edits, at=at, permissions=permissions)
    assert g.compose(draft.id).step == []
    saved = g.save(draft.id, draft.version, edits)
    with pytest.raises(ImportForbiddenError):
        g.commit(draft.id, saved.ref.version, CommitOptions(at=at, permissions=["recipes.import"]))
    assert g.commit(draft.id, saved.ref.version).commit is not None
    with pytest.raises(ImportForbiddenError):
        g.merge(draft.id, main.id, main.version, (), CommitOptions(at=at, permissions=["recipes.import"]))


def hyphenated(key):
    alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
    n = 0
    for c in key:
        n = n * 62 + alphabet.index(c)
    text = format(n, "032x")
    return "-".join((text[:8], text[8:12], text[12:16], text[16:20], text[20:]))
`
