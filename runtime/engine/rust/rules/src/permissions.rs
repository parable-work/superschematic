//! Whether a caller holds a permission, as the engine's behaviors ask it
//! today (D58's `can()`), ported to the core (D103). A behavior's context
//! asks the core's matcher whether the caller's permissions satisfy one; a
//! service standing in for an end user holds none (D37), so it is never
//! asked. The default matcher is the HTTP runtime's `hasAnyPermission`:
//! dotted paths, where a granted permission covers itself and every
//! permission nested under it, and no root permission. A deployment with a
//! vocabulary of its own compiles its matcher into its core
//! ([`crate::Core::with_matcher`]), or, where the matcher is the host's
//! and cannot be compiled in (a generated Go or TypeScript server's
//! `identity.WithMatcher` or `permissionMatcher`), the host asks it about
//! each permission its API names and hands the core the ones it granted
//! as the caller's exact permissions ([`crate::Caller::holds`]): the core
//! then compares names and asks its own matcher nothing.

/// Decides whether held permissions satisfy required ones.
pub trait PermissionMatcher: Send + Sync {
    /// Whether `held` satisfies `required`; an empty `required` is
    /// satisfied.
    fn matches(&self, held: &[String], required: &[String]) -> bool;
}

/// The default matcher: dotted paths ([`has_any_permission`]).
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct DottedPermissions;

impl PermissionMatcher for DottedPermissions {
    fn matches(&self, held: &[String], required: &[String]) -> bool {
        has_any_permission(held, required)
    }
}

/// Whether a granted permission covers a required one: equal, or the
/// required one nested under it (`orders` covers `orders.ship`, not
/// `ordersx`).
pub fn covers(granted: &str, required: &str) -> bool {
    granted == required
        || required
            .strip_prefix(granted)
            .is_some_and(|rest| rest.starts_with('.'))
}

/// True when `required` is empty or any held permission covers any
/// required one: the HTTP runtime's `hasAnyPermission`.
pub fn has_any_permission(held: &[String], required: &[String]) -> bool {
    required.is_empty()
        || required
            .iter()
            .any(|need| held.iter().any(|have| covers(have, need)))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn held(permissions: &[&str]) -> Vec<String> {
        permissions.iter().map(|p| (*p).to_owned()).collect()
    }

    #[test]
    fn a_permission_covers_itself_and_what_nests_under_it() {
        assert!(covers("orders", "orders"));
        assert!(covers("orders", "orders.ship"));
        assert!(!covers("orders", "ordersx.ship"));
        assert!(!covers("orders.ship", "orders"));
        assert!(!covers("root", "orders.ship"));
    }

    #[test]
    fn any_held_permission_may_satisfy_any_required_one() {
        let need = held(&["orders.ship"]);
        assert!(has_any_permission(&held(&["orders"]), &need));
        assert!(has_any_permission(&held(&["x", "orders.ship"]), &need));
        assert!(!has_any_permission(&held(&[]), &need));
        assert!(has_any_permission(&held(&[]), &[]));
        assert!(DottedPermissions.matches(&held(&["orders.ship"]), &need));
    }

    // A matcher that grants everything, as a deployment's own might.
    struct Everything;

    impl PermissionMatcher for Everything {
        fn matches(&self, _held: &[String], _required: &[String]) -> bool {
            true
        }
    }

    #[test]
    fn a_caller_whose_permissions_are_exact_holds_them_by_name_alone() {
        use crate::Caller;

        // The core's matcher decides for a caller as hosts gave it before.
        let dotted = Caller::new("alice", ["orders"]);
        assert!(dotted.holds(&DottedPermissions, "orders.ship"));
        assert!(Caller::new("alice", ["root"]).holds(&Everything, "orders.ship"));

        // The host's matcher already decided: the names it granted, and no
        // permission nested under one, whatever the core's matcher says.
        let exact = Caller::new("alice", ["orders", "payments.refund"]).with_exact_permissions();
        assert!(exact.holds(&DottedPermissions, "orders"));
        assert!(exact.holds(&DottedPermissions, "payments.refund"));
        assert!(!exact.holds(&DottedPermissions, "orders.ship"));
        assert!(!exact.holds(&Everything, "orders.ship"));
        assert!(!exact.holds(&DottedPermissions, "payments"));
        assert!(!Caller::new("alice", [""; 0])
            .with_exact_permissions()
            .holds(&Everything, "orders"));

        // A service standing in for an end user holds none, exact or not.
        let mut service = Caller::standing_in("billing");
        service.permissions = held(&["orders"]);
        assert!(!service.holds(&Everything, "orders"));
        service.exact_permissions = true;
        assert!(!service.holds(&DottedPermissions, "orders"));

        // The member crosses the contract as exactPermissions, and is left
        // out when false, as every host wrote a caller before.
        let json = serde_json::to_value(&exact).unwrap();
        assert_eq!(json["exactPermissions"], serde_json::json!(true));
        assert!(serde_json::to_value(&dotted)
            .unwrap()
            .get("exactPermissions")
            .is_none());
        let read: Caller =
            serde_json::from_value(serde_json::json!({"subject": "a", "permissions": ["x"]}))
                .unwrap();
        assert!(!read.exact_permissions);
    }
}
