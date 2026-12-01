use crate::client::{ClientConfig, HttpClient};
use crate::errors::SDKError;
use crate::namespaces;

#[derive(Clone)]
pub struct FixtureApprovalsApiSdk {
    client: HttpClient,
    pub task: namespaces::TaskNamespace,
    pub task_admin: namespaces::TaskAdminNamespace,
}

impl FixtureApprovalsApiSdk {
    pub fn new(config: ClientConfig) -> Result<Self, SDKError> {
        Ok(Self::from_client(HttpClient::new(config)?))
    }

    fn from_client(client: HttpClient) -> Self {
        Self {
            client: client.clone(),
            task: namespaces::TaskNamespace::new(client.clone()),
            task_admin: namespaces::TaskAdminNamespace::new(client.clone()),
        }
    }

    pub fn client(&self) -> &HttpClient {
        &self.client
    }

    /// An SDK that sends a call again at most `retries` times after a 429,
    /// in place of `ClientConfig::max_rate_limit_retries`; 0 returns the
    /// first 429. It shares this SDK's connections and credentials.
    pub fn with_max_rate_limit_retries(&self, retries: u32) -> Self {
        Self::from_client(self.client.with_max_rate_limit_retries(retries))
    }
    pub fn set_token(&self, token: impl Into<String>) {
        self.client.set_token(token);
    }

    pub fn clear_token(&self) {
        self.client.clear_token();
    }
}
