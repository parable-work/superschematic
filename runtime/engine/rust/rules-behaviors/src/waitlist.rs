//! FIFO claims for a single interchangeable unit. Workflow owns the claim's
//! lifecycle and Holds takes, releases or commits the unit in the same write.
//! A failed reservation rolls back the ticket, offer and deadline together.
//! A successful release requests another promotion via the event queue so
//! the next claim's veto can never undo a release.

mod queue;

use std::sync::OnceLock;

use serde_json::{json, Value};
use superschematic_rules::{
    Behavior, ConfigError, ConfigTarget, Cx, Declaration, GuardRequest, Hook, Refusal, SchemaIssue,
    Veto, View,
};

use crate::{
    ajv, declared, flow,
    holds::{self, Amount, HoldAsk, HoldSource, HoldsConfig},
    stock, subjects, supply, workflow,
};
use queue::Queue;

pub const NAME: &str = "Waitlist";
pub const DECLARATION: &str = include_str!("../declarations/Waitlist.behavior.json");
const STATE: &str = "state";
const POSITION: &str = "position";
const EXPIRES_AT: &str = "expiresAt";
const EXPIRE: &str = "expireOffer";

fn file() -> &'static Value {
    static FILE: OnceLock<Value> = OnceLock::new();
    FILE.get_or_init(|| ajv::file(DECLARATION))
}

/// All lifecycle states except the initial one are named explicitly.
/// The resource and Workflow come from the same Holds configuration
/// that will make the reservation.
pub struct WaitlistConfig {
    claimant: String,
    claimant_type: String,
    resource: String,
    resource_type: String,
    schema: String,
    status: String,
    initial: String,
    offered: String,
    accepted: String,
    released: String,
    offer_ms: i64,
    permission: String,
}

fn field_type(target: &ConfigTarget<'_>, name: &str) -> Result<String, ConfigError> {
    target
        .fields()
        .iter()
        .find(|field| field.name == name && subjects::holds_subject(&field.type_name))
        .map(|field| field.type_name.clone())
        .ok_or_else(|| format!("{name:?} must be an own string or UUID field").into())
}

impl WaitlistConfig {
    fn parse(raw: &Value, target: &ConfigTarget<'_>) -> Result<Self, ConfigError> {
        let issues = ajv::config_issues(file(), raw);
        if !issues.is_empty() {
            return Err(ConfigError::Schema(issues));
        }
        if target.field().is_some() {
            return Err("Waitlist is anchored on the claim type".into());
        }
        let use_spec = target
            .uses()
            .iter()
            .find(|entry| entry.behavior == holds::NAME && entry.field().is_none())
            .ok_or("a claim must compose Holds")?;
        let config = use_spec.config_or_empty();
        let holds = HoldsConfig::parse(&config, target)?;
        let [(name, unit)] = holds.holds.as_slice() else {
            return Err("Waitlist needs exactly one hold".into());
        };
        let HoldSource::Link { field, schema, .. } = &unit.source else {
            return Err("a waitlisted hold must name a single link".into());
        };
        if unit.ask != HoldAsk::Quantity(Amount::Count(1))
            || supply::integer(&config["holds"][name]["quantity"]) != Some(1)
        {
            return Err("a waitlisted hold needs a fixed quantity of 1".into());
        }
        let claimant = raw["claimant"].as_str().unwrap_or_default();
        if field == claimant {
            return Err("claimant and resource must be distinct fields".into());
        }
        let offered = raw["offered"].as_str().unwrap_or_default();
        let accepted = raw["accepted"].as_str().unwrap_or_default();
        let released = raw["released"].as_str().unwrap_or_default();
        if holds.take_on.as_deref().unwrap_or_default() != [offered]
            || holds.commit_on != [accepted]
            || holds.release_on != [released]
            || !holds.return_on.is_empty()
        {
            return Err(
                "Holds must take on offered, commit on accepted and release on released only"
                    .into(),
            );
        }
        let flow = flow::flow_of(target, Some(&holds.status))?;
        let initial = flow.initial.as_str();
        let states = [initial, offered, accepted, released];
        if flow.states.len() != states.len()
            || states
                .iter()
                .enumerate()
                .any(|(i, state)| states[..i].contains(state))
        {
            return Err(
                "Workflow must have distinct initial, offered, accepted and released states".into(),
            );
        }
        let edges = [
            (initial, offered),
            (initial, released),
            (offered, accepted),
            (offered, released),
        ];
        if flow.transitions.len() != edges.len()
            || edges
                .iter()
                .any(|(from, to)| !flow::leads(&flow.transitions, from, to))
        {
            return Err("Workflow needs only initial to offered or released, and offered to accepted or released".into());
        }
        let workflow = target
            .uses()
            .iter()
            .find(|entry| entry.id() == holds.status)
            .ok_or("missing Workflow")?
            .config_or_empty();
        if workflow.get("named").is_some() {
            return Err("a waitlisted Workflow cannot use named states".into());
        }
        for edge in workflow["transitions"].as_array().into_iter().flatten() {
            if edge["to"] == released
                && (edge.get("by").is_some() || edge.get("permission").is_some())
            {
                return Err("release transitions must allow withdrawal and automatic expiry without by or permission".into());
            }
        }
        Ok(Self {
            claimant: claimant.to_owned(),
            claimant_type: field_type(target, claimant)?,
            resource: field.clone(),
            resource_type: field_type(target, field)?,
            schema: schema.clone(),
            status: holds.status,
            initial: flow.initial,
            offered: offered.to_owned(),
            accepted: accepted.to_owned(),
            released: released.to_owned(),
            offer_ms: supply::integer(&raw["offerMs"]).ok_or("invalid offerMs")?,
            permission: raw["offerPermission"]
                .as_str()
                .unwrap_or_default()
                .to_owned(),
        })
    }

    fn owner(&self, view: &View<'_, Self>) -> bool {
        subjects::names_subject(
            &self.claimant_type,
            view.own_field(&self.claimant).as_ref(),
            &view.caller().subject,
        )
    }

    fn check_stock(&self, view: &View<'_, Self>) -> Hook<()> {
        let stock = view
            .read_spec(&self.schema)?
            .and_then(|spec| spec.use_of(stock::NAME));
        if !stock.is_some_and(|(_, entry)| {
            entry.behavior == stock::NAME && entry.config_or_empty()["backorder"] != true
        }) {
            return Err(view.veto(resource_error()));
        }
        Ok(())
    }
}

fn resource_error() -> Veto {
    Veto::new("a claim needs a linked Stock resource without backorders")
        .with_code("waitlist_resource")
}

fn summary(view: &View<'_, WaitlistConfig>) -> Value {
    let mut result = json!({"state": view.get(STATE)});
    for field in [POSITION, EXPIRES_AT] {
        if let Some(value) = view.get(field).as_ref().and_then(supply::integer) {
            result[field] = json!(value);
        }
    }
    result
}

#[derive(Clone, Copy, Debug, Default)]
pub struct Waitlist;

impl Behavior for Waitlist {
    type Config = WaitlistConfig;

    fn declaration(&self) -> Declaration {
        declared::declaration(DECLARATION)
    }

    fn parse_config(
        &self,
        raw: &Value,
        target: &ConfigTarget<'_>,
    ) -> Result<Self::Config, ConfigError> {
        WaitlistConfig::parse(raw, target)
    }

    fn check_params(&self, _: &Self::Config, name: &str, params: &Value) -> Vec<SchemaIssue> {
        ajv::params_issues(file(), name, params)
    }

    fn initialize(&self, cx: &Cx<'_, Self::Config>, _: &Value) -> Hook<()> {
        cx.set(STATE, "new")
    }

    fn guard(
        &self,
        view: &View<'_, Self::Config>,
        request: &GuardRequest<'_>,
    ) -> Hook<Option<Veto>> {
        let config = view.config();
        let state = view.get(STATE);
        let active = matches!(
            state.as_ref().and_then(Value::as_str),
            Some("waiting" | "offered")
        );
        let protected = match request {
            GuardRequest::Update { after, .. } if active => [&config.claimant, &config.resource]
                .iter()
                .any(|key| view.own_field(key).as_ref() != after.get(*key)),
            GuardRequest::Delete => active,
            GuardRequest::Operation {
                use_id,
                operation: workflow::TRANSITION,
                caller,
                caller_type,
                ..
            } if *use_id == config.status => {
                *caller != Some(view.use_id()) || caller_type.is_some()
            }
            GuardRequest::Operation {
                behavior: holds::NAME,
                operation: holds::RETAKE_HOLDS,
                ..
            } => true,
            _ => false,
        };
        Ok(protected.then(|| {
            Veto::new("use the waitlist to manage this claim").with_code("waitlist_protected")
        }))
    }

    fn operation(&self, cx: &Cx<'_, Self::Config>, op: &str, _: &Value) -> Hook<Value> {
        let config = cx.config();
        let permitted = match op {
            "offer" => cx.can(&config.permission)?,
            "getWaitlist" => config.owner(cx) || cx.can(&config.permission)?,
            _ => config.owner(cx),
        };
        if !permitted {
            return Err(cx.forbidden("this caller cannot perform the requested waitlist operation"));
        }
        let state = cx.get(STATE);
        match (op, state.as_ref().and_then(Value::as_str)) {
            ("getWaitlist", Some(_)) => (),
            // Existing rows from a direct schema migration may have a
            // Workflow and reservation but no initialized waitlist state.
            ("join" | "reserve", Some("new"))
                if cx.get_of(&config.status, workflow::STATUS) == Some(json!(config.initial)) =>
            {
                config.check_stock(cx)?;
                let queue = Queue::open(cx)?;
                if op == "join" {
                    let resource = cx.own_field(&config.resource);
                    let key = resource
                        .as_ref()
                        .and_then(Value::as_str)
                        .unwrap_or_default();
                    if cx.row_of(&config.schema, key)?.is_none() {
                        return Err(cx.veto(resource_error()));
                    }
                }
                let position = queue.join(cx, op == "join")?;
                cx.set(POSITION, position)?;
                if op == "reserve" {
                    offer(cx, position)?;
                } else {
                    cx.set(STATE, "waiting")?;
                }
            }
            ("offer", Some("waiting")) => {
                config.check_stock(cx)?;
                let position = Queue::open(cx)?.promote(cx)?;
                offer(cx, position)?;
            }
            ("withdraw", Some("waiting")) => finish(cx, "withdrawn", false)?,
            ("withdraw" | "accept" | "decline", Some("offered")) => {
                let due = cx
                    .get(EXPIRES_AT)
                    .as_ref()
                    .and_then(supply::integer)
                    .ok_or_else(|| cx.defect("an offered unit has no expiry"))?;
                let outcome = match op {
                    "accept" if cx.now() >= due => {
                        return Err(
                            cx.veto(Veto::new("the offer has expired").with_code("offer_expired"))
                        )
                    }
                    _ if cx.now() >= due => "expired",
                    "accept" => "accepted",
                    "decline" => "declined",
                    _ => "withdrawn",
                };
                finish(cx, outcome, false)?;
            }
            _ => {
                return Err(cx.veto(
                    Veto::new("the claim is not in the required waitlist state")
                        .with_code("waitlist_state"),
                ))
            }
        }
        Ok(summary(cx))
    }

    fn deadline(&self, cx: &Cx<'_, Self::Config>, name: &str, payload: &Value) -> Hook<()> {
        let due = cx.get(EXPIRES_AT).as_ref().and_then(supply::integer);
        if name == EXPIRE
            && cx.get(STATE) == Some(json!("offered"))
            && due.is_some_and(|at| cx.now() >= at && payload[EXPIRES_AT] == at)
            && cx.get(POSITION).as_ref().and_then(supply::integer)
                == supply::integer(&payload[POSITION])
        {
            finish(cx, "expired", true)?;
        }
        Ok(())
    }
}

fn offer(cx: &Cx<'_, WaitlistConfig>, position: i64) -> Hook<()> {
    let config = cx.config();
    let due = cx
        .now()
        .checked_add(config.offer_ms)
        .filter(|time| *time <= supply::LATEST_MS)
        .ok_or_else(|| {
            Refusal::invalid_argument("the offer expires outside the supported date range")
        })?;
    cx.call_as_caller(
        &config.status,
        workflow::TRANSITION,
        &json!({"to": config.offered}),
    )?;
    cx.set(STATE, "offered")?;
    cx.set(EXPIRES_AT, due)?;
    let payload = json!({"position":position, "expiresAt":due});
    cx.arm(EXPIRE, due, payload.clone())?;
    cx.emit("offered", payload)
}

fn finish(cx: &Cx<'_, WaitlistConfig>, outcome: &str, fired: bool) -> Hook<()> {
    // A same-row composition cannot give up or accept an offer it has
    // just made. Holds takes the unit in the outer command's after_change.
    if cx.get(STATE) == Some(json!("offered"))
        && cx.get_of(holds::NAME, holds::STATE) != Some(json!("held"))
    {
        return Err(cx.veto(
            Veto::new("the offer must hold its unit before it can be resolved")
                .with_code("waitlist_state"),
        ));
    }
    Queue::open(cx)?.remove(cx)?;
    let config = cx.config();
    let target = if outcome == "accepted" {
        &config.accepted
    } else {
        &config.released
    };
    let params = json!({"to": target});
    if fired {
        cx.call(&config.status, workflow::TRANSITION, &params)?;
    } else {
        cx.call_as_caller(&config.status, workflow::TRANSITION, &params)?;
        if cx.get(EXPIRES_AT).is_some() {
            cx.clear(EXPIRE)?;
        }
    }
    cx.set(EXPIRES_AT, Value::Null)?;
    cx.set(STATE, outcome)
}
