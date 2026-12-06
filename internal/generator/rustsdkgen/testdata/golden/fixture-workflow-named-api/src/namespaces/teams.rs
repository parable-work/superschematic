#[allow(unused_imports)]
use serde::Serialize;


use crate::client::HttpClient;
use crate::errors::SDKError;
use crate::runtime;
use crate::types;

#[derive(Clone)]
pub struct TeamsNamespace {
    client: HttpClient,
}
/// The HTTP method of `TeamsNamespace::create_team`.
pub const CREATE_TEAM_HTTP_METHOD: &str = "POST";
/// The path of `TeamsNamespace::create_team` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const CREATE_TEAM_PATH_TEMPLATE: &str = "/api/teams";
/// The HTTP method of `TeamsNamespace::create_team_state`.
pub const CREATE_TEAM_STATE_HTTP_METHOD: &str = "POST";
/// The path of `TeamsNamespace::create_team_state` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const CREATE_TEAM_STATE_PATH_TEMPLATE: &str = "/api/teams/{teamId}/states";

impl TeamsNamespace {
    pub(crate) fn new(
        client: HttpClient,
    ) -> Self {
        Self {
            client,
        }
    }
    /// A new team.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn create_team(
        &self,
        input: types::CreateTeamInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TeamView, SDKError> {
        let path = "/api/teams";
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("CreateTeamInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", path, &query_params, body, options)
            .await
    }
    /// A new named state of the team the path names.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn create_team_state(
        &self,
        team_id: types::IdentityUUID,
        input: types::CreateTeamStateInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::TeamStateView, SDKError> {
        let path = format!("/api/teams/{}/states", runtime::path_segment(&team_id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("CreateTeamStateInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
}
