#[allow(unused_imports)]
use serde::Serialize;


use crate::client::HttpClient;
use crate::errors::SDKError;
use crate::runtime;
use crate::types;

#[derive(Clone)]
pub struct TicketsNamespace {
    client: HttpClient,
}
/// The HTTP method of `TicketsNamespace::create_ticket`.
pub const CREATE_TICKET_HTTP_METHOD: &str = "POST";
/// The path of `TicketsNamespace::create_ticket` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const CREATE_TICKET_PATH_TEMPLATE: &str = "/api/tickets";
/// The HTTP method of `TicketsNamespace::update_ticket`.
pub const UPDATE_TICKET_HTTP_METHOD: &str = "PATCH";
/// The path of `TicketsNamespace::update_ticket` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const UPDATE_TICKET_PATH_TEMPLATE: &str = "/api/tickets/{id}";

impl TicketsNamespace {
    pub(crate) fn new(
        client: HttpClient,
    ) -> Self {
        Self {
            client,
        }
    }
    /// Opens a ticket.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn create_ticket(
        &self,
        input: types::CreateTicketInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TicketView, SDKError> {
        let path = "/api/tickets";
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("CreateTicketInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", path, &query_params, body, options)
            .await
    }
    /// Changes a ticket.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn update_ticket(
        &self,
        id: types::IdentityUUID,
        input: types::UpdateTicketInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TicketView, SDKError> {
        let path = format!("/api/tickets/{}", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("UpdateTicketInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("PATCH", &path, &query_params, body, options)
            .await
    }
}
