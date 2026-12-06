#[allow(unused_imports)]
use serde::Serialize;


use crate::client::HttpClient;
use crate::errors::SDKError;
use crate::runtime;
use crate::types;

#[derive(Clone)]
pub struct IssueNamespace {
    /// The operations of Issue's status, a Workflow (D103).
    pub status: IssueStatusOperations,
}

impl IssueNamespace {
    pub(crate) fn new(
        client: HttpClient,
    ) -> Self {
        Self {
            status: IssueStatusOperations::new(client),
        }
    }
}

/// The operations of Issue's status, a Workflow (D103).
#[derive(Clone)]
pub struct IssueStatusOperations {
    client: HttpClient,
}
/// The HTTP method of `IssueStatusOperations::transition`.
pub const STATUS_TRANSITION_HTTP_METHOD: &str = "POST";
/// The path of `IssueStatusOperations::transition` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const STATUS_TRANSITION_PATH_TEMPLATE: &str = "/api/issue/{id}/status/transition";

impl IssueStatusOperations {
    pub(crate) fn new(client: HttpClient) -> Self {
        Self { client }
    }
    /// Moves the instance to another state along a transition the config lists. A transition that names a permission needs a caller who holds it.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn transition(
        &self,
        id: types::IdentityUUID,
        input: types::IssueStatusTransitionInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::IssueStatusTransitionResult, SDKError> {
        let path = format!("/api/issue/{}/status/transition", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("IssueStatusTransitionInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
}
