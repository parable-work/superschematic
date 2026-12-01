#[allow(unused_imports)]
use serde::Serialize;


use crate::client::HttpClient;
use crate::errors::SDKError;
use crate::runtime;
use crate::types;

#[derive(Clone)]
pub struct AccountNamespace {
    client: HttpClient,
}
/// The HTTP method of `AccountNamespace::capabilities`.
pub const CAPABILITIES_HTTP_METHOD: &str = "GET";
/// The path of `AccountNamespace::capabilities` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const CAPABILITIES_PATH_TEMPLATE: &str = "/api/auth/capabilities";
/// The HTTP method of `AccountNamespace::change_password`.
pub const CHANGE_PASSWORD_HTTP_METHOD: &str = "POST";
/// The path of `AccountNamespace::change_password` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const CHANGE_PASSWORD_PATH_TEMPLATE: &str = "/api/auth/password";
/// The HTTP method of `AccountNamespace::create_api_key`.
pub const CREATE_API_KEY_HTTP_METHOD: &str = "POST";
/// The path of `AccountNamespace::create_api_key` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const CREATE_API_KEY_PATH_TEMPLATE: &str = "/api/auth/keys";
/// The HTTP method of `AccountNamespace::list_api_keys`.
pub const LIST_API_KEYS_HTTP_METHOD: &str = "GET";
/// The path of `AccountNamespace::list_api_keys` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const LIST_API_KEYS_PATH_TEMPLATE: &str = "/api/auth/keys";
/// The HTTP method of `AccountNamespace::list_sessions`.
pub const LIST_SESSIONS_HTTP_METHOD: &str = "GET";
/// The path of `AccountNamespace::list_sessions` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const LIST_SESSIONS_PATH_TEMPLATE: &str = "/api/auth/sessions";
/// The HTTP method of `AccountNamespace::login`.
pub const LOGIN_HTTP_METHOD: &str = "POST";
/// The path of `AccountNamespace::login` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const LOGIN_PATH_TEMPLATE: &str = "/api/auth/login";
/// The HTTP method of `AccountNamespace::logout`.
pub const LOGOUT_HTTP_METHOD: &str = "POST";
/// The path of `AccountNamespace::logout` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const LOGOUT_PATH_TEMPLATE: &str = "/api/auth/logout";
/// The HTTP method of `AccountNamespace::me`.
pub const ME_HTTP_METHOD: &str = "GET";
/// The path of `AccountNamespace::me` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const ME_PATH_TEMPLATE: &str = "/api/auth/me";
/// The HTTP method of `AccountNamespace::register`.
pub const REGISTER_HTTP_METHOD: &str = "POST";
/// The path of `AccountNamespace::register` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const REGISTER_PATH_TEMPLATE: &str = "/api/auth/register";
/// The HTTP method of `AccountNamespace::revoke_api_key`.
pub const REVOKE_API_KEY_HTTP_METHOD: &str = "DELETE";
/// The path of `AccountNamespace::revoke_api_key` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const REVOKE_API_KEY_PATH_TEMPLATE: &str = "/api/auth/keys/{id}";
/// The HTTP method of `AccountNamespace::revoke_session`.
pub const REVOKE_SESSION_HTTP_METHOD: &str = "DELETE";
/// The path of `AccountNamespace::revoke_session` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const REVOKE_SESSION_PATH_TEMPLATE: &str = "/api/auth/sessions/{id}";
/// The HTTP method of `AccountNamespace::rotate_api_key`.
pub const ROTATE_API_KEY_HTTP_METHOD: &str = "POST";
/// The path of `AccountNamespace::rotate_api_key` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const ROTATE_API_KEY_PATH_TEMPLATE: &str = "/api/auth/keys/{id}/rotate";

impl AccountNamespace {
    pub(crate) fn new(
        client: HttpClient,
    ) -> Self {
        Self {
            client,
        }
    }
    /// For each operation of the API an end user may call, keyed by its OpenAPI operation id, whether its route admits the caller.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn capabilities(
        &self,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::Capabilities, SDKError> {
        let path = "/api/auth/capabilities";
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("GET", path, &query_params, None, options)
            .await
    }
    /// Changes the caller's password, given their current one, and ends their other sessions. It answers true.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn change_password(
        &self,
        input: types::ChangePasswordInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<bool, SDKError> {
        let path = "/api/auth/password";
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("ChangePasswordInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", path, &query_params, body, options)
            .await
    }
    /// Makes an API key of the caller's: a named token a program calls as them with, sent as Authorization: Bearer. It answers the key and its token, this once. The caller is signed in with a session; a key makes no key.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn create_api_key(
        &self,
        input: types::CreateApiKeyInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::CreatedApiKey, SDKError> {
        let path = "/api/auth/keys";
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("CreateApiKeyInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", path, &query_params, body, options)
            .await
    }
    /// Lists the caller's API keys that are not revoked, newest first, each without its token.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn list_api_keys(
        &self,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<Vec<types::ApiKey>, SDKError> {
        let path = "/api/auth/keys";
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("GET", path, &query_params, None, options)
            .await
    }
    /// Lists the caller's active sessions, newest first, never a token or hash.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn list_sessions(
        &self,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<Vec<types::IdentitySession>, SDKError> {
        let path = "/api/auth/sessions";
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("GET", path, &query_params, None, options)
            .await
    }
    /// Signs a user in with their login and password and starts a session. A bearer session answers its token; a cookie session sets the session cookie and answers none.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn login(
        &self,
        input: types::LoginInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::LoginResult, SDKError> {
        let path = "/api/auth/login";
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("LoginInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", path, &query_params, body, options)
            .await
    }
    /// Ends the caller's session and clears the session cookie. It answers true.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn logout(
        &self,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<bool, SDKError> {
        let path = "/api/auth/logout";
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("POST", path, &query_params, None, options)
            .await
    }
    /// The caller's user, the roles they hold and the permissions those roles grant.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn me(
        &self,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::CurrentUser, SDKError> {
        let path = "/api/auth/me";
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("GET", path, &query_params, None, options)
            .await
    }
    /// Creates a user with the login, name and password given, who waits for an administrator's approval: it answers 202 with pending true and starts no session. The first administrator, when the set names one, is signed in as login does.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn register(
        &self,
        input: types::RegisterInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::RegisterResult, SDKError> {
        let path = "/api/auth/register";
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("RegisterInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", path, &query_params, body, options)
            .await
    }
    /// Revokes an API key of the caller's, which authenticates no request after. It answers true.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn revoke_api_key(
        &self,
        id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<bool, SDKError> {
        let path = format!("/api/auth/keys/{}", runtime::path_segment(&id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("DELETE", &path, &query_params, None, options)
            .await
    }
    /// Revokes a session of the caller's, which authenticates no request after. It answers true.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn revoke_session(
        &self,
        id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<bool, SDKError> {
        let path = format!("/api/auth/sessions/{}", runtime::path_segment(&id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("DELETE", &path, &query_params, None, options)
            .await
    }
    /// Replaces a live API key's token in place and answers the new token, this once. The caller is signed in with a session; a key rotates no key.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn rotate_api_key(
        &self,
        id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::CreatedApiKey, SDKError> {
        let path = format!("/api/auth/keys/{}/rotate", runtime::path_segment(&id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("POST", &path, &query_params, None, options)
            .await
    }
}
