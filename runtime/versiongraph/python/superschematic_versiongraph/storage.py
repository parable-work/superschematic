"""The seam between the version-graph engine and the database that holds a
graph (D19): the operations a storage adapter implements, and the values
they take and return. The Python counterpart of the Go module's package
``storage``.

The engine reaches storage only through this protocol, and asks for one
transaction per operation. Every row an adapter returns, live or from
history, is a canonical row (runtime/versiongraph/README.md, "Canonical
rows") as JSON text, so its numbers keep their digits. Every row the engine
hands an adapter is canonical too, and every id, of a ref, a commit, a root,
a row or an actor, is a UUID in its canonical form (base62).

The module imports nothing but the errors, so an adapter can implement it
without loading the core.
"""

from dataclasses import dataclass
from datetime import timedelta
from typing import Callable, List, Mapping, Optional, Protocol, Sequence, TypeVar

from .errors import NameTakenError, NotFoundError, VersionConflictError

__all__ = [
    "NotFoundError",
    "VersionConflictError",
    "NameTakenError",
    "Storage",
    "Tx",
    "Ref",
    "NewRef",
    "RefUpdate",
    "RowWrite",
    "Pin",
    "Commit",
    "NewCommit",
    "Patch",
    "SnapshotEntry",
    "CommitNode",
    "Release",
    "ReleaseWrite",
    "ReleasedWrite",
]

T = TypeVar("T")


@dataclass(frozen=True)
class Ref:
    """A ref's graph columns. An absent reference is None."""

    id: str
    root: str
    parent: Optional[str]
    base: Optional[str]
    head: Optional[str]
    name: str
    sealed: bool
    #: True once the ref is soft-deleted.
    discarded: bool
    version: int


@dataclass(frozen=True)
class NewRef:
    """A ref to write: a primary line when parent is None, else a change set
    of parent whose base is base (None for none)."""

    root: str
    parent: Optional[str]
    base: Optional[str]
    name: str
    actor: str


@dataclass(frozen=True)
class RefUpdate:
    """Changes a ref at version: moves the head to head and the base to base
    (each unless it is None), seals the ref when seal is set, and bumps its
    version in any case."""

    id: str
    version: int
    head: Optional[str]
    base: Optional[str]
    seal: bool
    actor: str


@dataclass(frozen=True)
class RowWrite:
    """A row to write onto a ref. The adapter writes ref, root and tombstone
    into the row's ref, root and tombstone columns, and actor and the time
    into its audit columns, whatever the row says; it never writes the row's
    id or version columns. A column the row lacks keeps its stored value on
    an update and its default on an insert; a row without an entity key is a
    new entity, whose key the database generates.

    The time is at when the write names one, else the storage's clock: the
    row's updated_at, and its created_at when the write creates the ref's
    row of the entity (an update keeps the created_at the row has). The
    history image of the write is recorded at the storage's clock either
    way."""

    ref: str
    root: str
    #: The canonical row, as JSON text.
    row: str
    tombstone: bool
    actor: str
    #: The time the row is written at: a canonical dateTime, to the
    #: microsecond. None, or "", is the storage's clock.
    at: Optional[str] = None


@dataclass(frozen=True)
class Pin:
    """One row version: the row's id and its version."""

    id: str
    version: int


@dataclass
class Commit:
    """A commit."""

    id: str
    root: str
    ref: str
    #: None for a commit with no parent.
    parent: Optional[str]
    #: "" for none.
    message: str
    schema_epoch: int
    content_hash: str
    #: None for an untagged commit.
    sequence: Optional[int]
    #: The commit's time as a canonical dateTime.
    created_at: str
    created_by: str
    #: True when the commit has a snapshot.
    snapshot: bool


@dataclass(frozen=True)
class NewCommit:
    """A commit to write."""

    root: str
    ref: str
    parent: Optional[str]
    message: str
    schema_epoch: int
    content_hash: str
    sequence: Optional[int]
    actor: str
    #: The commit's time, its created_at: a canonical dateTime, to the
    #: microsecond. None, or "", is the storage's clock.
    created_at: Optional[str] = None


@dataclass(frozen=True)
class Patch:
    """One entity a commit changed, pinned to the row version it sealed.
    operation is ADD, UPDATE or DELETE; commit is set on a patch read back
    and "" on one to write."""

    commit: str
    kind: str
    entity_key: str
    entity_id: str
    entity_version: int
    operation: str


@dataclass(frozen=True)
class SnapshotEntry:
    """One entity of a snapshotted commit's tree, pinned to the row version
    the tree holds."""

    kind: str
    entity_key: str
    entity_id: str
    entity_version: int


@dataclass(frozen=True)
class CommitNode:
    """One commit of the graph as a sweep reads it: its parent (None for
    none), and whether it is tagged and has a snapshot."""

    id: str
    parent: Optional[str]
    tagged: bool
    snapshot: bool


@dataclass(frozen=True)
class Release:
    """A root's release pointer: the commit it names, fenced by its
    version."""

    id: str
    root: str
    commit: str
    version: int


@dataclass(frozen=True)
class ReleaseWrite:
    """Points a root's release at commit, fenced by version (0 for the
    root's first pointer)."""

    root: str
    commit: str
    version: int
    actor: str


@dataclass(frozen=True)
class ReleasedWrite:
    """What a release writes of one kind into its released table (D139): the
    root, the commit released and its sequence, the canonical rows (JSON
    text) the release adds or changes, and the entity keys it removes.
    replace is set for a root's first release and for a release of the
    commit already released, which rewrite every row of the root."""

    root: str
    commit: str
    sequence: int
    replace: bool = False
    upsert: Sequence[str] = ()
    delete: Sequence[str] = ()


class Tx(Protocol):
    """One transaction's view of a graph: the operations the engine builds
    every graph operation from."""

    def create_ref(self, ref: NewRef) -> Ref:
        """Writes a ref and returns it. A root that already has a live ref of
        the name is NameTakenError."""
        ...

    def read_ref(self, id: str) -> Ref:
        """Reads a ref, a discarded one included. A ref that does not exist
        is NotFoundError."""
        ...

    def lock_ref(self, id: str) -> Ref:
        """Reads a ref as read_ref does and locks it until the transaction
        ends."""
        ...

    def update_ref(self, update: RefUpdate) -> Ref:
        """Moves a ref's head or base, seals it, or only bumps its version,
        fenced by the version it expects. Returns the ref as written, or
        raises VersionConflictError."""
        ...

    def discard_ref(self, id: str, version: int, actor: str) -> None:
        """Soft-deletes a live ref at the version it expects, or raises
        VersionConflictError and leaves the transaction usable."""
        ...

    def rows(self, kind: str, ref: str) -> List[str]:
        """Reads every row a ref holds of one kind, tombstones included, in
        no particular order."""
        ...

    def upsert_row(self, kind: str, write: RowWrite) -> str:
        """Writes a row as the ref's row of its entity: an update of the
        ref's row of the entity when it has one, else a new row, at the time
        the write names (write.at) or, with none, at the storage's clock.
        Returns the row as stored."""
        ...

    def remove_row(self, kind: str, ref: str, entity_key: str, actor: str) -> bool:
        """Hard-deletes the ref's row of an entity, recording actor as the
        delete's actor in history. Reports whether there was one."""
        ...

    def images(self, kind: str, pins: Sequence[Pin]) -> List[str]:
        """Reads the history images of row versions. A pin whose image
        history no longer holds is left out."""
        ...

    def recorded_images(self, kind: str, columns: Mapping[str, str], pins: Sequence[Pin]) -> List[str]:
        """Reads what images reads, for rows an epoch step brings to the
        kind's shape afterwards, so an image of an older shape reads too.
        columns are the classes to read an image's columns by, each the class
        of the column the steps leave its value in. A column columns lacks,
        and a value its class refuses, have the JSON history holds."""
        ...

    def read_commit(self, id: str) -> Commit:
        """Reads a commit, or raises NotFoundError."""
        ...

    def insert_commit(self, commit: NewCommit) -> Commit:
        """Writes a commit, at the time it names (commit.created_at) or,
        with none, at the storage's clock, and returns it."""
        ...

    def insert_patches(self, commit: str, patches: Sequence[Patch]) -> None:
        """Writes a commit's patches."""
        ...

    def walk(self, commit: str, limit: int) -> List[Commit]:
        """Reads a commit and its parents, nearest first, at most limit of
        them, and stops after the first that has a snapshot. A commit that
        does not exist reads as no commits."""
        ...

    def ref_commits(self, ref: str, head: str, limit: int) -> List[Commit]:
        """Reads head and the parents of it that ref wrote, nearest first, at
        most limit of them."""
        ...

    def primary_refs(self, root: str) -> List[Ref]:
        """Reads a root's primary lines: its refs with no parent that are not
        discarded, in the order they were created."""
        ...

    def entity_patches(self, commits: Sequence[str], kind: str, entity_key: str) -> List[Patch]:
        """Reads the patches of one entity among commits, in no particular
        order: at most one a commit."""
        ...

    def patches(self, commits: Sequence[str]) -> List[Patch]:
        """Reads every patch of the commits."""
        ...

    def next_sequence(self, root: str) -> int:
        """Locks the root against other taggers until the transaction ends,
        and returns the root's next published sequence."""
        ...

    def snapshot(self, commit: str) -> List[SnapshotEntry]:
        """Reads a commit's snapshot: its full pin set, in no particular
        order. A commit without one reads as no entries."""
        ...

    def insert_snapshot(self, commit: str, entries: Sequence[SnapshotEntry]) -> None:
        """Writes a commit's snapshot."""
        ...

    def commits(self) -> List[CommitNode]:
        """Reads every commit of the graph, in no particular order, with
        whether each is tagged and snapshotted."""
        ...

    def read_release(self, root: str) -> Release:
        """Reads a root's release pointer, or raises NotFoundError when the
        root has none."""
        ...

    def write_release(self, write: ReleaseWrite) -> Release:
        """Points a root's release at a commit, fenced by the pointer's
        version: version 0 writes the root's first pointer, and any other
        moves the pointer at that version. A pointer at another version, or
        one that already exists when version is 0, is VersionConflictError.
        Returns the pointer as written."""
        ...

    def write_released(self, kind: str, write: ReleasedWrite) -> None:
        """Rewrites one kind's rows of a root in the kind's released table
        (D139): with replace it deletes every row of the root first; it
        deletes the entities delete names, then writes each row of upsert,
        by entity key, with the release's commit and sequence. A kind whose
        descriptor names no released table is refused."""
        ...

    def prune(self, kind: str, retention_days: int, batch_size: int) -> int:
        """Deletes the history images of one kind older than retention_days
        (0 for the kind's declared retention), keeping every image a patch or
        a snapshot pins, at most batch_size of them (0 for no limit). Returns
        how many it deleted."""
        ...

    def discarded_refs(self, grace: timedelta) -> List[Ref]:
        """Reads refs past the grace period with member rows left to collect."""
        ...

    def idle_drafts(self, idle: timedelta) -> List[Ref]:
        """Reads the live change sets whose last write is older than idle."""
        ...

    def remove_ref_rows(self, kind: str, ref: str, actor: str) -> int:
        """Hard-deletes every row a ref holds of one kind, recording actor as
        each delete's actor in history. Returns how many it deleted."""
        ...

    def sweep_lock(self) -> bool:
        """Takes the graph's sweep lock until the transaction ends. Reports
        False, without waiting, when another transaction holds it."""
        ...


class Storage(Protocol):
    """Holds one version graph. An adapter builds it from the graph's
    descriptor."""

    def transact(self, fn: Callable[[Tx], T]) -> T:
        """Runs fn in one transaction. It commits when fn returns and rolls
        back when it raises, raising fn's error."""
        ...
