#[allow(unused_imports)]
use serde::Serialize;


use crate::client::HttpClient;
use crate::errors::SDKError;
use crate::runtime;
use crate::types;

#[derive(Clone)]
pub struct TicketCommentsNamespace {
    /// The operations of the Comments Ticket implements (D103).
    pub comments: TicketCommentsCommentsOperations,
}

impl TicketCommentsNamespace {
    pub(crate) fn new(
        client: HttpClient,
    ) -> Self {
        Self {
            comments: TicketCommentsCommentsOperations::new(client),
        }
    }
}

/// The operations of the Comments Ticket implements (D103).
#[derive(Clone)]
pub struct TicketCommentsCommentsOperations {
    client: HttpClient,
}
/// The HTTP method of `TicketCommentsCommentsOperations::delete_message`.
pub const COMMENTS_DELETE_MESSAGE_HTTP_METHOD: &str = "POST";
/// The path of `TicketCommentsCommentsOperations::delete_message` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const COMMENTS_DELETE_MESSAGE_PATH_TEMPLATE: &str = "/api/ticket/{id}/comments/delete-message";
/// The HTTP method of `TicketCommentsCommentsOperations::edit`.
pub const COMMENTS_EDIT_HTTP_METHOD: &str = "POST";
/// The path of `TicketCommentsCommentsOperations::edit` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const COMMENTS_EDIT_PATH_TEMPLATE: &str = "/api/ticket/{id}/comments/edit";
/// The HTTP method of `TicketCommentsCommentsOperations::follow`.
pub const COMMENTS_FOLLOW_HTTP_METHOD: &str = "POST";
/// The path of `TicketCommentsCommentsOperations::follow` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const COMMENTS_FOLLOW_PATH_TEMPLATE: &str = "/api/ticket/{id}/comments/follow";
/// The HTTP method of `TicketCommentsCommentsOperations::get_message`.
pub const COMMENTS_GET_MESSAGE_HTTP_METHOD: &str = "POST";
/// The path of `TicketCommentsCommentsOperations::get_message` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const COMMENTS_GET_MESSAGE_PATH_TEMPLATE: &str = "/api/ticket/{id}/comments/get-message";
/// The HTTP method of `TicketCommentsCommentsOperations::list_edits`.
pub const COMMENTS_LIST_EDITS_HTTP_METHOD: &str = "POST";
/// The path of `TicketCommentsCommentsOperations::list_edits` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const COMMENTS_LIST_EDITS_PATH_TEMPLATE: &str = "/api/ticket/{id}/comments/list-edits";
/// The HTTP method of `TicketCommentsCommentsOperations::list_messages`.
pub const COMMENTS_LIST_MESSAGES_HTTP_METHOD: &str = "POST";
/// The path of `TicketCommentsCommentsOperations::list_messages` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const COMMENTS_LIST_MESSAGES_PATH_TEMPLATE: &str = "/api/ticket/{id}/comments/list-messages";
/// The HTTP method of `TicketCommentsCommentsOperations::list_pinned`.
pub const COMMENTS_LIST_PINNED_HTTP_METHOD: &str = "POST";
/// The path of `TicketCommentsCommentsOperations::list_pinned` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const COMMENTS_LIST_PINNED_PATH_TEMPLATE: &str = "/api/ticket/{id}/comments/list-pinned";
/// The HTTP method of `TicketCommentsCommentsOperations::list_reactions`.
pub const COMMENTS_LIST_REACTIONS_HTTP_METHOD: &str = "POST";
/// The path of `TicketCommentsCommentsOperations::list_reactions` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const COMMENTS_LIST_REACTIONS_PATH_TEMPLATE: &str = "/api/ticket/{id}/comments/list-reactions";
/// The HTTP method of `TicketCommentsCommentsOperations::mark_read`.
pub const COMMENTS_MARK_READ_HTTP_METHOD: &str = "POST";
/// The path of `TicketCommentsCommentsOperations::mark_read` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const COMMENTS_MARK_READ_PATH_TEMPLATE: &str = "/api/ticket/{id}/comments/mark-read";
/// The HTTP method of `TicketCommentsCommentsOperations::pin`.
pub const COMMENTS_PIN_HTTP_METHOD: &str = "POST";
/// The path of `TicketCommentsCommentsOperations::pin` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const COMMENTS_PIN_PATH_TEMPLATE: &str = "/api/ticket/{id}/comments/pin";
/// The HTTP method of `TicketCommentsCommentsOperations::post`.
pub const COMMENTS_POST_HTTP_METHOD: &str = "POST";
/// The path of `TicketCommentsCommentsOperations::post` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const COMMENTS_POST_PATH_TEMPLATE: &str = "/api/ticket/{id}/comments/post";
/// The HTTP method of `TicketCommentsCommentsOperations::purge`.
pub const COMMENTS_PURGE_HTTP_METHOD: &str = "POST";
/// The path of `TicketCommentsCommentsOperations::purge` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const COMMENTS_PURGE_PATH_TEMPLATE: &str = "/api/ticket/{id}/comments/purge";
/// The HTTP method of `TicketCommentsCommentsOperations::react`.
pub const COMMENTS_REACT_HTTP_METHOD: &str = "POST";
/// The path of `TicketCommentsCommentsOperations::react` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const COMMENTS_REACT_PATH_TEMPLATE: &str = "/api/ticket/{id}/comments/react";
/// The HTTP method of `TicketCommentsCommentsOperations::reopen`.
pub const COMMENTS_REOPEN_HTTP_METHOD: &str = "POST";
/// The path of `TicketCommentsCommentsOperations::reopen` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const COMMENTS_REOPEN_PATH_TEMPLATE: &str = "/api/ticket/{id}/comments/reopen";
/// The HTTP method of `TicketCommentsCommentsOperations::resolve`.
pub const COMMENTS_RESOLVE_HTTP_METHOD: &str = "POST";
/// The path of `TicketCommentsCommentsOperations::resolve` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const COMMENTS_RESOLVE_PATH_TEMPLATE: &str = "/api/ticket/{id}/comments/resolve";
/// The HTTP method of `TicketCommentsCommentsOperations::unpin`.
pub const COMMENTS_UNPIN_HTTP_METHOD: &str = "POST";
/// The path of `TicketCommentsCommentsOperations::unpin` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const COMMENTS_UNPIN_PATH_TEMPLATE: &str = "/api/ticket/{id}/comments/unpin";
/// The HTTP method of `TicketCommentsCommentsOperations::unreact`.
pub const COMMENTS_UNREACT_HTTP_METHOD: &str = "POST";
/// The path of `TicketCommentsCommentsOperations::unreact` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const COMMENTS_UNREACT_PATH_TEMPLATE: &str = "/api/ticket/{id}/comments/unreact";
/// The HTTP method of `TicketCommentsCommentsOperations::view`.
pub const COMMENTS_VIEW_HTTP_METHOD: &str = "GET";
/// The path of `TicketCommentsCommentsOperations::view` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const COMMENTS_VIEW_PATH_TEMPLATE: &str = "/api/ticket/{id}/comments/view";

impl TicketCommentsCommentsOperations {
    pub(crate) fn new(client: HttpClient) -> Self {
        Self { client }
    }
    /// Deletes a message, a composing one included, which drops its draft: its author may, or a caller holding moderatePermission. The message keeps its id, its place, its author and its thread's replies, and loses its body, blocks, mentions, reactions, pin and the text its edits kept.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn delete_message(
        &self,
        id: types::IdentityUUID,
        input: types::TicketCommentsDeleteMessageInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TicketCommentsCommentMessage, SDKError> {
        let path = format!("/api/ticket/{}/comments/delete-message", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("TicketCommentsDeleteMessageInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
    /// Replaces a posted or interrupted message's body, blocks or mentions, keeping what it held before for listEdits; an edit by its author posts an interrupted message. Its author may, within the config's editWindowMs of its postedAt when it sets one; a caller holding moderatePermission may edit any message, at any time. A ref block not on the message before must name an instance the caller may read, and an attachment not on it before must be one the config's attachments allow; a code block equal to the one at its place before keeps its moves. Acting for the author is not being it: only the author's own subject, or moderatePermission, may edit.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn edit(
        &self,
        id: types::IdentityUUID,
        input: types::TicketCommentsEditInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TicketCommentsCommentMessage, SDKError> {
        let path = format!("/api/ticket/{}/comments/edit", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("TicketCommentsEditInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
    /// Follows a thread, so each reply that comes to stand in it records a delivery for the caller and the inbox lists it, or with on false stops. A caller follows each thread it posts in and each it is mentioned in without asking, again after it stopped. Following counts the thread's replies from the latest message of the conversation. Only the caller reads it back, so it appends no event, and a caller who may read the instance may call it.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn follow(
        &self,
        id: types::IdentityUUID,
        input: types::TicketCommentsFollowInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TicketCommentsFollowResult, SDKError> {
        let path = format!("/api/ticket/{}/comments/follow", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("TicketCommentsFollowInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
    /// Reads one message of the conversation, a deleted one included; a composing one's body is its draft so far, from which a reader follows the draft signals.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn get_message(
        &self,
        id: types::IdentityUUID,
        input: types::TicketCommentsGetMessageInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TicketCommentsCommentMessage, SDKError> {
        let path = format!("/api/ticket/{}/comments/get-message", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("TicketCommentsGetMessageInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
    /// Lists what a message held before each of its edits, oldest first, one page at a time.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn list_edits(
        &self,
        id: types::IdentityUUID,
        input: types::TicketCommentsListEditsInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TicketCommentsListEditsResult, SDKError> {
        let path = format!("/api/ticket/{}/comments/list-edits", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("TicketCommentsListEditsInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
    /// Lists a page of the conversation's top-level messages, or with thread a page of that thread's replies, composing and deleted ones included, a composing one with its draft so far as its body, in ascending id order: the latest page when no anchor is given, the page before or after a message id, or the page around a message of the listing. Each page says where the next older and newer ones start.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn list_messages(
        &self,
        id: types::IdentityUUID,
        input: types::TicketCommentsListMessagesInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TicketCommentsListMessagesResult, SDKError> {
        let path = format!("/api/ticket/{}/comments/list-messages", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("TicketCommentsListMessagesInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
    /// Lists the conversation's pinned messages, top-level and replies, in ascending id order, one page at a time. Only a posted or interrupted message is pinned: a deleted one loses its pin, and a composing one cannot take one.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn list_pinned(
        &self,
        id: types::IdentityUUID,
        input: types::TicketCommentsListPinnedInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TicketCommentsListPinnedResult, SDKError> {
        let path = format!("/api/ticket/{}/comments/list-pinned", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("TicketCommentsListPinnedInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
    /// Lists who reacted to a message with an emoji, in the order they reacted, one page at a time.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn list_reactions(
        &self,
        id: types::IdentityUUID,
        input: types::TicketCommentsListReactionsInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TicketCommentsListReactionsResult, SDKError> {
        let path = format!("/api/ticket/{}/comments/list-reactions", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("TicketCommentsListReactionsInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
    /// Moves the caller's read marker past the messages it has read: on the conversation's top-level messages, or with thread on that thread's replies. upTo is the greatest message id the caller has shown; every posted or interrupted message of the listing with an id up to it is read, and a streamed reply that comes to stand later is not. The marker never moves back. Only the caller reads it back, so it appends no event, and a caller who may read the instance may call it.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn mark_read(
        &self,
        id: types::IdentityUUID,
        input: types::TicketCommentsMarkReadInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TicketCommentsMarkReadResult, SDKError> {
        let path = format!("/api/ticket/{}/comments/mark-read", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("TicketCommentsMarkReadInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
    /// Pins a posted or interrupted message, top-level or a reply. Needs pinPermission when the config names one.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn pin(
        &self,
        id: types::IdentityUUID,
        input: types::TicketCommentsPinInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TicketCommentsCommentMessage, SDKError> {
        let path = format!("/api/ticket/{}/comments/pin", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("TicketCommentsPinInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
    /// Posts a message as the caller: top-level, or a reply in the thread of a top-level message, which may quote a message of that thread. A composing message has no thread to reply in and cannot be quoted. A ref block's instance must be one the caller may read, each block's kind one the config allows, and an attachment's uri scheme, media type and size ones the config's attachments allow. A caller acting for someone records that subject as the message's for. A retry with the clientId of a message the caller posted or began returns that message and posts nothing. With the config's reopenOnReply, a reply reopens its resolved thread. A caller holding the config's importPermission may give postedAt, the time the message was posted at, as an import does; a post that gives it without the permission is refused and posts nothing.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn post(
        &self,
        id: types::IdentityUUID,
        input: types::TicketCommentsPostInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TicketCommentsCommentMessage, SDKError> {
        let path = format!("/api/ticket/{}/comments/post", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("TicketCommentsPostInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
    /// Removes a message, its edits and its reactions from the conversation, and for a top-level message its whole thread; needs moderatePermission. A purged message's id is not reused, and the copies earlier events hold stay until retention prunes them.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn purge(
        &self,
        id: types::IdentityUUID,
        input: types::TicketCommentsPurgeInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TicketCommentsPurgeResult, SDKError> {
        let path = format!("/api/ticket/{}/comments/purge", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("TicketCommentsPurgeInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
    /// Adds the caller's reaction to a posted or interrupted message. A message holds at most 20 distinct emoji.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn react(
        &self,
        id: types::IdentityUUID,
        input: types::TicketCommentsReactInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TicketCommentsCommentMessage, SDKError> {
        let path = format!("/api/ticket/{}/comments/react", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("TicketCommentsReactInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
    /// Reopens a resolved thread: its top-level message's author may, or a caller holding resolvePermission. With the config's reopenOnReply, a reply that comes to stand in the thread reopens it too, whoever replies.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn reopen(
        &self,
        id: types::IdentityUUID,
        input: types::TicketCommentsReopenInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TicketCommentsCommentMessage, SDKError> {
        let path = format!("/api/ticket/{}/comments/reopen", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("TicketCommentsReopenInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
    /// Resolves the thread of a posted or interrupted top-level message: its author may, or a caller holding resolvePermission. Replies may still be posted in it, and leave it resolved unless the config sets reopenOnReply. A caller holding the config's importPermission may give resolvedAt, the time the thread was resolved at, as an import does; a resolve that gives it without the permission is refused and resolves nothing.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn resolve(
        &self,
        id: types::IdentityUUID,
        input: types::TicketCommentsResolveInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TicketCommentsCommentMessage, SDKError> {
        let path = format!("/api/ticket/{}/comments/resolve", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("TicketCommentsResolveInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
    /// Unpins a pinned message. Needs pinPermission when the config names one.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn unpin(
        &self,
        id: types::IdentityUUID,
        input: types::TicketCommentsUnpinInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TicketCommentsCommentMessage, SDKError> {
        let path = format!("/api/ticket/{}/comments/unpin", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("TicketCommentsUnpinInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
    /// Removes the caller's reaction from a posted or interrupted message.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn unreact(
        &self,
        id: types::IdentityUUID,
        input: types::TicketCommentsUnreactInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TicketCommentsCommentMessage, SDKError> {
        let path = format!("/api/ticket/{}/comments/unreact", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("TicketCommentsUnreactInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
    /// Reads what comments computes at a read of the Ticket row, as the caller.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn view(
        &self,
        id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TicketCommentsViewResult, SDKError> {
        let path = format!("/api/ticket/{}/comments/view", runtime::path_segment(&id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("GET", &path, &query_params, None, options)
            .await
    }
}
