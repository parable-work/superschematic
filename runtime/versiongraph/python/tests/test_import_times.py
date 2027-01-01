"""The time a save, a commit and a merge may name (#1043), where the
scenarios import_times and import_no_permission do not reach: which
permissions cover an engine's import permission, the engine's clock to the
microsecond, the times a storage adapter cannot hold, what a refusal costs
(no transaction for a time refused on its own, no write for one refused
against a commit), that permissions without a time change no call the engine
makes, that an engine's copies keep its import permission and its clock, and
the two functions that turn a date-time into microseconds and back. The
Python counterpart of the TypeScript package's test/import-times.test.ts. It
runs the engine over the SQLite adapter in memory, and over storage it never
reaches, so it needs no server."""

import copy
import json
import sqlite3
import time
from datetime import datetime, timedelta, timezone
from typing import Any, Callable, Dict, Iterator, List, Optional, Sequence, Tuple

import pytest
from support import DESCRIPTOR

from superschematic_versiongraph import facade
from superschematic_versiongraph.canonical import CanonicalError, date_time_micros, micros_date_time
from superschematic_versiongraph.engine import CommitOptions, Engine, KindEdits
from superschematic_versiongraph.errors import EngineError, ImportForbiddenError, InvalidTimeError, error_code
from superschematic_versiongraph.sqlite import SqliteAdapter, sqlite_client
from superschematic_versiongraph.storage import NewCommit, Ref, RowWrite

COOK = "Cook"
BREAD = "Bread"
PERMISSION = "recipes.import"
HELD = [PERMISSION]
MAX_SAFE = (1 << 53) - 1

# The clock the storage and the engine share: 2027-01-15T08:00:00Z.
NOW = 1_800_000_000_000_000
NOW_TEXT = "2027-01-15T08:00:00Z"

# The storage calls that write.
WRITES = ("upsert_row", "remove_row", "insert_commit", "insert_patches", "insert_snapshot", "update_ref")


class Recorded:
    """A transaction that records each call the engine makes of it, with
    its arguments as they were when it was made."""

    def __init__(self, tx: Any, made: List[Tuple[str, Tuple[Any, ...]]]) -> None:
        self._tx = tx
        self._made = made

    def __getattr__(self, method: str) -> Any:
        value = getattr(self._tx, method)
        if not callable(value):
            return value

        def call(*args: Any) -> Any:
            self._made.append((method, copy.deepcopy(args)))
            return value(*args)

        return call


class Graph:
    """An engine over the SQLite adapter in memory, with how many
    transactions it opened and each storage call it made."""

    def __init__(self, storage_clock: Callable[[], int], **options: Any) -> None:
        self.connection = sqlite3.connect(":memory:", isolation_level=None)
        client = sqlite_client(self.connection)
        adapter = SqliteAdapter(DESCRIPTOR, graph="recipe", clock=storage_clock)
        adapter.create_tables(client)
        self.inner = adapter.storage(client)
        self.transactions = 0
        self.made: List[Tuple[str, Tuple[Any, ...]]] = []
        self.engine = Engine(DESCRIPTOR, self, schema_epoch=1, snapshot_every=3, **options)

    def transact(self, fn: Any) -> Any:
        self.transactions += 1
        return self.inner.transact(lambda tx: fn(Recorded(tx, self.made)))

    def lines(self) -> Tuple[Ref, Ref]:
        """A primary line and a change set of it."""
        main = self.engine.create_primary(COOK, BREAD, "main")
        return main, self.engine.branch(COOK, main.id, "draft")


@pytest.fixture
def open_graph() -> Iterator[Callable[..., Graph]]:
    """Opens graphs whose engine has the import permission and the storage's
    clock unless the options say otherwise, each closed when the test
    ends."""
    opened: List[Graph] = []

    def make(storage_clock: Callable[[], int] = lambda: NOW, **options: Any) -> Graph:
        options.setdefault("import_permission", PERMISSION)
        options.setdefault("clock", lambda: NOW)
        g = Graph(storage_clock, **options)
        opened.append(g)
        return g

    yield make
    for g in opened:
        g.connection.close()


def step_row(key: str, instruction: str) -> str:
    return json.dumps({"entity_key": key, "position": 1, "instruction": instruction, "timings": {}})


def mix(instruction: str = "Mix") -> Dict[str, KindEdits]:
    return {"step": KindEdits(upsert=[step_row("Mix", instruction)])}


def code(fn: Callable[[], Any]) -> str:
    """The code of the error fn raises, "" when it returns."""
    try:
        fn()
    except EngineError as error:
        return error_code(error)
    return ""


def times(row: str) -> Tuple[Any, Any]:
    columns = json.loads(row)
    return columns.get("created_at"), columns.get("updated_at")


def test_the_two_errors_have_their_codes_and_the_facade_exports_them() -> None:
    forbidden = ImportForbiddenError()
    assert isinstance(forbidden, EngineError)
    assert error_code(forbidden) == "import_forbidden"
    assert str(forbidden) != ""
    invalid = InvalidTimeError()
    assert isinstance(invalid, EngineError)
    assert error_code(invalid) == "invalid_time"
    assert str(invalid) != ""
    assert facade.ImportForbiddenError is ImportForbiddenError
    assert facade.InvalidTimeError is InvalidTimeError
    assert "ImportForbiddenError" in facade.__all__ and "InvalidTimeError" in facade.__all__


# A granted permission covers a required one when they are equal or the
# required one is nested under it with a dot: the rule the HTTP runtime
# holds a route's permissions to.
COVERS: List[Tuple[str, Optional[Sequence[str]], bool]] = [
    ("recipes.import", ["recipes.import"], True),
    ("recipes.import", ["recipes"], True),
    ("recipes.import", ["kitchen", "recipesx", "recipes"], True),
    ("recipes.import", ("recipes",), True),
    ("recipes.import", None, False),
    ("recipes.import", [], False),
    ("recipes.import", ["recipesx"], False),
    ("recipes.import", ["recipe"], False),
    ("recipes.import", ["recipes."], False),
    ("recipes.import", ["recipes.imp"], False),
    ("recipes.import", ["recipes.importx"], False),
    ("recipes.import", ["recipes.import.steps"], False),
    ("recipes.import", ["import"], False),
    ("recipes.import", [""], False),
    ("recipes.import", ["*"], False),
    ("recipes.import", ["Recipes.import"], False),
    ("recipes.import", [" recipes.import"], False),
    ("a.b.c", ["a"], True),
    ("a.b.c", ["a.b"], True),
    ("a.b.c", ["a.b.c"], True),
    ("a.b.c", ["a.b.c.d"], False),
    ("a.b.c", ["b.c"], False),
    ("a.b.c", ["a.c"], False),
    ("import", ["import"], True),
    ("import", ["imp"], False),
    ("import", [""], False),
    # Text is no list of names: its characters are not the permissions held.
    ("i", "i", False),
    ("recipes.import", "recipes.import", False),
]


@pytest.mark.parametrize("required,permissions,covered", COVERS, ids=[f"{c[0]} held {c[1]!r}" for c in COVERS])
def test_a_permission_covers_the_import_permission_when_it_is_equal_or_a_dotted_parent_of_it(
    open_graph: Callable[..., Graph], required: str, permissions: Any, covered: bool
) -> None:
    g = open_graph(import_permission=required)
    _, draft = g.lines()
    at = "2001-02-03T04:05:06Z"
    got = code(lambda: g.engine.save(COOK, draft.id, draft.version, mix(), at=at, permissions=permissions))
    assert got == ("" if covered else "import_forbidden")


@pytest.mark.parametrize("import_permission", [None, ""], ids=["none", "empty"])
def test_an_engine_with_no_import_permission_takes_no_time_whatever_permissions_are_passed(
    open_graph: Callable[..., Graph], import_permission: Optional[str]
) -> None:
    g = open_graph(import_permission=import_permission)
    main, draft = g.lines()
    at = "2001-02-03T04:05:06Z"
    held: List[Any] = [None, [], [""], [PERMISSION], ["recipes"], ["", PERMISSION]]
    for permissions in held:
        options = CommitOptions(at=at, permissions=permissions)
        save = lambda: g.engine.save(COOK, draft.id, draft.version, mix(), at=at, permissions=permissions)  # noqa: E731
        assert code(save) == "import_forbidden"
        assert code(lambda: g.engine.commit(COOK, draft.id, draft.version, options)) == "import_forbidden"
        assert code(lambda: g.engine.merge(COOK, draft.id, main.id, main.version, [], options)) == "import_forbidden"
    # Without a time the same writes run, and the permissions are not read.
    saved = g.engine.save(COOK, draft.id, draft.version, mix(), permissions=["", PERMISSION])
    assert times(saved.saved["step"][0]) == (NOW_TEXT, NOW_TEXT)


# A time is held to the permission first, then read, then held to the clock,
# all before a transaction begins: a refusal opens none.
REFUSALS: List[Tuple[Any, Optional[List[str]], str]] = [
    ("2001-02-03T04:05:06Z", None, "import_forbidden"),
    ("not a time", ["recipesx"], "import_forbidden"),
    ("2999-01-01T00:00:00Z", [], "import_forbidden"),
    (981173106, None, "import_forbidden"),
    ("not a time", HELD, "invalid_time"),
    ("2001-02-03T04:05:06", HELD, "invalid_time"),
    ("2001-02-03", HELD, "invalid_time"),
    ("2001-02-30T04:05:06Z", HELD, "invalid_time"),
    ("2001-02-03T24:00:00Z", HELD, "invalid_time"),
    ("2001-02-03T04:05:06+24:00", HELD, "invalid_time"),
    ("2001-02-03t04:05:06z", HELD, "invalid_time"),
    (" 2001-02-03T04:05:06Z", HELD, "invalid_time"),
    ("2001-02-03T04:05:06Z\n", HELD, "invalid_time"),
    (981173106, HELD, "invalid_time"),
    (datetime(2001, 2, 3, 4, 5, 6, tzinfo=timezone.utc), HELD, "invalid_time"),
    ("2999-01-01T00:00:00Z", HELD, "invalid_time"),
    ("1600-01-01T00:00:00Z", HELD, "invalid_time"),
    ("0000-01-01T00:00:00Z", HELD, "invalid_time"),
    ("9999-12-31T23:59:59Z", HELD, "invalid_time"),
]


def test_a_time_refused_on_its_own_opens_no_transaction_and_is_forbidden_before_it_is_read(
    open_graph: Callable[..., Graph],
) -> None:
    g = open_graph()
    main, draft = g.lines()
    opened = g.transactions
    for at, permissions, want in REFUSALS:
        options = CommitOptions(at=at, permissions=permissions)  # type: ignore[arg-type]
        save = lambda: g.engine.save(COOK, draft.id, draft.version, mix(), at=at, permissions=permissions)  # noqa: E731
        assert (at, code(save)) == (at, want)
        assert (at, code(lambda: g.engine.commit(COOK, draft.id, draft.version, options))) == (at, want)
        assert (at, code(lambda: g.engine.merge(COOK, draft.id, main.id, main.version, [], options))) == (at, want)
    assert g.transactions == opened
    # A write with no actor is refused as one first.
    assert code(lambda: g.engine.save("", draft.id, draft.version, mix(), at="2001-02-03T04:05:06Z")) == "no_actor"
    assert code(lambda: g.engine.commit("", draft.id, draft.version, CommitOptions(at="not a time"))) == "no_actor"
    # An absent or empty time is no time: the write is at the clock.
    for at in (None, ""):
        fresh = g.engine.branch(COOK, main.id, f"no time {at!r}")
        saved = g.engine.save(COOK, fresh.id, fresh.version, mix(), at=at, permissions=[])
        assert times(saved.saved["step"][0]) == (NOW_TEXT, NOW_TEXT)
        committed = g.engine.commit(COOK, fresh.id, saved.ref.version, CommitOptions(at=at, permissions=["recipesx"]))
        assert committed.commit is not None and committed.commit.created_at == NOW_TEXT


class Unreached:
    def transact(self, fn: Any) -> Any:
        raise AssertionError("the engine opened a transaction")


def test_an_engine_refuses_a_time_before_it_reaches_storage_and_its_copies_keep_the_permission() -> None:
    with_permission = Engine(DESCRIPTOR, Unreached(), import_permission=PERMISSION)
    without = Engine(DESCRIPTOR, Unreached())
    at = "2001-02-03T04:05:06Z"
    with pytest.raises(ImportForbiddenError, match="this graph has none"):
        without.save(COOK, "Draft", 1, mix(), at=at, permissions=HELD)
    with pytest.raises(ImportForbiddenError, match="needs the import permission: recipes.import"):
        with_permission.save(COOK, "Draft", 1, mix(), at=at)
    with pytest.raises(ImportForbiddenError):
        with_permission.commit(COOK, "Draft", 1, CommitOptions(at=at, permissions=["recipesx"]))
    with pytest.raises(InvalidTimeError, match="is not a date-time with an offset"):
        with_permission.merge(COOK, "Draft", "Main", 1, [], CommitOptions(at="tomorrow", permissions=HELD))
    with pytest.raises(InvalidTimeError, match="is after the engine's clock"):
        with_permission.save(COOK, "Draft", 1, mix(), at="2200-01-01T00:00:00Z", permissions=HELD)
    # The range is held before the clock: a time past it is refused for it.
    for at_range in ("1600-01-01T00:00:00Z", "2999-01-01T00:00:00Z"):
        with pytest.raises(InvalidTimeError, match="more than 2\\^53 - 1 microseconds"):
            with_permission.save(COOK, "Draft", 1, mix(), at=at_range, permissions=HELD)
    # Its copies keep the permission: a copy refuses the time as invalid,
    # not as forbidden.
    for engine in (with_permission.with_walk_ceiling(5), with_permission.with_storage(Unreached())):
        with pytest.raises(InvalidTimeError):
            engine.save(COOK, "Draft", 1, mix(), at="tomorrow", permissions=HELD)
    # A clock is a function, and gives whole microseconds.
    with pytest.raises(TypeError, match="clock is a function"):
        Engine(DESCRIPTOR, Unreached(), clock=NOW)  # type: ignore[arg-type]
    broken = Engine(DESCRIPTOR, Unreached(), import_permission=PERMISSION, clock=lambda: 1.5)  # type: ignore[arg-type,return-value]
    with pytest.raises(TypeError, match="the clock returned 1.5"):
        broken.save(COOK, "Draft", 1, mix(), at=at, permissions=HELD)


def test_a_time_at_the_engines_clock_is_taken_and_one_a_microsecond_after_it_is_refused(
    open_graph: Callable[..., Graph],
) -> None:
    g = open_graph()
    _, draft = g.lines()
    after = "2027-01-15T08:00:00.000001Z"
    assert code(lambda: g.engine.save(COOK, draft.id, draft.version, mix(), at=after, permissions=HELD)) == "invalid_time"
    # Digits past the microsecond are dropped before the time is held to the
    # clock.
    saved = g.engine.save(COOK, draft.id, draft.version, mix(), at="2027-01-15T08:00:00.0000009Z", permissions=HELD)
    assert times(saved.saved["step"][0]) == (NOW_TEXT, NOW_TEXT)
    committed = g.engine.commit(
        COOK, draft.id, saved.ref.version, CommitOptions(at="2027-01-15T09:00:00+01:00", permissions=HELD)
    )
    assert committed.commit is not None and committed.commit.created_at == NOW_TEXT


def test_an_engine_with_no_clock_of_its_own_reads_the_system_clock(open_graph: Callable[..., Graph]) -> None:
    g = open_graph(lambda: time.time_ns() // 1000, clock=None)
    _, draft = g.lines()
    now = datetime.now(timezone.utc)
    later = (now + timedelta(minutes=1)).isoformat()
    assert code(lambda: g.engine.save(COOK, draft.id, draft.version, mix(), at=later, permissions=HELD)) == "invalid_time"
    earlier = (now - timedelta(minutes=1)).isoformat()
    saved = g.engine.save(COOK, draft.id, draft.version, mix(), at=earlier, permissions=HELD)
    # isoformat writes +00:00 and keeps the zeros a canonical dateTime drops.
    canonical = micros_date_time(date_time_micros(earlier))
    assert times(saved.saved["step"][0]) == (canonical, canonical)


def test_the_engines_copies_keep_its_import_permission_and_its_clock(open_graph: Callable[..., Graph]) -> None:
    g = open_graph()
    main, _ = g.lines()
    at = "2001-02-03T04:05:06Z"
    copies = [g.engine.with_walk_ceiling(7), g.engine.with_storage(g), g.engine.with_walk_ceiling(7).with_storage(g)]
    for i, engine in enumerate(copies):
        fresh = engine.branch(COOK, main.id, f"copy {i}")
        saved = engine.save(COOK, fresh.id, fresh.version, mix(), at=at, permissions=HELD)
        assert times(saved.saved["step"][0]) == (at, at)
        # The clock is the engine's, not the system's: a time after it is
        # refused though it is long past.
        after = "2027-01-15T08:00:00.000001Z"
        again = lambda: engine.save(COOK, fresh.id, saved.ref.version, mix(), at=after, permissions=HELD)  # noqa: E731
        assert code(again) == "invalid_time"


# The SQLite layout keeps a time as microseconds a JavaScript number holds
# exactly, 2^53 - 1 of them either side of the epoch, so the engine refuses a
# time outside them whatever its storage is.
def test_the_earliest_time_taken_is_2_53_minus_1_microseconds_before_the_unix_epoch(
    open_graph: Callable[..., Graph],
) -> None:
    g = open_graph()
    _, draft = g.lines()
    earliest = micros_date_time(-MAX_SAFE)
    assert earliest == "1684-07-28T00:12:25.259009Z"
    saved = g.engine.save(COOK, draft.id, draft.version, mix(), at=earliest, permissions=HELD)
    assert times(saved.saved["step"][0]) == (earliest, earliest)
    before = "1684-07-28T00:12:25.259008Z"
    refused = lambda: g.engine.save(COOK, draft.id, saved.ref.version, mix(), at=before, permissions=HELD)  # noqa: E731
    assert code(refused) == "invalid_time"
    # The latest is held to the clock first, unless the clock is past it.
    late = open_graph(lambda: MAX_SAFE, clock=lambda: MAX_SAFE + 10)
    _, draft = late.lines()
    latest = "2255-06-05T23:47:34.740991Z"
    saved = late.engine.save(COOK, draft.id, draft.version, mix(), at=latest, permissions=HELD)
    assert times(saved.saved["step"][0]) == (latest, latest)
    past = lambda: late.engine.save(  # noqa: E731
        COOK, draft.id, saved.ref.version, mix(), at="2255-06-05T23:47:34.740992Z", permissions=HELD
    )
    with pytest.raises(InvalidTimeError, match="more than 2\\^53 - 1 microseconds"):
        past()


# A commit's time is held to the commit it follows inside its transaction,
# once the refs are read and before anything is written.
def test_a_time_before_the_commit_it_follows_is_refused_in_the_transaction_with_no_write(
    open_graph: Callable[..., Graph],
) -> None:
    g = open_graph()
    main, draft = g.lines()
    at = "2003-04-05T06:07:08Z"
    before = CommitOptions(at="2003-04-05T06:07:07.999999Z", permissions=HELD)
    old = CommitOptions(at="2001-01-01T00:00:00Z", permissions=HELD)
    saved = g.engine.save(COOK, draft.id, draft.version, mix(), at=at, permissions=HELD)
    first = g.engine.commit(COOK, draft.id, saved.ref.version, CommitOptions(at=at, permissions=HELD))
    again = g.engine.save(COOK, draft.id, first.ref.version, mix("Mix well"), at=at, permissions=HELD)

    opened = g.transactions
    g.made.clear()
    with pytest.raises(InvalidTimeError, match="is before the commit it follows, commit .* of 2003-04-05T06:07:08Z"):
        g.engine.commit(COOK, draft.id, again.ref.version, before)
    assert g.transactions == opened + 1
    assert [method for method, _ in g.made] == ["lock_ref", "read_commit"]

    opened = g.transactions
    g.made.clear()
    with pytest.raises(InvalidTimeError, match="is before the head of the ref it merges"):
        g.engine.merge(COOK, draft.id, main.id, main.version, [], before)
    assert g.transactions == opened + 1
    assert [method for method, _ in g.made if method in WRITES] == []

    # The ref's other refusals come first: a stale version, a primary line,
    # a merge into itself.
    assert code(lambda: g.engine.commit(COOK, draft.id, again.ref.version + 1, old)) == "version_conflict"
    assert code(lambda: g.engine.commit(COOK, main.id, main.version, old)) == "primary_merge_only"
    assert code(lambda: g.engine.merge(COOK, draft.id, draft.id, again.ref.version, [], old)) == "merge_into_itself"
    # It is held to the commit it follows even when there is nothing to
    # commit.
    second = g.engine.commit(COOK, draft.id, again.ref.version, CommitOptions(at=at, permissions=HELD))
    assert second.commit is not None and second.commit.created_at == at
    assert code(lambda: g.engine.commit(COOK, draft.id, second.ref.version, old)) == "invalid_time"
    same = CommitOptions(at=at, permissions=HELD)
    assert code(lambda: g.engine.commit(COOK, draft.id, second.ref.version, same)) == "nothing_to_commit"
    # A refusal moved no version: the ref takes its next write where it was.
    assert g.engine.save(COOK, draft.id, second.ref.version, mix("Mix more")).ref.version == second.ref.version + 1


def shape(made: List[Tuple[str, Tuple[Any, ...]]]) -> List[Any]:
    """The calls an engine made, by method and by the time each write names:
    ids differ from one database to the next."""
    out: List[Any] = []
    for method, args in made:
        if method == "upsert_row":
            assert isinstance(args[1], RowWrite)
            out.append((method, args[1].tombstone, args[1].at))
        elif method == "insert_commit":
            assert isinstance(args[0], NewCommit)
            out.append((method, args[0].created_at))
        else:
            out.append((method,))
    return out


# What an engine asks of its storage for a save, a commit and a merge that
# name no time does not depend on the arguments that carry one: the same
# calls, with no time named in a row write or a commit.
def test_permissions_without_a_time_change_no_call_the_engine_makes(open_graph: Callable[..., Graph]) -> None:
    def run(import_permission: Optional[str], **named: Any) -> List[Any]:
        g = open_graph(import_permission=import_permission)
        main, draft = g.lines()
        g.made.clear()
        saved = g.engine.save(COOK, draft.id, draft.version, mix(), **named)
        committed = g.engine.commit(COOK, draft.id, saved.ref.version, CommitOptions(message="Mixed", **named))
        g.engine.merge(COOK, draft.id, main.id, main.version, [], CommitOptions(tag=True, **named))
        assert committed.commit is not None and committed.commit.created_at == NOW_TEXT
        return shape(g.made)

    plain = run(None)
    assert ("upsert_row", False, None) in plain
    assert ("insert_commit", None) in plain
    assert ("read_commit",) not in plain
    for import_permission in (None, PERMISSION):
        for permissions in ([], [PERMISSION], ["recipesx"], [""]):
            assert run(import_permission, permissions=permissions) == plain
            assert run(import_permission, permissions=permissions, at="") == plain
            assert run(import_permission, permissions=permissions, at=None) == plain


# A write that names a time names it to its storage with every row it writes
# and with its commit, as a canonical dateTime to the microsecond.
def test_a_write_that_names_a_time_hands_it_to_its_storage_with_each_row_and_with_the_commit(
    open_graph: Callable[..., Graph],
) -> None:
    g = open_graph()
    main, draft = g.lines()
    g.made.clear()
    saved = g.engine.save(
        COOK,
        draft.id,
        draft.version,
        {"step": KindEdits(upsert=[step_row("Mix", "Mix"), step_row("Bake", "Bake")])},
        at="2001-02-03T06:05:06.1234569+02:00",
        permissions=HELD,
    )
    deleted = g.engine.save(
        COOK, draft.id, saved.ref.version, {"step": KindEdits(delete=["Bake"])}, at="2001-02-03T04:05:07Z", permissions=HELD
    )
    committed = g.engine.commit(
        COOK, draft.id, deleted.ref.version, CommitOptions(at="2002-03-04T05:06:07Z", permissions=HELD)
    )
    merged = g.engine.merge(
        COOK, draft.id, main.id, main.version, [], CommitOptions(at="2003-04-05T06:07:08.000000Z", permissions=HELD)
    )
    assert [call for call in shape(g.made) if call[0] in ("upsert_row", "insert_commit")] == [
        ("upsert_row", False, "2001-02-03T04:05:06.123456Z"),
        ("upsert_row", False, "2001-02-03T04:05:06.123456Z"),
        # The row that deletes an entity on the ref is a row the save writes.
        ("upsert_row", True, "2001-02-03T04:05:07Z"),
        ("insert_commit", "2002-03-04T05:06:07Z"),
        ("upsert_row", False, "2003-04-05T06:07:08Z"),
        ("insert_commit", "2003-04-05T06:07:08Z"),
    ]
    assert committed.commit is not None and committed.commit.created_at == "2002-03-04T05:06:07Z"
    assert merged.commit is not None and merged.commit.created_at == "2003-04-05T06:07:08Z"
    assert [commit.created_at for commit in g.engine.history(main.id)] == ["2003-04-05T06:07:08Z"]
    # The row that deletes Bake kept the created_at of the ref's row it
    # updated.
    rows = [json.loads(row) for row in g.inner.transact(lambda tx: tx.rows("step", draft.id))]
    bake = next(row for row in rows if row["entity_key"] == "Bake")
    assert (bake["deleted_on_ref"], bake["created_at"], bake["updated_at"]) == (
        True,
        "2001-02-03T04:05:06.123456Z",
        "2001-02-03T04:05:07Z",
    )


# seal, revert, rebase and arrange take no time: what they write is at the
# storage's clock, also on a ref whose earlier writes named one.
def test_the_operations_that_take_no_time_write_at_the_storages_clock(open_graph: Callable[..., Graph]) -> None:
    g = open_graph()
    main, draft = g.lines()
    at = "2001-02-03T04:05:06Z"
    held = CommitOptions(at=at, permissions=HELD)

    def written() -> List[Any]:
        """The row writes and commit writes made since the last look."""
        named = [call for call in shape(g.made) if call[0] in ("upsert_row", "insert_commit")]
        g.made.clear()
        return named

    saved = g.engine.save(COOK, draft.id, draft.version, mix(), at=at, permissions=HELD)
    g.engine.commit(COOK, draft.id, saved.ref.version, held)
    first = g.engine.merge(COOK, draft.id, main.id, main.version, [], held)
    assert first.commit is not None and first.commit.created_at == at
    # A change set at the first merge, and a second merge past it.
    other = g.engine.branch(COOK, main.id, "other")
    stirred = g.engine.save(COOK, other.id, other.version, mix("Stir"), at=at, permissions=HELD)
    more = g.engine.branch(COOK, main.id, "more")
    bake = {"step": KindEdits(upsert=[step_row("Bake", "Bake")])}
    baked = g.engine.save(COOK, more.id, more.version, bake, at=at, permissions=HELD)
    g.engine.commit(COOK, more.id, baked.ref.version, held)
    g.engine.merge(COOK, more.id, main.id, first.ref.version, [], held)
    written()

    # A rebase commits at the clock, after commits written at a time.
    rebased = g.engine.rebase(COOK, other.id, stirred.ref.version)
    assert rebased.commit is not None and rebased.commit.created_at == NOW_TEXT
    assert written() == [("insert_commit", None)]
    # A revert writes its rows, the row that deletes an entity among them,
    # and its commit at the clock.
    reverted = g.engine.revert(COOK, other.id, rebased.ref.version, first.commit.id)
    assert reverted.commit is not None and reverted.commit.created_at == NOW_TEXT
    assert sorted(written()) == [("insert_commit", None), ("upsert_row", False, None), ("upsert_row", True, None)]
    rows = {json.loads(row)["entity_key"]: row for row in g.inner.transact(lambda tx: tx.rows("step", other.id))}
    assert times(rows["Mix"]) == (at, NOW_TEXT)
    assert times(rows["Bake"]) == (NOW_TEXT, NOW_TEXT)
    # An arrange writes the rows it moves at the clock.
    parts = [json.dumps({"entity_key": key, "rank": rank, "heading": key}) for key, rank in (("Mix", "F"), ("Bake", "V"))]
    with_parts = g.engine.save(
        COOK, other.id, reverted.ref.version, {"part": KindEdits(upsert=parts)}, at=at, permissions=HELD
    )
    assert written() == [("upsert_row", False, at), ("upsert_row", False, at)]
    arranged = g.engine.arrange(COOK, other.id, with_parts.ref.version, "part", None, ["Bake", "Mix"])
    assert written() == [("upsert_row", False, None)]
    # A seal commits what the ref holds at the clock.
    sealed = g.engine.seal(COOK, other.id, arranged.ref.version)
    assert sealed.ref.sealed and sealed.commit is not None and sealed.commit.created_at == NOW_TEXT
    assert written() == [("insert_commit", None)]


CASES: List[Tuple[str, int, str]] = [
    ("1970-01-01T00:00:00Z", 0, "1970-01-01T00:00:00Z"),
    ("2001-02-03T04:05:06Z", 981_173_106_000_000, "2001-02-03T04:05:06Z"),
    ("2001-02-03T06:05:06+02:00", 981_173_106_000_000, "2001-02-03T04:05:06Z"),
    ("2001-02-02 23:05:06-05", 981_173_106_000_000, "2001-02-03T04:05:06Z"),
    ("2001-02-03T04:05:06.5Z", 981_173_106_500_000, "2001-02-03T04:05:06.5Z"),
    ("2001-02-03T04:05:06.000001Z", 981_173_106_000_001, "2001-02-03T04:05:06.000001Z"),
    # Digits past the microsecond are dropped, not rounded.
    ("2001-02-03T04:05:06.123456999Z", 981_173_106_123_456, "2001-02-03T04:05:06.123456Z"),
    ("2001-02-03T04:05:06.9999999Z", 981_173_106_999_999, "2001-02-03T04:05:06.999999Z"),
    ("1969-12-31T23:59:59.999999Z", -1, "1969-12-31T23:59:59.999999Z"),
    ("1969-12-31T23:59:59.9999999Z", -1, "1969-12-31T23:59:59.999999Z"),
    ("1969-12-31T23:59:58.5Z", -1_500_000, "1969-12-31T23:59:58.5Z"),
    ("1684-07-28T00:12:25.259009Z", -MAX_SAFE, "1684-07-28T00:12:25.259009Z"),
    ("2255-06-05T23:47:34.740991Z", MAX_SAFE, "2255-06-05T23:47:34.740991Z"),
]


@pytest.mark.parametrize("text,micros,canonical", CASES, ids=[c[0] for c in CASES])
def test_date_time_micros_reads_a_date_time_to_the_microsecond_and_micros_date_time_writes_it_back(
    text: str, micros: int, canonical: str
) -> None:
    assert date_time_micros(text) == micros
    assert micros_date_time(micros) == canonical


def test_date_time_micros_and_micros_date_time_refuse_what_they_cannot_read() -> None:
    refused: List[Any] = ["2001-02-03T04:05:06", "2001-02-03", "", "yesterday", "2001-13-01T00:00:00Z", 981173106, None]
    refused.append("2001-02-03T04:05:60Z")
    for value in refused:
        with pytest.raises(CanonicalError):
            date_time_micros(value)
    # Outside the microseconds the layout holds, the time is still exact.
    assert date_time_micros("1600-01-01T00:00:00Z") == -11_676_096_000_000_000
    assert date_time_micros("1600-01-01T00:00:00Z") < -MAX_SAFE
    assert date_time_micros("9999-12-31T23:59:59Z") > MAX_SAFE
    for micros in (MAX_SAFE + 1, -MAX_SAFE - 1):
        with pytest.raises(ValueError, match="more than 2\\^53 - 1"):
            micros_date_time(micros)
    for other in (0.5, True, "0"):
        with pytest.raises(TypeError):
            micros_date_time(other)  # type: ignore[arg-type]


def test_one_materialization_per_commit_and_transaction(open_graph: Callable[..., Graph]) -> None:
    graph = open_graph()
    engine = graph.engine
    main, draft = graph.lines()
    saved = engine.save(COOK, draft.id, draft.version, mix())
    engine.commit(COOK, draft.id, saved.ref.version)
    main = engine.merge(COOK, draft.id, main.id, main.version).ref
    assert main.head
    waiting = engine.branch(COOK, main.id, "waiting")
    update = engine.branch(COOK, main.id, "update")
    saved = engine.save(COOK, update.id, update.version, mix("Mix well"))
    graph.made.clear()

    def check(*commits: str) -> None:
        # Each tree holds one kind, so each takes one call to images.
        assert [args[0] for name, args in graph.made if name == "walk"] == list(commits)
        assert sum(name == "images" for name, _ in graph.made) == len(commits)
        graph.made.clear()

    updated = engine.commit(COOK, update.id, saved.ref.version, CommitOptions(tag=True))
    assert updated.ref.head
    check(main.head)
    moved = engine.merge(COOK, update.id, main.id, main.version)
    assert moved.ref.head
    check(main.head, updated.ref.head)
    rebased = engine.rebase(COOK, waiting.id, waiting.version)
    assert rebased.ref.base == moved.ref.head and rebased.commit is None
    check(main.head, moved.ref.head)

    for _ in range(2):
        assert engine.diff(main.head, main.head) == []
        check(main.head)
    # A public result is mutable and must not affect a later operation.
    engine.materialize(main.head).tree["step"].clear()
    check(main.head)
    assert len(engine.materialize(main.head).tree["step"]) == 1
    check(main.head)
