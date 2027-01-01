"""What every generated Python facade of a version graph shares (D19): the
typed operations over the engine and the Postgres adapter, and the
conversions between typed values and canonical rows. pygen writes one
subclass per graph beside the Python types (versiongraph_<name>.py): its
descriptor, its kinds, the columns each typed value's fields map to, and the
tree and edits types.

A typed value becomes a canonical row through the schema runtime's JSON
(``model_dump(mode="json", by_alias=True)`` of a generated pydantic model,
or a mapping keyed by JSON field name) and the canonical rules; a canonical
row becomes a typed value through the type's ``model_validate_json``, so an
instant comes back as a datetime. A value read back has its canonical form:
a UUID in base62, an instant in UTC, a time of day as HH:MM:SS, a duration
in the scalar core's form. A to-one relation is written as its target's key
and read back empty, since the row does not hold its target.

A merge's conflicts and resolutions name each unit by the typed value's
field, by its JSON name, as an edit and a tree's row do; the engine's name
it by column.
"""

import copy
import json
import threading
from dataclasses import dataclass, replace
from datetime import timedelta
from typing import Any, Callable, Dict, Generic, List, Mapping, Optional, Sequence, Tuple, TypeVar

from .canonical import canonical_row
from .contract import Finding
from .engine import (
    DEFAULT_DISCARD_GRACE,
    DEFAULT_SNAPSHOT_EVERY,
    DEFAULT_WALK_CEILING,
    Change,
    CommitOptions,
    CommitResult,
    Conflict,
    Engine,
    EntityChange,
    KindEdits,
    MergeResult,
    Resolution,
    SweepOptions,
    SweepReport,
    TreeResult,
    order_keys,
)
from . import errors as _errors
from .errors import *  # noqa: F401,F403
from .exactjson import dumps, loads
from .postgres import Client, PostgresAdapter, psycopg_client
from .storage import Commit, Ref, Release

__all__ = [
    "Column",
    "FacadeKind",
    "FacadeGraph",
    "TypedKindEdits",
    "TypedSaveResult",
    "TypedReleased",
    "TypedConflict",
    "TypedMergeResult",
    "TypedEntityChange",
    "VersionGraphFacade",
    "Change",
    "Client",
    "Commit",
    "CommitOptions",
    "CommitResult",
    "Conflict",
    "EntityChange",
    "Finding",
    "MergeResult",
    "Ref",
    "Release",
    "Resolution",
    "SweepOptions",
    "SweepReport",
    "DEFAULT_DISCARD_GRACE",
    "DEFAULT_SNAPSHOT_EVERY",
    "DEFAULT_WALK_CEILING",
    "order_keys",
    "psycopg_client",
]
__all__ += _errors.__all__

T = TypeVar("T")
TreeT = TypeVar("TreeT")
EditsT = TypeVar("EditsT")
FacadeT = TypeVar("FacadeT", bound="VersionGraphFacade[Any, Any]")


@dataclass(frozen=True)
class Column:
    """One column of a kind's canonical rows and the typed field that holds
    it, by the field's JSON name."""

    column: str
    field: str
    #: For a to-one relation, the target's key field: the typed field holds
    #: the target, and the column its key. A read leaves the field empty.
    relation_key: str = ""
    #: True for a column a typed upsert writes: every column but the row id,
    #: the version, the ref, the root, the tombstone and the audit columns,
    #: which the engine and its adapter write.
    write: bool = False


@dataclass(frozen=True)
class FacadeKind:
    """How a facade reads and writes one member kind."""

    #: The kind's name in the descriptor.
    kind: str
    #: The attribute of the graph's tree and edits that holds the kind.
    member: str
    #: Every column of the kind's rows, with the field it holds.
    columns: Tuple[Column, ...]
    #: The schema runtime's JSON, as text, to a typed value: a generated
    #: model's model_validate_json.
    parse: Callable[[str], Any]


@dataclass(frozen=True)
class FacadeGraph:
    """A generated facade's graph: its descriptor, schema epoch, snapshot
    interval, history actor setting, kinds, the tree type its reads return,
    built with a list per kind member, content_hash and findings, its import
    permission and its epoch steps."""

    descriptor: str
    schema_epoch: int
    snapshot_every: int
    history_actor_setting: str
    kinds: Tuple[FacadeKind, ...]
    tree: Callable[..., Any]
    #: The permission a write that names a time needs: a save's at, and a
    #: commit's or a merge's options.at, is held to the permissions passed
    #: with it. "" is none, and then no write takes a time.
    import_permission: str = ""
    #: The graph's epoch steps, as JSON, which a read of an older commit's
    #: tree passes through (the engine's epochs). "" is none.
    epochs: str = ""


@dataclass
class TypedKindEdits(Generic[T]):
    """One kind's edits of a ref, applied by a graph's save: every kind's
    upserts, then its deletes, then its unsets. upsert writes each value as
    the ref's override of its entity, found by its entity key; a value
    without one is a new entity, whose key the database generates. delete
    writes a row that deletes each entity on the ref. unset removes the
    ref's own row of each entity, so the ref reads the entity through its
    base again."""

    upsert: Sequence[T] = ()
    delete: Sequence[str] = ()
    unset: Sequence[str] = ()


@dataclass
class TypedSaveResult(Generic[TreeT]):
    """A saved ref at its new version and the rows save upserted, in edit
    order per kind."""

    ref: Ref
    saved: TreeT


@dataclass
class TypedReleased(Generic[TreeT]):
    """A root's release pointer and the tree of the commit it names."""

    release: Release
    tree: TreeT


@dataclass(frozen=True)
class TypedConflict:
    """One unit both sides of a merge changed differently. path names the
    unit by the typed value's field, by its JSON name, as an edit and a
    tree's row name it: a field (/contentHash), an entry of a keyed or JSON
    Schema field (/timings/bake), a group of fields the graph declares
    (/rating), or the whole entity (""), for an edit against a delete and
    for two edits of a kind that is one unit. base, ours and theirs are the
    unit's canonical values as JSON text, None where the unit is absent. A
    group's is the object of its fields, a to-one relation among them as the
    object that holds its key, as an upsert takes one, so a side's value is a
    resolution's as it stands. The whole entity's is its row keyed by field,
    as a tree's row is: its to-one relations are left out, and the kind's
    model reads it. fields lists the fields of a group, or of an entity that
    is one unit, that ours and theirs hold differently, and is None for any
    other conflict. The authors are each side's author column, as JSON
    text."""

    kind: str
    entity_key: str
    path: str
    base: Optional[str] = None
    ours: Optional[str] = None
    theirs: Optional[str] = None
    fields: Optional[List[str]] = None
    ours_author: Optional[str] = None
    theirs_author: Optional[str] = None


@dataclass
class TypedMergeResult:
    """The target of a merge, or the change set a rebase moved, and the
    commit written, with the conflicts left, each named by field. When
    conflicts is not empty nothing was written and ref is the ref as it
    was."""

    ref: Ref
    commit: Optional[Commit]
    conflicts: List[TypedConflict]


@dataclass(frozen=True)
class TypedEntityChange(Generic[T]):
    """One commit that changed an entity, what it did to it (operation is
    ADD, UPDATE or DELETE), and the entity's row as of the commit, typed as
    a tree's row of its kind is; None for a DELETE, and for a row version
    history no longer holds."""

    commit: Commit
    operation: str
    row: Optional[T] = None


class VersionGraphFacade(Generic[TreeT, EditsT]):
    """A version graph's typed operations over the engine and the Postgres
    adapter: refs that hold sparse override rows of each member kind,
    commits that pin the exact row versions a ref sealed, and merges between
    refs. A primary line takes writes only from merge; work happens on
    change sets, which rebase catches up with their parent. Each root's
    release pointer names one tagged commit. Every operation runs in one
    transaction of the client; every write but sweep records the facade's
    actor, and every write through a ref takes the ref's expected version
    and fails with VersionConflictError when the ref has moved on."""

    def __init__(self, graph: FacadeGraph, client: Client, *, actor: str = "", walk_ceiling: int = 0) -> None:
        """The graph over client. actor, a UUID, is who the facade's writes
        are recorded as; a write without one fails with NoActorError.
        walk_ceiling is how many commits a read walks before it fails with
        WalkCeilingError; 0 is DEFAULT_WALK_CEILING."""
        self._graph = graph
        self._client = client
        self._actor = actor
        self._by_kind = {k.kind: k for k in graph.kinds}
        # Each kind's columns by column name and by field name, the first
        # of a name winning.
        self._by_column: Dict[str, Dict[str, Column]] = {}
        self._by_field: Dict[str, Dict[str, Column]] = {}
        for k in graph.kinds:
            by_column = self._by_column.setdefault(k.kind, {})
            by_field = self._by_field.setdefault(k.kind, {})
            for c in k.columns:
                by_column.setdefault(c.column, c)
                by_field.setdefault(c.field, c)
        self._columns: Dict[str, Dict[str, str]] = {
            k["kind"]: k["columns"] for k in json.loads(graph.descriptor)["kinds"]
        }
        adapter = PostgresAdapter(graph.descriptor, history_actor_setting=graph.history_actor_setting)
        self._engine = Engine(
            graph.descriptor,
            adapter.storage(client),
            schema_epoch=graph.schema_epoch,
            snapshot_every=graph.snapshot_every,
            walk_ceiling=walk_ceiling,
            import_permission=graph.import_permission,
            epochs=graph.epochs or None,
        )

    @property
    def engine(self) -> Engine:
        """The engine the graph runs on."""
        return self._engine

    def with_actor(self: FacadeT, actor: str) -> FacadeT:
        """A copy of this graph whose writes record actor."""
        copied = copy.copy(self)
        copied._actor = actor
        return copied

    def with_walk_ceiling(self: FacadeT, n: int) -> FacadeT:
        """A copy of this graph that reads a commit's tree by walking at most
        n commits, and fails with WalkCeilingError past them."""
        copied = copy.copy(self)
        copied._engine = self._engine.with_walk_ceiling(n)
        return copied

    def create_primary(self, root: str, name: str) -> Ref:
        """Creates a primary line of root: a ref with no parent."""
        return self._engine.create_primary(self._actor, root, name)

    def branch(self, from_ref: str, name: str, base: Optional[str] = None) -> Ref:
        """Creates a change set of from_ref whose base is from_ref's head, or
        the commit base names: a commit of from_ref's root, so a change set
        can start at an older commit, and its merge is three-way against
        that commit. A base that does not exist is NotFoundError, and
        another root's RootMismatchError."""
        return self._engine.branch(self._actor, from_ref, name, base)

    def save(
        self,
        ref: str,
        version: int,
        edits: EditsT,
        *,
        at: Optional[str] = None,
        permissions: Sequence[str] = (),
    ) -> TypedSaveResult[TreeT]:
        """Applies edits to a change set at version: upserts, then deletes,
        then unsets, kind by kind. It refuses a sealed ref, and a primary
        line with PrimaryMergeOnlyError. at is the time of the rows it
        writes, for an import of history made elsewhere: the graph must have
        an import permission that permissions, the permissions the caller
        holds, cover, else the save is ImportForbiddenError; a time that is
        not a date-time with an offset, or is in the future, is
        InvalidTimeError. Without it the rows are written at the database's
        clock, and permissions is not read."""
        canonical: Dict[str, KindEdits] = {}
        for kind in self._graph.kinds:
            kind_edits = edits.get(kind.member) if isinstance(edits, Mapping) else getattr(edits, kind.member, None)
            if kind_edits is None:
                continue
            upsert = [self._row(kind, value) for value in kind_edits.upsert]
            if upsert or kind_edits.delete or kind_edits.unset:
                canonical[kind.kind] = KindEdits(upsert, list(kind_edits.delete), list(kind_edits.unset))
        saved = self._engine.save(self._actor, ref, version, canonical, at=at, permissions=permissions)
        return TypedSaveResult(saved.ref, self._tree(TreeResult(saved.saved, "", [])))

    def arrange(
        self, ref: str, version: int, kind: str, parent: Optional[str], keys: Sequence[str]
    ) -> TypedSaveResult[TreeT]:
        """Puts one parent's children of kind, named as the descriptor names
        it, in the order keys gives, on a change set at version. keys are the
        entity keys of every live child of parent in the ref's tree, in the
        order wanted; a parent of None is none: the rows of the kind that
        have no parent. The longest run of children already in order keeps
        its order keys, and each other child takes a new one between its
        neighbors', written as the ref's override of it. It returns the ref
        at its new version and the rows written, in the order wanted. The
        kind's order is a string key: the core refuses another with
        order_not_a_key, and a list that is not exactly the parent's live
        children with invalid_arrangement. It refuses a sealed ref, and a
        primary line with PrimaryMergeOnlyError."""
        saved = self._engine.arrange(self._actor, ref, version, kind, parent, keys)
        return TypedSaveResult(saved.ref, self._tree(TreeResult(saved.saved, "", [])))

    @staticmethod
    def order_keys(before: Optional[str], after: Optional[str], count: int) -> List[str]:
        """Makes count order keys that sort strictly between before and
        after, the start and the end when None: evenly spread, each as short
        as it can be. A row saved with one of them as its order reads between
        the rows that hold the bounds. It reads no ref and writes nothing."""
        return order_keys(before, after, count)

    def commit(self, ref: str, version: int, options: CommitOptions = CommitOptions()) -> CommitResult:
        """Composes a change set at version, diffs it against its last commit
        (or its base), writes a commit with a patch per changed entity and
        moves the ref's head. It raises NothingToCommitError when nothing
        changed, InvalidTreeError when the composed tree breaks the graph's
        rules, and PrimaryMergeOnlyError for a primary line. options.at is
        the commit's time, held to options.permissions as a save's is, and
        InvalidTimeError too when it is before the time of the ref's head,
        or of its base when the ref has no commit of its own."""
        return self._engine.commit(self._actor, ref, version, options)

    def seal(self, ref: str, version: int) -> CommitResult:
        """Commits a change set at version when it has changes, and seals it:
        the ref then refuses writes."""
        return self._engine.seal(self._actor, ref, version)

    def merge(
        self,
        source: str,
        target: str,
        target_version: int,
        resolutions: Sequence[Resolution] = (),
        options: CommitOptions = CommitOptions(),
    ) -> TypedMergeResult:
        """Merges source's head into target at target_version, against
        source's base. Without conflicts it writes the result onto target and
        commits it in the same transaction, with options' message and tag.
        With conflicts left after resolutions it returns them, each unit
        named by field, and writes nothing. A resolution's path is a
        conflict's: it names the unit by field, and the column's name is
        read too. A group's value is an object of each of the group's
        fields; the whole entity takes a side. It is the only write a
        primary line takes. options.at is the time of the commit and of the
        rows written onto target, held to options.permissions as a save's
        is, and InvalidTimeError too when it is before the time of target's
        head (or its base, with none) or of source's head."""
        merged = self._engine.merge(
            self._actor, source, target, target_version, [self._resolution(r) for r in resolutions], options
        )
        return self._merged(merged)

    def rebase(self, draft: str, version: int, resolutions: Sequence[Resolution] = ()) -> TypedMergeResult:
        """Moves a change set at version onto its parent's head: it merges
        the parent's head into the change set against the change set's base,
        with its composed tree, uncommitted work included, as ours. Without
        conflicts it rewrites the change set's rows over the new base, moves
        its base and commits on it after its previous head. With conflicts
        left after resolutions it returns them, each unit named by field as
        merge names it, and writes nothing. A primary line is
        NoParentError."""
        rebased = self._engine.rebase(self._actor, draft, version, [self._resolution(r) for r in resolutions])
        return self._merged(rebased)

    def revert(self, ref: str, version: int, to_commit: str) -> CommitResult:
        """Writes the rows that make a change set at version compose to the
        tree of to_commit, and commits them. History is never rewritten. A
        primary line is PrimaryMergeOnlyError: revert a change set of it and
        merge that."""
        return self._engine.revert(self._actor, ref, version, to_commit)

    def release(self, root: str, commit: str, version: int) -> Release:
        """Points root's release at commit, a tagged commit of root, fenced
        by the pointer's version: 0 for the root's first release. It writes
        no member rows, so a rollback is a release to an earlier tagged
        commit, and the pointer's history is the release log. An untagged
        commit is NotTaggedError. For each kind that keeps a released table
        it rewrites the root's rows there in the same transaction: it writes
        the rows the release adds or changes, with this commit and its
        sequence, and deletes the ones it removes."""
        return self._engine.release(self._actor, root, commit, version)

    def released(self, root: str) -> TypedReleased[TreeT]:
        """Reads root's release pointer and the tree of the commit it names:
        the released content. A root never released is NotFoundError."""
        read = self._engine.released(root)
        return TypedReleased(read.release, self._tree(read.tree))

    def materialize(self, commit: str) -> TreeT:
        """Reads a commit's tree: the nearest snapshot on its chain with each
        later commit's patches laid over it, the nearest winning and a DELETE
        removing the entity."""
        return self._tree(self._engine.materialize(commit))

    def compose(self, ref: str) -> TreeT:
        """Reads a ref's tree: its base commit's tree with the ref's own rows
        laid over it."""
        return self._tree(self._engine.compose(ref))

    def diff(self, from_commit: str, to_commit: str) -> List[Change]:
        """Lists the entities the trees of two commits differ on."""
        return self._engine.diff(from_commit, to_commit)

    def history(self, ref: str) -> List[Commit]:
        """Lists the commits a ref wrote, newest first."""
        return self._engine.history(ref)

    def entity_history(self, root: str, kind: str, key: str) -> List[TypedEntityChange[Any]]:
        """Lists the commits of root's primary line that changed the entity
        key of kind, named as the descriptor names it, newest first, each
        with what it did to the entity (ADD, UPDATE or DELETE) and the
        entity's row as of the commit, typed as the commit's tree holds it;
        a DELETE has none. It reads the line's commits, the entity's patches
        among them and the row versions they pin, and no tree. A root with
        no primary line, or an entity no commit changed, lists nothing."""
        changes = self._engine.entity_history(root, kind, key)
        member = self._by_kind.get(kind)
        return [
            TypedEntityChange(
                change.commit,
                change.operation,
                self._value(member, change.row) if change.row is not None and member is not None else None,
            )
            for change in changes
        ]

    def discard(self, ref: str, version: int) -> None:
        """Soft-deletes a ref at version, which frees its name."""
        self._engine.discard(self._actor, ref, version)

    def sweep(self, options: SweepOptions) -> SweepReport:
        """Runs one maintenance pass of the graph in a transaction of its
        own, as options.actor rather than the facade's actor, under the
        graph's sweep lock; while another pass holds the lock it does nothing
        and reports skipped. It discards change sets idle past
        options.abandon_after, deletes the member rows of refs discarded
        longer ago than options.discard_grace, prunes each kind's history
        past its retention while keeping every pinned row version. Set
        options.backfill_snapshots to scan commit history and repair missing
        snapshots."""
        return self._engine.sweep(options)

    def run_sweeper(
        self,
        interval: timedelta,
        options: SweepOptions,
        on_pass: Optional[Callable[[Optional[SweepReport], Optional[BaseException]], None]] = None,
        stop: Optional[threading.Event] = None,
    ) -> None:
        """Runs a sweep pass now and then once every interval until stop is
        set. One replica sweeps at a time: a pass that finds the sweep lock
        held is skipped. on_pass, when given, receives each pass's report or
        error; an error does not stop the sweeper."""
        self._engine.run_sweeper(interval, options, on_pass, stop)

    def _row(self, kind: FacadeKind, value: Any) -> str:
        """The canonical row of a typed value of kind, whose every written
        column holds the schema runtime's JSON of its field. The engine
        writes the id, root, ref, tombstone, version and audit columns, and a
        value without an entity key makes a new entity."""
        if hasattr(value, "model_dump"):
            fields = value.model_dump(mode="json", by_alias=True)
        elif isinstance(value, Mapping):
            fields = dict(value)
        else:
            raise TypeError(f"version graph: a {kind.kind} upsert is a model or a mapping, not {type(value).__name__}")
        row: Dict[str, Any] = {}
        for c in kind.columns:
            if not c.write:
                continue
            held = fields.get(c.field)
            if c.relation_key and isinstance(held, Mapping):
                held = held.get(c.relation_key)
            # An unset field is null: an optional field left out, or an
            # entity key left out, which makes a new entity.
            row[c.column] = held
        return canonical_row(self._columns[kind.kind], json.dumps(row, allow_nan=False))

    def _tree(self, result: TreeResult) -> TreeT:
        """Types a tree of canonical rows the engine returned."""
        members: Dict[str, List[Any]] = {k.member: [] for k in self._graph.kinds}
        for kind_name, rows in result.tree.items():
            kind = self._by_kind.get(kind_name)
            if kind is None:
                raise ValueError(f"version graph: the engine returned rows of an unknown kind {kind_name}")
            members[kind.member] = [self._value(kind, row) for row in rows]
        return self._graph.tree(content_hash=result.content_hash, findings=result.findings, **members)  # type: ignore[no-any-return]

    def _value(self, kind: FacadeKind, row: str) -> Any:
        """The typed value of a canonical row of kind: each column the row
        has, but a relation's, into its field."""
        columns = loads(row)
        fields = {c.field: columns[c.column] for c in kind.columns if not c.relation_key and c.column in columns}
        return kind.parse(dumps(fields))

    def _merged(self, merged: MergeResult) -> TypedMergeResult:
        """A merge's or a rebase's result, its conflicts named by field."""
        return TypedMergeResult(merged.ref, merged.commit, [self._conflict(c) for c in merged.conflicts])

    def _conflict(self, conflict: Conflict) -> TypedConflict:
        """A conflict the engine returned, named by field as a tree's row
        is: its path's column, the columns it lists, and the members of a
        group's value and of a whole entity's row. A unit under a column (a
        key of a keyed column, say) keeps its own names."""
        out = TypedConflict(
            conflict.kind,
            conflict.entity_key,
            conflict.path,
            conflict.base,
            conflict.ours,
            conflict.theirs,
            conflict.columns,
            conflict.ours_author,
            conflict.theirs_author,
        )
        by_column = self._by_column.get(conflict.kind)
        if by_column is None:
            return out
        token, rest = _split_path(conflict.path)
        column = by_column.get(token)
        named: Dict[str, Any] = {}
        if column is not None:
            named["path"] = _join_path(column.field, rest)
        else:
            # The whole entity (""), or a group: the value is an object of
            # columns.
            for side in ("base", "ours", "theirs"):
                value = getattr(conflict, side)
                if value is not None:
                    named[side] = _fields_of(by_column, value, conflict.path == "")
        if conflict.columns is not None:
            named["fields"] = [by_column[name].field if name in by_column else name for name in conflict.columns]
        return replace(out, **named)

    def _resolution(self, resolution: Resolution) -> Resolution:
        """The resolution the engine takes for a typed one: its path's field
        as the column it holds, and a group's value keyed by column. A path
        that names a column already, as the engine's conflicts do, is
        kept."""
        by_field = self._by_field.get(resolution.kind)
        by_column = self._by_column.get(resolution.kind)
        if by_field is None or by_column is None:
            return resolution
        token, rest = _split_path(resolution.path)
        column = by_field.get(token) or by_column.get(token)
        if column is not None:
            return replace(resolution, path=_join_path(column.column, rest))
        if resolution.value and resolution.path != "":
            return replace(resolution, value=_columns_of(by_field, by_column, resolution.value))
        return resolution


def _split_path(path: str) -> Tuple[str, str]:
    """A unit path's first reference token, unescaped (RFC 6901), and the
    rest of the path; two empty strings for the whole entity."""
    if not path.startswith("/"):
        return "", ""
    end = path.find("/", 1)
    token = path[1:] if end < 0 else path[1:end]
    return token.replace("~1", "/").replace("~0", "~"), "" if end < 0 else path[end:]


def _join_path(token: str, rest: str) -> str:
    """The unit path of a first reference token and the rest of a path."""
    return "/" + token.replace("~", "~0").replace("/", "~1") + rest


def _fields_of(by_column: Mapping[str, Column], text: str, row: bool) -> str:
    """An object of a kind's columns, as JSON text, keyed by field: a
    group's value, or with row set a whole entity's row. A to-one relation
    is the object that holds its key, as an upsert takes one; a row leaves
    it out, as a tree's row does. Its numbers keep their digits. Text that
    is not an object is returned as it is."""
    value = loads(text)
    if not isinstance(value, dict):
        return text
    out: Dict[str, Any] = {}
    for name, member in value.items():
        column = by_column.get(name)
        if column is None:
            out[name] = member
        elif not column.relation_key:
            out[column.field] = member
        elif not row:
            out[column.field] = None if member is None else {column.relation_key: member}
    return dumps(out)


def _columns_of(by_field: Mapping[str, Column], by_column: Mapping[str, Column], text: str) -> str:
    """_fields_of's inverse for a group's value: an object keyed by field,
    or by column already, as JSON text keyed by column."""
    value = loads(text)
    if not isinstance(value, dict):
        return text
    out: Dict[str, Any] = {}
    for name, member in value.items():
        column = by_field.get(name) or by_column.get(name)
        if column is None:
            out[name] = member
        elif column.relation_key and isinstance(member, dict):
            out[column.column] = member.get(column.relation_key)
        else:
            out[column.column] = member
    return dumps(out)
