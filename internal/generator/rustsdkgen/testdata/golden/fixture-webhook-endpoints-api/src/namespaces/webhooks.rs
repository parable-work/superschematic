#[allow(unused_imports)]
use serde::Serialize;

use regex::Regex;


use crate::client::HttpClient;
use crate::errors::SDKError;
use crate::runtime;
use crate::types;

#[derive(Clone)]
pub struct WebhooksNamespace {
    client: HttpClient,
}
/// The HTTP method of `WebhooksNamespace::create_webhook_endpoint`.
pub const CREATE_WEBHOOK_ENDPOINT_HTTP_METHOD: &str = "POST";
/// The path of `WebhooksNamespace::create_webhook_endpoint` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const CREATE_WEBHOOK_ENDPOINT_PATH_TEMPLATE: &str = "/api/webhook-endpoints";
/// The HTTP method of `WebhooksNamespace::delete_webhook_endpoint`.
pub const DELETE_WEBHOOK_ENDPOINT_HTTP_METHOD: &str = "DELETE";
/// The path of `WebhooksNamespace::delete_webhook_endpoint` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const DELETE_WEBHOOK_ENDPOINT_PATH_TEMPLATE: &str = "/api/webhook-endpoints/{endpointId}";
/// The HTTP method of `WebhooksNamespace::disable_webhook_endpoint`.
pub const DISABLE_WEBHOOK_ENDPOINT_HTTP_METHOD: &str = "POST";
/// The path of `WebhooksNamespace::disable_webhook_endpoint` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const DISABLE_WEBHOOK_ENDPOINT_PATH_TEMPLATE: &str = "/api/webhook-endpoints/{endpointId}/disable";
/// The HTTP method of `WebhooksNamespace::enable_webhook_endpoint`.
pub const ENABLE_WEBHOOK_ENDPOINT_HTTP_METHOD: &str = "POST";
/// The path of `WebhooksNamespace::enable_webhook_endpoint` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const ENABLE_WEBHOOK_ENDPOINT_PATH_TEMPLATE: &str = "/api/webhook-endpoints/{endpointId}/enable";
/// The HTTP method of `WebhooksNamespace::get_webhook_delivery`.
pub const GET_WEBHOOK_DELIVERY_HTTP_METHOD: &str = "GET";
/// The path of `WebhooksNamespace::get_webhook_delivery` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const GET_WEBHOOK_DELIVERY_PATH_TEMPLATE: &str = "/api/webhook-endpoints/{endpointId}/deliveries/{deliveryId}";
/// The HTTP method of `WebhooksNamespace::get_webhook_endpoint`.
pub const GET_WEBHOOK_ENDPOINT_HTTP_METHOD: &str = "GET";
/// The path of `WebhooksNamespace::get_webhook_endpoint` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const GET_WEBHOOK_ENDPOINT_PATH_TEMPLATE: &str = "/api/webhook-endpoints/{endpointId}";
/// The HTTP method of `WebhooksNamespace::list_webhook_deliveries`.
pub const LIST_WEBHOOK_DELIVERIES_HTTP_METHOD: &str = "GET";
/// The path of `WebhooksNamespace::list_webhook_deliveries` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const LIST_WEBHOOK_DELIVERIES_PATH_TEMPLATE: &str = "/api/webhook-endpoints/{endpointId}/deliveries";
#[derive(Debug, Clone, Default)]
pub struct ListWebhookDeliveriesQueryParams {
    pub state: Option<types::WebhookDeliveryState>,
    pub cursor: Option<String>,
    pub limit: Option<i64>,
}


/// The HTTP method of `WebhooksNamespace::list_webhook_endpoints`.
pub const LIST_WEBHOOK_ENDPOINTS_HTTP_METHOD: &str = "GET";
/// The path of `WebhooksNamespace::list_webhook_endpoints` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const LIST_WEBHOOK_ENDPOINTS_PATH_TEMPLATE: &str = "/api/webhook-endpoints";
#[derive(Debug, Clone, Default)]
pub struct ListWebhookEndpointsQueryParams {
    pub all: Option<bool>,
    pub cursor: Option<String>,
    pub limit: Option<i64>,
}


/// The HTTP method of `WebhooksNamespace::list_webhook_events`.
pub const LIST_WEBHOOK_EVENTS_HTTP_METHOD: &str = "GET";
/// The path of `WebhooksNamespace::list_webhook_events` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const LIST_WEBHOOK_EVENTS_PATH_TEMPLATE: &str = "/api/webhook-events";
/// The HTTP method of `WebhooksNamespace::redeliver_webhook_delivery`.
pub const REDELIVER_WEBHOOK_DELIVERY_HTTP_METHOD: &str = "POST";
/// The path of `WebhooksNamespace::redeliver_webhook_delivery` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const REDELIVER_WEBHOOK_DELIVERY_PATH_TEMPLATE: &str = "/api/webhook-endpoints/{endpointId}/deliveries/{deliveryId}/redeliver";
/// The HTTP method of `WebhooksNamespace::rotate_webhook_endpoint_secret`.
pub const ROTATE_WEBHOOK_ENDPOINT_SECRET_HTTP_METHOD: &str = "POST";
/// The path of `WebhooksNamespace::rotate_webhook_endpoint_secret` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const ROTATE_WEBHOOK_ENDPOINT_SECRET_PATH_TEMPLATE: &str = "/api/webhook-endpoints/{endpointId}/rotate-secret";
/// The HTTP method of `WebhooksNamespace::test_webhook_endpoint`.
pub const TEST_WEBHOOK_ENDPOINT_HTTP_METHOD: &str = "POST";
/// The path of `WebhooksNamespace::test_webhook_endpoint` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const TEST_WEBHOOK_ENDPOINT_PATH_TEMPLATE: &str = "/api/webhook-endpoints/{endpointId}/test";
/// The HTTP method of `WebhooksNamespace::update_webhook_endpoint`.
pub const UPDATE_WEBHOOK_ENDPOINT_HTTP_METHOD: &str = "PATCH";
/// The path of `WebhooksNamespace::update_webhook_endpoint` as the schema declares
/// it, with a `{name}` placeholder for each path parameter.
pub const UPDATE_WEBHOOK_ENDPOINT_PATH_TEMPLATE: &str = "/api/webhook-endpoints/{endpointId}";

impl WebhooksNamespace {
    pub(crate) fn new(
        client: HttpClient,
    ) -> Self {
        Self {
            client,
        }
    }
    /// Registers a URL that receives a signed POST each time an event happens. The endpoint is the caller's, and receives what the caller may read, until it is disabled or deleted. The answer holds the signing secret, which nothing can read again.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn create_webhook_endpoint(
        &self,
        input: types::CreateWebhookEndpointInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::WebhookEndpointSecret, SDKError> {
        let path = "/api/webhook-endpoints";
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("CreateWebhookEndpointInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", path, &query_params, body, options)
            .await
    }
    /// Deletes a webhook endpoint. What was still to be sent to it is not sent.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn delete_webhook_endpoint(
        &self,
        endpoint_id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<bool, SDKError> {
        let path = format!("/api/webhook-endpoints/{}", runtime::path_segment(&endpoint_id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("DELETE", &path, &query_params, None, options)
            .await
    }
    /// Stops sending to a webhook endpoint, and keeps it, until its owner enables it again.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn disable_webhook_endpoint(
        &self,
        endpoint_id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::WebhookEndpoint, SDKError> {
        let path = format!("/api/webhook-endpoints/{}/disable", runtime::path_segment(&endpoint_id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("POST", &path, &query_params, None, options)
            .await
    }
    /// Enables the caller's endpoint again. It receives what happens from now on, and nothing of what happened while it was disabled.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn enable_webhook_endpoint(
        &self,
        endpoint_id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::WebhookEndpoint, SDKError> {
        let path = format!("/api/webhook-endpoints/{}/enable", runtime::path_segment(&endpoint_id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("POST", &path, &query_params, None, options)
            .await
    }
    /// Reads one delivery of a webhook endpoint, with the body it sends when the endpoint is the caller's.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn get_webhook_delivery(
        &self,
        endpoint_id: types::IdentityUUID,
        delivery_id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::WebhookDelivery, SDKError> {
        let path = format!("/api/webhook-endpoints/{}/deliveries/{}", runtime::path_segment(&endpoint_id), runtime::path_segment(&delivery_id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("GET", &path, &query_params, None, options)
            .await
    }
    /// Reads one webhook endpoint, with no secret: the caller's own, or anyone's for a caller who may manage them, who sees the origin of its URL alone.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn get_webhook_endpoint(
        &self,
        endpoint_id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::WebhookEndpoint, SDKError> {
        let path = format!("/api/webhook-endpoints/{}", runtime::path_segment(&endpoint_id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("GET", &path, &query_params, None, options)
            .await
    }
    /// Lists what was sent to a webhook endpoint, and what is still to be, newest first, a page at a time. state keeps those in one state.
    ///
    /// Requires authentication.
    ///
    /// - `query`: optional query parameters for this request.
    ///
    /// Answers one page (D60): `query.cursor` is the `next` of the page
    /// before, `None` for the first, and `query.limit` the most items the
    /// page holds, 1 to 200, 50 when `None`. `list_webhook_deliveries_all`
    /// yields every item, page after page.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn list_webhook_deliveries(
        &self,
        endpoint_id: types::IdentityUUID,
        query: Option<&ListWebhookDeliveriesQueryParams>,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<runtime::Page<types::WebhookDelivery>, SDKError> {
        let path = format!("/api/webhook-endpoints/{}/deliveries", runtime::path_segment(&endpoint_id));
        let mut query_params: Vec<(String, String)> = Vec::new();
        if let Some(query) = query {
            if let Some(query_param_value) = &query.state {
            query_params.push(("state".to_string(), query_param_value.to_string()));
            }
            // An empty value is left out, as the route reads it: none.
            if let Some(query_param_value) = query.cursor.as_ref().filter(|text| !text.is_empty()) {
            let query_param_text = query_param_value.to_string();
            if query_param_text.chars().count() > 1024 {
                return Err(SDKError::config("cursor must be at most 1024 characters"));
            }
            let query_param_pattern = Regex::new("^[A-Za-z0-9_-]+$")
                .map_err(|err| SDKError::config(format!("invalid validation pattern for cursor: {}", err)))?;
            if !query_param_pattern.is_match(&query_param_text) {
                return Err(SDKError::config("cursor has an invalid format"));
            }
            query_params.push(("cursor".to_string(), query_param_value.to_string()));
            }
            if let Some(query_param_value) = &query.limit {
            let query_param_text = query_param_value.to_string();
            let query_param_number = query_param_text
                .parse::<f64>()
                .map_err(|_| SDKError::config("limit must be numeric"))?;
            if query_param_number < 1.0 {
                return Err(SDKError::config("limit must be at least 1"));
            }
            if query_param_number > 200.0 {
                return Err(SDKError::config("limit must be at most 200"));
            }
            query_params.push(("limit".to_string(), query_param_value.to_string()));
            }
        }
        self.client
            .request_json("GET", &path, &query_params, None, options)
            .await
    }
    /// Yields every item of `list_webhook_deliveries`, page after page (D60). The
    /// first page is the one `query.cursor` names, the first of the list
    /// when it is `None`, and each page holds up to `query.limit` items. A
    /// page is asked for, with the last one's `next`, only when the items
    /// before it are taken; an error ends the iteration, and so does a page
    /// whose `next` is the cursor it was asked with, after its items.
    // Each page's request takes its own copy of a path value, whose type
    // may be Copy (a number or an enum).
    #[allow(clippy::clone_on_copy)]
    pub fn list_webhook_deliveries_all<'a>(
        &'a self,
        endpoint_id: types::IdentityUUID,
        query: Option<&ListWebhookDeliveriesQueryParams>,
        options: Option<&'a runtime::RequestOptions>,
    ) -> runtime::Pager<'a, types::WebhookDelivery> {
        let mut query = query.cloned().unwrap_or_default();
        let cursor = query.cursor.take();
        runtime::Pager::new("list_webhook_deliveries", cursor, move |cursor| {
            query.cursor = cursor;
            let page_query = query.clone();
            let endpoint_id = endpoint_id.clone();
            Box::pin(async move {
                self.list_webhook_deliveries(
                    endpoint_id,
                    Some(&page_query),
                    options,
                )
                .await
            })
        })
    }
    /// Lists the caller's webhook endpoints, newest first, a page at a time. all lists everyone's, for a caller who may manage them.
    ///
    /// Requires authentication.
    ///
    /// - `query`: optional query parameters for this request.
    ///
    /// Answers one page (D60): `query.cursor` is the `next` of the page
    /// before, `None` for the first, and `query.limit` the most items the
    /// page holds, 1 to 200, 50 when `None`. `list_webhook_endpoints_all`
    /// yields every item, page after page.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn list_webhook_endpoints(
        &self,
        query: Option<&ListWebhookEndpointsQueryParams>,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<runtime::Page<types::WebhookEndpoint>, SDKError> {
        let path = "/api/webhook-endpoints";
        let mut query_params: Vec<(String, String)> = Vec::new();
        if let Some(query) = query {
            if let Some(query_param_value) = &query.all {
            query_params.push(("all".to_string(), query_param_value.to_string()));
            }
            // An empty value is left out, as the route reads it: none.
            if let Some(query_param_value) = query.cursor.as_ref().filter(|text| !text.is_empty()) {
            let query_param_text = query_param_value.to_string();
            if query_param_text.chars().count() > 1024 {
                return Err(SDKError::config("cursor must be at most 1024 characters"));
            }
            let query_param_pattern = Regex::new("^[A-Za-z0-9_-]+$")
                .map_err(|err| SDKError::config(format!("invalid validation pattern for cursor: {}", err)))?;
            if !query_param_pattern.is_match(&query_param_text) {
                return Err(SDKError::config("cursor has an invalid format"));
            }
            query_params.push(("cursor".to_string(), query_param_value.to_string()));
            }
            if let Some(query_param_value) = &query.limit {
            let query_param_text = query_param_value.to_string();
            let query_param_number = query_param_text
                .parse::<f64>()
                .map_err(|_| SDKError::config("limit must be numeric"))?;
            if query_param_number < 1.0 {
                return Err(SDKError::config("limit must be at least 1"));
            }
            if query_param_number > 200.0 {
                return Err(SDKError::config("limit must be at most 200"));
            }
            query_params.push(("limit".to_string(), query_param_value.to_string()));
            }
        }
        self.client
            .request_json("GET", path, &query_params, None, options)
            .await
    }
    /// Yields every item of `list_webhook_endpoints`, page after page (D60). The
    /// first page is the one `query.cursor` names, the first of the list
    /// when it is `None`, and each page holds up to `query.limit` items. A
    /// page is asked for, with the last one's `next`, only when the items
    /// before it are taken; an error ends the iteration, and so does a page
    /// whose `next` is the cursor it was asked with, after its items.
    pub fn list_webhook_endpoints_all<'a>(
        &'a self,
        query: Option<&ListWebhookEndpointsQueryParams>,
        options: Option<&'a runtime::RequestOptions>,
    ) -> runtime::Pager<'a, types::WebhookEndpoint> {
        let mut query = query.cloned().unwrap_or_default();
        let cursor = query.cursor.take();
        runtime::Pager::new("list_webhook_endpoints", cursor, move |cursor| {
            query.cursor = cursor;
            let page_query = query.clone();
            Box::pin(async move {
                self.list_webhook_endpoints(
                    Some(&page_query),
                    options,
                )
                .await
            })
        })
    }
    /// Lists the events a webhook endpoint may receive, of those the caller may see: each one's name, the filter it takes and the shape of what it sends.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn list_webhook_events(
        &self,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<Vec<types::WebhookEvent>, SDKError> {
        let path = "/api/webhook-events";
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("GET", path, &query_params, None, options)
            .await
    }
    /// Sends a delivery of the caller's endpoint again, with the body and the webhook-id it had: a dead one is tried again at once, and a delivered one is sent once more as a new delivery.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn redeliver_webhook_delivery(
        &self,
        endpoint_id: types::IdentityUUID,
        delivery_id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::WebhookDelivery, SDKError> {
        let path = format!("/api/webhook-endpoints/{}/deliveries/{}/redeliver", runtime::path_segment(&endpoint_id), runtime::path_segment(&delivery_id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("POST", &path, &query_params, None, options)
            .await
    }
    /// Gives the caller's endpoint a new signing secret, answered once. The old one signs each delivery beside it for overlapSeconds, so a receiver can change over without missing one.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn rotate_webhook_endpoint_secret(
        &self,
        endpoint_id: types::IdentityUUID,
        input: types::RotateWebhookEndpointSecretInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::WebhookEndpointSecret, SDKError> {
        let path = format!("/api/webhook-endpoints/{}/rotate-secret", runtime::path_segment(&endpoint_id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("RotateWebhookEndpointSecretInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("POST", &path, &query_params, body, options)
            .await
    }
    /// Sends one delivery of the event webhook.test, with no data, to the caller's endpoint, signed as any other.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn test_webhook_endpoint(
        &self,
        endpoint_id: types::IdentityUUID,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::WebhookDelivery, SDKError> {
        let path = format!("/api/webhook-endpoints/{}/test", runtime::path_segment(&endpoint_id));
        let query_params: Vec<(String, String)> = Vec::new();
        self.client
            .request_json("POST", &path, &query_params, None, options)
            .await
    }
    /// Changes the URL, the filter or the description of the caller's endpoint. A null filter or description clears it, and one left out stays. The event does not change: register another endpoint for another event.
    ///
    /// Requires authentication.
    ///
    /// - `options.timeout_ms`: optional per-request timeout override.
    /// - `options.request_hook`: optional request builder hook.
    pub async fn update_webhook_endpoint(
        &self,
        endpoint_id: types::IdentityUUID,
        input: types::UpdateWebhookEndpointInput,
        options: Option<&runtime::RequestOptions>,
    ) -> Result<types::WebhookEndpoint, SDKError> {
        let path = format!("/api/webhook-endpoints/{}", runtime::path_segment(&endpoint_id));
        let input_value = serde_json::to_value(&input)?;
        runtime::validate_input("UpdateWebhookEndpointInput", &input_value)?;
        let query_params: Vec<(String, String)> = Vec::new();
        let body = Some(input_value);
        self.client
            .request_json("PATCH", &path, &query_params, body, options)
            .await
    }
}
