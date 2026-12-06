use crate::client::{ClientConfig, HttpClient, JsonResponseObserver, ResponseObserver};
use crate::errors::SDKError;
use crate::namespaces;

#[derive(Clone)]
pub struct FixtureWorkflowNamedApiSdk {
    client: HttpClient,
    pub issue: namespaces::IssueNamespace,
    pub issues: namespaces::IssuesNamespace,
    pub teams: namespaces::TeamsNamespace,
}

impl FixtureWorkflowNamedApiSdk {
    pub fn new(config: ClientConfig) -> Result<Self, SDKError> {
        Ok(Self::from_client(HttpClient::new(config)?))
    }

    /// An SDK that follows no redirect, so a 3xx is the call's error. For a
    /// caller whose requests carry a credential that must reach no host but
    /// the one `base_url` names.
    pub fn new_without_redirects(config: ClientConfig) -> Result<Self, SDKError> {
        Ok(Self::from_client(HttpClient::new_without_redirects(config)?))
    }

    fn from_client(client: HttpClient) -> Self {
        Self {
            client: client.clone(),
            issue: namespaces::IssueNamespace::new(client.clone()),
            issues: namespaces::IssuesNamespace::new(client.clone()),
            teams: namespaces::TeamsNamespace::new(client.clone()),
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

    /// An SDK whose `observer` sees the data of each successful JSON
    /// response before it is decoded into the method's type. It shares this
    /// SDK's connections and credentials.
    pub fn with_json_response_observer(&self, observer: JsonResponseObserver) -> Self {
        Self::from_client(self.client.with_json_response_observer(observer))
    }

    /// An SDK whose `observer` sees the status and the headers of every
    /// response, before its body is read. It shares this SDK's connections
    /// and credentials.
    pub fn with_response_observer(&self, observer: ResponseObserver) -> Self {
        Self::from_client(self.client.with_response_observer(observer))
    }
    pub fn set_token(&self, token: impl Into<String>) {
        self.client.set_token(token);
    }

    pub fn clear_token(&self) {
        self.client.clear_token();
    }
}
