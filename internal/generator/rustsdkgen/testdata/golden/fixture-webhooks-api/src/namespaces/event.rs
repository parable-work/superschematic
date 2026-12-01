#[allow(unused_imports)]
use serde::Serialize;


use crate::client::HttpClient;
use crate::errors::SDKError;
use crate::runtime;
use crate::types;

#[derive(Clone)]
pub struct EventNamespace {
    client: HttpClient,
}
/// The HTTP method of `EventNamespace::get_event`.
pub const GET_EVENT_HTTP_METHOD: &str = "GET";
/// The path of `EventNamespace::get_event` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const GET_EVENT_PATH_TEMPLATE: &str = "/api/events/{id}";

impl EventNamespace {
    pub(crate) fn new(
        client: HttpClient,
    ) -> Self {
        Self {
            client,
        }
    }
    /// A received event. Not a webhook, so no verifier runs.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn get_event(
        &self,
        id: String,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::EventReceipt, SDKError> {
        let path = format!("/api/events/{}", runtime::path_segment(&id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("GET", &path, &query_params, None, options)
            .await
    }
}
