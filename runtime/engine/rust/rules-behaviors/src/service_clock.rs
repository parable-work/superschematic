//! Staffed time in Workflow states. Each cycle pins its own calendar and
//! thresholds, so a calendar edit cannot change time already promised.
//! Deadline delivery and a transition out of active time settle the same
//! thresholds in order. The emitted flags, events and queue changes travel
//! in one change set held to the row version.

mod calendar;

use std::{collections::BTreeMap, sync::OnceLock};

use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use superschematic_rules::{
    Behavior, Change, ConfigCx, ConfigError, ConfigTarget, Cx, Declaration, Heard, Hook,
    SchemaIssue, View,
};

use self::calendar::Policy;
use crate::{ajv, declared, supply::integer, timers::parse_date_time, workflow};

pub const NAME: &str = "ServiceClock";
pub const DECLARATION: &str = include_str!("../declarations/ServiceClock.behavior.json");
pub const GET_SERVICE_CLOCK: &str = "getServiceClock";
pub const WARNING: &str = "warning";
pub const BREACH: &str = "breach";
const CLOCKS: &str = "clocks";
const CURRENT: &str = "current";

fn file() -> &'static Value {
    static FILE: OnceLock<Value> = OnceLock::new();
    FILE.get_or_init(|| ajv::file(DECLARATION))
}

#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
enum Phase {
    Active,
    Paused,
    Stopped,
}

/// A checked use with the Workflow resolved by its use id.
#[derive(Clone, Debug, PartialEq)]
pub struct ServiceClockConfig {
    status: String,
    states: BTreeMap<String, Phase>,
    policy: Policy,
    permission: Option<String>,
}

impl ServiceClockConfig {
    fn parse(raw: &Value, target: &ConfigTarget<'_>) -> Result<Self, ConfigError> {
        let issues = ajv::config_issues(file(), raw);
        if !issues.is_empty() {
            return Err(ConfigError::Schema(issues));
        }
        let named = raw.get("status").and_then(Value::as_str);
        let mut workflows = target.uses().iter().filter(|entry| {
            entry.behavior == workflow::NAME && named.is_none_or(|id| id == entry.id())
        });
        let use_spec = workflows
            .next()
            .ok_or("status must name a Workflow of the type")?;
        if workflows.next().is_some() {
            return Err("status is required when the type has several Workflows".into());
        }
        let flow = workflow::WorkflowConfig::parse(&use_spec.config_or_empty(), target)?;
        let mut states = BTreeMap::new();
        for (key, phase) in [
            ("active", Phase::Active),
            ("paused", Phase::Paused),
            ("stopped", Phase::Stopped),
        ] {
            for state in raw[key]
                .as_array()
                .into_iter()
                .flatten()
                .filter_map(Value::as_str)
            {
                if !flow.has_state(state) {
                    return Err(format!("{key} names unknown Workflow state {state:?}").into());
                }
                if states.insert(state.to_owned(), phase).is_some() {
                    return Err(
                        format!("state {state:?} belongs to more than one clock phase").into(),
                    );
                }
            }
        }
        for state in &flow.states {
            if !states.contains_key(state) {
                return Err(format!("state {state:?} must be active, paused or stopped").into());
            }
        }

        // JSON Schema also accepts whole numbers spelled with an exponent.
        let mut policy = raw.clone();
        for key in ["targetMs", "warningMs"] {
            if let Some(ms) = integer(&policy[key]) {
                policy[key] = Value::from(ms);
            }
        }
        let policy: Policy = serde_json::from_value(policy).map_err(|err| err.to_string())?;
        policy.calendar()?;
        Ok(Self {
            status: use_spec.id().to_owned(),
            states,
            policy,
            permission: raw["permission"].as_str().map(str::to_owned),
        })
    }
}

#[derive(Clone, Copy, Debug, Default)]
pub struct ServiceClock;

impl Behavior for ServiceClock {
    type Config = ServiceClockConfig;

    fn declaration(&self) -> Declaration {
        declared::declaration_of(file())
    }

    fn parse_config(
        &self,
        raw: &Value,
        target: &ConfigTarget<'_>,
    ) -> Result<Self::Config, ConfigError> {
        ServiceClockConfig::parse(raw, target)
    }

    fn config_change(
        &self,
        _cx: &ConfigCx<'_>,
        before: Option<&Self::Config>,
        after: Option<&Self::Config>,
    ) -> Hook<Option<String>> {
        // A new calendar is safe: it takes effect on reopening. Changing
        // what counts as running would reinterpret a transition mid-cycle.
        if let (Some(old), Some(new)) = (before, after) {
            if (old.status != new.status || old.states != new.states) && _cx.has_rows()? {
                return Ok(Some("changing ServiceClock's Workflow binding or clock phases requires an empty table".into()));
            }
        }
        Ok(None)
    }

    fn check_params(
        &self,
        _config: &Self::Config,
        operation: &str,
        params: &Value,
    ) -> Vec<SchemaIssue> {
        ajv::params_issues(file(), operation, params)
    }

    fn operation(&self, cx: &Cx<'_, Self::Config>, name: &str, _params: &Value) -> Hook<Value> {
        if name != GET_SERVICE_CLOCK {
            return Err(cx.defect(format!("it declares no operation {name}")));
        }
        if let Some(permission) = &cx.config().permission {
            if !cx.can(permission)? {
                return Err(cx.forbidden(format!("{name} needs permission {permission}")));
            }
        }
        let cycle = Cycle::read(cx)?.unwrap_or_else(|| Cycle::new(0, &cx.config().policy));
        cycle.result(cx)
    }

    fn after_change(&self, cx: &Cx<'_, Self::Config>, change: &Change<'_>) -> Hook<()> {
        match change {
            Change::Delete | Change::Purge => Ok(()),
            Change::Deadline { use_id, .. } if *use_id == cx.use_id() => Ok(()),
            // A soft delete dropped the pending thresholds' deadlines and
            // the clock ran on: what passed settles now, and the rest arm
            // again (#1360).
            Change::Restore { .. } => reconcile(cx, cx.now(), Arming::Restored),
            _ => reconcile(cx, cx.now(), Arming::Kept),
        }
    }

    fn heard(&self, cx: &Cx<'_, Self::Config>, heard: &Heard<'_>) -> Hook<()> {
        let Heard::Own { change } = heard else {
            return Ok(());
        };
        // A queued write can be older than the current row. Never replay a
        // past transition over a newer Workflow status.
        let status = &cx.config().status;
        let image = change
            .after
            .as_ref()
            .and_then(|row| row.owned(status, workflow::STATUS));
        if image != cx.get_of(status, workflow::STATUS).as_ref() {
            return Ok(());
        }
        reconcile(cx, change.at.min(cx.now()), Arming::Kept)
    }

    fn deadline(&self, cx: &Cx<'_, Self::Config>, name: &str, _payload: &Value) -> Hook<()> {
        reconcile(cx, cx.now(), Arming::Delivered(name))
    }
}

/// A singleton sub-table row. elapsed_ms excludes the current active
/// interval. The time of an emitted threshold stays available after a stop.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
struct Cycle {
    cycle: i64,
    state: Phase,
    policy: Policy,
    elapsed_ms: i64,
    active_since: Option<i64>,
    warning_at: Option<i64>,
    due_at: Option<i64>,
    warned: bool,
    breached: bool,
}

impl Cycle {
    fn new(cycle: i64, policy: &Policy) -> Self {
        Self {
            cycle,
            state: Phase::Stopped,
            policy: policy.clone(),
            elapsed_ms: 0,
            active_since: None,
            warning_at: None,
            due_at: None,
            warned: false,
            breached: false,
        }
    }

    fn read(view: &View<'_, ServiceClockConfig>) -> Hook<Option<Self>> {
        let Some(mut row) = view
            .sub_rows(CLOCKS)?
            .into_iter()
            .find(|row| row.key == CURRENT)
        else {
            return Ok(None);
        };
        // An adapter can supply a decimal string for a 64-bit column,
        // or ISO 8601 for a date-time.
        for key in ["cycle", "elapsedMs", "activeSince", "warningAt", "dueAt"] {
            if let Some(value) = row.values.get_mut(key) {
                if let Some(ms) =
                    integer(value).or_else(|| value.as_str().and_then(parse_date_time))
                {
                    *value = ms.into();
                }
            }
        }
        serde_json::from_value(Value::Object(row.values))
            .map(Some)
            .map_err(|err| view.defect(format!("invalid ServiceClock row: {err}")))
    }

    fn write(&self, cx: &Cx<'_, ServiceClockConfig>, exists: bool) -> Hook<()> {
        let Value::Object(mut values) = json!(self) else {
            return Err(cx.defect("invalid ServiceClock row"));
        };
        if exists {
            cx.update_row(CLOCKS, CURRENT, values)
        } else {
            values.retain(|_, value| !value.is_null());
            cx.insert_row(CLOCKS, CURRENT, values)
        }
    }

    fn elapsed(&self, at: i64) -> Result<i64, String> {
        let Some(start) = self.active_since else {
            return Ok(self.elapsed_ms);
        };
        Ok(self.elapsed_ms + self.policy.calendar()?.elapsed(start, at))
    }

    fn result(&self, view: &View<'_, ServiceClockConfig>) -> Hook<Value> {
        let mut value = json!({
            "cycle": self.cycle, "state": self.state,
            "elapsedMs": self.elapsed(view.now()).map_err(|err| view.defect(err))?,
            "calendarVersion": self.policy.calendar_version,
            "targetMs": self.policy.target_ms, "warned": self.warned, "breached": self.breached,
        });
        for (key, instant) in [
            ("activeSince", self.active_since),
            ("warningAt", self.warning_at),
            ("dueAt", self.due_at),
        ] {
            if let Some(ms) = instant {
                value[key] = ms.into();
            }
        }
        Ok(value)
    }

    fn pending(&self, name: &str) -> Option<i64> {
        match name {
            WARNING if !self.warned => self.warning_at,
            BREACH if !self.breached => self.due_at,
            _ => None,
        }
    }

    // Settle late work before a pause or stop. A late breach delivered
    // before its warning therefore still emits the warning first.
    fn settle(&mut self, cx: &Cx<'_, ServiceClockConfig>, through: i64) -> Hook<()> {
        for (name, threshold) in [
            (WARNING, self.policy.warning_ms),
            (BREACH, Some(self.policy.target_ms)),
        ] {
            let Some(due) = self.pending(name).filter(|due| *due <= through) else {
                continue;
            };
            cx.emit(
                name,
                json!({
                    "cycle": self.cycle, "calendarVersion": self.policy.calendar_version,
                    "thresholdMs": threshold, "dueAt": due, "firedAt": cx.now(),
                }),
            )?;
            if name == WARNING {
                self.warned = true;
            } else {
                self.breached = true;
            }
        }
        Ok(())
    }

    fn transition(&mut self, next: Phase, at: i64, policy: &Policy) -> Result<(), String> {
        if self.state == next {
            return Ok(());
        }
        if self.state == Phase::Stopped {
            *self = Self::new(self.cycle + 1, policy);
        }
        if next == Phase::Active {
            let calendar = self.policy.calendar()?;
            self.active_since = Some(at);
            if !self.warned {
                self.warning_at = self
                    .policy
                    .warning_ms
                    .map(|ms| calendar.due_at(at, ms - self.elapsed_ms))
                    .transpose()?;
            }
            if !self.breached {
                self.due_at = Some(calendar.due_at(at, self.policy.target_ms - self.elapsed_ms)?);
            }
        } else {
            self.elapsed_ms = self.elapsed(at)?;
            self.active_since = None;
            if !self.warned {
                self.warning_at = None;
            }
            if !self.breached {
                self.due_at = None;
            }
        }
        self.state = next;
        Ok(())
    }
}

// What the host still holds of the row's deadlines as it reconciles.
#[derive(Clone, Copy, Eq, PartialEq)]
enum Arming<'a> {
    /// Each pending threshold's.
    Kept,
    /// Each but the one delivered, which this command spends.
    Delivered(&'a str),
    /// None: a soft delete dropped them (#1360).
    Restored,
}

fn reconcile(cx: &Cx<'_, ServiceClockConfig>, at: i64, arming: Arming<'_>) -> Hook<()> {
    let config = cx.config();
    let status = cx.get_of(&config.status, workflow::STATUS);
    let state = status
        .as_ref()
        .and_then(Value::as_str)
        .and_then(|s| config.states.get(s))
        .copied()
        .ok_or_else(|| cx.defect("Workflow status has no ServiceClock phase"))?;
    let before = Cycle::read(cx)?;
    let mut cycle = before
        .clone()
        .unwrap_or_else(|| Cycle::new(0, &config.policy));
    cycle.settle(cx, at)?;
    cycle
        .transition(state, at, &config.policy)
        .map_err(|err| cx.defect(err))?;
    if at < cx.now() {
        cycle.settle(cx, cx.now())?;
    }
    if before.as_ref() != Some(&cycle) {
        cycle.write(cx, before.is_some())?;
    }
    for name in [WARNING, BREACH] {
        let was = before.as_ref().and_then(|old| old.pending(name));
        let now = cycle.pending(name);
        // A delivery spends its own arming. Restore a newer deadline if
        // a stale message arrives while the new cycle is still running.
        let spent = arming == Arming::Delivered(name);
        if now != was || spent || arming == Arming::Restored {
            if let Some(due) = now {
                cx.arm(name, due, Value::Null)?;
            } else if !spent {
                cx.clear(name)?;
            }
        }
    }
    Ok(())
}
