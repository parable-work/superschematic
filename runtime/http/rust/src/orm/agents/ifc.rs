//! Information-flow control (IFC) runtime hooks for `@agents` runs (#924).
//!
//! Provides observation hooks (`observe_read`, `observe_row`), egress checks
//! (`check_egress`), new-row hardening (`prepare_new_row`), declassification
//! approver enforcement (`check_declassification_approver`), and sandbox
//! internet boundary checks (`check_sandbox_ifc_boundary`).

use std::collections::BTreeMap;
use std::sync::Arc;

use serde_json::{json, Value};

use super::super::{FindOptions, Values, WriteOptions};
use super::dispatcher::{millis_of, Agents, AgentsError};
use super::{params_hash, permissions, OperationClass};
use crate::auth::Principal;
use crate::ifc::{
    check_sandbox_boundary, ApproverCandidate, ClassificationPolicy, ConfidentialityLabel,
    DeclassificationMetadata, EgressError, FlowState, FlowStateSnapshot, IfcMode, LabelSnapshot,
    PolicyRegistry, ReaderSet, ReaderSetSnapshot, SandboxBoundaryDecision, SandboxBoundaryInput,
    SourceRef, TableClassification, DEFAULT_UNIVERSE,
};
use crate::orm::values::{at_text, key, many, millis, number, obj, opt, string};

type Result<T, E = AgentsError> = std::result::Result<T, E>;

/// Team expansion callback invoked freshly on every read/egress (fail-closed on error).
pub type ExpandTeamsFn =
    Arc<dyn Fn(&[String]) -> std::result::Result<Vec<String>, String> + Send + Sync>;

/// Approver candidate resolver for routing declassification approvals.
pub type ApproverCandidatesFn = Arc<
    dyn Fn(&Values, &FlowStateSnapshot) -> std::result::Result<Vec<ApproverCandidate>, String>
        + Send
        + Sync,
>;

/// Principal clearance resolver used when enforcing declassification approvers.
pub type PrincipalClearancesFn =
    Arc<dyn Fn(&Principal) -> std::result::Result<BTreeMap<String, usize>, String> + Send + Sync>;

/// Callback checking whether an agent definition permits reading confidential rows.
pub type PermitsConfidentialReadsFn = Arc<dyn Fn(&Values) -> bool + Send + Sync>;

/// Callback resolving the universe/tenant name for a run.
pub type UniverseResolverFn = Arc<dyn Fn(&Values) -> String + Send + Sync>;

/// Access log entry emitted on IFC egress blocks, declassifications, and audit events.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct IfcAccessLogEntry {
    pub kind: String,
    pub principal: String,
    pub acting_for: Option<String>,
    pub operation: String,
    pub target_type: Option<String>,
    pub target_id: Option<String>,
}

/// Callback receiving IFC access log entries.
pub type IfcAccessLogFn = Arc<dyn Fn(IfcAccessLogEntry) + Send + Sync>;

/// Information-flow control configuration attached to [`Agents`] via [`Agents::with_ifc`].
#[derive(Clone, Default)]
pub struct IfcConfig {
    /// Ordered `@classificationPolicy` definitions.
    pub policies: Vec<ClassificationPolicy>,
    /// Table type name -> `@classification` binding.
    pub tables: BTreeMap<String, TableClassification>,
    /// Default enforcement mode when an agent definition omits `ifcMode` (`ask-declassify`).
    pub default_mode: Option<IfcMode>,
    /// Resolves the tenant/universe name for a run (`"default"` when omitted).
    pub universe: Option<UniverseResolverFn>,
    /// Fresh `@teamMembers` expansion on every read and egress check (never cached).
    pub expand_teams: Option<ExpandTeamsFn>,
    /// Supplies candidate principals and clearances for declassification routing.
    pub approver_candidates: Option<ApproverCandidatesFn>,
    /// Resolves a deciding principal's clearances during approval enforcement.
    pub principal_clearances: Option<PrincipalClearancesFn>,
    /// Reports whether an agent definition permits reading confidential rows.
    pub permits_confidential_reads: Option<PermitsConfidentialReadsFn>,
    /// Receives IFC access log entries (`ifcEgressBlock`, `ifcDeclassify`, `ifcAudit`).
    pub on_access_log: Option<IfcAccessLogFn>,
}

/// Options customizing [`Agents::observe_row`].
#[derive(Clone, Debug, Default)]
pub struct ObserveRowOptions {
    pub owner_field: Option<String>,
    pub key_field: Option<String>,
    pub field: Option<String>,
    pub kind: Option<String>,
    pub reveal_authorized_principals: Option<Vec<String>>,
}

/// Input to [`Agents::check_egress`].
#[derive(Clone, Debug)]
pub struct CheckEgressInput {
    pub operation: String,
    pub operation_class: OperationClass,
    pub params: Value,
    pub destination: Option<ConfidentialityLabel>,
    pub destination_table: Option<String>,
    pub destination_row: Option<Values>,
    pub owner_field: Option<String>,
    pub summary: Option<String>,
}

/// Result returned by [`Agents::check_egress`].
#[derive(Clone, Debug)]
pub struct EgressOutcome {
    pub allowed: bool,
    pub mode: IfcMode,
    pub status: u16,
    pub code: Option<String>,
    pub detail: Option<String>,
    pub approval: Option<String>,
    pub error: Option<EgressError>,
    pub audited_error: Option<EgressError>,
    pub declassification: Option<DeclassificationMetadata>,
}

/// Options controlling [`Agents::prepare_new_row`] hardening for tainted runs.
#[derive(Clone, Debug)]
pub struct PrepareNewRowOptions {
    pub has_audience: bool,
    pub owner_field: Option<String>,
    pub auto_restrict: bool,
}

impl Default for PrepareNewRowOptions {
    fn default() -> Self {
        Self {
            has_audience: false,
            owner_field: None,
            auto_restrict: true,
        }
    }
}

impl Agents {
    pub(super) fn table_has_field(&self, table: &str, field: &str) -> bool {
        self.inner.definition.table(table).is_ok_and(|t| {
            t.columns
                .iter()
                .any(|c| c.name == field || c.field == field)
        })
    }

    pub(super) fn ifc_universe_of(&self, run: &Values) -> String {
        if let Some(cfg) = &self.inner.ifc {
            if let Some(resolver) = &cfg.universe {
                let u = resolver(run);
                if !u.trim().is_empty() {
                    return u.trim().to_owned();
                }
            }
        }
        if let Some(tenant) = opt(run, "tenantId") {
            return tenant;
        }
        DEFAULT_UNIVERSE.to_owned()
    }

    pub(super) fn ifc_mode_of(&self, definition: Option<&Values>) -> IfcMode {
        if let Some(def) = definition {
            if let Some(raw) = opt(def, "ifcMode") {
                if let Some(mode) = IfcMode::parse(&raw) {
                    return mode;
                }
            }
        }
        if let Some(cfg) = &self.inner.ifc {
            if let Some(mode) = cfg.default_mode {
                return mode;
            }
        }
        IfcMode::AskDeclassify
    }

    pub(super) fn log_ifc_access(
        &self,
        kind: &str,
        run: &Values,
        operation: &str,
        target_type: Option<String>,
        target_id: Option<String>,
    ) {
        if let Some(cfg) = &self.inner.ifc {
            if let Some(cb) = &cfg.on_access_log {
                cb(IfcAccessLogEntry {
                    kind: kind.to_owned(),
                    principal: string(run, "id"),
                    acting_for: opt(run, "actingFor"),
                    operation: operation.to_owned(),
                    target_type,
                    target_id,
                });
            }
        }
    }

    fn expand_principals_fresh(&self, ids: &[String]) -> Result<Vec<String>> {
        if ids.is_empty() {
            return Ok(Vec::new());
        }
        if let Some(cfg) = &self.inner.ifc {
            if let Some(expander) = &cfg.expand_teams {
                let expanded = expander(ids).map_err(|err| {
                    AgentsError::new(
                        403,
                        "team_expansion_failed",
                        format!("fail-closed: team membership expansion failed: {err}"),
                    )
                })?;
                return Ok(ReaderSet::only(expanded)
                    .principals()
                    .map(|s| s.iter().cloned().collect())
                    .unwrap_or_default());
            }
        }
        Ok(ReaderSet::only(ids.iter().cloned())
            .principals()
            .map(|s| s.iter().cloned().collect())
            .unwrap_or_default())
    }

    fn parse_audience_slice(raw: Option<&Value>) -> Result<(Vec<String>, bool)> {
        let Some(val) = raw else {
            return Ok((Vec::new(), false));
        };
        match val {
            Value::Null => Ok((Vec::new(), false)),
            Value::Array(items) => {
                let mut out = Vec::with_capacity(items.len());
                for item in items {
                    match item {
                        Value::String(s) => out.push(s.clone()),
                        other => out.push(other.to_string()),
                    }
                }
                Ok((out, true))
            }
            Value::String(s) => {
                let trimmed = s.trim();
                if trimmed.is_empty() || trimmed == "null" {
                    return Ok((Vec::new(), false));
                }
                let parsed: Vec<String> = serde_json::from_str(trimmed).map_err(|err| {
                    AgentsError::new(
                        403,
                        "invalid_audience",
                        format!("fail-closed: malformed effectiveAudience JSON: {err}"),
                    )
                })?;
                Ok((parsed, true))
            }
            other => Err(AgentsError::new(
                403,
                "invalid_audience",
                format!("fail-closed: unsupported audience value {other}"),
            )),
        }
    }

    pub(super) fn resolve_row_readers(
        &self,
        row: &Values,
        owner_field: Option<&str>,
        reveal_principals: Option<&[String]>,
    ) -> Result<ReaderSet<String>> {
        let mut readers = ReaderSet::Everyone;
        if let Some(raw_eff) = row.get("effectiveAudience") {
            let (list, restricted) = Self::parse_audience_slice(Some(raw_eff))?;
            // The id of every member is everyone, as a null list is (#1360),
            // and no principal a team could hold.
            let everyone = list.iter().any(|id| crate::share::is_members_principal(id));
            if restricted && !everyone {
                let expanded = self.expand_principals_fresh(&list)?;
                readers = ReaderSet::only(expanded);
            }
        } else if let Some(aud) = opt(row, "audience") {
            match aud.as_str() {
                "everyone" | "public" => {
                    readers = ReaderSet::Everyone;
                }
                "private" => {
                    let owner_key = owner_field.unwrap_or_else(|| {
                        if row.contains_key("ownerId") {
                            "ownerId"
                        } else {
                            "createdBy"
                        }
                    });
                    let owner = opt(row, owner_key).ok_or_else(|| {
                        AgentsError::new(
                            403,
                            "missing_owner",
                            format!(
                                "fail-closed: private row is missing owner field {owner_key:?}"
                            ),
                        )
                    })?;
                    let expanded = self.expand_principals_fresh(&[owner])?;
                    readers = ReaderSet::only(expanded);
                }
                "named" => {
                    let (mut named, _) = Self::parse_audience_slice(row.get("audienceNamed"))?;
                    let owner_key = owner_field.unwrap_or_else(|| {
                        if row.contains_key("ownerId") {
                            "ownerId"
                        } else {
                            "createdBy"
                        }
                    });
                    if let Some(owner) = opt(row, owner_key) {
                        named.push(owner);
                    }
                    let expanded = self.expand_principals_fresh(&named)?;
                    readers = ReaderSet::only(expanded);
                }
                other => {
                    return Err(AgentsError::new(
                        403,
                        "unresolved_audience",
                        format!(
                            "fail-closed: audience {other:?} requires resolved effectiveAudience"
                        ),
                    ));
                }
            }
        }

        if let Some(reveal) = reveal_principals {
            let expanded = self.expand_principals_fresh(reveal)?;
            readers = readers.join(&ReaderSet::only(expanded));
        }

        Ok(readers)
    }

    pub(super) fn resolve_row_label(
        &self,
        universe: &str,
        table: &str,
        row: &Values,
        owner_field: Option<&str>,
        reveal_principals: Option<&[String]>,
    ) -> Result<ConfidentialityLabel> {
        let readers = self.resolve_row_readers(row, owner_field, reveal_principals)?;

        let mut clearances = BTreeMap::new();
        if let Some(cfg) = &self.inner.ifc {
            if let Some(cls) = cfg.tables.get(table) {
                let reg = self.inner.ifc_policies.as_ref().ok_or_else(|| {
                    AgentsError::new(
                        403,
                        "unknown_policy",
                        format!(
                            "fail-closed: missing PolicyRegistry for policy {:?}",
                            cls.policy
                        ),
                    )
                })?;
                let raw_level = cls
                    .level
                    .clone()
                    .or_else(|| cls.field.as_deref().and_then(|f| opt(row, f)))
                    .ok_or_else(|| {
                        AgentsError::new(
                            403,
                            "missing_classification",
                            format!(
                                "fail-closed: classified row {table} is missing level for policy {:?}",
                                cls.policy
                            ),
                        )
                    })?;
                let idx = reg.resolve_level(&cls.policy, &raw_level).map_err(|err| {
                    AgentsError::new(403, "unknown_level", format!("fail-closed: {err}"))
                })?;
                if idx > 0 {
                    clearances.insert(cls.policy.clone(), idx);
                }
            }
        }

        Ok(ConfidentialityLabel::new(
            universe.to_owned(),
            readers,
            clearances,
        ))
    }

    /// Returns the persisted IFC [`FlowStateSnapshot`] of `run_id`.
    pub async fn flow_state_of(&self, run_id: &str) -> Result<FlowStateSnapshot> {
        let run = self
            .run_row(run_id)
            .await?
            .ok_or_else(|| AgentsError::new(404, "not_found", "no such run"))?;
        let flow = FlowState::parse_value(run.get("ifcFlowState"))
            .map_err(|err| AgentsError::new(403, "invalid_snapshot", err.to_string()))?;
        Ok(flow.to_snapshot())
    }

    /// Monotonically observes `label` on the run and durably persists
    /// `AgentRun.ifcFlowState` before returning.
    pub async fn observe_read(
        &self,
        principal: &Principal,
        label: &ConfidentialityLabel,
        source: Option<SourceRef>,
    ) -> Result<FlowStateSnapshot> {
        let run = self.run_of(principal).await?;
        let run_id = string(&run, "id");
        let runs_table = self.inner.parts.runs.clone();
        let has_flow = self.table_has_field(&runs_table, "ifcFlowState");
        let has_blocks = self.table_has_field(&runs_table, "ifcEgressBlocks");

        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        let outcome: Result<FlowStateSnapshot> = async {
            let repositories = self.sys_tx(tx.db(), None)?;
            let current = repositories
                .table(&runs_table)?
                .find_one(
                    Some(&obj(json!({ "id": { "eq": run_id } }))),
                    &FindOptions::default(),
                )
                .await?
                .unwrap_or_else(|| run.clone());
            let mut flow = FlowState::parse_value(current.get("ifcFlowState"))
                .map_err(|err| AgentsError::new(403, "invalid_snapshot", err.to_string()))?;
            if let Err(egress_err) = flow.observe(label, source.clone()) {
                if has_blocks {
                    repositories
                        .table(&runs_table)?
                        .update_one(
                            &key(&run_id),
                            &obj(json!({
                                "ifcEgressBlocks": number(&current, "ifcEgressBlocks") + 1
                            })),
                            &WriteOptions::default(),
                        )
                        .await?;
                }
                self.log_ifc_access(
                    "ifcEgressBlock",
                    &current,
                    "ifc.observe",
                    source.as_ref().map(|s| s.table.clone()),
                    source.as_ref().map(|s| s.key.clone()),
                );
                return Err(AgentsError::new(
                    403,
                    egress_err.code(),
                    egress_err.to_string(),
                ));
            }
            let snap = flow.to_snapshot();
            if has_flow {
                let encoded = serde_json::to_value(&snap)
                    .map_err(|err| AgentsError::failed(err.to_string()))?;
                repositories
                    .table(&runs_table)?
                    .update_one(
                        &key(&run_id),
                        &obj(json!({ "ifcFlowState": encoded })),
                        &WriteOptions::default(),
                    )
                    .await?;
            }
            Ok(snap)
        }
        .await;
        match outcome {
            Ok(snap) => {
                tx.commit().await?;
                Ok(snap)
            }
            Err(err) => {
                // Commit block counter increment if we updated it before returning refusal.
                if has_blocks && err.status == 403 {
                    let _ = tx.commit().await;
                }
                Err(err)
            }
        }
    }

    /// Computes a row's effective [`ConfidentialityLabel`] from `@audience`,
    /// fresh `@teamMembers` expansion, `@classification`, and optional `@decrypted`
    /// reveal principals, then calls [`Agents::observe_read`].
    pub async fn observe_row(
        &self,
        principal: &Principal,
        table: &str,
        row: &Values,
        opts: ObserveRowOptions,
    ) -> Result<FlowStateSnapshot> {
        let run = self.run_of(principal).await?;
        let universe = self.ifc_universe_of(&run);
        let label = self.resolve_row_label(
            &universe,
            table,
            row,
            opts.owner_field.as_deref(),
            opts.reveal_authorized_principals.as_deref(),
        )?;
        let key_field = opts.key_field.as_deref().unwrap_or("id");
        let row_key = opt(row, key_field).unwrap_or_else(|| "unknown".to_owned());
        let source = SourceRef {
            table: table.to_owned(),
            key: row_key,
            field: opts.field,
            kind: opts.kind,
        };
        self.observe_read(principal, &label, Some(source)).await
    }

    /// Checks whether an agent run may perform an outbound write, notification,
    /// comment, or `message_party` call under its persisted IFC [`FlowState`].
    pub async fn check_egress(
        &self,
        principal: &Principal,
        input: CheckEgressInput,
    ) -> Result<EgressOutcome> {
        let run = self.run_of(principal).await?;
        let run_id = string(&run, "id");
        let definition = self.definition_row(&string(&run, "agent")).await?;
        let mode = self.ifc_mode_of(definition.as_ref());
        let universe = self.ifc_universe_of(&run);

        let flow = FlowState::parse_value(run.get("ifcFlowState"))
            .map_err(|err| AgentsError::new(403, "invalid_snapshot", err.to_string()))?;

        let dest = if let Some(ref label) = input.destination {
            label.clone()
        } else if let (Some(table), Some(row)) = (&input.destination_table, &input.destination_row)
        {
            self.resolve_row_label(&universe, table, row, input.owner_field.as_deref(), None)?
        } else {
            ConfidentialityLabel::public(universe)
        };

        let policies = self.inner.ifc_policies.as_ref();
        let egress_err = match flow.check_egress(&dest, policies) {
            Ok(()) => {
                return Ok(EgressOutcome {
                    allowed: true,
                    mode,
                    status: 200,
                    code: None,
                    detail: None,
                    approval: None,
                    error: None,
                    audited_error: None,
                    declassification: None,
                });
            }
            Err(err) => err,
        };

        let target_id = input.destination_row.as_ref().and_then(|r| opt(r, "id"));

        match mode {
            IfcMode::AuditOnly => {
                self.log_ifc_access(
                    "ifcAudit",
                    &run,
                    &input.operation,
                    input.destination_table.clone(),
                    target_id,
                );
                Ok(EgressOutcome {
                    allowed: true,
                    mode,
                    status: 200,
                    code: None,
                    detail: None,
                    approval: None,
                    error: None,
                    audited_error: Some(egress_err),
                    declassification: None,
                })
            }
            IfcMode::Enforce => {
                let runs_table = &self.inner.parts.runs;
                if self.table_has_field(runs_table, "ifcEgressBlocks") {
                    self.update(
                        runs_table,
                        &run_id,
                        json!({ "ifcEgressBlocks": number(&run, "ifcEgressBlocks") + 1 }),
                    )
                    .await?;
                }
                self.log_ifc_access(
                    "ifcEgressBlock",
                    &run,
                    &input.operation,
                    input.destination_table.clone(),
                    target_id,
                );
                let code = egress_err.code().to_owned();
                let detail = egress_err.to_string();
                Ok(EgressOutcome {
                    allowed: false,
                    mode,
                    status: 403,
                    code: Some(code),
                    detail: Some(detail),
                    approval: None,
                    error: Some(egress_err),
                    audited_error: None,
                    declassification: None,
                })
            }
            IfcMode::AskDeclassify => {
                self.handle_ask_declassify(&run, &flow, &dest, egress_err, &input, target_id)
                    .await
            }
        }
    }

    async fn handle_ask_declassify(
        &self,
        run: &Values,
        flow: &FlowState,
        dest: &ConfidentialityLabel,
        egress_err: EgressError,
        input: &CheckEgressInput,
        target_id: Option<String>,
    ) -> Result<EgressOutcome> {
        let run_id = string(run, "id");
        let approvals_table = &self.inner.parts.approvals;
        let runs_table = &self.inner.parts.runs;
        let hash = params_hash(&input.operation, &input.params);

        let open = self
            .find_many(
                approvals_table,
                json!({
                    "run": { "eq": run_id },
                    "operation": { "eq": input.operation },
                    "state": { "in": ["pending", "approved"] },
                }),
                &many(100),
            )
            .await?;
        let now_ms = millis(self.now());
        let live: Vec<Values> = open
            .into_iter()
            .filter(|a| millis_of(a.get("expiresAt")).is_none_or(|at| at > now_ms))
            .collect();

        // Any payload mutation invalidates open approvals for this operation.
        for other in live.iter().filter(|a| string(a, "paramsHash") != hash) {
            self.update(
                approvals_table,
                &string(other, "id"),
                json!({ "state": "superseded" }),
            )
            .await?;
        }

        let same = live.into_iter().find(|a| string(a, "paramsHash") == hash);
        if let Some(approved) = same.as_ref().filter(|a| string(a, "state") == "approved") {
            let approval_id = string(approved, "id");
            self.update(
                approvals_table,
                &approval_id,
                json!({ "state": "used", "usedAt": at_text(self.now()) }),
            )
            .await?;
            if self.table_has_field(runs_table, "ifcDeclassifications") {
                let fresh = self.run_row(&run_id).await?.unwrap_or_else(|| run.clone());
                self.update(
                    runs_table,
                    &run_id,
                    json!({
                        "ifcDeclassifications": number(&fresh, "ifcDeclassifications") + 1
                    }),
                )
                .await?;
            }
            if string(run, "status") == "waiting" {
                self.move_run(&run_id, "running", json!({})).await?;
            }
            self.log_ifc_access(
                "ifcDeclassify",
                run,
                &input.operation,
                input.destination_table.clone(),
                target_id,
            );
            return Ok(EgressOutcome {
                allowed: true,
                mode: IfcMode::AskDeclassify,
                status: 200,
                code: None,
                detail: None,
                approval: Some(approval_id),
                error: None,
                audited_error: None,
                declassification: None,
            });
        }

        let denied = self
            .find_many(
                approvals_table,
                json!({
                    "run": { "eq": run_id },
                    "operation": { "eq": input.operation },
                    "paramsHash": { "eq": hash },
                    "state": { "eq": "denied" },
                }),
                &many(1),
            )
            .await?;
        if let Some(denied_row) = denied.first() {
            if self.table_has_field(runs_table, "ifcEgressBlocks") {
                self.update(
                    runs_table,
                    &run_id,
                    json!({ "ifcEgressBlocks": number(run, "ifcEgressBlocks") + 1 }),
                )
                .await?;
            }
            self.log_ifc_access(
                "ifcEgressBlock",
                run,
                &input.operation,
                input.destination_table.clone(),
                target_id,
            );
            return Ok(EgressOutcome {
                allowed: false,
                mode: IfcMode::AskDeclassify,
                status: 403,
                code: Some("approval_denied".to_owned()),
                detail: Some(format!(
                    "declassification for {} was denied",
                    input.operation
                )),
                approval: Some(string(denied_row, "id")),
                error: Some(egress_err),
                audited_error: None,
                declassification: None,
            });
        }

        let snap = flow.to_snapshot();
        let candidates = if let Some(cfg) = &self.inner.ifc {
            if let Some(resolver) = &cfg.approver_candidates {
                resolver(run, &snap).map_err(|err| {
                    AgentsError::new(
                        403,
                        "approver_resolution_failed",
                        format!("fail-closed: approver candidate resolution failed: {err}"),
                    )
                })?
            } else {
                default_candidates_from_readers(&flow.readers)
            }
        } else {
            default_candidates_from_readers(&flow.readers)
        };
        let eligible = flow.eligible_approvers(&candidates);
        let empty_reader_set = flow.readers.is_empty();

        let metadata = DeclassificationMetadata {
            reason: egress_err.code().to_owned(),
            observed_sources: flow.sources.clone(),
            required_readers: ReaderSetSnapshot::from_reader_set(&flow.readers),
            required_clearances: flow.clearances.clone(),
            destination: LabelSnapshot::from_label(dest),
            eligible_approvers: eligible,
            empty_reader_set,
        };

        let approval = match same {
            Some(existing) => existing,
            None => {
                let perm = if empty_reader_set {
                    permissions::IFC_ADMIN
                } else {
                    permissions::APPROVE
                };
                let summary = input.summary.clone().unwrap_or_else(|| {
                    format!(
                        "{} requests IFC declassification for {}: {}",
                        string(run, "agentName"),
                        input.operation,
                        egress_err
                    )
                });
                self.ask_approval_with_declassification(
                    run,
                    &input.operation,
                    input.operation_class,
                    &input.params,
                    perm,
                    &summary,
                    Some(&metadata),
                )
                .await?
            }
        };

        if string(run, "status") == "running" {
            self.move_run(&run_id, "waiting", json!({})).await?;
        }
        let approval_id = string(&approval, "id");
        Ok(EgressOutcome {
            allowed: false,
            mode: IfcMode::AskDeclassify,
            status: 428,
            code: Some("approval_required".to_owned()),
            detail: Some(format!(
                "{} requires IFC declassification approval {approval_id}: {egress_err}",
                input.operation
            )),
            approval: Some(approval_id),
            error: Some(egress_err),
            audited_error: None,
            declassification: Some(metadata),
        })
    }

    /// Hardens new-row creation for a tainted run: defaults or validates
    /// `@audience` and `@classification` fields so newly created rows are at
    /// least as restrictive as the run's persisted [`FlowState`].
    pub async fn prepare_new_row(
        &self,
        principal: &Principal,
        table: &str,
        values: &Values,
        opts: PrepareNewRowOptions,
    ) -> Result<Values> {
        let run = self.run_of(principal).await?;
        let flow = FlowState::parse_value(run.get("ifcFlowState"))
            .map_err(|err| AgentsError::new(403, "invalid_snapshot", err.to_string()))?;
        if !flow.is_tainted() {
            return Ok(values.clone());
        }

        let mut out = values.clone();
        if opts.has_audience {
            if let ReaderSet::Only(ref required) = flow.readers {
                if required.is_empty() {
                    return Err(AgentsError::new(
                        403,
                        "egress_widens_readers",
                        "tainted run has empty reader-set intersection; cannot create new row without explicit declassification",
                    ));
                }
                let has_explicit =
                    out.contains_key("audience") || out.contains_key("effectiveAudience");
                if !has_explicit {
                    if !opts.auto_restrict {
                        return Err(AgentsError::new(
                            403,
                            "egress_widens_readers",
                            "tainted run must specify an audience at least as restrictive as its observed FlowState",
                        ));
                    }
                    let req_list: Vec<String> = required.iter().cloned().collect();
                    out.insert("audience".to_owned(), Value::String("named".to_owned()));
                    out.insert("audienceNamed".to_owned(), json!(req_list));
                    out.insert("effectiveAudience".to_owned(), json!(req_list));
                } else {
                    let dest_readers =
                        self.resolve_row_readers(&out, opts.owner_field.as_deref(), None)?;
                    if let Err(err) =
                        flow.readers
                            .added_readers(&dest_readers)
                            .map_or(Ok(()), |added| {
                                Err(EgressError::DestinationWidensReaders {
                                    added_readers: added.into_iter().collect(),
                                    destination_is_everyone: dest_readers.is_everyone(),
                                    empty_reader_set: flow.readers.is_empty(),
                                })
                            })
                    {
                        return Err(AgentsError::new(403, err.code(), err.to_string()));
                    }
                }
            }
        }

        if let Some(cfg) = &self.inner.ifc {
            if let Some(cls) = cfg.tables.get(table) {
                if let Some(&required_idx) = flow.clearances.get(&cls.policy) {
                    if required_idx > 0 {
                        let reg = self.inner.ifc_policies.as_ref().ok_or_else(|| {
                            AgentsError::new(
                                403,
                                "unknown_policy",
                                format!("missing PolicyRegistry for policy {:?}", cls.policy),
                            )
                        })?;
                        if let Some(field) = &cls.field {
                            let existing = opt(&out, field);
                            match existing {
                                None => {
                                    if !opts.auto_restrict {
                                        return Err(AgentsError::new(
                                            403,
                                            "classification_downgrade",
                                            format!(
                                                "tainted run must set classification field {field:?} to at least level index {required_idx}"
                                            ),
                                        ));
                                    }
                                    let level_name = reg
                                        .level_name(&cls.policy, required_idx)
                                        .ok_or_else(|| {
                                            AgentsError::new(
                                                403,
                                                "unknown_level",
                                                format!(
                                                    "cannot resolve level index {required_idx} for policy {:?}",
                                                    cls.policy
                                                ),
                                            )
                                        })?;
                                    out.insert(field.clone(), Value::String(level_name));
                                }
                                Some(level_name) => {
                                    let actual_idx = reg
                                        .resolve_level(&cls.policy, &level_name)
                                        .map_err(|err| {
                                            AgentsError::new(403, "unknown_level", err.to_string())
                                        })?;
                                    if actual_idx < required_idx {
                                        return Err(AgentsError::new(
                                            403,
                                            "classification_downgrade",
                                            format!(
                                                "new row classification {level_name:?} ({actual_idx}) is lower than run's observed clearance ({required_idx}) on policy {:?}",
                                                cls.policy
                                            ),
                                        ));
                                    }
                                }
                            }
                        } else if let Some(static_level) = &cls.level {
                            let actual_idx =
                                reg.resolve_level(&cls.policy, static_level)
                                    .map_err(|err| {
                                        AgentsError::new(403, "unknown_level", err.to_string())
                                    })?;
                            if actual_idx < required_idx {
                                return Err(AgentsError::new(
                                    403,
                                    "classification_downgrade",
                                    format!(
                                        "table {table} static classification {static_level:?} ({actual_idx}) is lower than run's observed clearance ({required_idx})"
                                    ),
                                ));
                            }
                        }
                    }
                }
            }
        }

        Ok(out)
    }

    /// Enforces declassification approver eligibility inside [`Agents::decide`].
    pub(super) fn check_declassification_approver(
        &self,
        principal: &Principal,
        approval: &Values,
    ) -> Result<()> {
        let Some(raw) = approval.get("ifcDeclassification") else {
            return Ok(());
        };
        if raw.is_null() {
            return Ok(());
        }
        let meta: DeclassificationMetadata = match raw {
            Value::String(s) => {
                let trimmed = s.trim();
                if trimmed.is_empty() || trimmed == "null" {
                    return Ok(());
                }
                serde_json::from_str(trimmed).map_err(|err| {
                    AgentsError::new(
                        403,
                        "invalid_declassification",
                        format!("malformed ifcDeclassification metadata: {err}"),
                    )
                })?
            }
            other => serde_json::from_value(other.clone()).map_err(|err| {
                AgentsError::new(
                    403,
                    "invalid_declassification",
                    format!("malformed ifcDeclassification metadata: {err}"),
                )
            })?,
        };

        if meta.empty_reader_set {
            let is_admin = self.holds_permission(&principal.permissions, permissions::IFC_ADMIN);
            if !is_admin {
                return Err(AgentsError::new(
                    403,
                    "forbidden",
                    format!(
                        "empty reader-set intersection declassification requires {}",
                        permissions::IFC_ADMIN
                    ),
                ));
            }
            return Ok(());
        }

        let required_readers = meta.required_readers.into_reader_set();
        if !required_readers.contains(&principal.subject) {
            return Err(AgentsError::new(
                403,
                "forbidden",
                format!(
                    "principal {:?} is not inside the observed reader set and cannot approve declassification",
                    principal.subject
                ),
            ));
        }

        if !meta.eligible_approvers.is_empty()
            && !meta.eligible_approvers.contains(&principal.subject)
        {
            return Err(AgentsError::new(
                403,
                "forbidden",
                format!(
                    "principal {:?} is not in the eligible declassification approver list",
                    principal.subject
                ),
            ));
        }

        if !meta.required_clearances.is_empty() {
            if let Some(cfg) = &self.inner.ifc {
                if let Some(resolver) = &cfg.principal_clearances {
                    let held = resolver(principal).map_err(|err| {
                        AgentsError::new(
                            403,
                            "clearance_resolution_failed",
                            format!("fail-closed: clearance lookup failed: {err}"),
                        )
                    })?;
                    for (policy, &req_idx) in &meta.required_clearances {
                        let got = held.get(policy).copied().unwrap_or(0);
                        if got < req_idx {
                            return Err(AgentsError::new(
                                403,
                                "forbidden",
                                format!(
                                    "principal {:?} lacks required clearance on policy {policy:?} (need {req_idx}, have {got})",
                                    principal.subject
                                ),
                            ));
                        }
                    }
                }
            }
        }

        Ok(())
    }

    /// Checks whether a sandbox run may enable raw internet access alongside
    /// confidential reads or elevated `ifcMaxClearance`.
    pub(super) fn check_sandbox_ifc_boundary(
        &self,
        run: &Values,
        definition: &Values,
        enable_internet: bool,
    ) -> std::result::Result<(), String> {
        let permits_confidential = self
            .inner
            .ifc
            .as_ref()
            .and_then(|cfg| cfg.permits_confidential_reads.as_ref())
            .is_some_and(|f| f(definition));
        let allow_opt_in = definition
            .get("allowUntrustedInternetWithConfidentialReads")
            .and_then(|v| match v {
                Value::Bool(b) => Some(*b),
                Value::Number(n) => Some(n.as_i64().unwrap_or(0) != 0),
                _ => None,
            })
            .unwrap_or(false);

        match check_sandbox_boundary(&SandboxBoundaryInput {
            enable_internet,
            ifc_max_clearance: definition.get("ifcMaxClearance"),
            permits_confidential_reads: permits_confidential,
            allow_untrusted_internet_with_confidential_reads: allow_opt_in,
            policies: self.inner.ifc_policies.as_ref(),
        }) {
            SandboxBoundaryDecision::Allowed { audited_opt_in } => {
                if audited_opt_in {
                    self.log_ifc_access(
                        "ifcAudit",
                        run,
                        "sandbox.enableInternet",
                        Some(self.inner.parts.definitions.clone()),
                        opt(definition, "id"),
                    );
                }
                Ok(())
            }
            SandboxBoundaryDecision::Refused { reason } => {
                self.log_ifc_access(
                    "ifcEgressBlock",
                    run,
                    "sandbox.enableInternet",
                    Some(self.inner.parts.definitions.clone()),
                    opt(definition, "id"),
                );
                Err(reason)
            }
        }
    }
}

fn default_candidates_from_readers(readers: &ReaderSet<String>) -> Vec<ApproverCandidate> {
    match readers {
        ReaderSet::Everyone => Vec::new(),
        ReaderSet::Only(set) => set
            .iter()
            .map(|p| ApproverCandidate {
                principal: p.clone(),
                clearances: BTreeMap::new(),
            })
            .collect(),
    }
}

/// Builds a [`PolicyRegistry`] from an [`IfcConfig`], validating all policies.
pub(super) fn build_policy_registry(config: &IfcConfig) -> Result<Option<PolicyRegistry>> {
    if config.policies.is_empty() {
        return Ok(None);
    }
    let reg = PolicyRegistry::from_policies(config.policies.clone())
        .map_err(|err| AgentsError::new(400, "invalid_policy", err.to_string()))?;
    Ok(Some(reg))
}
