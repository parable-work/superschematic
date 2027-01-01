//! A behavior with its config type erased, so the core holds behaviors of
//! every config type in one list and a run holds each use's parsed config
//! as `dyn Any`. Each call downcasts the config back to the behavior's
//! type and hands the hook the typed context it expects.

use std::any::Any;
use std::collections::BTreeMap;

use serde_json::{Map, Value};

use crate::behavior::{
    Along, AlongOf, Behavior, Change, Concerned, ConfigError, ConfigTarget, ContractQuery,
    Declaration, GuardRequest, Heard, Hook, Listen, OperationCall, ValidationRequest, Written,
};
use crate::context::{ConfigCx, Cx, View};
use crate::namespace::NamespaceCx;
use crate::reads::{Row, SubRow};
use crate::refusal::{SchemaIssue, ValidationIssue, Veto};
use crate::run::{Frame, Run};

/// A use's parsed config, as a run holds it.
pub(crate) type AnyConfig = Box<dyn Any + Send + Sync>;

/// Where a hook runs: the run, the frame (a type, its uses and a row), the
/// use's position in the type's list, the action a veto refuses, whether
/// the hook may write, whether it is the command's own operation's
/// handler, whether it is a deadline's handler, whose calls are the
/// worker's requests, and the use's entry of the command's preconditions,
/// which only a guard asked about the command's own write is handed.
#[derive(Clone, Copy)]
pub(crate) struct Scope<'s> {
    pub run: &'s Run<'s>,
    pub frame: Frame<'s>,
    pub index: usize,
    pub action: &'s str,
    pub writable: bool,
    pub own: bool,
    pub fired: bool,
    /// The call this is the handler of, when it is an operation's, which
    /// may write its row's own fields ([`crate::Cx::update`]).
    pub handler: Option<OperationCall<'s>>,
    pub precondition: Option<&'s Value>,
}

pub(crate) trait Erased: Send + Sync {
    fn declaration(&self) -> Declaration;
    fn parse(&self, raw: &Value, target: &ConfigTarget<'_>) -> Result<AnyConfig, ConfigError>;
    fn config_change(
        &self,
        cx: &ConfigCx<'_>,
        before: Option<&(dyn Any + Send + Sync)>,
        after: Option<&(dyn Any + Send + Sync)>,
    ) -> Hook<Option<String>>;
    /// The fields a config change makes stale; `None` for a config of
    /// another type.
    fn config_stale(
        &self,
        before: Option<&(dyn Any + Send + Sync)>,
        after: &(dyn Any + Send + Sync),
    ) -> Option<Vec<String>>;
    fn check_create_params(
        &self,
        config: &(dyn Any + Send + Sync),
        params: &Value,
    ) -> Option<Vec<SchemaIssue>>;
    fn check_params(
        &self,
        config: &(dyn Any + Send + Sync),
        operation: &str,
        params: &Value,
    ) -> Option<Vec<SchemaIssue>>;
    fn check_precondition(
        &self,
        config: &(dyn Any + Send + Sync),
        entry: &Value,
    ) -> Option<Vec<SchemaIssue>>;
    fn initialize(&self, scope: Scope<'_>, params: &Value) -> Hook<()>;
    fn settle(&self, scope: Scope<'_>, operation: &str, params: &Value) -> Hook<Option<Value>>;
    fn guard(&self, scope: Scope<'_>, request: &GuardRequest<'_>) -> Hook<Option<Veto>>;
    fn validate(
        &self,
        scope: Scope<'_>,
        request: &ValidationRequest<'_>,
    ) -> Hook<Vec<ValidationIssue>>;
    fn validate_referenced(
        &self,
        config: &(dyn Any + Send + Sync),
        owner_type: &str,
        referenced_type: &str,
        request: &ValidationRequest<'_>,
    ) -> Option<Vec<ValidationIssue>>;
    fn operation(&self, scope: Scope<'_>, name: &str, params: &Value) -> Hook<Value>;
    fn deadline(&self, scope: Scope<'_>, name: &str, payload: &Value) -> Hook<()>;
    fn along(&self, scope: Scope<'_>, what: AlongOf) -> Hook<Along>;
    fn after_change(&self, scope: Scope<'_>, change: &Change<'_>) -> Hook<()>;
    fn listens(&self, config: &(dyn Any + Send + Sync)) -> Option<Vec<Listen>>;
    fn hears(&self, type_name: &str, config: &(dyn Any + Send + Sync)) -> Option<Vec<String>>;
    fn concerns(
        &self,
        scope: Scope<'_>,
        written: &Written<'_>,
        after: Option<&str>,
    ) -> Hook<Concerned>;
    fn heard(&self, scope: Scope<'_>, heard: &Heard<'_>) -> Hook<()>;
    fn read_view(&self, scope: Scope<'_>) -> Hook<Map<String, Value>>;
    fn check_signal(
        &self,
        config: &(dyn Any + Send + Sync),
        name: &str,
        data: &Value,
    ) -> Option<Vec<SchemaIssue>>;
    fn check_namespace_params(&self, operation: &str, params: &Value) -> Vec<SchemaIssue>;
    fn namespace(&self, cx: &NamespaceCx<'_>, name: &str, params: &Value) -> Hook<Value>;
    fn read_fields(
        &self,
        config: &(dyn Any + Send + Sync),
        row: &Row,
        tables: &BTreeMap<String, Vec<SubRow>>,
    ) -> Option<Map<String, Value>>;
    fn read_fields_at(
        &self,
        config: &(dyn Any + Send + Sync),
        row: &Row,
        tables: &BTreeMap<String, Vec<SubRow>>,
        now: i64,
    ) -> Option<Map<String, Value>>;
    /// The behavior's answer to a contract's query about a row; the outer
    /// `None` for a config of another type.
    fn answer(
        &self,
        config: &(dyn Any + Send + Sync),
        query: &ContractQuery<'_>,
        row: &Row,
        tables: &BTreeMap<String, Vec<SubRow>>,
        now: i64,
    ) -> Option<Option<Value>>;
}

/// A typed behavior behind [`Erased`].
pub(crate) struct Typed<B>(pub B);

// typed downcasts one side of a config change to the behavior's config.
fn typed<'c, C: 'static>(
    cx: &ConfigCx<'_>,
    side: Option<&'c (dyn Any + Send + Sync)>,
) -> Hook<Option<&'c C>> {
    match side {
        None => Ok(None),
        Some(config) => config
            .downcast_ref::<C>()
            .map(Some)
            .ok_or_else(|| cx.defect("the core holds a config of another type")),
    }
}

impl<B: Behavior> Typed<B> {
    // view is the hook's read-only context, its config downcast; a config
    // of another type is a defect of the core's, refused as the behavior's.
    fn view<'s>(&self, scope: Scope<'s>) -> Hook<View<'s, B::Config>> {
        let config = scope.frame.uses[scope.index]
            .config
            .downcast_ref::<B::Config>()
            .ok_or_else(|| {
                scope.run.defect_of(
                    scope.frame,
                    scope.index,
                    "the core holds a config of another type for this use",
                )
            })?;
        Ok(View {
            run: scope.run,
            frame: scope.frame,
            index: scope.index,
            config,
            action: scope.action,
            precondition: scope.precondition,
        })
    }

    fn cx<'s>(&self, scope: Scope<'s>) -> Hook<Cx<'s, B::Config>> {
        Ok(Cx {
            view: self.view(scope)?,
            writable: scope.writable,
            own: scope.own,
            fired: scope.fired,
            handler: scope.handler,
        })
    }
}

impl<B: Behavior> Erased for Typed<B> {
    fn declaration(&self) -> Declaration {
        self.0.declaration()
    }

    fn parse(&self, raw: &Value, target: &ConfigTarget<'_>) -> Result<AnyConfig, ConfigError> {
        self.0
            .parse_config(raw, target)
            .map(|config| Box::new(config) as AnyConfig)
    }

    fn config_change(
        &self,
        cx: &ConfigCx<'_>,
        before: Option<&(dyn Any + Send + Sync)>,
        after: Option<&(dyn Any + Send + Sync)>,
    ) -> Hook<Option<String>> {
        self.0.config_change(
            cx,
            typed::<B::Config>(cx, before)?,
            typed::<B::Config>(cx, after)?,
        )
    }

    fn config_stale(
        &self,
        before: Option<&(dyn Any + Send + Sync)>,
        after: &(dyn Any + Send + Sync),
    ) -> Option<Vec<String>> {
        let before = match before {
            None => None,
            Some(config) => Some(config.downcast_ref::<B::Config>()?),
        };
        let after = after.downcast_ref::<B::Config>()?;
        Some(self.0.config_stale(before, after))
    }

    fn check_create_params(
        &self,
        config: &(dyn Any + Send + Sync),
        params: &Value,
    ) -> Option<Vec<SchemaIssue>> {
        let config = config.downcast_ref::<B::Config>()?;
        Some(self.0.check_create_params(config, params))
    }

    fn check_params(
        &self,
        config: &(dyn Any + Send + Sync),
        operation: &str,
        params: &Value,
    ) -> Option<Vec<SchemaIssue>> {
        let config = config.downcast_ref::<B::Config>()?;
        Some(self.0.check_params(config, operation, params))
    }

    fn check_precondition(
        &self,
        config: &(dyn Any + Send + Sync),
        entry: &Value,
    ) -> Option<Vec<SchemaIssue>> {
        let config = config.downcast_ref::<B::Config>()?;
        Some(self.0.check_precondition(config, entry))
    }

    fn initialize(&self, scope: Scope<'_>, params: &Value) -> Hook<()> {
        self.0.initialize(&self.cx(scope)?, params)
    }

    fn settle(&self, scope: Scope<'_>, operation: &str, params: &Value) -> Hook<Option<Value>> {
        self.0.settle(&self.view(scope)?, operation, params)
    }

    fn guard(&self, scope: Scope<'_>, request: &GuardRequest<'_>) -> Hook<Option<Veto>> {
        self.0.guard(&self.view(scope)?, request)
    }

    fn validate(
        &self,
        scope: Scope<'_>,
        request: &ValidationRequest<'_>,
    ) -> Hook<Vec<ValidationIssue>> {
        self.0.validate(&self.view(scope)?, request)
    }

    fn validate_referenced(
        &self,
        config: &(dyn Any + Send + Sync),
        owner_type: &str,
        referenced_type: &str,
        request: &ValidationRequest<'_>,
    ) -> Option<Vec<ValidationIssue>> {
        let config = config.downcast_ref::<B::Config>()?;
        Some(
            self.0
                .validate_referenced(config, owner_type, referenced_type, request),
        )
    }

    fn operation(&self, scope: Scope<'_>, name: &str, params: &Value) -> Hook<Value> {
        self.0.operation(&self.cx(scope)?, name, params)
    }

    fn deadline(&self, scope: Scope<'_>, name: &str, payload: &Value) -> Hook<()> {
        self.0.deadline(&self.cx(scope)?, name, payload)
    }

    fn along(&self, scope: Scope<'_>, what: AlongOf) -> Hook<Along> {
        self.0.along(&self.cx(scope)?, what)
    }

    fn after_change(&self, scope: Scope<'_>, change: &Change<'_>) -> Hook<()> {
        self.0.after_change(&self.cx(scope)?, change)
    }

    fn listens(&self, config: &(dyn Any + Send + Sync)) -> Option<Vec<Listen>> {
        let config = config.downcast_ref::<B::Config>()?;
        Some(self.0.listens(config))
    }

    fn hears(&self, type_name: &str, config: &(dyn Any + Send + Sync)) -> Option<Vec<String>> {
        let config = config.downcast_ref::<B::Config>()?;
        Some(self.0.hears(type_name, config))
    }

    fn concerns(
        &self,
        scope: Scope<'_>,
        written: &Written<'_>,
        after: Option<&str>,
    ) -> Hook<Concerned> {
        self.0.concerns(&self.view(scope)?, written, after)
    }

    fn heard(&self, scope: Scope<'_>, heard: &Heard<'_>) -> Hook<()> {
        self.0.heard(&self.cx(scope)?, heard)
    }

    fn read_view(&self, scope: Scope<'_>) -> Hook<Map<String, Value>> {
        self.0.read_view(&self.view(scope)?)
    }

    fn check_signal(
        &self,
        config: &(dyn Any + Send + Sync),
        name: &str,
        data: &Value,
    ) -> Option<Vec<SchemaIssue>> {
        let config = config.downcast_ref::<B::Config>()?;
        Some(self.0.check_signal(config, name, data))
    }

    fn check_namespace_params(&self, operation: &str, params: &Value) -> Vec<SchemaIssue> {
        self.0.check_namespace_params(operation, params)
    }

    fn namespace(&self, cx: &NamespaceCx<'_>, name: &str, params: &Value) -> Hook<Value> {
        self.0.namespace(cx, name, params)
    }

    fn read_fields(
        &self,
        config: &(dyn Any + Send + Sync),
        row: &Row,
        tables: &BTreeMap<String, Vec<SubRow>>,
    ) -> Option<Map<String, Value>> {
        let config = config.downcast_ref::<B::Config>()?;
        Some(self.0.read_fields(config, row, tables))
    }

    fn read_fields_at(
        &self,
        config: &(dyn Any + Send + Sync),
        row: &Row,
        tables: &BTreeMap<String, Vec<SubRow>>,
        now: i64,
    ) -> Option<Map<String, Value>> {
        let config = config.downcast_ref::<B::Config>()?;
        Some(self.0.read_fields_at(config, row, tables, now))
    }

    fn answer(
        &self,
        config: &(dyn Any + Send + Sync),
        query: &ContractQuery<'_>,
        row: &Row,
        tables: &BTreeMap<String, Vec<SubRow>>,
        now: i64,
    ) -> Option<Option<Value>> {
        let config = config.downcast_ref::<B::Config>()?;
        Some(self.0.answer(config, query, row, tables, now))
    }
}
