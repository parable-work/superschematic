//! One schedule per business key. Dates are canonical local calendar dates,
//! so comparison is independent of a host's clock, zone and worker schedule.
//! A correction retires its source and appends new immutable intervals.

use std::sync::OnceLock;

use jiff::civil::Date;
use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};
use superschematic_rules::{
    Behavior, Condition, ConfigCx, ConfigError, ConfigTarget, Cx, Declaration, Hook, SchemaIssue,
    SubRow, Veto,
};

use crate::{
    ajv, declared,
    subjects::{uuid_value, uuid_wire},
    supply::{integer, MAX_SAFE_INTEGER},
};

pub const NAME: &str = "EffectiveDates";
pub const DECLARATION: &str = include_str!("../declarations/EffectiveDates.behavior.json");
const INTERVALS: &str = "intervals";

fn file() -> &'static Value {
    static FILE: OnceLock<Value> = OnceLock::new();
    FILE.get_or_init(|| ajv::file(DECLARATION))
}

#[derive(Clone, Copy, Debug, Deserialize, Eq, PartialEq)]
#[serde(rename_all = "lowercase")]
enum ValueType {
    Integer,
    Number,
    String,
    Boolean,
    Object,
}

#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct EffectiveDatesConfig {
    value_type: ValueType,
    write_permission: String,
    read_permission: Option<String>,
}

type Config = EffectiveDatesConfig;

#[derive(Clone, Copy, Debug, Default)]
pub struct EffectiveDates;

impl Behavior for EffectiveDates {
    type Config = Config;

    fn declaration(&self) -> Declaration {
        declared::declaration_of(file())
    }

    fn parse_config(&self, raw: &Value, target: &ConfigTarget<'_>) -> Result<Config, ConfigError> {
        let issues = ajv::config_issues(file(), raw);
        if !issues.is_empty() {
            return Err(ConfigError::Schema(issues));
        }
        if target.field().is_some() {
            return Err("EffectiveDates is anchored on the type".into());
        }
        serde_json::from_value(raw.clone()).map_err(|err| err.to_string().into())
    }

    fn config_change(
        &self,
        cx: &ConfigCx<'_>,
        before: Option<&Config>,
        after: Option<&Config>,
    ) -> Hook<Option<String>> {
        // The core checks removal here only for a populated table.
        if after.is_none() {
            return Ok(Some(
                "removing EffectiveDates requires an empty table".into(),
            ));
        }
        if let (Some(old), Some(new)) = (before, after) {
            if old.value_type != new.value_type && cx.has_rows()? {
                return Ok(Some(
                    "changing EffectiveDates valueType requires an empty table".into(),
                ));
            }
        }
        Ok(None)
    }

    fn check_params(&self, _: &Config, operation: &str, params: &Value) -> Vec<SchemaIssue> {
        ajv::params_issues(file(), operation, params)
    }

    fn operation(&self, cx: &Cx<'_, Config>, operation: &str, params: &Value) -> Hook<Value> {
        let config = cx.config();
        let writing = matches!(operation, "schedule" | "supersede" | "cancel");
        let permission = if writing {
            Some(&config.write_permission)
        } else {
            config.read_permission.as_ref()
        };
        if let Some(permission) = permission {
            if !cx.can(permission)? {
                return Err(cx.forbidden(format!("{operation} needs permission {permission}")));
            }
        }
        if writing {
            // Both UUID spellings accepted by the adapters name the same
            // business key. Lock before reading even an empty schedule.
            let key = cx.key().ok_or_else(|| cx.defect("missing business key"))?;
            let key = uuid_value(key)
                .map(uuid_wire)
                .unwrap_or_else(|| key.to_owned());
            cx.lock(format!("{NAME}/{}/{key}", cx.type_name()))?;
        }
        match operation {
            "schedule" => schedule(cx, params),
            "supersede" | "cancel" => {
                let current = by_version(cx, &params["version"])?
                    .filter(|interval| interval.active)
                    .ok_or_else(|| {
                        cx.veto(Veto::new("version is not active").with_code("inactive_version"))
                    })?;
                if operation == "cancel" {
                    current.retire(cx)?;
                    return Ok(json!({ "version": current.version }));
                }
                supersede(cx, params, current)
            }
            "resolveAt" => {
                let date = business_date(cx, &params["date"])?;
                let conditions = active().test("validFrom", "lte", json!(date));
                let interval = cx
                    .sub_rows_where(INTERVALS, &conditions)?
                    .into_iter()
                    .find(|row| ends_after(row, date))
                    .map(|row| Interval::read(cx, row))
                    .transpose()?;
                Ok(resolution(interval))
            }
            "getEffectiveVersion" => Ok(resolution(by_version(cx, &params["version"])?)),
            _ => Err(cx.defect(format!("unknown operation {operation}"))),
        }
    }
}

fn business_date<'a>(cx: &Cx<'_, Config>, value: &'a Value) -> Hook<&'a str> {
    value
        .as_str()
        .filter(|text| !text.starts_with("0000") && text.parse::<Date>().is_ok())
        .ok_or_else(|| {
            cx.veto(Veto::new("expected a valid YYYY-MM-DD date").with_code("invalid_interval"))
        })
}

fn checked_value(cx: &Cx<'_, Config>, value: &Value) -> Hook<Value> {
    match cx.config().value_type {
        ValueType::Integer if value.is_number() => {
            if let Some(n) =
                integer(value).filter(|n| (-MAX_SAFE_INTEGER..=MAX_SAFE_INTEGER).contains(n))
            {
                return Ok(n.into());
            }
        }
        ValueType::Number if value.is_number() => return Ok(value.clone()),
        ValueType::String if value.is_string() => return Ok(value.clone()),
        ValueType::Boolean if value.is_boolean() => return Ok(value.clone()),
        ValueType::Object if value.is_object() => return Ok(value.clone()),
        _ => {}
    }
    Err(cx.veto(Veto::new("value does not match valueType").with_code("invalid_value")))
}

#[derive(Serialize)]
struct Interval {
    version: String,
    from: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    until: Option<String>,
    value: Value,
    // The snapshot never changes. Only its membership in the schedule does.
    #[serde(skip)]
    active: bool,
}

impl Interval {
    fn proposed(cx: &Cx<'_, Config>, params: &Value, end: Option<&str>) -> Hook<Self> {
        let from = business_date(cx, &params["from"])?;
        let until = params
            .get("until")
            .map(|v| business_date(cx, v))
            .transpose()?
            .or(end);
        if until.is_some_and(|end| end <= from) {
            return Err(
                cx.veto(Veto::new("until must be after from").with_code("invalid_interval"))
            );
        }
        Ok(Self {
            version: cx.new_key("version")?,
            from: from.into(),
            until: until.map(str::to_owned),
            value: checked_value(cx, &params["value"])?,
            active: true,
        })
    }

    fn read(cx: &Cx<'_, Config>, row: SubRow) -> Hook<Self> {
        let invalid = || cx.defect("invalid stored interval");
        Ok(Self {
            from: row
                .value("validFrom")
                .and_then(Value::as_str)
                .ok_or_else(invalid)?
                .into(),
            until: row
                .value("validUntil")
                .and_then(Value::as_str)
                .map(str::to_owned),
            value: row.value("payload").ok_or_else(invalid)?.clone(),
            active: row
                .value("active")
                .and_then(Value::as_bool)
                .ok_or_else(invalid)?,
            version: row.key,
        })
    }

    fn insert(&self, cx: &Cx<'_, Config>) -> Hook<()> {
        let mut fields = Map::from_iter([
            ("validFrom".into(), json!(self.from)),
            ("payload".into(), self.value.clone()),
            ("active".into(), Value::Bool(true)),
        ]);
        if let Some(end) = &self.until {
            fields.insert("validUntil".into(), json!(end));
        }
        cx.insert_row(INTERVALS, &self.version, fields)
    }

    fn retire(&self, cx: &Cx<'_, Config>) -> Hook<()> {
        cx.update_row(
            INTERVALS,
            &self.version,
            Map::from_iter([("active".into(), Value::Bool(false))]),
        )
    }
}

fn active() -> Condition {
    Condition::new().test("active", "eq", Value::Bool(true))
}

fn ends_after(row: &SubRow, date: &str) -> bool {
    row.value("validUntil")
        .and_then(Value::as_str)
        .is_none_or(|end| date < end)
}

fn by_version(cx: &Cx<'_, Config>, version: &Value) -> Hook<Option<Interval>> {
    let condition = Condition::new().test("version", "eq", version.clone());
    cx.sub_rows_where(INTERVALS, &condition)?
        .into_iter()
        .next()
        .map(|row| Interval::read(cx, row))
        .transpose()
}

fn resolution(interval: Option<Interval>) -> Value {
    match interval {
        None => json!({"found": false}),
        Some(i) => json!({"found": true, "active": i.active, "interval": i}),
    }
}

fn schedule(cx: &Cx<'_, Config>, params: &Value) -> Hook<Value> {
    let proposed = Interval::proposed(cx, params, None)?;
    // Half-open ranges intersect iff each starts before the other's end.
    let mut candidates = active();
    if let Some(end) = &proposed.until {
        candidates = candidates.test("validFrom", "lt", json!(end));
    }
    if cx
        .sub_rows_where(INTERVALS, &candidates)?
        .iter()
        .any(|row| ends_after(row, &proposed.from))
    {
        return Err(
            cx.veto(Veto::new("interval overlaps an active version").with_code("interval_overlap"))
        );
    }
    proposed.insert(cx)?;
    Ok(json!(proposed))
}

fn supersede(cx: &Cx<'_, Config>, params: &Value, old: Interval) -> Hook<Value> {
    let replacement = Interval::proposed(cx, params, old.until.as_deref())?;
    if replacement.from < old.from
        || old
            .until
            .as_ref()
            .is_some_and(|end| replacement.until.as_ref() > Some(end))
    {
        return Err(cx.veto(
            Veto::new("replacement extends outside the original interval")
                .with_code("outside_interval"),
        ));
    }
    // The replacement and the retained pieces exactly partition the old
    // interval. None can overlap any other version in the schedule.
    old.retire(cx)?;
    replacement.insert(cx)?;
    let mut retained = vec![];
    if old.from < replacement.from {
        let prefix = Interval {
            version: cx.new_key("version")?,
            from: old.from,
            until: Some(replacement.from.clone()),
            value: old.value.clone(),
            active: true,
        };
        prefix.insert(cx)?;
        retained.push(prefix.version);
    }
    if let Some(end) = &replacement.until {
        if Some(end) != old.until.as_ref() {
            let suffix = Interval {
                version: cx.new_key("version")?,
                from: end.clone(),
                until: old.until,
                value: old.value,
                active: true,
            };
            suffix.insert(cx)?;
            retained.push(suffix.version);
        }
    }
    Ok(json!({"interval": replacement, "retained": retained}))
}
