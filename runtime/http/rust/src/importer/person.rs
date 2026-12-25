//! The person an import acts as (#820), looked up again before each of its
//! lines.

use async_trait::async_trait;
use serde::{Deserialize, Serialize};

use crate::ApiError;

/// Who started an import, as its run records them.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Caller {
    pub subject: String,
    pub permissions: Vec<String>,
    /// The API key the import was started with.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub api_key_id: Option<String>,
    /// Whether the person was a guest when they started the import (#1360).
    /// It goes on as one.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub guest: bool,
}

/// Why an import stops: the person it acts as may not go on, or its worker
/// cannot.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Stop {
    pub code: String,
    pub detail: String,
}

impl Stop {
    pub fn new(code: impl Into<String>, detail: impl Into<String>) -> Self {
        Self {
            code: code.into(),
            detail: detail.into(),
        }
    }
}

/// The person an import acts as, as they are now.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Person {
    /// One who may act, with the permissions they hold now. The import runs
    /// with no more than both these and its start allowed.
    Holds(Vec<String>),
    /// One who cannot be looked up, whose start is refused.
    Unknown,
    /// One who may no longer act.
    Stopped(Stop),
}

/// Looks up the person an import acts as, as they are when a line runs.
#[async_trait]
pub trait PersonOf: Send + Sync {
    async fn person(&self, caller: &Caller) -> Result<Person, ApiError>;

    /// Whether the person is a guest now (#1360), who reads less than a
    /// member. An import whose person was one at its start asks nothing.
    async fn guest(&self, _caller: &Caller) -> Result<bool, ApiError> {
        Ok(false)
    }
}

#[cfg(feature = "identity")]
pub use from_identity::IdentityPerson;

#[cfg(feature = "identity")]
mod from_identity {
    use std::sync::Arc;
    use std::time::SystemTime;

    use async_trait::async_trait;

    use super::{Caller, Person, PersonOf, Stop};
    use crate::identity::{Store, StoreError};
    use crate::tenancy::current_tenant;
    use crate::ApiError;

    /// [`PersonOf`] over an identity store: the user who started the
    /// import, with the permissions of the roles they hold now. A user
    /// gone, disabled or waiting for approval, one who is no longer a
    /// member of the import's tenant, and one whose API key was revoked or
    /// has expired since, stops the import.
    pub struct IdentityPerson(pub Arc<dyn Store>);

    fn failed(err: StoreError) -> ApiError {
        ApiError::internal(format!("the person of an import: {err}"))
    }

    impl IdentityPerson {
        async fn member(&self, tenant: &str, user: &str) -> Result<bool, StoreError> {
            let store = &self.0;
            if store.has_tenancy() && store.resolve_tenant_by_key(tenant).await?.is_none() {
                return Ok(false);
            }
            if !store.has_tenant_members() {
                return Ok(true);
            }
            store.is_tenant_member(tenant, user).await
        }
    }

    #[async_trait]
    impl PersonOf for IdentityPerson {
        async fn person(&self, caller: &Caller) -> Result<Person, ApiError> {
            let store = &self.0;
            if store.has_external_identities() {
                // An issuer signs these users in and may grant them what
                // the store does not hold.
                return Ok(Person::Unknown);
            }
            let stopped = |code, detail| Ok(Person::Stopped(Stop::new(code, detail)));
            let user = match store.get_user(&caller.subject).await {
                Ok(user) => user,
                Err(StoreError::NotFound) => {
                    return stopped(
                        "person_gone",
                        "The person who started the import is no longer a user",
                    )
                }
                Err(err) => return Err(failed(err)),
            };
            if user.disabled || user.pending {
                return stopped(
                    "person_disabled",
                    "The person who started the import may no longer sign in",
                );
            }
            let tenant = current_tenant();
            if let Some(tenant) = &tenant {
                if !self
                    .member(tenant.tenant_id(), &user.id)
                    .await
                    .map_err(failed)?
                {
                    return stopped(
                        "person_not_member",
                        "The person who started the import is no longer a member of its tenant",
                    );
                }
            }
            if let Some(id) = &caller.api_key_id {
                let keys = if store.has_api_keys() {
                    store.list_api_keys(&user.id).await.map_err(failed)?
                } else {
                    Vec::new()
                };
                let now = SystemTime::now();
                if !keys.iter().any(|key| key.id == *id && key.expires_at > now) {
                    return stopped(
                        "key_revoked",
                        "The API key the import was started with is revoked or past its expiry",
                    );
                }
            }
            let roles = match &tenant {
                Some(tenant) => store
                    .user_roles_in_tenant(tenant.tenant_id(), &user.id)
                    .await
                    .map_err(failed)?,
                None => user.roles,
            };
            let mut permissions: Vec<String> = Vec::new();
            for role in roles {
                for held in role.permissions {
                    if !permissions.contains(&held) {
                        permissions.push(held);
                    }
                }
            }
            Ok(Person::Holds(permissions))
        }

        async fn guest(&self, caller: &Caller) -> Result<bool, ApiError> {
            let tenant = current_tenant();
            let tenant = tenant.as_ref().map(|tenant| tenant.tenant_id());
            let standing = self.0.standing(tenant, &caller.subject).await;
            Ok(standing.map_err(failed)?.guest)
        }
    }
}
