//! A provider call crosses two commits. The first reserves a send, the
//! second acknowledges it. Silence between them can never prove failure.
//! Only the adapter performs I/O, always with the original intent's key.

use std::sync::OnceLock;

use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};
use sha2::{Digest, Sha256};
use superschematic_rules::{
    Behavior, ConfigError, ConfigTarget, Cx, Declaration, GuardRequest, Hook, Refusal, SchemaIssue,
    Veto, View,
};

use crate::{ajv, declared, supply::integer, values::normalize_numbers};

pub const NAME: &str = "ExternalAction";
pub const DECLARATION: &str = include_str!("../declarations/ExternalAction.behavior.json");
const TABLE: &str = "actions";
const CURRENT: &str = "current";
const LEASE: &str = "lease";
const MAX_ATTEMPTS: usize = 16;

fn file() -> &'static Value {
    static FILE: OnceLock<Value> = OnceLock::new();
    FILE.get_or_init(|| ajv::file(DECLARATION))
}

#[derive(Clone, Copy, Debug, Default)]
pub struct ExternalAction;

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
enum Recovery {
    Idempotent,
    Query,
    Manual,
}

#[derive(Clone, Debug)]
pub struct ExternalActionConfig {
    recovery: Recovery,
    lease_ms: i64,
    request: String,
    worker: String,
    review: String,
}

type Config = ExternalActionConfig;

impl Behavior for ExternalAction {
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
            return Err("ExternalAction is anchored on the type".into());
        }
        let permission = |name: &str| raw[name].as_str().unwrap_or_default().to_owned();
        Ok(Config {
            recovery: serde_json::from_value(raw["recovery"].clone()).map_err(|e| e.to_string())?,
            lease_ms: integer(&raw["leaseMs"]).unwrap_or(60_000),
            request: permission("requestPermission"),
            worker: permission("workerPermission"),
            review: permission("reviewPermission"),
        })
    }

    fn check_params(&self, _: &Config, name: &str, params: &Value) -> Vec<SchemaIssue> {
        ajv::params_issues(file(), name, params)
    }

    fn guard(&self, view: &View<'_, Config>, request: &GuardRequest<'_>) -> Hook<Option<Veto>> {
        if matches!(request, GuardRequest::Delete)
            && Intent::read(view)?
                .is_some_and(|intent| !matches!(intent.state(), "succeeded" | "failed"))
        {
            return Ok(Some(
                Veto::new("resolve the outstanding external action before deleting its row")
                    .with_code("action_pending"),
            ));
        }
        Ok(None)
    }

    fn operation(&self, cx: &Cx<'_, Config>, name: &str, params: &Value) -> Hook<Value> {
        let config = cx.config();
        let allowed = match name {
            "requestAction" => cx.can(&config.request)?,
            "resolveAction" => cx.can(&config.review)?,
            "getAction" => {
                cx.can(&config.request)? || cx.can(&config.worker)? || cx.can(&config.review)?
            }
            "claimAction" | "reportAction" | "retryAction" | "reconcileAction" => {
                cx.can(&config.worker)?
            }
            _ => return Err(cx.defect(format!("unknown operation {name}"))),
        };
        if !allowed || cx.caller().subject.is_empty() {
            return Err(cx.forbidden(format!("{name} requires an authorized subject")));
        }
        if cx.caller().subject.len() > 256 {
            return Err(Refusal::invalid_argument("subject exceeds 256 bytes").into());
        }
        let current = Intent::read(cx)?;
        if name == "getAction" {
            return Ok(current.map_or_else(
                || json!({"state":"idle","history":[]}),
                |intent| intent.status(),
            ));
        }
        if name == "requestAction" {
            return request(cx, current, &params["request"]);
        }
        let mut intent = current
            .filter(|intent| intent.matches(params))
            .ok_or_else(|| cx.veto(stale()))?;
        let result = match name {
            "claimAction" => intent.claim(cx)?,
            "reportAction" => {
                intent.report(cx, params, false)?;
                intent.status()
            }
            _ => {
                intent.recover(cx, name, params)?;
                intent.status()
            }
        };
        cx.update_row(TABLE, CURRENT, intent.fields())?;
        Ok(result)
    }

    fn deadline(&self, cx: &Cx<'_, Config>, name: &str, payload: &Value) -> Hook<()> {
        if name != LEASE {
            return Err(Refusal::invalid_argument("unknown ExternalAction deadline").into());
        }
        let Some(mut intent) = Intent::read(cx)?.filter(|intent| intent.matches(payload)) else {
            return Err(Refusal::not_found("no matching external action lease").into());
        };
        intent.report(cx, &json!({"outcome":"unknown"}), true)?;
        cx.update_row(TABLE, CURRENT, intent.fields())
    }
}

fn stale() -> Veto {
    Veto::new("this attempt is no longer available to this caller").with_code("stale_attempt")
}

fn bounded(value: &Value, name: &str, limit: usize) -> Hook<()> {
    if !value.as_object().is_some_and(|members| !members.is_empty())
        || !serde_json::to_vec(value).is_ok_and(|bytes| bytes.len() <= limit)
    {
        return Err(Refusal::invalid_argument(format!(
            "{name} must be a nonempty object of at most {limit} bytes"
        ))
        .into());
    }
    Ok(())
}

fn request(cx: &Cx<'_, Config>, current: Option<Intent>, request: &Value) -> Hook<Value> {
    bounded(request, "request", 16 * 1024)?;
    if let Some(mut intent) = current {
        // Compare the original JSON numbers precisely, even for amounts
        // too large for an f64. The persisted request stays untouched.
        let mut presented = request.clone();
        normalize_numbers(&mut presented);
        normalize_numbers(&mut intent.request);
        if presented != intent.request {
            return Err(cx.veto(
                Veto::new("this row already has a different intent").with_code("intent_exists"),
            ));
        }
        cx.unchanged()?;
        return Ok(intent.status());
    }
    // A new command can repeat a lost response. Only the first insertion
    // allocates a provider key. Never embed a raw row key in the event.
    let seed = json!([cx.type_name(), cx.key(), cx.new_key("intent")?]);
    let intent = Intent {
        key: Sha256::digest(seed.to_string())
            .iter()
            .map(|b| format!("{b:02x}"))
            .collect(),
        request: request.clone(),
        requested_by: cx.caller().subject.clone(),
        requested_at: cx.now(),
        recovery: cx.config().recovery,
        history: Vec::new(),
    };
    cx.insert_row(TABLE, CURRENT, intent.fields())?;
    cx.emit("dispatch", intent.ticket())?;
    Ok(intent.status())
}

// An intent never changes its request or recovery policy. Each claim
// appends a record. A report and one later recovery fill separate parts
// of that record, so a successful recovery cannot erase the uncertainty.
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
struct Intent {
    key: String,
    request: Value,
    requested_by: String,
    requested_at: i64,
    recovery: Recovery,
    history: Vec<Attempt>,
}

#[derive(Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
struct Attempt {
    attempt: usize,
    holder: String,
    claimed_at: i64,
    lease_until: i64,
    #[serde(skip_serializing_if = "Option::is_none")]
    outcome: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    reported_at: Option<i64>,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    expired: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    reference: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    receipt: Option<Value>,
    #[serde(skip_serializing_if = "Option::is_none")]
    recovery: Option<Resolution>,
}

#[derive(Serialize, Deserialize)]
struct Resolution {
    method: Recovery,
    by: String,
    at: i64,
    decision: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    reference: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    receipt: Option<Value>,
}

impl Intent {
    fn read(view: &View<'_, Config>) -> Hook<Option<Self>> {
        let Some(mut row) = view
            .sub_rows(TABLE)?
            .into_iter()
            .find(|row| row.key == CURRENT)
        else {
            return Ok(None);
        };
        let value = row
            .values
            .remove("record")
            .ok_or_else(|| view.defect("missing intent record"))?;
        serde_json::from_value(value)
            .map(Some)
            .map_err(|_| view.defect("invalid intent record"))
    }

    fn fields(&self) -> Map<String, Value> {
        Map::from_iter([("record".to_owned(), json!(self))])
    }

    fn state(&self) -> &str {
        let Some(last) = self.history.last() else {
            return "pending";
        };
        match last.recovery.as_ref().map(|r| r.decision.as_str()) {
            Some("retry") => "pending",
            Some(result) => result,
            None => last.outcome.as_deref().unwrap_or("claimed"),
        }
    }

    fn attempt(&self) -> usize {
        self.history.len() + usize::from(self.state() == "pending")
    }

    fn ticket(&self) -> Value {
        json!({"key": self.key, "attempt": self.attempt()})
    }

    fn matches(&self, params: &Value) -> bool {
        params["key"] == self.key && integer(&params["attempt"]) == Some(self.attempt() as i64)
    }

    fn status(&self) -> Value {
        let mut status = json!({
            "key": self.key, "attempt": self.attempt(), "state": self.state(),
            "requestedBy": self.requested_by, "requestedAt": self.requested_at,
            "recovery": self.recovery, "history": self.history
        });
        // Keep the immutable request off status reads and all queues.
        if let Some(last) = self.history.last().filter(|a| a.attempt == self.attempt()) {
            let decision = last.recovery.as_ref();
            if let Some(reference) = decision
                .and_then(|r| r.reference.as_ref())
                .or(last.reference.as_ref())
            {
                status["reference"] = json!(reference);
            }
            if let Some(receipt) = decision
                .and_then(|r| r.receipt.as_ref())
                .or(last.receipt.as_ref())
            {
                status["receipt"] = receipt.clone();
            }
        }
        status
    }

    fn claim(&mut self, cx: &Cx<'_, Config>) -> Hook<Value> {
        if self.state() != "pending" {
            return Err(cx.veto(stale()));
        }
        let until = cx
            .now()
            .checked_add(cx.config().lease_ms)
            .ok_or_else(|| Refusal::invalid_argument("lease expiry out of range"))?;
        self.history.push(Attempt {
            attempt: self.attempt(),
            holder: cx.caller().subject.clone(),
            claimed_at: cx.now(),
            lease_until: until,
            outcome: None,
            reported_at: None,
            expired: false,
            reference: None,
            receipt: None,
            recovery: None,
        });
        cx.arm(LEASE, until, self.ticket())?;
        Ok(
            json!({"key": self.key, "attempt": self.attempt(), "leaseUntil": until, "request": self.request}),
        )
    }

    fn report(&mut self, cx: &Cx<'_, Config>, params: &Value, expired: bool) -> Hook<()> {
        if self.state() != "claimed" {
            return Err(cx.veto(stale()));
        }
        let last = self.history.last_mut().ok_or_else(|| cx.veto(stale()))?;
        if expired != (cx.now() >= last.lease_until)
            || (!expired && (last.holder != cx.caller().subject || cx.now() < last.claimed_at))
        {
            return Err(cx.veto(stale()));
        }
        let outcome = params["outcome"].as_str().unwrap_or_default();
        if outcome != "unknown" || params.get("receipt").is_some() {
            bounded(&params["receipt"], "receipt", 2048)?;
        }
        last.reported_at = Some(cx.now());
        last.expired = expired;
        last.outcome = Some(outcome.to_owned());
        last.reference = params["reference"].as_str().map(str::to_owned);
        last.receipt = params.get("receipt").cloned();
        if !expired {
            cx.clear(LEASE)?;
        }
        self.notify(cx)
    }

    fn recover(&mut self, cx: &Cx<'_, Config>, name: &str, params: &Value) -> Hook<()> {
        if self.state() != "unknown" {
            return Err(cx.veto(stale()));
        }
        let blocked = || {
            cx.veto(
                Veto::new("a different recovery decision is required")
                    .with_code("recovery_required"),
            )
        };
        let (method, decision) = match name {
            "retryAction" if self.recovery == Recovery::Idempotent => {
                (Recovery::Idempotent, "retry")
            }
            "reconcileAction" if self.recovery == Recovery::Query => {
                let outcome = params["outcome"].as_str().unwrap_or_default();
                (
                    Recovery::Query,
                    if outcome == "absent" {
                        "retry"
                    } else {
                        outcome
                    },
                )
            }
            "resolveAction" => (
                Recovery::Manual,
                params["decision"].as_str().unwrap_or_default(),
            ),
            _ => return Err(blocked()),
        };
        if decision == "retry" && self.history.len() >= MAX_ATTEMPTS {
            return Err(blocked());
        }
        if method != Recovery::Idempotent {
            bounded(&params["receipt"], "receipt", 2048)?;
        }
        let last = self.history.last_mut().ok_or_else(|| cx.veto(stale()))?;
        last.recovery = Some(Resolution {
            method,
            by: cx.caller().subject.clone(),
            at: cx.now(),
            decision: decision.to_owned(),
            reference: params["reference"].as_str().map(str::to_owned),
            receipt: params.get("receipt").cloned(),
        });
        self.notify(cx)
    }

    fn notify(&self, cx: &Cx<'_, Config>) -> Hook<()> {
        let mut payload = self.ticket();
        match self.state() {
            "pending" => cx.emit("dispatch", payload),
            "unknown" => {
                payload["recovery"] = json!(if self.history.len() >= MAX_ATTEMPTS {
                    Recovery::Manual
                } else {
                    self.recovery
                });
                cx.emit("actionUnknown", payload)
            }
            outcome => {
                payload["outcome"] = json!(outcome);
                cx.emit("actionCompleted", payload)
            }
        }
    }
}
