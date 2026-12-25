//! Claiming the invitations of an address (#1360).

use std::time::SystemTime;

use super::store::Store;

/// Claims the open invitations of `address` for the user, in every tenant
/// (#1360): each row they were invited to names them in its audience, and a
/// tenant that does not know them gets them as a guest. Answers how many it
/// claimed.
///
/// **The caller vouches for the address.** Whoever is passed here gets every
/// row anybody shared with it, in every tenant. Pass only an address the
/// person has proven to hold, such as one an identity provider says it
/// verified, and never one they typed. [`super::Service`] calls it at its own
/// sign-ins; a project whose authenticator is its own calls it at that one's.
///
/// One that cannot be claimed is logged, stays open for the next sign-in,
/// and never fails this one. A user who is disabled or waits for approval
/// claims nothing.
pub async fn claim_invitations(store: &dyn Store, user_id: &str, address: &str) -> usize {
    claim_invitations_in(store, user_id, address, None, SystemTime::now()).await
}

/// [`claim_invitations`] of `tenant` alone, when there is one.
pub(super) async fn claim_invitations_in(
    store: &dyn Store,
    user_id: &str,
    address: &str,
    tenant: Option<&str>,
    now: SystemTime,
) -> usize {
    if !store.has_invitations() {
        return 0;
    }
    // Neither line names the address or the row: whoever reads the log may
    // see neither.
    let open = match store.open_invitations(address, tenant, now).await {
        Ok(open) => open,
        Err(err) => {
            tracing::warn!(error = %err, "the invitations of an address could not be read");
            return 0;
        }
    };
    let mut claimed = 0;
    for invitation in &open {
        match store
            .claim_invitation(invitation, user_id, address, now)
            .await
        {
            Ok(true) => claimed += 1,
            Ok(false) => {}
            Err(err) => {
                tracing::warn!(error = %err, invitation = %invitation.id, "an invitation could not be claimed");
            }
        }
    }
    claimed
}
