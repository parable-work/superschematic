//! Pure, zero-I/O information-flow control (IFC) confidentiality lattice and
//! egress checker for `@agents` runs (#924).
//!
//! The HTTP runtime re-exports these same types and operations.

#[doc(inline)]
pub use superschematic_schema_runtime::ifc::*;

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::{BTreeMap, BTreeSet};

    /// Deterministic SplitMix64 PRNG for zero-dependency property tests.
    struct Rng(u64);

    impl Rng {
        fn next_u64(&mut self) -> u64 {
            self.0 = self.0.wrapping_add(0x9e37_79b9_7f4a_7c15);
            let mut z = self.0;
            z = (z ^ (z >> 30)).wrapping_mul(0xbf58_476d_1ce4_e5b9);
            z = (z ^ (z >> 27)).wrapping_mul(0x94d0_49bb_1331_11eb);
            z ^ (z >> 31)
        }

        fn next_usize(&mut self, bound: usize) -> usize {
            (self.next_u64() as usize) % bound
        }

        fn gen_reader_set(&mut self, universe: &[&str]) -> ReaderSet<String> {
            if self.next_usize(5) == 0 {
                return ReaderSet::Everyone;
            }
            let mask = self.next_u64();
            let mut set = BTreeSet::new();
            for (idx, p) in universe.iter().enumerate() {
                if (mask >> idx) & 1 == 1 {
                    set.insert((*p).to_owned());
                }
            }
            ReaderSet::Only(set)
        }

        fn gen_label(
            &mut self,
            tenant: &str,
            principals: &[&str],
        ) -> ConfidentialityLabel<String, String> {
            let readers = self.gen_reader_set(principals);
            let mut clearances = BTreeMap::new();
            for policy in ["personnel", "finance", "legal"] {
                let idx = self.next_usize(4);
                if idx > 0 {
                    clearances.insert(policy.to_owned(), idx);
                }
            }
            ConfidentialityLabel::new(tenant.to_owned(), readers, clearances)
        }
    }

    fn all_reader_sets_over(principals: &[&str]) -> Vec<ReaderSet<String>> {
        let mut out = vec![ReaderSet::Everyone];
        let count = 1usize << principals.len();
        for mask in 0..count {
            let mut set = BTreeSet::new();
            for (bit, p) in principals.iter().enumerate() {
                if (mask >> bit) & 1 == 1 {
                    set.insert((*p).to_owned());
                }
            }
            out.push(ReaderSet::Only(set));
        }
        out
    }

    #[test]
    fn exhaustive_reader_set_lattice_laws() {
        let sets = all_reader_sets_over(&["alice", "bob", "carol"]);
        // 1 (Everyone) + 8 (subsets of 3 principals) = 9 elements; 9^3 = 729 triples.
        for a in &sets {
            // Idempotence
            assert_eq!(a.join(a), *a);
            assert_eq!(a.meet(a), *a);
            // Bottom / Top identities
            assert_eq!(a.join(&ReaderSet::Everyone), *a);
            assert_eq!(ReaderSet::Everyone.join(a), *a);
            assert_eq!(a.join(&ReaderSet::empty()), ReaderSet::empty());
            assert_eq!(a.meet(&ReaderSet::Everyone), ReaderSet::Everyone);
            assert_eq!(a.meet(&ReaderSet::empty()), *a);
            // Reflexivity
            assert!(a.can_flow_to(a));

            for b in &sets {
                // Commutativity
                assert_eq!(a.join(b), b.join(a));
                assert_eq!(a.meet(b), b.meet(a));
                // Absorption
                assert_eq!(a.join(&a.meet(b)), *a);
                assert_eq!(a.meet(&a.join(b)), *a);
                // Antisymmetry
                if a.can_flow_to(b) && b.can_flow_to(a) {
                    assert_eq!(a, b);
                }
                // Order consistency with join: a <= b iff join(a, b) == b
                assert_eq!(a.can_flow_to(b), a.join(b) == *b);
                // Upper bound property
                let joined = a.join(b);
                assert!(a.can_flow_to(&joined));
                assert!(b.can_flow_to(&joined));

                for c in &sets {
                    // Associativity
                    assert_eq!(a.join(b).join(c), a.join(&b.join(c)));
                    assert_eq!(a.meet(b).meet(c), a.meet(&b.meet(c)));
                    // Transitivity
                    if a.can_flow_to(b) && b.can_flow_to(c) {
                        assert!(a.can_flow_to(c));
                    }
                }
            }
        }
    }

    #[test]
    fn randomized_label_and_flow_state_property_tests() {
        let mut rng = Rng(0x5eed_0924_cafe_babe);
        let principals = ["alice", "bob", "carol", "dave", "erin", "frank"];
        for _ in 0..5_000 {
            let a = rng.gen_label("t1", &principals);
            let b = rng.gen_label("t1", &principals);
            let c = rng.gen_label("t1", &principals);

            // Commutativity, associativity, idempotence on full ConfidentialityLabel
            assert_eq!(a.join(&a).unwrap(), a);
            assert_eq!(a.join(&b).unwrap(), b.join(&a).unwrap());
            assert_eq!(
                a.join(&b).unwrap().join(&c).unwrap(),
                a.join(&b.join(&c).unwrap()).unwrap()
            );

            // Monotonicity of FlowState.observe across sequences
            let mut flow = FlowState::new(Some("t1".to_owned()));
            let initial = flow.effective_label();
            flow.observe(&a, None).unwrap();
            let after_a = flow.effective_label();
            assert!(initial.check_flow_to(&after_a, None).is_ok());
            flow.observe(&b, None).unwrap();
            let after_ab = flow.effective_label();
            assert!(after_a.check_flow_to(&after_ab, None).is_ok());
            assert!(b.check_flow_to(&after_ab, None).is_ok());

            // Observing a less-restrictive (public) label never loosens flow state
            let pub_label = ConfidentialityLabel::public("t1".to_owned());
            flow.observe(&pub_label, None).unwrap();
            assert_eq!(flow.effective_label(), after_ab);

            // Snapshot round-trip preserves exact state
            let snap = flow.to_snapshot();
            let encoded = serde_json::to_string(&snap).unwrap();
            let decoded: FlowStateSnapshot = serde_json::from_str(&encoded).unwrap();
            let restored = FlowState::from_snapshot(decoded).unwrap();
            assert_eq!(restored, flow);

            // Cross-universe rejection on join, observe, and check_egress
            let other_tenant = rng.gen_label("t2", &principals);
            assert!(matches!(
                a.join(&other_tenant),
                Err(EgressError::CrossUniverse { .. })
            ));
            let before_err = flow.clone();
            assert!(matches!(
                flow.observe(&other_tenant, None),
                Err(EgressError::CrossUniverse { .. })
            ));
            // Failed observation must not mutate state
            assert_eq!(flow, before_err);
            assert!(matches!(
                flow.check_egress(&other_tenant, None),
                Err(EgressError::CrossUniverse { .. })
            ));
        }
    }

    #[test]
    fn empty_reader_set_intersection_blocks_shared_writes_and_has_no_eligible_approvers() {
        let mut flow = FlowState::new(Some("default".to_owned()));
        flow.observe(
            &ConfidentialityLabel::restricted_to("default".to_owned(), "alice".to_owned()),
            Some(SourceRef {
                table: "Note".to_owned(),
                key: "n1".to_owned(),
                field: None,
                kind: Some("row".to_owned()),
            }),
        )
        .unwrap();
        flow.observe(
            &ConfidentialityLabel::restricted_to("default".to_owned(), "bob".to_owned()),
            Some(SourceRef {
                table: "Note".to_owned(),
                key: "n2".to_owned(),
                field: None,
                kind: Some("row".to_owned()),
            }),
        )
        .unwrap();
        assert!(flow.readers.is_empty());

        let err = flow
            .check_egress(
                &ConfidentialityLabel::restricted_to("default".to_owned(), "alice".to_owned()),
                None,
            )
            .unwrap_err();
        assert_eq!(
            err,
            EgressError::DestinationWidensReaders {
                added_readers: vec!["alice".to_owned()],
                destination_is_everyone: false,
                empty_reader_set: true,
            }
        );

        let err_pub = flow
            .check_egress(&ConfidentialityLabel::public("default".to_owned()), None)
            .unwrap_err();
        assert_eq!(
            err_pub,
            EgressError::DestinationWidensReaders {
                added_readers: vec![],
                destination_is_everyone: true,
                empty_reader_set: true,
            }
        );

        let candidates = vec![
            ApproverCandidate {
                principal: "alice".to_owned(),
                clearances: BTreeMap::new(),
            },
            ApproverCandidate {
                principal: "bob".to_owned(),
                clearances: BTreeMap::new(),
            },
        ];
        assert!(flow.eligible_approvers(&candidates).is_empty());
    }

    #[test]
    fn classification_policy_and_eligible_approver_filtering() {
        let policies = PolicyRegistry::from_policies(vec![ClassificationPolicy::new(
            "personnel",
            vec![
                "none".to_owned(),
                "internal".to_owned(),
                "confidential".to_owned(),
            ],
        )
        .unwrap()])
        .unwrap();

        let mut flow = FlowState::new(Some("acme".to_owned()));
        let secret_note = ConfidentialityLabel::restricted(
            "acme".to_owned(),
            ["alice".to_owned(), "bob".to_owned()],
        )
        .with_clearance(
            "personnel",
            policies.resolve_level("personnel", "confidential").unwrap(),
        );

        flow.observe(&secret_note, None).unwrap();

        // Narrowing readers {alice, bob} -> {alice} with same clearance succeeds
        let alice_confidential =
            ConfidentialityLabel::restricted_to("acme".to_owned(), "alice".to_owned())
                .with_clearance("personnel", 2);
        assert!(flow
            .check_egress(&alice_confidential, Some(&policies))
            .is_ok());

        // Same readers, lower clearance fails with ClassificationDowngrade
        let alice_internal =
            ConfidentialityLabel::restricted_to("acme".to_owned(), "alice".to_owned())
                .with_clearance("personnel", 1);
        assert_eq!(
            flow.check_egress(&alice_internal, Some(&policies))
                .unwrap_err(),
            EgressError::ClassificationDowngrade {
                policy: "personnel".to_owned(),
                required_index: 2,
                destination_index: 1,
                required_level: Some("confidential".to_owned()),
                destination_level: Some("internal".to_owned()),
            }
        );

        // Eligible approvers must be in {alice, bob} AND hold personnel >= 2
        let candidates = vec![
            ApproverCandidate {
                principal: "alice".to_owned(),
                clearances: BTreeMap::from([("personnel".to_owned(), 2)]),
            },
            ApproverCandidate {
                principal: "bob".to_owned(),
                clearances: BTreeMap::from([("personnel".to_owned(), 1)]),
            },
            ApproverCandidate {
                principal: "carol".to_owned(),
                clearances: BTreeMap::from([("personnel".to_owned(), 2)]),
            },
        ];
        assert_eq!(
            flow.eligible_approvers(&candidates),
            vec!["alice".to_owned()]
        );
    }
}
