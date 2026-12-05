//! Pure, zero-I/O information-flow control (IFC) confidentiality lattice,
//! egress checker, and sandbox boundary validator for `@agents` runs (#924).
//!
//! Mirrors `runtime/engine/rust/ifc` (`superschematic-ifc`), TypeScript's
//! `runtime/http/typescript/src/ifc.ts`, and Go's `runtime/http/go/ifc`,
//! held byte-identical via `runtime/http/testdata/ifc_parity.json`.

use std::collections::{BTreeMap, BTreeSet};
use std::fmt;

use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

/// Current snapshot schema version for persisted `AgentRun.ifcFlowState`.
pub const SNAPSHOT_VERSION: u32 = 1;

/// Default universe identifier for single-tenant deployments.
pub const DEFAULT_UNIVERSE: &str = "default";

/// Enforcement mode for IFC egress checks on an agent definition.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub enum IfcMode {
    #[serde(rename = "enforce")]
    Enforce,
    #[serde(rename = "ask-declassify")]
    AskDeclassify,
    #[serde(rename = "audit-only")]
    AuditOnly,
}

impl IfcMode {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Enforce => "enforce",
            Self::AskDeclassify => "ask-declassify",
            Self::AuditOnly => "audit-only",
        }
    }

    pub fn parse(text: &str) -> Option<Self> {
        match text {
            "enforce" => Some(Self::Enforce),
            "ask-declassify" => Some(Self::AskDeclassify),
            "audit-only" => Some(Self::AuditOnly),
            _ => None,
        }
    }
}

/// Who may read data carrying a confidentiality label.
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

    /// Top element: empty reader set.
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

    /// Lattice join: `Everyone` is identity; `Only(L) join Only(R) = Only(L intersection R)`.
    pub fn join(&self, other: &Self) -> Self {
        match (self, other) {
            (Self::Everyone, rhs) => rhs.clone(),
            (lhs, Self::Everyone) => lhs.clone(),
            (Self::Only(lhs), Self::Only(rhs)) => {
                Self::Only(lhs.intersection(rhs).cloned().collect())
            }
        }
    }

    /// Lattice meet: `Everyone` absorbs; `Only(L) meet Only(R) = Only(L union R)`.
    pub fn meet(&self, other: &Self) -> Self {
        match (self, other) {
            (Self::Everyone, _) | (_, Self::Everyone) => Self::Everyone,
            (Self::Only(lhs), Self::Only(rhs)) => Self::Only(lhs.union(rhs).cloned().collect()),
        }
    }

    /// Returns true iff `self` may flow to `dest` without adding unauthorized readers.
    pub fn can_flow_to(&self, dest: &Self) -> bool {
        match (self, dest) {
            (Self::Everyone, _) => true,
            (Self::Only(_), Self::Everyone) => false,
            (Self::Only(src), Self::Only(dst)) => dst.is_subset(src),
        }
    }

    /// Returns readers in `dest` not permitted by `self`, or `None` if flow is allowed.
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
    pub fn new() -> Self {
        Self::default()
    }

    pub fn register(&mut self, policy: ClassificationPolicy) -> Result<(), PolicyError> {
        let validated = ClassificationPolicy::new(policy.name, policy.levels)?;
        if self.policies.contains_key(&validated.name) {
            return Err(PolicyError::DuplicatePolicy(validated.name));
        }
        self.policies.insert(validated.name.clone(), validated);
        Ok(())
    }

    pub fn from_policies(policies: Vec<ClassificationPolicy>) -> Result<Self, PolicyError> {
        let mut reg = Self::new();
        for policy in policies {
            reg.register(policy)?;
        }
        Ok(reg)
    }

    pub fn get(&self, name: &str) -> Option<&ClassificationPolicy> {
        self.policies.get(name)
    }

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

/// Table-level `@classification` binding configuration.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TableClassification {
    pub policy: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub field: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub level: Option<String>,
    #[serde(default)]
    pub monotonic: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub override_permission: Option<String>,
}

/// Confidentiality label combining a universe/tenant scope, a [`ReaderSet`],
/// and a normalized clearance vector (`policy -> level_index`, omitting zero).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ConfidentialityLabel<U = String, P: Ord = String> {
    pub universe: U,
    pub readers: ReaderSet<P>,
    pub clearances: BTreeMap<String, usize>,
}

impl<U: Eq + Clone + fmt::Display, P: Ord + Clone + fmt::Display> ConfidentialityLabel<U, P> {
    pub fn public(universe: U) -> Self {
        Self {
            universe,
            readers: ReaderSet::Everyone,
            clearances: BTreeMap::new(),
        }
    }

    pub fn restricted(universe: U, principals: impl IntoIterator<Item = P>) -> Self {
        Self {
            universe,
            readers: ReaderSet::only(principals),
            clearances: BTreeMap::new(),
        }
    }

    pub fn restricted_to(universe: U, principal: P) -> Self {
        Self {
            universe,
            readers: ReaderSet::single(principal),
            clearances: BTreeMap::new(),
        }
    }

    pub fn new(universe: U, readers: ReaderSet<P>, clearances: BTreeMap<String, usize>) -> Self {
        Self {
            universe,
            readers,
            clearances: normalize_clearances(clearances),
        }
    }

    pub fn with_clearance(mut self, policy: impl Into<String>, level_index: usize) -> Self {
        let policy = policy.into();
        if level_index == 0 {
            self.clearances.remove(&policy);
        } else {
            self.clearances.insert(policy, level_index);
        }
        self
    }

    pub fn clearance_of(&self, policy: &str) -> usize {
        self.clearances.get(policy).copied().unwrap_or(0)
    }

    pub fn is_confidential(&self) -> bool {
        !self.readers.is_everyone() || !self.clearances.is_empty()
    }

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
    #[serde(rename = "cross_universe")]
    CrossUniverse {
        observed: String,
        destination: String,
    },
    #[serde(rename = "egress_widens_readers")]
    DestinationWidensReaders {
        #[serde(rename = "addedReaders")]
        added_readers: Vec<String>,
        #[serde(rename = "destinationIsEveryone")]
        destination_is_everyone: bool,
        #[serde(rename = "emptyReaderSet")]
        empty_reader_set: bool,
    },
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

/// Metadata persisted on `AgentApproval.ifcDeclassification`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct DeclassificationMetadata {
    pub reason: String,
    pub observed_sources: Vec<SourceRef>,
    pub required_readers: ReaderSetSnapshot,
    pub required_clearances: BTreeMap<String, usize>,
    pub destination: LabelSnapshot,
    pub eligible_approvers: Vec<String>,
    pub empty_reader_set: bool,
}

/// Monotonic per-run confidentiality tracker persisted on `AgentRun.ifcFlowState`.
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
    pub fn new(universe: Option<String>) -> Self {
        Self {
            universe,
            readers: ReaderSet::Everyone,
            clearances: BTreeMap::new(),
            sources: Vec::new(),
        }
    }

    pub fn is_tainted(&self) -> bool {
        !self.readers.is_everyone() || !self.clearances.is_empty()
    }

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

    pub fn to_snapshot(&self) -> FlowStateSnapshot {
        FlowStateSnapshot {
            version: SNAPSHOT_VERSION,
            universe: self.universe.clone(),
            readers: ReaderSetSnapshot::from_reader_set(&self.readers),
            clearances: normalize_clearances(self.clearances.clone()),
            sources: self.sources.clone(),
        }
    }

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

/// Canonical JSON snapshot persisted on `AgentRun.ifcFlowState`.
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

/// JSON representation of a confidentiality label.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct LabelSnapshot {
    pub universe: String,
    pub readers: ReaderSetSnapshot,
    #[serde(default)]
    pub clearances: BTreeMap<String, usize>,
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

/// Input to [`check_sandbox_boundary`]: checks whether a sandbox with
/// `enable_internet: true` is allowed for an agent definition.
#[derive(Debug, Clone, Default)]
pub struct SandboxBoundaryInput<'a> {
    pub enable_internet: bool,
    pub ifc_max_clearance: Option<&'a Value>,
    pub permits_confidential_reads: bool,
    pub allow_untrusted_internet_with_confidential_reads: bool,
    pub policies: Option<&'a PolicyRegistry>,
}

/// Result of [`check_sandbox_boundary`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum SandboxBoundaryDecision {
    Allowed { audited_opt_in: bool },
    Refused { reason: String },
}

/// Checks whether a sandbox run may enable raw internet access alongside
/// confidential reads or non-zero `ifcMaxClearance`.
pub fn check_sandbox_boundary(input: &SandboxBoundaryInput<'_>) -> SandboxBoundaryDecision {
    if !input.enable_internet {
        return SandboxBoundaryDecision::Allowed {
            audited_opt_in: false,
        };
    }
    let has_elevated_clearance = has_nonzero_max_clearance(input.ifc_max_clearance, input.policies);
    if !has_elevated_clearance && !input.permits_confidential_reads {
        return SandboxBoundaryDecision::Allowed {
            audited_opt_in: false,
        };
    }
    if input.allow_untrusted_internet_with_confidential_reads {
        return SandboxBoundaryDecision::Allowed {
            audited_opt_in: true,
        };
    }
    SandboxBoundaryDecision::Refused {
        reason: "sandbox enableInternet=true is refused when the agent definition permits confidential reads or maxClearance > none; set allowUntrustedInternetWithConfidentialReads=true to explicitly opt in (audited)".to_owned(),
    }
}

fn has_nonzero_max_clearance(raw: Option<&Value>, policies: Option<&PolicyRegistry>) -> bool {
    let Some(val) = raw else {
        return false;
    };
    let parsed: Option<Value> = match val {
        Value::Null => return false,
        Value::String(s) => {
            let trimmed = s.trim();
            if trimmed.is_empty() || trimmed == "null" {
                return false;
            }
            serde_json::from_str(trimmed).ok()
        }
        other => Some(other.clone()),
    };
    let Some(Value::Object(map)) = parsed else {
        return false;
    };
    for (policy, entry) in map {
        match entry {
            Value::Number(n) => {
                if n.as_f64().unwrap_or(0.0) > 0.0 {
                    return true;
                }
            }
            Value::String(level) => {
                let trimmed = level.trim();
                if trimmed.is_empty() || trimmed.eq_ignore_ascii_case("none") {
                    continue;
                }
                if let Some(reg) = policies {
                    if let Ok(idx) = reg.resolve_level(&policy, trimmed) {
                        if idx > 0 {
                            return true;
                        }
                        continue;
                    }
                }
                // Fail-closed: unknown level name is treated as potentially elevated.
                return true;
            }
            _ => {}
        }
    }
    false
}

/// JSON request envelope for parity verification.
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
                Ok(()) => Ok(json!({
                    "ok": true,
                    "state": flow.to_snapshot(),
                })),
                Err(err) => Ok(json!({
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
                Ok(()) => Ok(json!({ "ok": true })),
                Err(err) => Ok(json!({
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
            Ok(json!({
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
                Ok(joined) => Ok(json!({
                    "ok": true,
                    "label": LabelSnapshot::from_label(&joined),
                })),
                Err(err) => Ok(json!({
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

#[cfg(test)]
mod tests {
    use super::*;
    use std::path::PathBuf;

    #[test]
    fn parity_vectors_match_canonical_file() {
        let path = PathBuf::from(env!("CARGO_MANIFEST_DIR"))
            .join("..")
            .join("testdata")
            .join("ifc_parity.json");
        let raw = std::fs::read_to_string(&path).expect("read ifc_parity.json");
        let doc: Value = serde_json::from_str(&raw).expect("parse ifc_parity.json");
        let cases = doc["cases"].as_array().expect("cases array");
        let top_policies = doc["policies"].clone();
        assert!(!cases.is_empty(), "parity vector file must not be empty");
        for case in cases {
            let name = case["name"].as_str().unwrap_or("<unnamed>");
            let mut command = case["command"].clone();
            if let Some(obj) = command.as_object_mut() {
                if !obj.contains_key("policies")
                    && obj.get("op").and_then(Value::as_str) != Some("eligible_approvers")
                {
                    obj.insert("policies".to_owned(), top_policies.clone());
                }
            }
            let input = serde_json::to_vec(&command).expect("encode command");
            let actual = evaluate_command_json(&input)
                .unwrap_or_else(|(c, m)| panic!("case {name} failed: {c}: {m}"));
            let expected = &case["expect"];
            assert_eq!(&actual, expected, "parity mismatch for case {name}");
        }
    }

    #[test]
    fn sandbox_boundary_checks() {
        let reg = PolicyRegistry::from_policies(vec![ClassificationPolicy {
            name: "personnel".to_owned(),
            levels: vec![
                "public".to_owned(),
                "internal".to_owned(),
                "confidential".to_owned(),
            ],
        }])
        .unwrap();

        let max_conf = json!({ "personnel": "confidential" });
        let max_pub = json!({ "personnel": "public" });

        // Internet disabled -> allowed
        assert_eq!(
            check_sandbox_boundary(&SandboxBoundaryInput {
                enable_internet: false,
                ifc_max_clearance: Some(&max_conf),
                permits_confidential_reads: true,
                allow_untrusted_internet_with_confidential_reads: false,
                policies: Some(&reg),
            }),
            SandboxBoundaryDecision::Allowed {
                audited_opt_in: false
            }
        );

        // Internet enabled + public clearance only -> allowed
        assert_eq!(
            check_sandbox_boundary(&SandboxBoundaryInput {
                enable_internet: true,
                ifc_max_clearance: Some(&max_pub),
                permits_confidential_reads: false,
                allow_untrusted_internet_with_confidential_reads: false,
                policies: Some(&reg),
            }),
            SandboxBoundaryDecision::Allowed {
                audited_opt_in: false
            }
        );

        // Internet enabled + confidential clearance without opt-in -> refused
        assert!(matches!(
            check_sandbox_boundary(&SandboxBoundaryInput {
                enable_internet: true,
                ifc_max_clearance: Some(&max_conf),
                permits_confidential_reads: false,
                allow_untrusted_internet_with_confidential_reads: false,
                policies: Some(&reg),
            }),
            SandboxBoundaryDecision::Refused { .. }
        ));

        // Internet enabled + confidential reads with opt-in -> allowed & audited
        assert_eq!(
            check_sandbox_boundary(&SandboxBoundaryInput {
                enable_internet: true,
                ifc_max_clearance: Some(&max_conf),
                permits_confidential_reads: true,
                allow_untrusted_internet_with_confidential_reads: true,
                policies: Some(&reg),
            }),
            SandboxBoundaryDecision::Allowed {
                audited_opt_in: true
            }
        );
    }
}
