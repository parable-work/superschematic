//! The implementation of fixture-webhook-endpoints-api in the end-to-end test
//! of its generated Rust server (#821): who each bearer is, and nothing of the
//! webhook endpoints, whose routes and deliveries are generated.

use std::sync::Arc;

use async_trait::async_trait;
use http::request::Parts;
use schemas_fixture_webhook_endpoints_api_api::runtime::bearer_token;
use schemas_fixture_webhook_endpoints_api_api::{BoxError, Deps, Handlers, Wire, WiringDeps};
use superschematic_http_runtime::{ApiError, Authenticator, Principal};

/// Builds the implementation: its authenticator, for each route is served by
/// generated code.
pub async fn create(_deps: Deps) -> Result<Handlers, Box<dyn std::error::Error + Send + Sync>> {
    Ok(Handlers {
        authenticator: Arc::new(Names),
    })
}

/// Takes the caller from the bearer, a name.
pub struct Names;

#[async_trait]
impl Authenticator for Names {
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
        let Some(name) = bearer_token(&request.headers) else {
            return Ok(None);
        };
        let permissions: &[&str] = match name {
            // Who registers the endpoint, and changes the tickets.
            "ada" => &["webhooks.use", "tickets.read", "tickets.write"],
            // A stranger to it.
            "sam" => &["webhooks.use", "tickets.read"],
            // Who may manage everyone's, and reads no ticket.
            "mel" => &["webhooks.use", "webhooks.manage"],
            // Who may use none.
            "nia" => &["tickets.read"],
            _ => return Ok(None),
        };
        Ok(Some(Principal::new(name, permissions.iter().copied())))
    }
}

/// The runtime parts, each as the server builds it.
pub async fn create_wiring(_deps: &WiringDeps) -> Result<Arc<dyn Wire>, BoxError> {
    Ok(Arc::new(AsBuilt))
}

/// Implements Wire.
pub struct AsBuilt;

impl Wire for AsBuilt {}
