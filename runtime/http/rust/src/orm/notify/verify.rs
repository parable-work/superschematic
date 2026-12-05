//! The notifier as the identity runtime's email verifier (#815): the
//! email confirmation routes send their code through `start_verification`
//! and check it with `confirm_identity`, the same functions a reply and
//! password reset run over.

use async_trait::async_trait;

use super::notifier::Notifier;

type BoxError = Box<dyn std::error::Error + Send + Sync>;

#[async_trait]
impl crate::identity::EmailVerifier for Notifier {
    async fn start_verification(&self, identity: &str) -> Result<(), BoxError> {
        Notifier::start_verification(self, identity, "verify")
            .await
            .map_err(|err| -> BoxError { Box::new(err) })
    }

    async fn confirm_identity(&self, identity: &str, code: &str) -> Result<bool, BoxError> {
        Notifier::confirm_identity(self, identity, code)
            .await
            .map_err(|err| -> BoxError { Box::new(err) })
    }
}

#[async_trait]
impl crate::identity::PushDeviceRevoker for Notifier {
    async fn revoke_session_push_devices(&self, session_id: &str) -> Result<usize, BoxError> {
        Notifier::revoke_session_push_devices(self, session_id)
            .await
            .map_err(|err| -> BoxError { Box::new(err) })
    }

    async fn revoke_principal_push_devices(
        &self,
        principal_id: &str,
        keep_session_id: Option<&str>,
    ) -> Result<usize, BoxError> {
        Notifier::revoke_principal_push_devices(self, principal_id, keep_session_id)
            .await
            .map_err(|err| -> BoxError { Box::new(err) })
    }
}
