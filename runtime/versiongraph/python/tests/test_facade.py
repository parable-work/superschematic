"""The facade's conversions a generated facade over the fixture does not
reach: fixture-version-graph-db's only to-one relations are the root and the
ref, which the engine writes, so no generated upsert writes a relation. This
facade's graph is built here over the fixture's descriptor, with the
ingredient's step_key as a writable to-one relation to the step, keyed by
the step's entity key, and plain mappings as its typed values. It also holds
the facade's arrange, order_keys and entity_history to the engine's, over the
fixture's part, the kind ordered by a string key, with each history entry's
row; a branch at an older commit; and a merge's conflicts and resolutions,
which name each unit by field: a field whose column has another name, the
fixture's group of a tasting's score and verdict, and a note, which is one
unit; the graph's epoch steps; and its import permission, with the time and
the permissions a write passes."""

import json
from dataclasses import dataclass, field, replace
from datetime import datetime, timedelta, timezone
from typing import Any, Callable, Dict, List

import pytest
from support import DESCRIPTOR, Scratch, hyphenated, requires_database

from superschematic_versiongraph import VersionGraphError
from superschematic_versiongraph.contract import Finding
from superschematic_versiongraph.exactjson import JsonNumber, loads
from superschematic_versiongraph.facade import (
    Column,
    CommitOptions,
    Conflict,
    FacadeGraph,
    FacadeKind,
    ImportForbiddenError,
    InvalidTimeError,
    NoActorError,
    Resolution,
    TypedConflict,
    TypedKindEdits,
    VersionGraphFacade,
    error_code,
    order_keys,
    psycopg_client,
)


@dataclass
class Tree:
    step: List[Dict[str, Any]] = field(default_factory=list)
    ingredient: List[Dict[str, Any]] = field(default_factory=list)
    part: List[Dict[str, Any]] = field(default_factory=list)
    note: List[Dict[str, Any]] = field(default_factory=list)
    tasting: List[Dict[str, Any]] = field(default_factory=list)
    content_hash: str = ""
    findings: List[Finding] = field(default_factory=list)


@dataclass
class Edits:
    step: TypedKindEdits[Dict[str, Any]] = field(default_factory=TypedKindEdits)
    ingredient: TypedKindEdits[Dict[str, Any]] = field(default_factory=TypedKindEdits)
    part: TypedKindEdits[Dict[str, Any]] = field(default_factory=TypedKindEdits)
    note: TypedKindEdits[Dict[str, Any]] = field(default_factory=TypedKindEdits)
    tasting: TypedKindEdits[Dict[str, Any]] = field(default_factory=TypedKindEdits)


GRAPH = FacadeGraph(
    descriptor=DESCRIPTOR,
    schema_epoch=1,
    snapshot_every=3,
    history_actor_setting="superschematic.history_actor_id",
    kinds=(
        FacadeKind(
            "step",
            "step",
            (
                Column("position", "position", write=True),
                Column("instruction", "instruction", write=True),
                Column("timings", "timings", write=True),
                Column("entity_key", "entityKey", write=True),
                Column("_version", "_version"),
            ),
            json.loads,
        ),
        FacadeKind(
            "ingredient",
            "ingredient",
            (
                Column("step_key", "step", relation_key="entityKey", write=True),
                Column("quantity", "quantity", write=True),
                Column("substitutes", "substitutes", write=True),
                Column("entity_key", "entityKey", write=True),
            ),
            json.loads,
        ),
        FacadeKind(
            "part",
            "part",
            (
                Column("parent_key", "parentKey", write=True),
                Column("rank", "rank", write=True),
                Column("heading", "heading", write=True),
                Column("entity_key", "entityKey", write=True),
            ),
            json.loads,
        ),
        FacadeKind(
            "note",
            "note",
            (
                Column("recipe_id", "recipe", relation_key="id"),
                Column("reply_to", "replyTo", write=True),
                Column("body", "body", write=True),
                Column("entity_key", "entityKey", write=True),
            ),
            json.loads,
        ),
        FacadeKind(
            "tasting",
            "tasting",
            (
                Column("taster", "taster", write=True),
                Column("salty", "salty", write=True),
                Column("score", "score", write=True),
                Column("servings", "servings", write=True),
                Column("tasted_on", "tastedOn", write=True),
                Column("tasted_at", "tastedAt", write=True),
                Column("served_at", "servedAt", write=True),
                Column("rested", "rested", write=True),
                Column("verdict", "verdict", write=True),
                Column("remarks", "remarks", write=True),
                Column("tags", "tags", write=True),
                Column("helpers", "helpers", write=True),
                Column("bites", "bites", write=True),
                Column("entity_key", "entityKey", write=True),
            ),
            json.loads,
        ),
    ),
    tree=Tree,
)

ACTOR = "5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90"
ROOT = "00000000-0000-4000-8000-000000000001"
OTHER_ROOT = "00000000-0000-4000-8000-000000000002"


class Unreachable:
    def transact(self, fn: Any) -> Any:
        raise AssertionError("the facade reached its client")


def test_a_write_without_an_actor_is_refused_before_the_client() -> None:
    graph: VersionGraphFacade[Tree, Edits] = VersionGraphFacade(GRAPH, Unreachable())
    with pytest.raises(NoActorError):
        graph.create_primary(ROOT, "main")
    with pytest.raises(TypeError, match="a model or a mapping"):
        graph.with_actor(ACTOR).save(ROOT, 1, Edits(step=TypedKindEdits(upsert=["Mix"])))  # type: ignore[list-item]
    with pytest.raises(NoActorError):
        graph.arrange(ROOT, 1, "part", None, [])
    with pytest.raises(ValueError, match="unknown kind"):
        graph.with_actor(ACTOR).arrange(ROOT, 1, "stew", None, [])
    # A read takes no actor, and an unknown kind is refused before the
    # client too.
    with pytest.raises(ValueError, match="unknown kind"):
        graph.entity_history(ROOT, "stew", ROOT)


def test_the_facade_gives_its_engine_the_graphs_import_permission_before_the_client() -> None:
    # A generated facade's graph names its import permission (#1043), which
    # the facade gives its engine, and a save, a commit and a merge pass
    # their time and the permissions their caller holds through: each time
    # is refused before the client is reached.
    assert GRAPH.import_permission == ""
    at = "2001-02-03T04:05:06Z"
    held = ["recipes"]
    edits = Edits(step=TypedKindEdits(upsert=[{"position": 1, "instruction": "Mix", "timings": {}}]))
    # A graph with no import permission takes no time, whatever its caller
    # holds.
    plain: VersionGraphFacade[Tree, Edits] = VersionGraphFacade(GRAPH, Unreachable(), actor=ACTOR)
    with pytest.raises(ImportForbiddenError, match="this graph has none"):
        plain.save(ROOT, 1, edits, at=at, permissions=held)
    with pytest.raises(ImportForbiddenError):
        plain.commit(ROOT, 1, CommitOptions(at=at, permissions=held))
    with pytest.raises(ImportForbiddenError):
        plain.merge(ROOT, OTHER_ROOT, 1, [], CommitOptions(at=at, permissions=held))
    # One with it holds a time to the permissions passed with it. The walk
    # ceiling makes the facade's engine a copy, which keeps the permission,
    # and so does a copy of the facade.
    imports = replace(GRAPH, import_permission="recipes.import")
    graph: VersionGraphFacade[Tree, Edits] = VersionGraphFacade(imports, Unreachable(), actor=ACTOR, walk_ceiling=100)
    for g in (graph, graph.with_walk_ceiling(7), graph.with_actor(ACTOR)):
        with pytest.raises(ImportForbiddenError, match="needs the import permission: recipes.import"):
            g.save(ROOT, 1, edits, at=at)
        with pytest.raises(ImportForbiddenError):
            g.save(ROOT, 1, edits, at=at, permissions=["recipesx"])
        with pytest.raises(InvalidTimeError):
            g.save(ROOT, 1, edits, at="tomorrow", permissions=held)
        with pytest.raises(InvalidTimeError):
            g.commit(ROOT, 1, CommitOptions(at="2999-01-01T00:00:00Z", permissions=held))
        with pytest.raises(InvalidTimeError):
            g.merge(ROOT, OTHER_ROOT, 1, [], CommitOptions(at="2001-02-03", permissions=("recipes.import",)))
    # A write with no actor is refused as one first.
    with pytest.raises(NoActorError):
        graph.with_actor("").save(ROOT, 1, edits, at=at)
    assert error_code(ImportForbiddenError()) == "import_forbidden"
    assert error_code(InvalidTimeError()) == "invalid_time"


def test_the_facade_gives_its_engine_the_graphs_epoch_steps() -> None:
    # A generated facade's graph carries its schema's epoch steps (#1254):
    # the facade builds its engine with them, which the core checks there.
    assert GRAPH.epochs == ""
    step = [{"epoch": 1, "kinds": {"part": [{"rename": {"from": "title", "to": "heading"}}]}}]
    VersionGraphFacade(replace(GRAPH, epochs=json.dumps(step)), Unreachable())
    step[0]["kinds"] = {"part": [{"drop": {"column": "entity_key"}}]}
    with pytest.raises(VersionGraphError) as refused:
        VersionGraphFacade(replace(GRAPH, epochs=json.dumps(step)), Unreachable())
    assert refused.value.code == "invalid_transform"


def test_the_facades_order_keys_are_the_cores() -> None:
    # The keys need no client and no actor: the class makes them, and so
    # does a graph.
    assert VersionGraphFacade.order_keys(None, None, 3) == ["F", "V", "k"]
    graph: VersionGraphFacade[Tree, Edits] = VersionGraphFacade(GRAPH, Unreachable())
    assert graph.order_keys("V", "W", 1) == ["VV"]
    assert graph.order_keys("z", None, 2) == order_keys("z", None, 2)
    with pytest.raises(VersionGraphError) as refused:
        graph.order_keys("W", "V", 1)
    assert error_code(refused.value) == "no_order_key"


def test_a_conflict_is_named_by_field_and_a_resolution_read_by_field_or_column() -> None:
    # The conversions need no client. The ingredient's step_key is the field
    # step, a to-one relation keyed by entityKey.
    graph: VersionGraphFacade[Tree, Edits] = VersionGraphFacade(GRAPH, Unreachable())
    conflict = graph._conflict
    resolution = graph._resolution

    # A column's unit is named by its field, and its values are the
    # column's; a unit under a column keeps the rest of its path.
    assert conflict(Conflict("ingredient", "K", "/step_key", '"A"', '"B"', None, '"Ann"', '"Bo"')) == TypedConflict(
        "ingredient", "K", "/step", '"A"', '"B"', None, None, '"Ann"', '"Bo"'
    )
    assert conflict(Conflict("step", "K", "/timings/a~1b~0c", ours="1.50")).path == "/timings/a~1b~0c"
    assert conflict(Conflict("part", "K", "/parent_key")).path == "/parentKey"
    # A group's value is keyed by field, a to-one relation as the object
    # that holds its key, and a number keeps its digits; fields are its
    # columns' fields.
    group = conflict(
        Conflict(
            "ingredient",
            "K",
            "/use",
            base='{"quantity":1.50,"step_key":"A"}',
            ours='{"quantity":12345678901234567890.25,"step_key":null}',
            columns=["quantity", "step_key"],
        )
    )
    assert (group.path, group.fields, group.theirs) == ("/use", ["quantity", "step"], None)
    assert group.base == '{"quantity":1.50,"step":{"entityKey":"A"}}'
    assert group.ours == '{"quantity":12345678901234567890.25,"step":null}'
    # A whole entity's row is keyed by field as a tree's row is: its to-one
    # relations are left out, and a column the kind does not name is kept.
    whole = conflict(
        Conflict(
            "ingredient",
            "K",
            "",
            ours='{"_version":2,"entity_key":"K","quantity":"500 g","step_key":"A"}',
            columns=["quantity", "step_key"],
        )
    )
    assert (whole.path, whole.fields) == ("", ["quantity", "step"])
    assert whole.ours == '{"_version":2,"entityKey":"K","quantity":"500 g"}'
    # A conflict of a kind the graph does not name is returned as it is.
    assert conflict(Conflict("stew", "K", "/step_key", columns=["a"])) == TypedConflict("stew", "K", "/step_key", fields=["a"])

    # A resolution's path is read by field, and by column; a unit under a
    # column keeps the rest of its path, and the whole entity is "".
    by_field = Resolution("ingredient", "K", "/step", take="ours")
    by_column = Resolution("ingredient", "K", "/step_key", take="ours")
    assert resolution(by_field) == by_column and resolution(by_column) == by_column
    assert resolution(Resolution("part", "K", "/parentKey/a~1b", value="1.50")) == Resolution(
        "part", "K", "/parent_key/a~1b", value="1.50"
    )
    assert resolution(Resolution("ingredient", "K", "", take="theirs")) == Resolution("ingredient", "K", "", take="theirs")
    # A group's value is keyed by column: each member by its field, or by
    # its column already.
    assert resolution(
        Resolution("ingredient", "K", "/use", value='{"quantity":1.50,"step":{"entityKey":"A"}}')
    ) == Resolution("ingredient", "K", "/use", value='{"quantity":1.50,"step_key":"A"}')
    assert resolution(Resolution("ingredient", "K", "/use", value='{"quantity":1.50,"step_key":"A"}')).value == (
        '{"quantity":1.50,"step_key":"A"}'
    )
    assert resolution(Resolution("ingredient", "K", "/use", value='{"step":null}')).value == '{"step_key":null}'
    assert resolution(Resolution("ingredient", "K", "/use", take="base")) == Resolution("ingredient", "K", "/use", take="base")
    assert resolution(Resolution("stew", "K", "/step", take="ours")) == Resolution("stew", "K", "/step", take="ours")

    # A path's first token is escaped as a JSON Pointer's is.
    odd = FacadeGraph(
        descriptor=DESCRIPTOR,
        schema_epoch=1,
        snapshot_every=3,
        history_actor_setting="superschematic.history_actor_id",
        kinds=(FacadeKind("step", "step", (Column("a/b", "c~d"),), json.loads),),
        tree=Tree,
    )
    escaped: VersionGraphFacade[Tree, Edits] = VersionGraphFacade(odd, Unreachable())
    assert escaped._conflict(Conflict("step", "K", "/a~1b/x~0y")).path == "/c~0d/x~0y"
    assert escaped._resolution(Resolution("step", "K", "/c~0d/x~0y", take="ours")).path == "/a~1b/x~0y"


@requires_database
def test_the_facade_writes_a_to_one_relation_as_its_targets_key(scratch_schema: Callable[[str], Scratch]) -> None:
    # An upsert writes a to-one relation as its target's key, and a read
    # leaves the relation out, since the row does not hold its target.
    scratch = scratch_schema("vg_facade_py")
    connection = scratch.connect()
    connection.execute("INSERT INTO recipe (id, title, created_by) VALUES (%s::uuid, 'Bread', %s::uuid)", [ROOT, ACTOR])
    graph: VersionGraphFacade[Tree, Edits] = VersionGraphFacade(GRAPH, psycopg_client(connection), actor=ACTOR)
    main = graph.create_primary(ROOT, "main")
    draft = graph.branch(main.id, "flour")
    with_step = graph.save(draft.id, draft.version, Edits(step=TypedKindEdits(upsert=[{"position": 1, "instruction": "Mix", "timings": {}}])))
    step_key = with_step.saved.step[0]["entityKey"]
    saved = graph.save(
        draft.id,
        with_step.ref.version,
        {"ingredient": TypedKindEdits(upsert=[{"step": {"entityKey": step_key}, "quantity": "500 g", "substitutes": []}])},  # type: ignore[arg-type]
    )
    assert [("step" in i, i["quantity"]) for i in saved.saved.ingredient] == [(False, "500 g")]

    stored = connection.execute("SELECT step_key::text FROM ingredient").fetchall()
    steps = connection.execute("SELECT entity_key::text FROM step").fetchall()
    assert stored == steps

    tree = graph.compose(draft.id)
    assert tree.findings == []
    assert [(i["quantity"], i["substitutes"]) for i in tree.ingredient] == [("500 g", [])]
    assert [(s["instruction"], s["_version"]) for s in tree.step] == [("Mix", 1)]


@requires_database
def test_the_facade_arranges_a_parents_children(scratch_schema: Callable[[str], Scratch]) -> None:
    # Parts saved with the keys order_keys makes read in that order. Arrange
    # writes the one part that moved, and returns it typed, as save does.
    scratch = scratch_schema("vg_facade_py")
    connection = scratch.connect()
    connection.execute("INSERT INTO recipe (id, title, created_by) VALUES (%s::uuid, 'Bread', %s::uuid)", [ROOT, ACTOR])
    graph: VersionGraphFacade[Tree, Edits] = VersionGraphFacade(GRAPH, psycopg_client(connection), actor=ACTOR)
    main = graph.create_primary(ROOT, "main")
    draft = graph.branch(main.id, "write")
    ranks = graph.order_keys(None, None, 3)
    written = graph.save(
        draft.id,
        draft.version,
        Edits(part=TypedKindEdits(upsert=[{"rank": r, "heading": h} for r, h in zip(ranks, ["Mix", "Knead", "Rest"])])),
    )
    mix, knead, rest = [p["entityKey"] for p in written.saved.part]

    arranged = graph.arrange(draft.id, written.ref.version, "part", None, [rest, mix, knead])
    assert arranged.ref.version == written.ref.version + 1
    assert arranged.saved.part == [dict(written.saved.part[2], rank="7")]
    assert (arranged.saved.step, arranged.saved.content_hash) == ([], "")
    assert [(p["heading"], p["rank"]) for p in graph.compose(draft.id).part] == [("Rest", "7"), ("Mix", "F"), ("Knead", "V")]

    # A parent's children are arranged apart from the rows with no parent,
    # and the parent and the keys read hyphenated as they read canonical.
    nested = graph.save(
        draft.id,
        arranged.ref.version,
        Edits(
            part=TypedKindEdits(
                upsert=[{"parentKey": mix, "rank": r, "heading": h} for r, h in zip(ranks, ["Weigh", "Stir", "Scrape"])]
            )
        ),
    )
    weigh, stir, scrape = [p["entityKey"] for p in nested.saved.part]
    moved = graph.arrange(draft.id, nested.ref.version, "part", hyphenated(mix), [hyphenated(stir), weigh, scrape])
    assert [(p["heading"], p["rank"], p["parentKey"]) for p in moved.saved.part] == [("Stir", "7", mix)]

    # Arranged as it stands, nothing is written and the ref's version moves.
    still = graph.arrange(draft.id, moved.ref.version, "part", mix, [stir, weigh, scrape])
    assert (still.saved.part, still.ref.version) == ([], moved.ref.version + 1)
    stored = connection.execute(
        'SELECT heading, rank FROM recipe_part ORDER BY parent_key NULLS FIRST, rank COLLATE "C"'
    ).fetchall()
    assert stored == [("Rest", "7"), ("Mix", "F"), ("Knead", "V"), ("Stir", "7"), ("Weigh", "F"), ("Scrape", "k")]

    # The core's refusal keeps its code, and writes nothing.
    for kind, parent, keys, code in [
        ("part", mix, [stir, weigh], "invalid_arrangement"),
        ("part", None, [rest, mix, knead, stir], "invalid_arrangement"),
        ("step", None, [], "order_not_a_key"),
    ]:
        with pytest.raises(VersionGraphError) as refused:
            graph.arrange(draft.id, still.ref.version, kind, parent, keys)
        assert error_code(refused.value) == code
    assert graph.compose(draft.id).findings == []
    assert connection.execute("SELECT _version FROM recipe_ref WHERE name = 'write'").fetchall() == [(still.ref.version,)]


@requires_database
def test_the_facade_lists_an_entitys_history(scratch_schema: Callable[[str], Scratch]) -> None:
    # The commits of the root's primary line that changed a part, newest
    # first, each the engine's commit with what it did to the part and the
    # part as of the commit. The kind is named as the descriptor names it; a
    # change set's own commit, and a commit that changed another part, are
    # not in it.
    scratch = scratch_schema("vg_facade_py")
    connection = scratch.connect()
    connection.execute("INSERT INTO recipe (id, title, created_by) VALUES (%s::uuid, 'Bread', %s::uuid)", [ROOT, ACTOR])
    graph: VersionGraphFacade[Tree, Edits] = VersionGraphFacade(GRAPH, psycopg_client(connection), actor=ACTOR)
    main = graph.create_primary(ROOT, "main")
    line = [main]

    def change(name: str, parts: List[Dict[str, Any]]) -> Any:
        # Merges a change set's parts into the primary line: the parts as
        # saved, and the commit the merge wrote.
        draft = graph.branch(main.id, name)
        saved = graph.save(draft.id, draft.version, Edits(part=TypedKindEdits(upsert=parts)))
        graph.commit(saved.ref.id, saved.ref.version)
        merged = graph.merge(draft.id, main.id, line[0].version)
        assert merged.commit is not None
        line[0] = merged.ref
        return saved.saved.part, merged.commit

    written, added = change("write", [{"rank": "F", "heading": "Mix"}, {"rank": "k", "heading": "Bake"}])
    mix, bake = [p["entityKey"] for p in written]
    _, edited = change("edit", [{"entityKey": mix, "rank": "F", "heading": "Mix well"}])
    _, baked = change("bake", [{"entityKey": bake, "rank": "k", "heading": "Bake hot"}])

    history = graph.entity_history(ROOT, "part", mix)
    assert [(c.commit.id, c.operation) for c in history] == [(edited.id, "UPDATE"), (added.id, "ADD")]
    assert history[0].commit == graph.history(main.id)[1]
    assert [(c.commit.id, c.operation) for c in graph.entity_history(ROOT, "part", hyphenated(bake))] == [
        (baked.id, "UPDATE"),
        (added.id, "ADD"),
    ]
    assert graph.entity_history(ROOT, "step", mix) == []
    assert graph.entity_history(ACTOR, "part", mix) == []

    # Each entry holds the part as of its commit, typed as a tree's row is:
    # the row the commit's tree holds.
    assert [c.row["heading"] for c in history] == ["Mix well", "Mix"]
    for entry, commit in ((history[1], added), (history[0], edited)):
        assert [entry.row] == [p for p in graph.materialize(commit.id).part if p["entityKey"] == mix]
    # A commit that deleted the part lists without a row.
    drop = graph.branch(main.id, "drop")
    dropped = graph.save(drop.id, drop.version, Edits(part=TypedKindEdits(delete=[mix])))
    graph.commit(drop.id, dropped.ref.version)
    assert graph.merge(drop.id, main.id, line[0].version).commit is not None
    assert [(c.operation, c.row is None) for c in graph.entity_history(ROOT, "part", mix)] == [
        ("DELETE", True),
        ("UPDATE", False),
        ("ADD", False),
    ]


def code(operation: Callable[[], Any]) -> str:
    """The code of the error an operation fails with, "" when it does not."""
    try:
        operation()
    except Exception as error:  # noqa: BLE001 - the caller names the code it wants
        return error_code(error)
    return ""


@requires_database
def test_the_facade_branches_a_change_set_at_an_older_commit(scratch_schema: Callable[[str], Scratch]) -> None:
    # branch takes a base commit: a change set that starts at an older
    # commit of its root composes to that commit's tree, and its merge is
    # three-way against it, so a change the line made since stays.
    scratch = scratch_schema("vg_facade_py")
    connection = scratch.connect()
    connection.execute(
        "INSERT INTO recipe (id, title, created_by) VALUES (%s::uuid, 'Bread', %s::uuid), (%s::uuid, 'Rolls', %s::uuid)",
        [ROOT, ACTOR, OTHER_ROOT, ACTOR],
    )
    graph: VersionGraphFacade[Tree, Edits] = VersionGraphFacade(GRAPH, psycopg_client(connection), actor=ACTOR)

    def change(line: List[Any], name: str, base: Any, steps: List[Dict[str, Any]]) -> Any:
        # Merges a change set's steps into a primary line: the change set
        # as branched, the steps as saved, and the commit the merge wrote.
        draft = graph.branch(line[0].id, name, base)
        saved = graph.save(draft.id, draft.version, Edits(step=TypedKindEdits(upsert=steps)))
        graph.commit(draft.id, saved.ref.version)
        merged = graph.merge(draft.id, line[0].id, line[0].version)
        assert merged.commit is not None
        line[0] = merged.ref
        return draft, saved.saved.step, merged.commit

    main = [graph.create_primary(ROOT, "main")]
    _, seeded, first = change(
        main,
        "seed",
        None,
        [{"position": 1, "instruction": "Mix", "timings": {}}, {"position": 2, "instruction": "Bake", "timings": {}}],
    )
    mix, bake = [s["entityKey"] for s in seeded]
    well, _, _ = change(main, "mix well", None, [{"entityKey": mix, "position": 1, "instruction": "Mix well", "timings": {}}])
    assert well.base == first.id

    old = graph.branch(main[0].id, "older copy", first.id)
    assert (old.parent, old.base, old.head) == (main[0].id, first.id, None)
    assert [s["instruction"] for s in graph.compose(old.id).step] == ["Mix", "Bake"]
    # The base reads hyphenated as it reads canonical.
    hot, _, third = change(
        main, "bake hot", hyphenated(first.id), [{"entityKey": bake, "position": 2, "instruction": "Bake hot", "timings": {}}]
    )
    assert hot.base == first.id
    assert [s["instruction"] for s in graph.materialize(third.id).step] == ["Mix well", "Bake hot"]

    # A base that does not exist, and one of another root, are refused.
    assert code(lambda: graph.branch(main[0].id, "nowhere", "00000000-0000-4000-8000-0000000000ff")) == "not_found"
    other = [graph.create_primary(OTHER_ROOT, "main")]
    _, _, foreign = change(other, "seed", None, [{"position": 1, "instruction": "Shape", "timings": {}}])
    assert code(lambda: graph.branch(main[0].id, "another root's", foreign.id)) == "root_mismatch"


@requires_database
def test_the_facade_names_a_conflicts_unit_by_field_and_takes_its_resolution_by_field(
    scratch_schema: Callable[[str], Scratch],
) -> None:
    # A conflict names its unit by the typed value's field, as an edit and a
    # tree's row do, and a resolution keyed by that name is applied: a field
    # whose column has another name (parentKey, the column parent_key), a
    # group of fields (rating), and a kind that is one unit (note).
    scratch = scratch_schema("vg_facade_py")
    connection = scratch.connect()
    connection.execute("INSERT INTO recipe (id, title, created_by) VALUES (%s::uuid, 'Bread', %s::uuid)", [ROOT, ACTOR])
    graph: VersionGraphFacade[Tree, Edits] = VersionGraphFacade(GRAPH, psycopg_client(connection), actor=ACTOR)
    main = graph.create_primary(ROOT, "main")
    tasting = {
        "taster": ACTOR,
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
    seed = graph.branch(main.id, "seed")
    seeded = graph.save(
        seed.id,
        seed.version,
        Edits(
            part=TypedKindEdits(
                upsert=[{"rank": "F", "heading": "Dough"}, {"rank": "V", "heading": "Crust"}, {"rank": "k", "heading": "Knead"}]
            ),
            note=TypedKindEdits(upsert=[{"replyTo": None, "body": "More salt"}]),
            tasting=TypedKindEdits(upsert=[tasting]),
        ),
    )
    dough, crust, knead = [p["entityKey"] for p in seeded.saved.part]
    note_key = seeded.saved.note[0]["entityKey"]
    tasting_key = seeded.saved.tasting[0]["entityKey"]
    graph.commit(seed.id, seeded.ref.version)
    main = graph.merge(seed.id, main.id, main.version).ref

    def kneaded(parent: Any) -> TypedKindEdits[Dict[str, Any]]:
        return TypedKindEdits(upsert=[{"entityKey": knead, "parentKey": parent, "rank": "k", "heading": "Knead"}])

    # Two change sets of one base, which change the same three units.
    sides = []
    for name, parent, body, rating_change in (
        ("ours", dough, "Less salt", {"score": 5}),
        ("theirs", crust, "No salt", {"verdict": "tweak"}),
    ):
        draft = graph.branch(main.id, name)
        saved = graph.save(
            draft.id,
            draft.version,
            Edits(
                part=kneaded(parent),
                note=TypedKindEdits(upsert=[{"entityKey": note_key, "replyTo": None, "body": body}]),
                tasting=TypedKindEdits(upsert=[dict(tasting, entityKey=tasting_key, **rating_change)]),
            ),
        )
        graph.commit(draft.id, saved.ref.version)
        sides.append(draft)
    main = graph.merge(sides[0].id, main.id, main.version).ref

    conflicted = graph.merge(sides[1].id, main.id, main.version)
    assert conflicted.commit is None
    assert [(c.kind, c.entity_key, c.path, c.fields) for c in conflicted.conflicts] == [
        ("note", note_key, "", ["body"]),
        ("part", knead, "/parentKey", None),
        ("tasting", tasting_key, "/rating", ["score", "verdict"]),
    ]
    note, part, rating = conflicted.conflicts
    # The whole entity's rows are keyed by field, as a tree's row is, and
    # hold no to-one relation.
    rows = [json.loads(side) for side in (note.base, note.ours, note.theirs) if side is not None]
    assert [(row["entityKey"], row["replyTo"], row["body"]) for row in rows] == [
        (note_key, None, "More salt"),
        (note_key, None, "Less salt"),
        (note_key, None, "No salt"),
    ]
    assert all(name not in row for row in rows for name in ("entity_key", "reply_to", "recipe_id", "recipe"))
    # A column's value is the column's, and a group's the object of its
    # fields, each number as written.
    assert [side and json.loads(side) for side in (part.base, part.ours, part.theirs)] == [None, dough, crust]
    assert [side and json.loads(side) for side in (rating.base, rating.ours, rating.theirs)] == [
        {"score": 4.5, "verdict": "again"},
        {"score": 5, "verdict": "again"},
        {"score": 4.5, "verdict": "tweak"},
    ]
    assert rating.base is not None and loads(rating.base)["score"] == JsonNumber("4.5")

    # A resolution names a conflict's unit, not a field inside it.
    by_score = [Resolution("tasting", tasting_key, "/score", take="ours")]
    assert code(lambda: graph.merge(sides[1].id, main.id, main.version, by_score)) == "unmatched_resolution"
    # Each resolution is keyed as its conflict was reported; the column's
    # name is read too, as the engine's conflicts name it.
    partial = graph.merge(sides[1].id, main.id, main.version, [Resolution("part", knead, "/parent_key", take="ours")])
    assert [c.path for c in partial.conflicts] == ["", "/rating"]
    merged = graph.merge(
        sides[1].id,
        main.id,
        main.version,
        [
            Resolution("note", note_key, note.path, take="theirs"),
            Resolution("part", knead, part.path, take="theirs"),
            Resolution("tasting", tasting_key, rating.path, value=json.dumps({"score": 5, "verdict": "tweak"})),
        ],
    )
    assert merged.conflicts == [] and merged.commit is not None
    tree = graph.materialize(merged.commit.id)
    assert [n["body"] for n in tree.note] == ["No salt"]
    assert [p["parentKey"] for p in tree.part if p["entityKey"] == knead] == [crust]
    assert [(t["score"], t["verdict"]) for t in tree.tasting] == [(5, "tweak")]

    # A rebase names its conflicts as a merge does, and takes its
    # resolutions the same way.
    late = graph.branch(merged.ref.id, "late")
    saved = graph.save(late.id, late.version, Edits(part=kneaded(dough)))
    quick = graph.branch(merged.ref.id, "quick")
    moved = graph.save(quick.id, quick.version, Edits(part=kneaded(None)))
    graph.commit(quick.id, moved.ref.version)
    graph.merge(quick.id, merged.ref.id, merged.ref.version)
    behind = graph.rebase(late.id, saved.ref.version)
    assert [(c.kind, c.path) for c in behind.conflicts] == [("part", "/parentKey")]
    caught_up = graph.rebase(late.id, saved.ref.version, [Resolution("part", knead, "/parentKey", take="ours")])
    assert caught_up.conflicts == []
    assert [p["parentKey"] for p in graph.compose(late.id).part if p["entityKey"] == knead] == [dough]


@requires_database
def test_the_facade_passes_a_writes_time_and_permissions_to_its_engine(scratch_schema: Callable[[str], Scratch]) -> None:
    # A facade whose graph names an import permission takes a time on a
    # save, a commit and a merge from a caller whose permissions cover it;
    # the facade keeps no permissions of its own.
    scratch = scratch_schema("vg_facade_py")
    connection = scratch.connect()
    connection.execute("INSERT INTO recipe (id, title, created_by) VALUES (%s::uuid, 'Imported', %s::uuid)", [ROOT, ACTOR])

    def written(ref: str, created_at: str, updated_at: str) -> List[Any]:
        """Whether each step row of a ref was created and last written at
        the times given."""
        return connection.execute(
            "SELECT created_at = %s::timestamptz, updated_at = %s::timestamptz FROM step WHERE ref_id = %s::uuid",
            [created_at, updated_at, hyphenated(ref)],
        ).fetchall()

    def mix(instruction: str) -> Edits:
        return Edits(step=TypedKindEdits(upsert=[{"entityKey": "Mix", "position": 1, "instruction": instruction, "timings": {}}]))

    held = ["recipes"]
    # A graph with no import permission takes no time, whatever its caller
    # holds.
    plain: VersionGraphFacade[Tree, Edits] = VersionGraphFacade(GRAPH, psycopg_client(connection), actor=ACTOR)
    main = plain.create_primary(ROOT, "main")
    draft = plain.branch(main.id, "imported")
    with pytest.raises(ImportForbiddenError):
        plain.save(draft.id, draft.version, mix("Mix"), at="2001-02-03T04:05:06Z", permissions=held)
    with pytest.raises(ImportForbiddenError):
        plain.commit(draft.id, draft.version, CommitOptions(at="2001-02-03T04:05:06Z", permissions=held))

    # One with it takes a time from a caller whose permissions cover it.
    imports = replace(GRAPH, import_permission="recipes.import")
    g: VersionGraphFacade[Tree, Edits] = VersionGraphFacade(imports, psycopg_client(connection), actor=ACTOR, walk_ceiling=100)
    with pytest.raises(ImportForbiddenError):
        g.save(draft.id, draft.version, mix("Mix"), at="2001-02-03T04:05:06Z")
    with pytest.raises(InvalidTimeError):
        g.save(draft.id, draft.version, mix("Mix"), at="tomorrow", permissions=held)
    saved = g.save(draft.id, draft.version, mix("Mix"), at="2001-02-03T06:05:06+02:00", permissions=held)
    assert [row["instruction"] for row in saved.saved.step] == ["Mix"]
    assert written(draft.id, "2001-02-03T04:05:06Z", "2001-02-03T04:05:06Z") == [(True, True)]
    again = g.save(draft.id, saved.ref.version, mix("Mix well"), at="2001-02-03T04:05:07Z", permissions=held)
    assert written(draft.id, "2001-02-03T04:05:06Z", "2001-02-03T04:05:07Z") == [(True, True)]

    committed = g.commit(
        draft.id, again.ref.version, CommitOptions(message="Imported", at="2002-03-04T05:06:07Z", permissions=held)
    )
    assert committed.commit is not None
    assert (committed.commit.message, committed.commit.created_at) == ("Imported", "2002-03-04T05:06:07Z")
    with pytest.raises(InvalidTimeError):
        g.merge(draft.id, main.id, main.version, [], CommitOptions(at="2002-03-04T05:06:06Z", permissions=held))
    merged = g.merge(
        draft.id, main.id, main.version, [], CommitOptions(tag=True, at="2003-04-05T06:07:08Z", permissions=held)
    )
    assert merged.commit is not None
    assert (merged.commit.sequence, merged.commit.created_at) == (1, "2003-04-05T06:07:08Z")
    assert written(main.id, "2003-04-05T06:07:08Z", "2003-04-05T06:07:08Z") == [(True, True)]
    assert [commit.created_at for commit in g.history(main.id)] == ["2003-04-05T06:07:08Z"]

    # A write that names no time is at the database's clock, and its
    # permissions are not read.
    today = g.branch(main.id, "today")
    now = g.save(today.id, today.version, mix("Mix by hand"), permissions=[])
    clock = g.commit(today.id, now.ref.version)
    assert clock.commit is not None
    at_clock = datetime.fromisoformat(clock.commit.created_at[:19] + "+00:00")
    assert abs(at_clock - datetime.now(timezone.utc)) < timedelta(minutes=10)
    assert written(today.id, "2003-04-05T06:07:08Z", "2003-04-05T06:07:08Z") == [(False, False)]
