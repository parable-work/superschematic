#[allow(unused_imports)]
use serde::Serialize;


use crate::client::HttpClient;
use crate::errors::SDKError;
use crate::runtime;
use crate::types;

#[derive(Clone)]
pub struct AccountAdminNamespace {
    client: HttpClient,
}
/// The HTTP method of `AccountAdminNamespace::approve_user`.
pub const APPROVE_USER_HTTP_METHOD: &str = "POST";
/// The path of `AccountAdminNamespace::approve_user` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const APPROVE_USER_PATH_TEMPLATE: &str = "/api/auth/admin/users/{id}/approve";
/// The HTTP method of `AccountAdminNamespace::create_role`.
pub const CREATE_ROLE_HTTP_METHOD: &str = "POST";
/// The path of `AccountAdminNamespace::create_role` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const CREATE_ROLE_PATH_TEMPLATE: &str = "/api/auth/admin/roles";
/// The HTTP method of `AccountAdminNamespace::create_user`.
pub const CREATE_USER_HTTP_METHOD: &str = "POST";
/// The path of `AccountAdminNamespace::create_user` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const CREATE_USER_PATH_TEMPLATE: &str = "/api/auth/admin/users";
/// The HTTP method of `AccountAdminNamespace::delete_role`.
pub const DELETE_ROLE_HTTP_METHOD: &str = "DELETE";
/// The path of `AccountAdminNamespace::delete_role` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const DELETE_ROLE_PATH_TEMPLATE: &str = "/api/auth/admin/roles/{id}";
/// The HTTP method of `AccountAdminNamespace::disable_user`.
pub const DISABLE_USER_HTTP_METHOD: &str = "POST";
/// The path of `AccountAdminNamespace::disable_user` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const DISABLE_USER_PATH_TEMPLATE: &str = "/api/auth/admin/users/{id}/disable";
/// The HTTP method of `AccountAdminNamespace::enable_user`.
pub const ENABLE_USER_HTTP_METHOD: &str = "POST";
/// The path of `AccountAdminNamespace::enable_user` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const ENABLE_USER_PATH_TEMPLATE: &str = "/api/auth/admin/users/{id}/enable";
/// The HTTP method of `AccountAdminNamespace::get_user`.
pub const GET_USER_HTTP_METHOD: &str = "GET";
/// The path of `AccountAdminNamespace::get_user` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const GET_USER_PATH_TEMPLATE: &str = "/api/auth/admin/users/{id}";
/// The HTTP method of `AccountAdminNamespace::grant_role`.
pub const GRANT_ROLE_HTTP_METHOD: &str = "PUT";
/// The path of `AccountAdminNamespace::grant_role` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const GRANT_ROLE_PATH_TEMPLATE: &str = "/api/auth/admin/users/{id}/roles/{roleId}";
/// The HTTP method of `AccountAdminNamespace::list_roles`.
pub const LIST_ROLES_HTTP_METHOD: &str = "GET";
/// The path of `AccountAdminNamespace::list_roles` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const LIST_ROLES_PATH_TEMPLATE: &str = "/api/auth/admin/roles";
/// The HTTP method of `AccountAdminNamespace::list_user_api_keys`.
pub const LIST_USER_API_KEYS_HTTP_METHOD: &str = "GET";
/// The path of `AccountAdminNamespace::list_user_api_keys` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const LIST_USER_API_KEYS_PATH_TEMPLATE: &str = "/api/auth/admin/users/{id}/keys";
/// The HTTP method of `AccountAdminNamespace::list_users`.
pub const LIST_USERS_HTTP_METHOD: &str = "GET";
/// The path of `AccountAdminNamespace::list_users` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const LIST_USERS_PATH_TEMPLATE: &str = "/api/auth/admin/users";
#[derive(Debug, Clone)]
pub struct ListUsersInput {
    pub pending: Option<bool>,
}

impl Serialize for ListUsersInput {
    fn serialize<S: serde::Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        use serde::ser::SerializeStruct;
        let mut count = 0usize;
        if self.pending.is_some() {
            count += 1;
        }
        let mut state = serializer.serialize_struct("ListUsersInput", count)?;
        if let Some(ref value) = self.pending {
            state.serialize_field("pending", value)?;
        }
        state.end()
    }
}


/// The HTTP method of `AccountAdminNamespace::revoke_role`.
pub const REVOKE_ROLE_HTTP_METHOD: &str = "DELETE";
/// The path of `AccountAdminNamespace::revoke_role` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const REVOKE_ROLE_PATH_TEMPLATE: &str = "/api/auth/admin/users/{id}/roles/{roleId}";
/// The HTTP method of `AccountAdminNamespace::revoke_user_api_key`.
pub const REVOKE_USER_API_KEY_HTTP_METHOD: &str = "DELETE";
/// The path of `AccountAdminNamespace::revoke_user_api_key` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const REVOKE_USER_API_KEY_PATH_TEMPLATE: &str = "/api/auth/admin/users/{id}/keys/{keyId}";
/// The HTTP method of `AccountAdminNamespace::set_user_password`.
pub const SET_USER_PASSWORD_HTTP_METHOD: &str = "PUT";
/// The path of `AccountAdminNamespace::set_user_password` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const SET_USER_PASSWORD_PATH_TEMPLATE: &str = "/api/auth/admin/users/{id}/password";
/// The HTTP method of `AccountAdminNamespace::update_role`.
pub const UPDATE_ROLE_HTTP_METHOD: &str = "PUT";
/// The path of `AccountAdminNamespace::update_role` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const UPDATE_ROLE_PATH_TEMPLATE: &str = "/api/auth/admin/roles/{id}";

impl AccountAdminNamespace {
    pub(crate) fn new(
        client: HttpClient,
    ) -> Self {
        Self {
            client,
        }
    }
    /// Approves a user who registered to wait for approval, who can then sign in with the roles register granted them. The caller's own permissions must cover those roles'.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn approve_user(
        &self,
        id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::IdentityUser, SDKError> {
        let path = format!("/api/auth/admin/users/{}/approve", runtime::path_segment(&id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("POST", &path, &query_params, None, options)
            .await
    }
    /// Creates a role. The caller's own permissions must cover each permission it grants.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn create_role(
        &self,
        input: types::RoleInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::IdentityRole, SDKError> {
        let path = "/api/auth/admin/roles";
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("RoleInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", path, &query_params, body, options)
            .await
    }
    /// Creates a user with the login, name and password given.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn create_user(
        &self,
        input: types::CreateUserInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::IdentityUser, SDKError> {
        let path = "/api/auth/admin/users";
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("CreateUserInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", path, &query_params, body, options)
            .await
    }
    /// Deletes a role and every grant of it. It answers true.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn delete_role(
        &self,
        id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<bool, SDKError> {
        let path = format!("/api/auth/admin/roles/{}", runtime::path_segment(&id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("DELETE", &path, &query_params, None, options)
            .await
    }
    /// Disables a user, who can no longer sign in, and ends their sessions.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn disable_user(
        &self,
        id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::IdentityUser, SDKError> {
        let path = format!("/api/auth/admin/users/{}/disable", runtime::path_segment(&id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("POST", &path, &query_params, None, options)
            .await
    }
    /// Enables a disabled user.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn enable_user(
        &self,
        id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::IdentityUser, SDKError> {
        let path = format!("/api/auth/admin/users/{}/enable", runtime::path_segment(&id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("POST", &path, &query_params, None, options)
            .await
    }
    /// One user and the roles they hold.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn get_user(
        &self,
        id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::IdentityUser, SDKError> {
        let path = format!("/api/auth/admin/users/{}", runtime::path_segment(&id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("GET", &path, &query_params, None, options)
            .await
    }
    /// Grants a user a role. The caller's own permissions must cover the role's.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn grant_role(
        &self,
        id: types::IdentityUUID,
        role_id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::IdentityUser, SDKError> {
        let path = format!("/api/auth/admin/users/{}/roles/{}", runtime::path_segment(&id), runtime::path_segment(&role_id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("PUT", &path, &query_params, None, options)
            .await
    }
    /// Lists the roles and the permissions each grants.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn list_roles(
        &self,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<Vec<types::IdentityRole>, SDKError> {
        let path = "/api/auth/admin/roles";
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("GET", path, &query_params, None, options)
            .await
    }
    /// Lists a user's API keys that are not revoked, newest first, each without its token.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn list_user_api_keys(
        &self,
        id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<Vec<types::ApiKey>, SDKError> {
        let path = format!("/api/auth/admin/users/{}/keys", runtime::path_segment(&id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("GET", &path, &query_params, None, options)
            .await
    }
    /// Lists the users and the roles each holds.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn list_users(
        &self,
        input: ListUsersInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<Vec<types::IdentityUser>, SDKError> {
        let path = "/api/auth/admin/users";
        let mut query_params: Vec<(String, String)> = Vec::new();
        // GET endpoint: scalar args go as query parameters, not request body.
        if let Some(ref val) = input.pending {
            query_params.push(("pending".to_string(), val.to_string()));
        }
        self.client
            .request_json("GET", path, &query_params, None, options)
            .await
    }
    /// Revokes a role from a user.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn revoke_role(
        &self,
        id: types::IdentityUUID,
        role_id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::IdentityUser, SDKError> {
        let path = format!("/api/auth/admin/users/{}/roles/{}", runtime::path_segment(&id), runtime::path_segment(&role_id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("DELETE", &path, &query_params, None, options)
            .await
    }
    /// Revokes an API key of a user's, which authenticates no request after. It answers true.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn revoke_user_api_key(
        &self,
        id: types::IdentityUUID,
        key_id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<bool, SDKError> {
        let path = format!("/api/auth/admin/users/{}/keys/{}", runtime::path_segment(&id), runtime::path_segment(&key_id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("DELETE", &path, &query_params, None, options)
            .await
    }
    /// Sets a user's password and ends their sessions. It answers true.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn set_user_password(
        &self,
        id: types::IdentityUUID,
        input: types::SetPasswordInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<bool, SDKError> {
        let path = format!("/api/auth/admin/users/{}/password", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("SetPasswordInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("PUT", &path, &query_params, body, options)
            .await
    }
    /// Renames a role or replaces its permissions. The caller's own permissions must cover each permission given.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn update_role(
        &self,
        id: types::IdentityUUID,
        input: types::RoleInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::IdentityRole, SDKError> {
        let path = format!("/api/auth/admin/roles/{}", runtime::path_segment(&id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("RoleInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("PUT", &path, &query_params, body, options)
            .await
    }
}
