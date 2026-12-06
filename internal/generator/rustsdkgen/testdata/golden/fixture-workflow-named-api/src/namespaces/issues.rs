#[allow(unused_imports)]
use serde::Serialize;


use crate::client::HttpClient;
use crate::errors::SDKError;
use crate::runtime;
use crate::types;

#[derive(Clone)]
pub struct IssuesNamespace {
    client: HttpClient,
}
/// The HTTP method of `IssuesNamespace::create_issue`.
pub const CREATE_ISSUE_HTTP_METHOD: &str = "POST";
/// The path of `IssuesNamespace::create_issue` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const CREATE_ISSUE_PATH_TEMPLATE: &str = "/api/teams/{teamId}/issues";
/// The HTTP method of `IssuesNamespace::get_issue`.
pub const GET_ISSUE_HTTP_METHOD: &str = "GET";
/// The path of `IssuesNamespace::get_issue` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const GET_ISSUE_PATH_TEMPLATE: &str = "/api/issues/{id}";

impl IssuesNamespace {
    pub(crate) fn new(
        client: HttpClient,
    ) -> Self {
        Self {
            client,
        }
    }
    /// A new issue of the team the path names. A body that names a state
    /// reaches the behaviors' core as it is: the issue starts in a named state
    /// of the initial state's category, and any other is refused (#817).
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn create_issue(
        &self,
        team_id: types::IdentityUUID,
        input: types::CreateIssueInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::IssueView, SDKError> {
        let path = format!("/api/teams/{}/issues", runtime::path_segment(&team_id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("CreateIssueInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
    /// One issue.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn get_issue(
        &self,
        id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::IssueView, SDKError> {
        let path = format!("/api/issues/{}", runtime::path_segment(&id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("GET", &path, &query_params, None, options)
            .await
    }
}
