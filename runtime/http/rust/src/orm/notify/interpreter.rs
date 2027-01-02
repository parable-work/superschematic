//! A reply interpreter other than keywords (#602, #607, D153, D158), matching
//! TypeScript's `reply-interpreter.ts`. Keywords stay the default: a reply
//! whose first word is `ack`, `undo` or a verb a reply action takes runs as
//! before. One whose words name none, from a user's verified identity, about
//! a notice of a record, goes to an agent run when
//! [`Notifier::with_reply_interpreter`] and [`Notifier::with_agents`] are set:
//!
//! - The reply row is written as `outcome: "interpreting"`, `interpreter:
//!   "agent:<name>"`, and a `trigger: "reply"` run request is enqueued in the
//!   same transaction, acting for the reply's sender about the notice's record
//!   alone.
//! - The run answers through [`Notifier::reply_tool`], which checks that the
//!   reply is still `interpreting` and `acting_for` matches the user sender,
//!   narrows permissions to the channel's trust, runs `ack` or the matching
//!   [`ReplyAction`] in the run's transaction, and echoes the action with
//!   `UNDO <reference>`. Refusals return `Ok(json!({ "outcome": "refused",
//!   ... }))` so SQLite commits the `refused` update.
//! - When a reply run ends without acting (`Agents::finish` or
//!   `Agents::refuse_run`), [`Notifier::reply_run_ended`] ends the reply
//!   `refused` and informs the sender on the reply's channel.

use std::sync::Arc;
use std::time::Duration;

use async_trait::async_trait;
use serde_json::{json, Value};

use super::super::agents::{
    AgentTool, AgentToolContext, AgentToolRun, AgentsError, OperationClass,
};
use super::super::store::{in_task_tenant, Db, PgClient, PoolTransaction};
use super::super::{FindOptions, Values};
use super::notifier::{
    ended, text, Notifier, NotifierError, RecipientRef, ReplyInput, ReplyOutcome, Replying,
};
use super::replies::{ReplyAction, ReplyContext};
use super::{narrowed_permissions, reply_allows, same_id};
use crate::auth::{covers, PrincipalKind};
use crate::orm::values::{at_text, eq, key, none, number, obj, string};
use crate::BoxError;

type Result<T> = std::result::Result<T, NotifierError>;

fn reply_input_from_row(row: &Values) -> ReplyInput {
    ReplyInput {
        channel: string(row, "channelKind"),
        slot: text(row, "slot").map(str::to_owned),
        from: string(row, "address"),
        body: string(row, "body"),
        received_at: None,
        provider_message_id: None,
    }
}

fn reply_args_from_tool(ctx: &AgentToolContext<'_, '_>) -> Vec<String> {
    ctx.args
        .get("args")
        .and_then(Value::as_array)
        .map(|items| {
            items
                .iter()
                .map(|item| match item {
                    Value::String(s) => s.clone(),
                    other => other.to_string(),
                })
                .collect()
        })
        .unwrap_or_default()
}

fn format_action_echo(
    action: &dyn ReplyAction,
    verb: &str,
    notice_ref: i64,
    title: &str,
) -> String {
    let describe = action
        .describe()
        .map_or_else(|| format!("Done: {verb}"), str::to_owned);
    let undo = if action.undoable() {
        format!(" Reply UNDO {notice_ref} to undo.")
    } else {
        " This cannot be undone here.".to_owned()
    };
    format!("{describe} {notice_ref}: {title}.{undo}")
}

impl Notifier {
    pub(super) fn can_interpret(&self, identity: &Values, recipient: &RecipientRef) -> bool {
        self.inner.interpret_agent.is_some()
            && self.inner.agents.is_some()
            && self.inner.parts.replies.is_some()
            && text(identity, "trust") == Some("verified")
            && recipient.kind == "user"
    }

    pub(super) fn can_interpret_notice(
        &self,
        identity: &Values,
        recipient: &RecipientRef,
        notice: &Values,
    ) -> bool {
        self.can_interpret(identity, recipient)
            && text(notice, "subjectTable").is_some_and(|s| !s.is_empty())
            && text(notice, "subjectKey").is_some_and(|s| !s.is_empty())
    }

    /// Records the reply as `interpreting` and enqueues its `trigger: "reply"`
    /// run request on the agent dispatcher's queue in one transaction.
    pub(super) async fn hand_to_interpreter(
        &self,
        ctx: &Replying<'_>,
        notice: &Values,
        body_text: &str,
    ) -> Result<ReplyOutcome> {
        let agent = self
            .inner
            .interpret_agent
            .as_deref()
            .expect("can_interpret checked interpret_agent");
        let requests = self
            .inner
            .agents
            .as_ref()
            .expect("can_interpret checked agents");
        let notice_key = string(notice, "id");
        let notice_ref = number(notice, "reference");
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        let mut values = ctx.base.clone();
        values.extend(obj(json!({
            "interpreter": format!("agent:{agent}"),
            "notice": notice_key,
            "reference": notice_ref,
            "outcome": "interpreting",
        })));
        let reply = self.record(tx.db(), &values).await?;
        let request = json!({
            "step": "start",
            "trigger": "reply",
            "agent": agent,
            "subjectTable": string(notice, "subjectTable"),
            "subjectKey": string(notice, "subjectKey"),
            "requestedBy": { "kind": ctx.recipient.kind, "subject": ctx.recipient.id },
            "actingFor": { "kind": ctx.recipient.kind, "subject": ctx.recipient.id },
            "input": {
                "task": body_text,
                "reply": reply,
                "notice": notice_key,
                "reference": notice_ref,
                "channel": ctx.input.channel,
            },
        });
        tx.db().enqueue(requests, &request, Duration::ZERO).await?;
        tx.commit().await?;
        Ok(ReplyOutcome {
            outcome: "interpreting".to_owned(),
            reply,
            notice: Some(notice_key),
            principal: Some(ctx.recipient.clone()),
            ..ReplyOutcome::default()
        })
    }

    /// The tool an interpreting agent run answers its reply with
    /// ([`Notifier::with_reply_interpreter`], #602): register it with
    /// `Agents::with_tool("reply", notifier.reply_tool())` and list `"reply"`
    /// in the interpreter agent's definition.
    pub fn reply_tool(&self) -> AgentTool {
        AgentTool::new(
            "Answers the reply this run interprets with one verb its notice takes: ack, or one of the verbs the task lists. It runs on that notice alone, as the reply's sender, and is repeated back on the reply's channel with its undo. A reply is answered once.",
            json!({
                "type": "object",
                "required": ["verb"],
                "properties": {
                    "verb": { "type": "string", "description": "ack, or a verb the notice takes." },
                    "args": { "type": "array", "items": { "type": "string" }, "description": "The words the verb takes after it." },
                },
            }),
            OperationClass::InternalWrite,
            Arc::new(ReplyTool(self.clone())),
        )
    }

    /// Ends a reply whose interpreting agent run finished without acting
    /// (`Agents::finish` and `Agents::refuse_run` call it, #602): if the reply
    /// row is still `interpreting`, it is marked `refused` and its sender is
    /// told on the reply's channel.
    pub async fn reply_run_ended(
        &self,
        reply_id: Option<&str>,
        outcome: &str,
        detail: Option<&str>,
    ) -> Result<()> {
        let (Some(replies_table), Some(reply_id)) = (
            &self.inner.parts.replies,
            reply_id.filter(|id| !id.is_empty()),
        ) else {
            return Ok(());
        };
        let row = {
            let filter = obj(json!({ "id": { "eq": reply_id } }));
            in_task_tenant!(self.store(), |db, _tenant| self
                .sys(db)?
                .table(replies_table)?
                .find_one(Some(&filter), &FindOptions::default())
                .await?)
        };
        let Some(row) = row else {
            return Ok(());
        };
        if text(&row, "outcome") != Some("interpreting") {
            return Ok(());
        }
        let why = if outcome == "done" {
            "the interpreter did not act on it".to_owned()
        } else {
            match detail.filter(|d| !d.is_empty()) {
                Some(d) => format!("the interpreter's run ended {outcome}: {d}"),
                None => format!("the interpreter's run ended {outcome}"),
            }
        };
        {
            in_task_tenant!(self.store(), |db, _tenant| self
                .sys(db)?
                .table(replies_table)?
                .update_one(
                    &key(&string(&row, "id")),
                    &obj(json!({ "outcome": "refused", "detail": why })),
                    &none(),
                )
                .await?);
        }
        let ref_part = if let Some(notice_id) = text(&row, "notice").filter(|s| !s.is_empty()) {
            let filter = obj(json!({ "id": { "eq": notice_id } }));
            in_task_tenant!(self.store(), |db, _tenant| self
                .sys(db)?
                .table(&self.inner.parts.inbox)?
                .find_one(Some(&filter), &FindOptions::default())
                .await?)
            .map(|notice| format!(" ({})", number(&notice, "reference")))
            .unwrap_or_default()
        } else {
            String::new()
        };
        let input = reply_input_from_row(&row);
        let address = string(&row, "address");
        let sender = string(&row, "principal");
        let message = format!(
            "Your reply was not acted on{ref_part}. Reply with a word it takes, or use the app."
        );
        self.echo(
            &input,
            &address,
            &message,
            (!sender.is_empty()).then_some(sender.as_str()),
        )
        .await;
        Ok(())
    }

    async fn refuse_interpreted_reply<C: PgClient>(
        &self,
        db: Db<'_, C>,
        replies_table: &str,
        row: &Values,
        detail: &str,
    ) -> std::result::Result<Value, BoxError> {
        self.sys(db)?
            .table(replies_table)?
            .update_one(
                &key(&string(row, "id")),
                &obj(json!({ "outcome": "refused", "detail": detail })),
                &none(),
            )
            .await?;
        let input = reply_input_from_row(row);
        let address = string(row, "address");
        let sender = string(row, "principal");
        self.echo_on(
            db,
            &input,
            &address,
            detail,
            (!sender.is_empty()).then_some(sender.as_str()),
        )
        .await;
        Ok(json!({ "outcome": "refused", "detail": detail }))
    }

    async fn load_interpreting_reply<C: PgClient>(
        &self,
        db: Db<'_, C>,
        ctx: &AgentToolContext<'_, '_>,
    ) -> std::result::Result<(String, Values), BoxError> {
        let Some(replies_table) = self.inner.parts.replies.clone() else {
            return Err(Box::new(AgentsError::new(
                400,
                "invalid_argument",
                "the database keeps no replies",
            )));
        };
        let reply_id = ctx
            .run
            .get("input")
            .and_then(Value::as_object)
            .and_then(|input| input.get("reply"))
            .and_then(Value::as_str)
            .filter(|id| !id.is_empty());
        let row = match reply_id {
            Some(id) => {
                let filter = obj(json!({ "id": eq(id) }));
                self.sys(db)?
                    .table(&replies_table)?
                    .find_one(Some(&filter), &FindOptions::default())
                    .await?
            }
            None => None,
        };
        let Some(row) = row else {
            return Err(Box::new(AgentsError::new(
                404,
                "not_found",
                "the run interprets no reply",
            )));
        };
        if text(&row, "outcome") != Some("interpreting") {
            return Err(Box::new(AgentsError::new(
                409,
                "conflict",
                "the reply was answered already",
            )));
        }
        // The run acts for the reply's sender and for no one else.
        let sender = string(&row, "principal");
        let matches_sender = ctx.principal.acting_for.as_ref().is_some_and(|acting| {
            acting.kind.unwrap_or(PrincipalKind::User) == PrincipalKind::User
                && same_id(&acting.subject) == same_id(&sender)
        });
        if !matches_sender {
            return Err(Box::new(AgentsError::new(
                403,
                "forbidden",
                "the run does not act for the reply's sender",
            )));
        }
        Ok((replies_table, row))
    }

    async fn interpret_ack<C: PgClient>(
        &self,
        db: Db<'_, C>,
        replies_table: &str,
        row: &Values,
        notice: &Values,
        channel: &str,
    ) -> std::result::Result<Value, BoxError> {
        let notice_ref = number(notice, "reference");
        if matches!(text(notice, "state"), Some("acknowledged" | "done")) {
            return self
                .refuse_interpreted_reply(
                    db,
                    replies_table,
                    row,
                    &format!("{notice_ref} is acknowledged already."),
                )
                .await;
        }
        self.acknowledge_in(db, notice, channel).await?;
        self.sys(db)?
            .table(replies_table)?
            .update_one(
                &key(&string(row, "id")),
                &obj(json!({
                    "verb": "ack",
                    "outcome": "done",
                    "undo": { "previous": notice.get("state") },
                })),
                &none(),
            )
            .await?;
        let title = string(notice, "title");
        let said = format!("Acknowledged {notice_ref}: {title}. Reply UNDO {notice_ref} to undo.");
        let input = reply_input_from_row(row);
        let address = string(row, "address");
        let sender = string(row, "principal");
        self.echo_on(
            db,
            &input,
            &address,
            &said,
            (!sender.is_empty()).then_some(sender.as_str()),
        )
        .await;
        Ok(json!({ "verb": "ack", "reference": notice_ref, "echo": said }))
    }

    async fn interpret_action<'a, 't>(
        &self,
        db: Db<'a, PoolTransaction<'t>>,
        ctx: &AgentToolContext<'a, 't>,
        replies_table: &str,
        row: &Values,
        notice: &Values,
        verb: &str,
    ) -> std::result::Result<Value, BoxError> {
        let notice_key = string(notice, "id");
        let notice_ref = number(notice, "reference");
        let kind = string(notice, "eventKind");
        let Some(action) = self.action_of(&kind, verb) else {
            return self
                .refuse_interpreted_reply(
                    db,
                    replies_table,
                    row,
                    &format!("\"{verb}\" is no reply {notice_ref} takes."),
                )
                .await;
        };
        let channel = string(row, "channelKind");
        let (level, permissions) = self.trust_of_on(db, &channel).await?;
        let entered = self.reply_identity_is_entered(db, row).await?;
        let cap = if entered {
            Some(Vec::new())
        } else {
            permissions
        };
        // The run's permissions are the agent's role narrowed to the sender's (D158).
        let held = &ctx.principal.permissions;
        if let Some(need) = action.permission() {
            if !reply_allows(held, cap.as_deref(), need) {
                let detail = if held.iter().any(|h| covers(h, need)) {
                    format!(
                        "A reply by {channel} may not {verb}: its trust is {}. Use the app.",
                        if entered { "entered by hand" } else { &level }
                    )
                } else {
                    format!("You may not {verb} {notice_ref}.")
                };
                return self
                    .refuse_interpreted_reply(db, replies_table, row, &detail)
                    .await;
            }
        }
        let mut principal = ctx.principal.clone();
        principal.permissions = narrowed_permissions(held, cap.as_deref());
        let args = reply_args_from_tool(ctx);
        let acting = self.acting(db, &principal, &channel)?;
        let reply_ctx = ReplyContext {
            repositories: &acting,
            notice,
            principal: &principal,
            args: &args,
            channel: &channel,
            now: self.now(),
        };
        let data = action.run(&reply_ctx).await?;
        let now = at_text(self.now());
        let acknowledged_at = notice
            .get("acknowledgedAt")
            .filter(|v| !v.is_null())
            .cloned()
            .unwrap_or(now);
        self.sys(db)?
            .table(&self.inner.parts.inbox)?
            .update_one(
                &key(&notice_key),
                &obj(json!({
                    "state": "done",
                    "acknowledgedAt": acknowledged_at,
                    "acknowledgedVia": channel,
                })),
                &none(),
            )
            .await?;
        self.end_deliveries(db, &notice_key, |state| !ended(state))
            .await?;
        let undo = if action.undoable() {
            json!({ "data": data, "previous": notice.get("state") })
        } else {
            Value::Null
        };
        self.sys(db)?
            .table(replies_table)?
            .update_one(
                &key(&string(row, "id")),
                &obj(json!({ "verb": verb, "outcome": "done", "undo": undo })),
                &none(),
            )
            .await?;
        let title = string(notice, "title");
        let said = format_action_echo(action.as_ref(), verb, notice_ref, &title);
        let input = reply_input_from_row(row);
        let address = string(row, "address");
        let sender = string(row, "principal");
        self.echo_on(
            db,
            &input,
            &address,
            &said,
            (!sender.is_empty()).then_some(sender.as_str()),
        )
        .await;
        Ok(json!({ "verb": verb, "reference": notice_ref, "echo": said }))
    }

    async fn reply_identity_is_entered<C: PgClient>(
        &self,
        db: Db<'_, C>,
        row: &Values,
    ) -> std::result::Result<bool, BoxError> {
        let (Some(table), Some(id)) = (
            &self.inner.parts.identities,
            text(row, "identity").filter(|s| !s.is_empty()),
        ) else {
            return Ok(false);
        };
        let filter = obj(json!({ "id": eq(id) }));
        let identity = self
            .sys(db)?
            .table(table)?
            .find_one(Some(&filter), &FindOptions::default())
            .await?;
        Ok(identity.as_ref().and_then(|found| text(found, "trust")) == Some("entered"))
    }
}

struct ReplyTool(Notifier);

#[async_trait]
impl AgentToolRun for ReplyTool {
    async fn run(&self, ctx: &AgentToolContext<'_, '_>) -> std::result::Result<Value, BoxError> {
        let db = ctx.repositories.db();
        let (replies_table, row) = self.0.load_interpreting_reply(db, ctx).await?;
        let notice = match text(&row, "notice").filter(|s| !s.is_empty()) {
            Some(id) => {
                let filter = obj(json!({ "id": eq(id) }));
                self.0
                    .sys(db)?
                    .table(&self.0.inner.parts.inbox)?
                    .find_one(Some(&filter), &FindOptions::default())
                    .await?
            }
            None => None,
        };
        let Some(notice) = notice else {
            return self
                .0
                .refuse_interpreted_reply(db, &replies_table, &row, "The notice is gone.")
                .await;
        };
        let verb = ctx
            .args
            .get("verb")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .trim()
            .to_lowercase();
        let channel = string(&row, "channelKind");
        if verb == "ack" || verb == "acknowledge" {
            return self
                .0
                .interpret_ack(db, &replies_table, &row, &notice, &channel)
                .await;
        }
        self.0
            .interpret_action(db, ctx, &replies_table, &row, &notice, &verb)
            .await
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    struct TestAction {
        describe: Option<&'static str>,
        undoable: bool,
    }

    #[async_trait]
    impl ReplyAction for TestAction {
        fn permission(&self) -> Option<&str> {
            None
        }

        fn describe(&self) -> Option<&str> {
            self.describe
        }

        fn undoable(&self) -> bool {
            self.undoable
        }

        async fn run(&self, _ctx: &ReplyContext<'_, '_>) -> std::result::Result<Value, BoxError> {
            Ok(Value::Null)
        }
    }

    #[test]
    fn format_action_echo_includes_undo_when_undoable() {
        let undoable = TestAction {
            describe: Some("Approved"),
            undoable: true,
        };
        assert_eq!(
            format_action_echo(&undoable, "approve", 42, "Wire transfer"),
            "Approved 42: Wire transfer. Reply UNDO 42 to undo."
        );

        let final_action = TestAction {
            describe: None,
            undoable: false,
        };
        assert_eq!(
            format_action_echo(&final_action, "close", 7, "Ticket"),
            "Done: close 7: Ticket. This cannot be undone here."
        );
    }

    #[test]
    fn reply_input_from_row_preserves_channel_and_slot() {
        let row = obj(json!({
            "channelKind": "sms",
            "slot": "primary",
            "address": "+15551234567",
            "body": "go ahead",
        }));
        let input = reply_input_from_row(&row);
        assert_eq!(input.channel, "sms");
        assert_eq!(input.slot.as_deref(), Some("primary"));
        assert_eq!(input.from, "+15551234567");
        assert_eq!(input.body, "go ahead");
    }
}
