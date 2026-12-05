//! The handlers of a generated router's triage operations (#746, D157): the
//! routes the loader adds for an API's `@triageOperations` set, which run the
//! inbound path's triage ([`Inbound::triage`], [`Inbound::message`],
//! [`Inbound::attachments_of`], [`Inbound::settle`] and
//! [`Inbound::settle_onto`]) with no implementation method, as the TypeScript
//! runtime's `triage-routes.ts` and the Go runtime's `inbound/triage_routes.go`
//! serve them.

use http::StatusCode;
use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

use super::inbound::{Inbound, InboundError, SettleOnto, TriageOptions};
use super::parties::PartyRef;
use super::rowfeatures::Attachment;
use super::Values;
use crate::auth::Principal;
use crate::error::ApiError;
use crate::page::{refused_cursor, Cursor, Page, PageRequest};

/// An operation of a `@triageOperations` set (`ir.TriageOperationNames`).
#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub enum TriageOp {
    /// Lists held messages, newest first, a page at a time.
    Triage,
    /// Reads one message that was held in triage (open or closed).
    TriageMessage,
    /// Settles an open held message onto a party row.
    SettleOnto,
    /// Closes an open held message's triage without filing it.
    Dismiss,
}

/// A triage operation as a generated router carries it: the messages table,
/// the party table, and the operation.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct TriageOperation {
    pub messages: &'static str,
    pub party: &'static str,
    pub operation: TriageOp,
}

impl TriageOperation {
    /// Constructs a [`TriageOperation`] descriptor.
    pub const fn new(messages: &'static str, party: &'static str, operation: TriageOp) -> Self {
        Self {
            messages,
            party,
            operation,
        }
    }
}

/// The cursor of a page of the triage list: how many messages come before it.
#[derive(Deserialize, Serialize)]
struct TriageCursor {
    offset: i64,
}

/// Reads the non-negative offset from an optional triage page cursor.
pub fn decode_triage_offset(cursor: Option<&Cursor>) -> Result<u32, ApiError> {
    let Some(cursor) = cursor else {
        return Ok(0);
    };
    let parsed: TriageCursor = cursor.decode()?;
    if parsed.offset < 0 {
        return Err(refused_cursor());
    }
    u32::try_from(parsed.offset).map_err(|_| refused_cursor())
}

/// Encodes a non-negative offset into a triage page cursor.
pub fn encode_triage_offset(offset: u32) -> Result<Cursor, ApiError> {
    Cursor::encode(&TriageCursor {
        offset: i64::from(offset),
    })
}

/// Converts a typed path, query, or body argument to its wire text form.
pub fn wire_text(value: &impl Serialize) -> Result<String, ApiError> {
    match serde_json::to_value(value) {
        Ok(Value::String(text)) => Ok(text),
        Ok(Value::Null) => Ok(String::new()),
        Ok(other) => Ok(other.to_string()),
        Err(err) => Err(ApiError::internal(format!(
            "triage operation: an argument: {err}"
        ))),
    }
}

/// Decodes a triage JSON value into the generated API's wire type.
pub fn recode<T: DeserializeOwned>(value: Value) -> Result<T, ApiError> {
    serde_json::from_value(value).map_err(|err| {
        ApiError::internal(format!(
            "triage operation: a value of the API's types: {err}"
        ))
    })
}

/// Maps a refusal of the inbound path into the HTTP [`ApiError`] a triage
/// route answers (#746).
pub fn triage_problem(err: InboundError) -> ApiError {
    match err {
        InboundError::Refused(message) => {
            if message
                .split_once(" may not ")
                .is_some_and(|(_, rest)| rest.contains(": it takes "))
            {
                ApiError::forbidden(message)
            } else if message.starts_with("no party ") {
                ApiError::not_found(message)
            } else if message.contains("is not held in triage") {
                ApiError::conflict(message)
            } else {
                ApiError::new(StatusCode::UNPROCESSABLE_ENTITY, "refused", message)
            }
        }
        other => ApiError::internal(other.to_string()),
    }
}

fn require_caller(principal: Option<&Principal>) -> Result<&Principal, ApiError> {
    match principal {
        Some(principal) if !principal.subject.is_empty() => Ok(principal),
        _ => Err(ApiError::unauthorized("triage takes a caller")),
    }
}

fn row_str(row: &Values, member: &str) -> String {
    match row.get(member) {
        Some(Value::String(text)) => text.clone(),
        Some(Value::Null) | None => String::new(),
        Some(other) => other.to_string(),
    }
}

/// Maps a held message row and its ready attachments to the `TriageMessage`
/// JSON shape (`triage-routes.ts`).
pub fn message_json(row: &Values, files: &[Attachment]) -> Value {
    let mut out = Values::new();
    for (target, source) in [
        ("id", "id"),
        ("channel", "via"),
        ("slot", "slot"),
        ("fromAddress", "fromAddress"),
        ("toAddress", "toAddress"),
        ("subject", "subject"),
        ("body", "body"),
        ("at", "at"),
        ("disposition", "disposition"),
        ("detail", "detail"),
        ("partyTable", "partyTable"),
        ("party", "party"),
        ("trust", "trust"),
        ("closedBy", "triageClosedBy"),
        ("closedAt", "triageClosedAt"),
    ] {
        if let Some(value) = row.get(source).filter(|v| !v.is_null()) {
            out.insert(target.to_owned(), value.clone());
        }
    }
    let state = if row.get("triage").and_then(Value::as_str) == Some("open") {
        "open"
    } else {
        "closed"
    };
    out.insert("state".to_owned(), Value::String(state.to_owned()));
    out.insert(
        "attachments".to_owned(),
        Value::Array(
            files
                .iter()
                .map(|file| {
                    json!({
                        "id": file.id,
                        "name": file.name,
                        "mediaType": file.media_type,
                        "size": file.size,
                    })
                })
                .collect(),
        ),
    );
    Value::Object(out)
}

async fn held_message(inbound: &Inbound, id: &str) -> Result<Values, ApiError> {
    let row = inbound.message(id).await.map_err(triage_problem)?;
    let Some(row) = row else {
        return Err(ApiError::not_found(format!(
            "no message {id} was held in triage"
        )));
    };
    let direction = row_str(&row, "direction");
    let triage = row_str(&row, "triage");
    if direction != "inbound" || (triage != "open" && triage != "closed") {
        return Err(ApiError::not_found(format!(
            "no message {id} was held in triage"
        )));
    }
    Ok(row)
}

async fn open_message(inbound: &Inbound, id: &str) -> Result<Values, ApiError> {
    let row = held_message(inbound, id).await?;
    if row_str(&row, "triage") != "open" {
        return Err(ApiError::conflict(format!(
            "message {} is no longer held in triage",
            row_str(&row, "id")
        )));
    }
    Ok(row)
}

async fn read_message<T: DeserializeOwned>(
    inbound: &Inbound,
    as_: &Principal,
    row: &Values,
) -> Result<T, ApiError> {
    let id = row_str(row, "id");
    let files = inbound
        .attachments_of(as_, &id)
        .await
        .map_err(triage_problem)?;
    recode(message_json(row, &files))
}

/// Lists a page of held messages, newest first, optionally filtered by
/// channel kind (#746).
pub async fn triage_list<T: DeserializeOwned>(
    inbound: &Inbound,
    principal: Option<&Principal>,
    page: &PageRequest,
    channel: Option<&str>,
) -> Result<Page<T>, ApiError> {
    let as_ = require_caller(principal)?;
    let offset = decode_triage_offset(page.cursor.as_ref())?;
    let limit = u32::try_from(page.limit.max(1)).unwrap_or(100);
    let fetch_limit = limit.saturating_add(1);
    let rows = inbound
        .triage(
            as_,
            TriageOptions {
                limit: Some(fetch_limit),
                offset: Some(offset),
                channel: channel.filter(|c| !c.is_empty()).map(str::to_owned),
            },
        )
        .await
        .map_err(triage_problem)?;
    let has_more = rows.len() > limit as usize;
    let mut items = Vec::with_capacity(rows.len().min(limit as usize));
    for row in rows.iter().take(limit as usize) {
        items.push(read_message(inbound, as_, row).await?);
    }
    if !has_more {
        return Ok(Page::last(items));
    }
    let next_offset = offset.checked_add(limit).ok_or_else(refused_cursor)?;
    Ok(Page::more(items, encode_triage_offset(next_offset)?))
}

/// Reads one message that was held in triage (open or closed), with its
/// ready attachments (#746).
pub async fn triage_message<T: DeserializeOwned>(
    inbound: &Inbound,
    principal: Option<&Principal>,
    id: &str,
) -> Result<T, ApiError> {
    let as_ = require_caller(principal)?;
    let row = held_message(inbound, id).await?;
    read_message(inbound, as_, &row).await
}

/// Settles an open held message onto a party row (#746).
pub async fn triage_settle_onto<T: DeserializeOwned>(
    inbound: &Inbound,
    principal: Option<&Principal>,
    party_table: &str,
    id: &str,
    party_key: &str,
    trust: &str,
) -> Result<T, ApiError> {
    let as_ = require_caller(principal)?;
    let row = open_message(inbound, id).await?;
    let row_id = row_str(&row, "id");
    let onto = if trust == "verified" {
        SettleOnto::verified(PartyRef::new(party_table, party_key))
    } else {
        SettleOnto::entered(PartyRef::new(party_table, party_key))
    };
    let outcome = inbound
        .settle_onto(as_, &row_id, &onto)
        .await
        .map_err(triage_problem)?;
    let mut out = Values::new();
    out.insert("outcome".to_owned(), Value::String(outcome.outcome));
    out.insert(
        "message".to_owned(),
        Value::String(outcome.message.unwrap_or(row_id)),
    );
    out.insert("party".to_owned(), Value::String(party_key.to_owned()));
    if let Some(grant) = outcome.grant {
        out.insert("grant".to_owned(), Value::String(grant));
    }
    recode(Value::Object(out))
}

/// Closes an open held message's triage without filing it and answers the
/// updated `TriageMessage` (#746).
pub async fn triage_dismiss<T: DeserializeOwned>(
    inbound: &Inbound,
    principal: Option<&Principal>,
    id: &str,
) -> Result<T, ApiError> {
    let as_ = require_caller(principal)?;
    let row = open_message(inbound, id).await?;
    let row_id = row_str(&row, "id");
    inbound.settle(as_, &row_id).await.map_err(triage_problem)?;
    let updated = inbound
        .message(&row_id)
        .await
        .map_err(triage_problem)?
        .unwrap_or(row);
    read_message(inbound, as_, &updated).await
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::orm::rowfeatures::{FileState, ProcessingState};

    #[test]
    fn decode_triage_offset_accepts_non_negative_and_refuses_bad_cursors() {
        assert_eq!(decode_triage_offset(None).unwrap(), 0);
        let cursor = encode_triage_offset(20).unwrap();
        assert_eq!(decode_triage_offset(Some(&cursor)).unwrap(), 20);

        let neg = Cursor::encode(&json!({ "offset": -1 })).unwrap();
        assert_eq!(
            decode_triage_offset(Some(&neg)).unwrap_err().status,
            StatusCode::BAD_REQUEST
        );

        let float = Cursor::encode(&json!({ "offset": 1.5 })).unwrap();
        assert_eq!(
            decode_triage_offset(Some(&float)).unwrap_err().status,
            StatusCode::BAD_REQUEST
        );

        let missing = Cursor::encode(&json!({ "other": 2 })).unwrap();
        assert_eq!(
            decode_triage_offset(Some(&missing)).unwrap_err().status,
            StatusCode::BAD_REQUEST
        );
    }

    #[test]
    fn triage_problem_maps_refusals_to_expected_statuses() {
        let perm = triage_problem(InboundError::Refused(
            "ann may not settle triage: it takes parties.triage".to_owned(),
        ));
        assert_eq!(perm.status, StatusCode::FORBIDDEN);

        let missing = triage_problem(InboundError::Refused("no party Contact c-1".to_owned()));
        assert_eq!(missing.status, StatusCode::NOT_FOUND);

        let closed = triage_problem(InboundError::Refused(
            "message m-1 is not held in triage".to_owned(),
        ));
        assert_eq!(closed.status, StatusCode::CONFLICT);

        let user = triage_problem(InboundError::Refused(
            "the address is a user's: it is no party's".to_owned(),
        ));
        assert_eq!(user.status, StatusCode::UNPROCESSABLE_ENTITY);
        assert_eq!(user.code, "refused");
    }

    #[test]
    fn message_json_maps_fields_and_attachments() {
        let mut row = Values::new();
        row.insert("id".to_owned(), json!("msg-1"));
        row.insert("via".to_owned(), json!("sms"));
        row.insert("slot".to_owned(), json!("SMS"));
        row.insert("fromAddress".to_owned(), json!("+15550100099"));
        row.insert("body".to_owned(), json!("hello"));
        row.insert("at".to_owned(), json!("2026-05-01T12:00:00.000Z"));
        row.insert("triage".to_owned(), json!("open"));
        row.insert("disposition".to_owned(), json!("unknown"));
        let files = vec![Attachment {
            id: "att-1".to_owned(),
            table: "Message".to_owned(),
            key: "msg-1".to_owned(),
            name: "photo.jpg".to_owned(),
            media_type: "image/jpeg".to_owned(),
            size: 12,
            content_hash: "00".repeat(32),
            object_key: "obj/1".to_owned(),
            caption: None,
            state: FileState::Ready,
            uploaded_by: None,
            uploaded_at: "2026-05-01T12:00:00.000Z".to_owned(),
            expires_at: None,
            filed_from: None,
            extraction: ProcessingState::None,
            extracted_text: None,
            preview: ProcessingState::None,
            preview_object: None,
            sniffed_media_type: None,
            width: None,
            height: None,
            blurhash: None,
            sanitized: None,
            derivatives: None,
        }];
        let mapped = message_json(&row, &files);
        assert_eq!(mapped["id"], "msg-1");
        assert_eq!(mapped["channel"], "sms");
        assert_eq!(mapped["state"], "open");
        assert_eq!(mapped["attachments"][0]["id"], "att-1");
        assert_eq!(mapped["attachments"][0]["size"], 12);
    }
}
