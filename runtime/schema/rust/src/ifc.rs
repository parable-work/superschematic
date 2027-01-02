//! Pure, zero-I/O information-flow control (IFC) confidentiality lattice and
//! egress checker for `@agents` runs (#924).
//!
//! Confidentiality is modeled as a product lattice over:
//!
//! 1. A **reader-set lattice** [`ReaderSet<Principal>`] (`Everyone | Only(BTreeSet<Principal>)`)
//!    derived from `@audience` and freshly expanded `@teamMembers`.
//!    - `Everyone` is the bottom element (least confidential; identity for `join`).
//!    - `Only(L) join Only(R) = Only(L intersection R)` (derived output is readable
//!      only by principals authorized for every observed input).
//!    - `Only(S)` can flow to `Only(D)` iff `D.is_subset(S)` (destination adds zero
//!      new readers). `Only(_)` can never flow to `Everyone`.
//! 2. An optional **classification clearance vector** (`BTreeMap<PolicyName, LevelIndex>`)
//!    derived from ordered `@classificationPolicy` levels.
//!    - `join` takes component-wise maximum of level indices (monotonic high-water mark).
//!    - Flow requires destination level >= observed level for every policy.
//! 3. A **universe / tenant scope** (`Universe`):
//!    - Joining or flowing across distinct universes is rejected with
//!      [`EgressError::CrossUniverse`].
//!
//! This module performs no I/O and builds cleanly for both native targets and
//! `wasm32-unknown-unknown`.

use std::collections::{BTreeMap, BTreeSet};
use std::fmt;

use serde::{Deserialize, Serialize};
use serde_json::Value;

/// Current snapshot schema version for persisted `AgentRun.ifc_flow_state`.
pub const SNAPSHOT_VERSION: u32 = 1;

/// Default universe identifier for single-tenant deployments.
pub const DEFAULT_UNIVERSE: &str = "default";

/// Who may read data carrying a confidentiality label.
///
/// Forms a bounded lattice ordered by confidentiality (restriction):
/// - Bottom: `Everyone` (public within its universe)
/// - Top: `Only({})` (empty reader set; no principal is authorized for every source)
/// - Partial order: `a <= b` (`a.can_flow_to(b)`) means `b` is at least as restrictive
///   as `a` (every reader of `b` is also a reader of `a`).
#[derive(Debug, Clone, PartialEq, Eq, Hash)]
pub enum ReaderSet<P: Ord> {
    /// Readable by every principal in the universe.
    Everyone,
    /// Readable only by principals in the explicit set.
    Only(BTreeSet<P>),
}

impl<P: Ord + Clone> ReaderSet<P> {
    /// Bottom element: readable by everyone in the universe.
    pub fn everyone() -> Self {
        Self::Everyone
    }

    /// Restricted to the given principals.
    pub fn only(principals: impl IntoIterator<Item = P>) -> Self {
        Self::Only(principals.into_iter().collect())
    }

    /// Restricted to a single principal.
    pub fn single(principal: P) -> Self {
        let mut set = BTreeSet::new();
        set.insert(principal);
        Self::Only(set)
    }

    /// Top element: empty reader set (no principal may read without declassification).
    pub fn empty() -> Self {
        Self::Only(BTreeSet::new())
    }

    /// Returns true if the reader set is `Everyone`.
    pub fn is_everyone(&self) -> bool {
        matches!(self, Self::Everyone)
    }

    /// Returns true if the reader set is `Only({})` (empty intersection).
    pub fn is_empty(&self) -> bool {
        matches!(self, Self::Only(set) if set.is_empty())
    }

    /// Returns true if `principal` is admitted by this reader set.
    pub fn contains(&self, principal: &P) -> bool {
        match self {
            Self::Everyone => true,
            Self::Only(set) => set.contains(principal),
        }
    }

    /// Returns the explicit principal set if `Only`, or `None` if `Everyone`.
    pub fn principals(&self) -> Option<&BTreeSet<P>> {
        match self {
            Self::Everyone => None,
            Self::Only(set) => Some(set),
        }
    }

    /// Lattice join (least upper bound / combine confidentiality of two inputs).
    ///
    /// `Everyone` is identity; `Only(L) join Only(R) = Only(L intersection R)`.
    pub fn join(&self, other: &Self) -> Self {
        match (self, other) {
            (Self::Everyone, rhs) => rhs.clone(),
            (lhs, Self::Everyone) => lhs.clone(),
            (Self::Only(lhs), Self::Only(rhs)) => {
                Self::Only(lhs.intersection(rhs).cloned().collect())
            }
        }
    }

    /// Lattice meet (greatest lower bound / widen to union of readers).
    ///
    /// `Everyone` absorbs; `Only(L) meet Only(R) = Only(L union R)`.
    pub fn meet(&self, other: &Self) -> Self {
        match (self, other) {
            (Self::Everyone, _) | (_, Self::Everyone) => Self::Everyone,
            (Self::Only(lhs), Self::Only(rhs)) => Self::Only(lhs.union(rhs).cloned().collect()),
        }
    }

    /// Returns true iff data with reader set `self` may flow to a destination
    /// with reader set `dest` without adding any unauthorized readers.
    pub fn can_flow_to(&self, dest: &Self) -> bool {
        match (self, dest) {
            (Self::Everyone, _) => true,
            (Self::Only(_), Self::Everyone) => false,
            (Self::Only(src), Self::Only(dst)) => dst.is_subset(src),
        }
    }

    /// Returns the readers in `dest` that are not permitted by `self`, or `None`
    /// if `self.can_flow_to(dest)`. When `dest` is `Everyone` and `self` is `Only`,
    /// returns `Some(BTreeSet::new())` (unbounded widening).
    pub fn added_readers(&self, dest: &Self) -> Option<BTreeSet<P>> {
        match (self, dest) {
            (Self::Everyone, _) => None,
            (Self::Only(_), Self::Everyone) => Some(BTreeSet::new()),
            (Self::Only(src), Self::Only(dst)) => {
                let added: BTreeSet<P> = dst.difference(src).cloned().collect();
                if added.is_empty() {
                    None
                } else {
                    Some(added)
                }
            }
        }
    }
}

/// Ordered classification policy declared via `@classificationPolicy`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ClassificationPolicy {
    pub name: String,
    pub levels: Vec<String>,
}

impl ClassificationPolicy {
    /// Validates and constructs an ordered classification policy.
    pub fn new(name: impl Into<String>, levels: Vec<String>) -> Result<Self, PolicyError> {
        let name = name.into();
        if name.trim().is_empty() {
            return Err(PolicyError::InvalidPolicy(
                "classification policy name must not be empty".to_owned(),
            ));
        }
        if levels.is_empty() {
            return Err(PolicyError::InvalidPolicy(format!(
                "classification policy {name:?} must declare at least one level"
            )));
        }
        let mut seen = BTreeSet::new();
        for level in &levels {
            if level.trim().is_empty() {
                return Err(PolicyError::InvalidPolicy(format!(
                    "classification policy {name:?} contains an empty level name"
                )));
            }
            if !seen.insert(level.as_str()) {
                return Err(PolicyError::InvalidPolicy(format!(
                    "classification policy {name:?} lists level {level:?} more than once"
                )));
            }
        }
        Ok(Self { name, levels })
    }

    /// Returns the zero-based rank of `level` in this policy, if present.
    pub fn index_of(&self, level: &str) -> Option<usize> {
        self.levels.iter().position(|l| l == level)
    }

    /// Returns the level name at `index`, if in bounds.
    pub fn level_at(&self, index: usize) -> Option<&str> {
        self.levels.get(index).map(String::as_str)
    }
}

/// Collection of classification policies for resolving level names to indices.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct PolicyRegistry {
    policies: BTreeMap<String, ClassificationPolicy>,
}

impl PolicyRegistry {
    /// Creates an empty policy registry.
    pub fn new() -> Self {
        Self::default()
    }

    /// Registers a validated policy. Duplicate policy names are rejected.
    pub fn register(&mut self, policy: ClassificationPolicy) -> Result<(), PolicyError> {
        let validated = ClassificationPolicy::new(policy.name, policy.levels)?;
        if self.policies.contains_key(&validated.name) {
            return Err(PolicyError::DuplicatePolicy(validated.name));
        }
        self.policies.insert(validated.name.clone(), validated);
        Ok(())
    }

    /// Builds a registry from a slice of policies.
    pub fn from_policies(policies: Vec<ClassificationPolicy>) -> Result<Self, PolicyError> {
        let mut reg = Self::new();
        for policy in policies {
            reg.register(policy)?;
        }
        Ok(reg)
    }

    /// Looks up a policy by name.
    pub fn get(&self, name: &str) -> Option<&ClassificationPolicy> {
        self.policies.get(name)
    }

    /// Resolves a `(policy, level_name)` pair to its zero-based rank.
    pub fn resolve_level(&self, policy: &str, level: &str) -> Result<usize, PolicyError> {
        let def = self
            .policies
            .get(policy)
            .ok_or_else(|| PolicyError::UnknownPolicy(policy.to_owned()))?;
        def.index_of(level)
            .ok_or_else(|| PolicyError::UnknownLevel {
                policy: policy.to_owned(),
                level: level.to_owned(),
            })
    }

    /// Resolves a `(policy, level_index)` back to its human-readable level name, if known.
    pub fn level_name(&self, policy: &str, index: usize) -> Option<String> {
        self.policies
            .get(policy)
            .and_then(|p| p.level_at(index))
            .map(str::to_owned)
    }
}

/// Errors arising from invalid policy definitions or level lookups.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum PolicyError {
    InvalidPolicy(String),
    DuplicatePolicy(String),
    UnknownPolicy(String),
    UnknownLevel { policy: String, level: String },
    InvalidSnapshot(String),
}

impl fmt::Display for PolicyError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::InvalidPolicy(msg) => write!(f, "invalid classification policy: {msg}"),
            Self::DuplicatePolicy(name) => write!(f, "duplicate classification policy: {name}"),
            Self::UnknownPolicy(name) => write!(f, "unknown classification policy: {name}"),
            Self::UnknownLevel { policy, level } => {
                write!(
                    f,
                    "unknown level {level:?} in classification policy {policy:?}"
                )
            }
            Self::InvalidSnapshot(msg) => write!(f, "invalid IFC flow state snapshot: {msg}"),
        }
    }
}

impl std::error::Error for PolicyError {}

/// Confidentiality label combining a universe/tenant scope, a [`ReaderSet`],
/// and a normalized clearance vector (`policy -> level_index`, omitting zero).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ConfidentialityLabel<U = String, P: Ord = String> {
    pub universe: U,
    pub readers: ReaderSet<P>,
    pub clearances: BTreeMap<String, usize>,
}

impl<U: Eq + Clone + fmt::Display, P: Ord + Clone + fmt::Display> ConfidentialityLabel<U, P> {
    /// Public label within `universe` (`ReaderSet::Everyone`, no clearances).
    pub fn public(universe: U) -> Self {
        Self {
            universe,
            readers: ReaderSet::Everyone,
            clearances: BTreeMap::new(),
        }
    }

    /// Restricted label for an explicit set of principals within `universe`.
    pub fn restricted(universe: U, principals: impl IntoIterator<Item = P>) -> Self {
        Self {
            universe,
            readers: ReaderSet::only(principals),
            clearances: BTreeMap::new(),
        }
    }

    /// Restricted label for a single principal within `universe`.
    pub fn restricted_to(universe: U, principal: P) -> Self {
        Self {
            universe,
            readers: ReaderSet::single(principal),
            clearances: BTreeMap::new(),
        }
    }

    /// Constructs a label with explicit reader set and clearances (normalized so
    /// level index 0 is omitted).
    pub fn new(universe: U, readers: ReaderSet<P>, clearances: BTreeMap<String, usize>) -> Self {
        Self {
            universe,
            readers,
            clearances: normalize_clearances(clearances),
        }
    }

    /// Attaches a clearance level index for `policy`. Level index 0 clears the entry.
    pub fn with_clearance(mut self, policy: impl Into<String>, level_index: usize) -> Self {
        let policy = policy.into();
        if level_index == 0 {
            self.clearances.remove(&policy);
        } else {
            self.clearances.insert(policy, level_index);
        }
        self
    }

    /// Returns the level index for `policy` (0 when absent).
    pub fn clearance_of(&self, policy: &str) -> usize {
        self.clearances.get(policy).copied().unwrap_or(0)
    }

    /// Returns true if this label carries any confidentiality restriction
    /// (restricted reader set or non-zero clearance).
    pub fn is_confidential(&self) -> bool {
        !self.readers.is_everyone() || !self.clearances.is_empty()
    }

    /// Lattice join of two labels. Fails with [`EgressError::CrossUniverse`] if
    /// universes differ.
    pub fn join(&self, other: &Self) -> Result<Self, EgressError> {
        if self.universe != other.universe {
            return Err(EgressError::CrossUniverse {
                observed: self.universe.to_string(),
                destination: other.universe.to_string(),
            });
        }
        Ok(Self {
            universe: self.universe.clone(),
            readers: self.readers.join(&other.readers),
            clearances: join_clearances(&self.clearances, &other.clearances),
        })
    }

    /// Checks whether data labeled `self` may flow to a destination labeled `dest`.
    pub fn check_flow_to(
        &self,
        dest: &Self,
        policies: Option<&PolicyRegistry>,
    ) -> Result<(), EgressError> {
        if self.universe != dest.universe {
            return Err(EgressError::CrossUniverse {
                observed: self.universe.to_string(),
                destination: dest.universe.to_string(),
            });
        }
        if let Some(added) = self.readers.added_readers(&dest.readers) {
            return Err(EgressError::DestinationWidensReaders {
                added_readers: added.into_iter().map(|p| p.to_string()).collect(),
                destination_is_everyone: dest.readers.is_everyone(),
                empty_reader_set: self.readers.is_empty(),
            });
        }
        for (policy, &required_index) in &self.clearances {
            let destination_index = dest.clearance_of(policy);
            if destination_index < required_index {
                return Err(EgressError::ClassificationDowngrade {
                    policy: policy.clone(),
                    required_index,
                    destination_index,
                    required_level: policies.and_then(|r| r.level_name(policy, required_index)),
                    destination_level: policies
                        .and_then(|r| r.level_name(policy, destination_index)),
                });
            }
        }
        Ok(())
    }
}

/// Structured error returned when an information flow violates the lattice.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "code")]
pub enum EgressError {
    /// Observed inputs and destination belong to different universes / tenants.
    #[serde(rename = "cross_universe")]
    CrossUniverse {
        observed: String,
        destination: String,
    },
    /// Destination admits principals not authorized for all observed inputs.
    #[serde(rename = "egress_widens_readers")]
    DestinationWidensReaders {
        #[serde(rename = "addedReaders")]
        added_readers: Vec<String>,
        #[serde(rename = "destinationIsEveryone")]
        destination_is_everyone: bool,
        #[serde(rename = "emptyReaderSet")]
        empty_reader_set: bool,
    },
    /// Destination carries a lower classification level than observed inputs.
    #[serde(rename = "classification_downgrade")]
    ClassificationDowngrade {
        policy: String,
        #[serde(rename = "requiredIndex")]
        required_index: usize,
        #[serde(rename = "destinationIndex")]
        destination_index: usize,
        #[serde(
            rename = "requiredLevel",
            default,
            skip_serializing_if = "Option::is_none"
        )]
        required_level: Option<String>,
        #[serde(
            rename = "destinationLevel",
            default,
            skip_serializing_if = "Option::is_none"
        )]
        destination_level: Option<String>,
    },
}

impl EgressError {
    /// Stable wire error code matching HTTP RFC 9457 / `AgentsError`.
    pub fn code(&self) -> &'static str {
        match self {
            Self::CrossUniverse { .. } => "cross_universe",
            Self::DestinationWidensReaders { .. } => "egress_widens_readers",
            Self::ClassificationDowngrade { .. } => "classification_downgrade",
        }
    }
}

impl fmt::Display for EgressError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::CrossUniverse {
                observed,
                destination,
            } => write!(
                f,
                "cross-universe egress denied: observed universe {observed:?} cannot flow to {destination:?}"
            ),
            Self::DestinationWidensReaders {
                added_readers,
                destination_is_everyone,
                empty_reader_set,
            } => {
                if *empty_reader_set {
                    write!(
                        f,
                        "egress denied: observed inputs have an empty reader-set intersection; explicit declassification is required"
                    )
                } else if *destination_is_everyone {
                    write!(
                        f,
                        "egress denied: destination is readable by everyone, widening restricted readers"
                    )
                } else {
                    write!(
                        f,
                        "egress denied: destination widens readers with {}",
                        added_readers.join(", ")
                    )
                }
            }
            Self::ClassificationDowngrade {
                policy,
                required_index,
                destination_index,
                required_level,
                destination_level,
            } => {
                let req = required_level
                    .as_deref()
                    .map(|l| format!("{l} ({required_index})"))
                    .unwrap_or_else(|| required_index.to_string());
                let dst = destination_level
                    .as_deref()
                    .map(|l| format!("{l} ({destination_index})"))
                    .unwrap_or_else(|| destination_index.to_string());
                write!(
                    f,
                    "egress denied: classification downgrade on policy {policy:?} (required {req}, destination {dst})"
                )
            }
        }
    }
}

impl std::error::Error for EgressError {}

/// Provenance reference to a row, reveal, attachment, or search hit observed by a run.
#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord, Serialize, Deserialize)]
pub struct SourceRef {
    pub table: String,
    pub key: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub field: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub kind: Option<String>,
}

/// Candidate principal considered for routing a declassification approval.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ApproverCandidate {
    pub principal: String,
    #[serde(default)]
    pub clearances: BTreeMap<String, usize>,
}

/// Monotonic per-run confidentiality tracker persisted on `AgentRun.ifc_flow_state`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct FlowState {
    pub universe: Option<String>,
    pub readers: ReaderSet<String>,
    pub clearances: BTreeMap<String, usize>,
    pub sources: Vec<SourceRef>,
}

impl Default for FlowState {
    fn default() -> Self {
        Self::new(None)
    }
}

impl FlowState {
    /// Creates a clean (untainted) flow state, optionally bound to a universe.
    pub fn new(universe: Option<String>) -> Self {
        Self {
            universe,
            readers: ReaderSet::Everyone,
            clearances: BTreeMap::new(),
            sources: Vec::new(),
        }
    }

    /// Returns true if any restricted reader set or non-zero clearance has been observed.
    pub fn is_tainted(&self) -> bool {
        !self.readers.is_everyone() || !self.clearances.is_empty()
    }

    /// Monotonically observes a read label and optional source provenance.
    ///
    /// Fails with [`EgressError::CrossUniverse`] without mutating state if the
    /// observed label belongs to a different universe.
    pub fn observe(
        &mut self,
        label: &ConfidentialityLabel<String, String>,
        source: Option<SourceRef>,
    ) -> Result<(), EgressError> {
        if let Some(ref existing) = self.universe {
            if existing != &label.universe {
                return Err(EgressError::CrossUniverse {
                    observed: existing.clone(),
                    destination: label.universe.clone(),
                });
            }
        }
        if self.universe.is_none() {
            self.universe = Some(label.universe.clone());
        }
        self.readers = self.readers.join(&label.readers);
        self.clearances = join_clearances(&self.clearances, &label.clearances);
        if let Some(src) = source {
            if !self.sources.contains(&src) {
                self.sources.push(src);
            }
        }
        Ok(())
    }

    /// Returns the effective confidentiality label currently accumulated on this run.
    pub fn effective_label(&self) -> ConfidentialityLabel<String, String> {
        ConfidentialityLabel {
            universe: self
                .universe
                .clone()
                .unwrap_or_else(|| DEFAULT_UNIVERSE.to_owned()),
            readers: self.readers.clone(),
            clearances: self.clearances.clone(),
        }
    }

    /// Checks whether this run may write or send to `destination`.
    pub fn check_egress(
        &self,
        destination: &ConfidentialityLabel<String, String>,
        policies: Option<&PolicyRegistry>,
    ) -> Result<(), EgressError> {
        if let Some(ref observed) = self.universe {
            if observed != &destination.universe {
                return Err(EgressError::CrossUniverse {
                    observed: observed.clone(),
                    destination: destination.universe.clone(),
                });
            }
        }
        let observed_label = ConfidentialityLabel {
            universe: destination.universe.clone(),
            readers: self.readers.clone(),
            clearances: self.clearances.clone(),
        };
        observed_label.check_flow_to(destination, policies)
    }

    /// Filters candidate principals to those strictly authorized to approve a
    /// declassification for this run:
    /// - Must be inside the observed [`ReaderSet`] (returns empty when `Only({})`)
    /// - Must hold clearances >= observed level for every policy
    ///
    /// Output is sorted and deduplicated.
    pub fn eligible_approvers(&self, candidates: &[ApproverCandidate]) -> Vec<String> {
        let mut eligible = BTreeSet::new();
        for candidate in candidates {
            if !self.readers.contains(&candidate.principal) {
                continue;
            }
            let cleared = self.clearances.iter().all(|(policy, &req_idx)| {
                candidate.clearances.get(policy).copied().unwrap_or(0) >= req_idx
            });
            if cleared {
                eligible.insert(candidate.principal.clone());
            }
        }
        eligible.into_iter().collect()
    }

    /// Converts this flow state into its canonical serializable JSON snapshot.
    pub fn to_snapshot(&self) -> FlowStateSnapshot {
        FlowStateSnapshot {
            version: SNAPSHOT_VERSION,
            universe: self.universe.clone(),
            readers: ReaderSetSnapshot::from_reader_set(&self.readers),
            clearances: normalize_clearances(self.clearances.clone()),
            sources: self.sources.clone(),
        }
    }

    /// Reconstructs a flow state from its persisted JSON snapshot.
    pub fn from_snapshot(snapshot: FlowStateSnapshot) -> Result<Self, PolicyError> {
        if snapshot.version != SNAPSHOT_VERSION {
            return Err(PolicyError::InvalidSnapshot(format!(
                "unsupported snapshot version {}, expected {}",
                snapshot.version, SNAPSHOT_VERSION
            )));
        }
        let mut dedup_sources = Vec::with_capacity(snapshot.sources.len());
        for src in snapshot.sources {
            if !dedup_sources.contains(&src) {
                dedup_sources.push(src);
            }
        }
        Ok(Self {
            universe: snapshot.universe,
            readers: snapshot.readers.into_reader_set(),
            clearances: normalize_clearances(snapshot.clearances),
            sources: dedup_sources,
        })
    }

    /// Parses an optional JSON column (`AgentRun.ifcFlowState`) into a [`FlowState`].
    pub fn parse_value(raw: Option<&Value>) -> Result<Self, PolicyError> {
        match raw {
            None | Some(Value::Null) => Ok(Self::default()),
            Some(Value::String(s)) => {
                let trimmed = s.trim();
                if trimmed.is_empty() || trimmed == "null" {
                    return Ok(Self::default());
                }
                let snap: FlowStateSnapshot = serde_json::from_str(trimmed)
                    .map_err(|e| PolicyError::InvalidSnapshot(e.to_string()))?;
                Self::from_snapshot(snap)
            }
            Some(val) => {
                let snap: FlowStateSnapshot = serde_json::from_value(val.clone())
                    .map_err(|e| PolicyError::InvalidSnapshot(e.to_string()))?;
                Self::from_snapshot(snap)
            }
        }
    }
}

/// Canonical JSON representation of [`ReaderSet<String>`].
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "kind")]
pub enum ReaderSetSnapshot {
    #[serde(rename = "everyone")]
    Everyone,
    #[serde(rename = "only")]
    Only { principals: Vec<String> },
}

impl ReaderSetSnapshot {
    pub fn from_reader_set(rs: &ReaderSet<String>) -> Self {
        match rs {
            ReaderSet::Everyone => Self::Everyone,
            ReaderSet::Only(set) => Self::Only {
                principals: set.iter().cloned().collect(),
            },
        }
    }

    pub fn into_reader_set(self) -> ReaderSet<String> {
        match self {
            Self::Everyone => ReaderSet::Everyone,
            Self::Only { principals } => ReaderSet::only(principals),
        }
    }
}

/// Canonical JSON snapshot persisted on `AgentRun.ifc_flow_state` and passed
/// across WASM/cgo boundaries.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct FlowStateSnapshot {
    pub version: u32,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub universe: Option<String>,
    pub readers: ReaderSetSnapshot,
    #[serde(default)]
    pub clearances: BTreeMap<String, usize>,
    #[serde(default)]
    pub sources: Vec<SourceRef>,
}

/// JSON input representation of a confidentiality label for ABI calls.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct LabelSnapshot {
    pub universe: String,
    pub readers: ReaderSetSnapshot,
    #[serde(default)]
    pub clearances: BTreeMap<String, usize>,
    /// Optional named clearances (`policy -> levelName`), resolved using `policies`.
    #[serde(
        rename = "clearanceLevels",
        default,
        skip_serializing_if = "BTreeMap::is_empty"
    )]
    pub clearance_levels: BTreeMap<String, String>,
}

impl LabelSnapshot {
    pub fn into_label(
        self,
        policies: Option<&PolicyRegistry>,
    ) -> Result<ConfidentialityLabel<String, String>, PolicyError> {
        let mut clearances = normalize_clearances(self.clearances);
        for (policy, level_name) in self.clearance_levels {
            let reg = policies.ok_or_else(|| PolicyError::UnknownPolicy(policy.clone()))?;
            let idx = reg.resolve_level(&policy, &level_name)?;
            if idx > 0 {
                let entry = clearances.entry(policy).or_insert(0);
                if idx > *entry {
                    *entry = idx;
                }
            }
        }
        Ok(ConfidentialityLabel::new(
            self.universe,
            self.readers.into_reader_set(),
            clearances,
        ))
    }

    pub fn from_label(label: &ConfidentialityLabel<String, String>) -> Self {
        Self {
            universe: label.universe.clone(),
            readers: ReaderSetSnapshot::from_reader_set(&label.readers),
            clearances: normalize_clearances(label.clearances.clone()),
            clearance_levels: BTreeMap::new(),
        }
    }
}

/// JSON request envelope for the WASM/cgo `rules_ifc` ABI entrypoint.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "op")]
pub enum IfcCommand {
    #[serde(rename = "observe")]
    Observe {
        #[serde(default)]
        state: Option<FlowStateSnapshot>,
        label: LabelSnapshot,
        #[serde(default)]
        source: Option<SourceRef>,
        #[serde(default)]
        policies: Vec<ClassificationPolicy>,
    },
    #[serde(rename = "check_egress")]
    CheckEgress {
        #[serde(default)]
        state: Option<FlowStateSnapshot>,
        destination: LabelSnapshot,
        #[serde(default)]
        policies: Vec<ClassificationPolicy>,
    },
    #[serde(rename = "eligible_approvers")]
    EligibleApprovers {
        #[serde(default)]
        state: Option<FlowStateSnapshot>,
        #[serde(default)]
        candidates: Vec<ApproverCandidate>,
    },
    #[serde(rename = "join")]
    Join {
        left: LabelSnapshot,
        right: LabelSnapshot,
        #[serde(default)]
        policies: Vec<ClassificationPolicy>,
    },
}

/// Evaluates a JSON-encoded [`IfcCommand`] and returns a JSON response value.
///
/// Protocol/input errors return `Err((code, message))`; lattice refusals return
/// `Ok({"ok": false, "error": EgressError})`.
pub fn evaluate_command_json(input: &[u8]) -> Result<Value, (&'static str, String)> {
    let cmd: IfcCommand =
        serde_json::from_slice(input).map_err(|e| ("invalid_json", format!("ifc: {e}")))?;
    evaluate_command(cmd).map_err(|e| ("invalid_input", format!("ifc: {e}")))
}

/// Evaluates a typed [`IfcCommand`] and returns its canonical JSON value.
pub fn evaluate_command(cmd: IfcCommand) -> Result<Value, PolicyError> {
    match cmd {
        IfcCommand::Observe {
            state,
            label,
            source,
            policies,
        } => {
            let registry = if policies.is_empty() {
                None
            } else {
                Some(PolicyRegistry::from_policies(policies)?)
            };
            let mut flow = match state {
                Some(snap) => FlowState::from_snapshot(snap)?,
                None => FlowState::default(),
            };
            let resolved = label.into_label(registry.as_ref())?;
            match flow.observe(&resolved, source) {
                Ok(()) => Ok(serde_json::json!({
                    "ok": true,
                    "state": flow.to_snapshot(),
                })),
                Err(err) => Ok(serde_json::json!({
                    "ok": false,
                    "error": err,
                })),
            }
        }
        IfcCommand::CheckEgress {
            state,
            destination,
            policies,
        } => {
            let registry = if policies.is_empty() {
                None
            } else {
                Some(PolicyRegistry::from_policies(policies)?)
            };
            let flow = match state {
                Some(snap) => FlowState::from_snapshot(snap)?,
                None => FlowState::default(),
            };
            let dest = destination.into_label(registry.as_ref())?;
            match flow.check_egress(&dest, registry.as_ref()) {
                Ok(()) => Ok(serde_json::json!({ "ok": true })),
                Err(err) => Ok(serde_json::json!({
                    "ok": false,
                    "error": err,
                })),
            }
        }
        IfcCommand::EligibleApprovers { state, candidates } => {
            let flow = match state {
                Some(snap) => FlowState::from_snapshot(snap)?,
                None => FlowState::default(),
            };
            let approvers = flow.eligible_approvers(&candidates);
            Ok(serde_json::json!({
                "ok": true,
                "approvers": approvers,
            }))
        }
        IfcCommand::Join {
            left,
            right,
            policies,
        } => {
            let registry = if policies.is_empty() {
                None
            } else {
                Some(PolicyRegistry::from_policies(policies)?)
            };
            let l = left.into_label(registry.as_ref())?;
            let r = right.into_label(registry.as_ref())?;
            match l.join(&r) {
                Ok(joined) => Ok(serde_json::json!({
                    "ok": true,
                    "label": LabelSnapshot::from_label(&joined),
                })),
                Err(err) => Ok(serde_json::json!({
                    "ok": false,
                    "error": err,
                })),
            }
        }
    }
}

fn normalize_clearances(map: BTreeMap<String, usize>) -> BTreeMap<String, usize> {
    map.into_iter().filter(|(_, idx)| *idx > 0).collect()
}

fn join_clearances(
    lhs: &BTreeMap<String, usize>,
    rhs: &BTreeMap<String, usize>,
) -> BTreeMap<String, usize> {
    let mut out = normalize_clearances(lhs.clone());
    for (policy, &idx) in rhs {
        if idx > 0 {
            let entry = out.entry(policy.clone()).or_insert(0);
            if idx > *entry {
                *entry = idx;
            }
        }
    }
    out
}
