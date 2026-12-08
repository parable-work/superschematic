use super::*;
use std::sync::atomic::AtomicI64;

/// A clock a test moves by hand, in milliseconds from the epoch.
#[derive(Clone, Default)]
struct TestClock(Arc<AtomicI64>);

impl TestClock {
    fn at(ms: i64) -> Self {
        Self(Arc::new(AtomicI64::new(ms)))
    }

    fn advance(&self, by: Duration) {
        self.0
            .fetch_add(i64::try_from(by.as_millis()).unwrap(), Ordering::SeqCst);
    }

    fn store(&self, name: &str) -> InProcessMemoryStore {
        let clock = self.clone();
        InProcessMemoryStore::with_clock(name, move || {
            SystemTime::UNIX_EPOCH
                + Duration::from_millis(u64::try_from(clock.0.load(Ordering::SeqCst)).unwrap())
        })
    }
}

#[tokio::test]
async fn a_counter_counts_until_its_ttl_from_the_first_increment() {
    let clock = TestClock::at(1_000_000);
    let store = clock.store("shop-cache");
    let key = Key::new("views", "views:a", Duration::from_secs(10));
    assert_eq!(key.count(&store).await, Ok(0));
    assert_eq!(key.increment(&store).await, Ok(1));
    clock.advance(Duration::from_secs(6));
    assert_eq!(key.increment(&store).await, Ok(2));
    assert_eq!(key.count(&store).await, Ok(2));
    // A later increment keeps the first one's expiry.
    clock.advance(Duration::from_secs(4));
    assert_eq!(key.count(&store).await, Ok(0));
    assert_eq!(key.increment(&store).await, Ok(1));
}

#[tokio::test]
async fn one_claim_wins_until_it_expires_or_is_given_back() {
    let clock = TestClock::at(0);
    let store = clock.store("shop-cache");
    let key = Key::new("receipt-sent", "receipt-sent:o1", Duration::from_secs(600));
    assert_eq!(key.claim(&store).await, Ok(true));
    assert_eq!(key.claim(&store).await, Ok(false));
    key.delete(&store).await.unwrap();
    assert_eq!(key.claim(&store).await, Ok(true));
    clock.advance(Duration::from_secs(599));
    assert_eq!(key.claim(&store).await, Ok(false));
    clock.advance(Duration::from_secs(1));
    assert_eq!(key.claim(&store).await, Ok(true));
}

#[tokio::test]
async fn a_ttl_out_of_range_is_refused() {
    let store = InProcessMemoryStore::new("s");
    let r = Ref::new("k", "k");
    assert!(matches!(
        store.increment(&r, Duration::ZERO).await,
        Err(MemoryStoreError::Ttl(_))
    ));
    assert!(matches!(
        store.claim(&r, MAX_TTL + Duration::from_millis(1)).await,
        Err(MemoryStoreError::Ttl(_))
    ));
    assert!(key_ttl("views", Duration::from_secs(10), Duration::from_secs(5)).is_err());
    assert_eq!(
        key_ttl("views", Duration::from_micros(1500), Duration::from_secs(5)),
        Ok(Duration::from_millis(1))
    );
}

#[tokio::test]
async fn names_carry_the_prefix_so_two_stores_do_not_meet() {
    let clock = TestClock::at(0);
    let a = clock.store("a");
    let key = Key::new("k", "k", Duration::from_secs(1));
    key.increment(&a).await.unwrap();
    assert_eq!(a.full_name(key.reference()), "a:k");
}

#[tokio::test]
async fn a_channel_delivers_to_each_subscription_until_it_stops() {
    let store = InProcessMemoryStore::new("shop-cache");
    let channel: Channel<Vec<i64>> = Channel::new("samples", "samples:p");
    let got = Arc::new(Mutex::new(Vec::new()));
    let seen = Arc::clone(&got);
    let first = channel
        .subscribe(&store, move |m| seen.lock().unwrap().push(m))
        .await
        .unwrap();
    let count = Arc::new(AtomicI64::new(0));
    let counted = Arc::clone(&count);
    let second = channel
        .subscribe(&store, move |_| {
            counted.fetch_add(1, Ordering::SeqCst);
        })
        .await
        .unwrap();
    channel.publish(&store, &vec![1, 2]).await.unwrap();
    // A message that does not decode is dropped.
    store
        .publish(channel.reference(), b"not json")
        .await
        .unwrap();
    first.unsubscribe();
    channel.publish(&store, &vec![3]).await.unwrap();
    assert_eq!(*got.lock().unwrap(), vec![vec![1, 2]]);
    assert_eq!(count.load(Ordering::SeqCst), 2);
    drop(second);
    assert!(store.state().channels.is_empty());
}

#[tokio::test]
async fn a_signal_is_any_message_and_encodes_as_an_empty_object() {
    let store = InProcessMemoryStore::new("s");
    let channel = Channel::signal("stock-changed", "stock-changed:p");
    let count = Arc::new(AtomicI64::new(0));
    let counted = Arc::clone(&count);
    let _sub = channel
        .subscribe(&store, move |Signal| {
            counted.fetch_add(1, Ordering::SeqCst);
        })
        .await
        .unwrap();
    channel.publish(&store, &Signal).await.unwrap();
    store.publish(channel.reference(), b"\x00").await.unwrap();
    assert_eq!(count.load(Ordering::SeqCst), 2);
    assert_eq!(serde_json::to_string(&Signal).unwrap(), "{}");
    assert_eq!(
        serde_json::from_str::<Signal>(r#"{"a":[1]}"#).unwrap(),
        Signal
    );
}

#[tokio::test]
async fn a_message_over_64_kib_is_refused() {
    let store = InProcessMemoryStore::new("s");
    let channel: Channel<String> = Channel::new("big", "big");
    let message = "x".repeat(MAX_MESSAGE_BYTES);
    assert!(matches!(
        channel.publish(&store, &message).await,
        Err(MemoryStoreError::TooLarge(n)) if n == MAX_MESSAGE_BYTES + 2
    ));
}

#[tokio::test]
async fn a_closed_or_disabled_store_is_unavailable() {
    let store = InProcessMemoryStore::new("s");
    store.close().await;
    assert!(!store.available());
    let key = Key::new("k", "k", Duration::from_secs(1));
    assert_eq!(
        key.increment(&store).await,
        Err(MemoryStoreError::Unavailable)
    );
    let disabled = DisabledMemoryStore::new("s");
    assert!(!disabled.available());
    assert_eq!(disabled.name(), "s");
    assert_eq!(
        key.claim(&disabled).await,
        Err(MemoryStoreError::Unavailable)
    );
    assert_eq!(
        Channel::signal("c", "c").publish(&disabled, &Signal).await,
        Err(MemoryStoreError::Unavailable)
    );
    assert!(Channel::signal("c", "c")
        .subscribe(&disabled, |_| {})
        .await
        .is_err());
    let viewers = MemberSet::new("page-viewers", "page-viewers:p1", Duration::from_secs(1), 8);
    for off in [&store as &dyn MemoryStore, &disabled] {
        assert_eq!(
            viewers.add(off, "ada").await,
            Err(MemoryStoreError::Unavailable)
        );
        assert_eq!(
            viewers.remove(off, "ada").await,
            Err(MemoryStoreError::Unavailable)
        );
        assert_eq!(
            viewers.members(off).await,
            Err(MemoryStoreError::Unavailable)
        );
        assert_eq!(
            viewers.delete(off).await,
            Err(MemoryStoreError::Unavailable)
        );
    }
}

fn names(members: &[&str]) -> Result<Vec<String>, MemoryStoreError> {
    Ok(members.iter().map(ToString::to_string).collect())
}

#[tokio::test]
async fn a_set_member_lives_its_ttl_from_the_add_that_wrote_it() {
    let clock = TestClock::at(1_000_000);
    let store = clock.store("shop-cache");
    let viewers = MemberSet::new(
        "page-viewers",
        "page-viewers:p1",
        Duration::from_secs(30),
        8,
    );
    assert_eq!(viewers.ttl(), Duration::from_secs(30));
    assert_eq!(viewers.max_members(), 8);
    assert_eq!(viewers.declaration(), "page-viewers");
    assert_eq!(viewers.name(), "page-viewers:p1");
    assert_eq!(viewers.members(&store).await, names(&[]));
    viewers.add(&store, "ada").await.unwrap();
    clock.advance(Duration::from_secs(10));
    viewers.add(&store, "bob").await.unwrap();
    clock.advance(Duration::from_secs(10));
    // ada, renewed at 20 s, now expires at 50 s; bob at 40 s.
    viewers.add(&store, "ada").await.unwrap();
    clock.advance(Duration::from_millis(19_999));
    assert_eq!(viewers.members(&store).await, names(&["ada", "bob"]));
    clock.advance(Duration::from_millis(1));
    assert_eq!(viewers.members(&store).await, names(&["ada"]));
    clock.advance(Duration::from_secs(10));
    assert_eq!(viewers.members(&store).await, names(&[]));
    assert!(
        store.state().sets.is_empty(),
        "the store holds a set with no live member"
    );
}

#[tokio::test]
async fn a_full_set_drops_the_member_that_expires_soonest() {
    let clock = TestClock::at(0);
    let store = clock.store("shop-cache");
    let viewers = MemberSet::new(
        "page-viewers",
        "page-viewers:p1",
        Duration::from_secs(30),
        3,
    );
    for member in ["a", "b", "c", "a", "d"] {
        viewers.add(&store, member).await.unwrap();
        clock.advance(Duration::from_secs(1));
    }
    assert_eq!(viewers.members(&store).await, names(&["a", "c", "d"]));
    for i in 0..20 {
        viewers.add(&store, &format!("m{i:02}")).await.unwrap();
        clock.advance(Duration::from_millis(10));
        let held = store.state().sets["shop-cache:page-viewers:p1"].len();
        assert!(held <= 3, "the set holds {held} members");
    }
    assert_eq!(viewers.members(&store).await, names(&["m17", "m18", "m19"]));
    // A tie goes to the higher member: the lowest in byte order is dropped.
    let tied = MemberSet::new(
        "page-viewers",
        "page-viewers:tied",
        Duration::from_secs(30),
        2,
    );
    for member in ["b", "\u{1F600}", "\u{FF5E}", "a"] {
        tied.add(&store, member).await.unwrap();
    }
    assert_eq!(
        tied.members(&store).await,
        names(&["\u{FF5E}", "\u{1F600}"])
    );
}

#[tokio::test]
async fn a_set_loses_one_member_to_remove_and_all_to_delete() {
    let clock = TestClock::at(0);
    let store = clock.store("shop-cache");
    let viewers = MemberSet::new(
        "page-viewers",
        "page-viewers:p1",
        Duration::from_secs(30),
        8,
    );
    let other = MemberSet::new(
        "page-viewers",
        "page-viewers:p2",
        Duration::from_secs(30),
        8,
    );
    for member in ["ada", "bob"] {
        viewers.add(&store, member).await.unwrap();
    }
    other.add(&store, "zed").await.unwrap();
    viewers.remove(&store, "ada").await.unwrap();
    assert_eq!(viewers.remove(&store, "nobody").await, Ok(()));
    assert_eq!(viewers.members(&store).await, names(&["bob"]));
    // Another prefix on the same state, as a member of a parameterized
    // environment or a tenant has, is another set.
    let preview = store
        .with_name_prefix("shop-cache@pr-12".to_string())
        .unwrap();
    assert_eq!(viewers.members(&*preview).await, names(&[]));
    viewers.add(&*preview, "cy").await.unwrap();
    viewers.delete(&store).await.unwrap();
    assert_eq!(viewers.members(&store).await, names(&[]));
    assert_eq!(other.members(&store).await, names(&["zed"]));
    assert_eq!(viewers.members(&*preview).await, names(&["cy"]));
}

#[tokio::test]
async fn a_set_refuses_a_member_a_ttl_and_a_bound_out_of_range() {
    let store = InProcessMemoryStore::new("shop-cache");
    let viewers = MemberSet::new(
        "page-viewers",
        "page-viewers:p1",
        Duration::from_secs(30),
        8,
    );
    let long = "m".repeat(129);
    for member in [
        "", "a:b", "a*b", "a?b", "a[b", "a]b", "a@b", "a\\b", "a\nb", "a\x7fb", &long,
    ] {
        for result in [
            viewers.add(&store, member).await,
            viewers.remove(&store, member).await,
            store
                .add(viewers.reference(), member, Duration::from_secs(1), 8)
                .await,
            store.remove(viewers.reference(), member).await,
        ] {
            assert!(
                matches!(result, Err(MemoryStoreError::Name(_))),
                "{member:?}: {result:?}"
            );
        }
    }
    // The refusal names the declaration and never the member.
    let err = viewers.add(&store, "ada:secret").await.unwrap_err();
    assert!(
        matches!(&err, MemoryStoreError::Name(m) if m.contains("set page-viewers member") && !m.contains("secret")),
        "{err}"
    );
    assert_eq!(viewers.members(&store).await, names(&[]));
    assert_eq!(viewers.add(&store, &"m".repeat(128)).await, Ok(()));
    for max_members in [0, MAX_SET_MEMBERS + 1] {
        assert!(matches!(
            store
                .add(
                    viewers.reference(),
                    "ada",
                    Duration::from_secs(1),
                    max_members
                )
                .await,
            Err(MemoryStoreError::Members(_))
        ));
        assert!(matches!(
            store.members(viewers.reference(), max_members).await,
            Err(MemoryStoreError::Members(_))
        ));
    }
    assert_eq!(
        store
            .add(
                viewers.reference(),
                "ada",
                Duration::from_secs(1),
                MAX_SET_MEMBERS
            )
            .await,
        Ok(())
    );
    for ttl in [Duration::ZERO, MAX_TTL + Duration::from_millis(1)] {
        assert!(matches!(
            store.add(viewers.reference(), "ada", ttl, 8).await,
            Err(MemoryStoreError::Ttl(_))
        ));
    }
    // A member that is no segment is refused before a store that is off is asked.
    assert!(matches!(
        viewers.add(&DisabledMemoryStore::new("s"), "a:b").await,
        Err(MemoryStoreError::Name(_))
    ));
}

#[tokio::test]
async fn a_set_is_refused_while_the_store_is_down_and_kept_through_it() {
    let store = InProcessMemoryStore::new("shop-cache");
    let viewers = MemberSet::new(
        "page-viewers",
        "page-viewers:p1",
        Duration::from_secs(30),
        8,
    );
    viewers.add(&store, "ada").await.unwrap();
    store.set_available(false);
    assert_eq!(
        viewers.add(&store, "bob").await,
        Err(MemoryStoreError::Unavailable)
    );
    assert_eq!(
        viewers.remove(&store, "ada").await,
        Err(MemoryStoreError::Unavailable)
    );
    assert_eq!(
        viewers.members(&store).await,
        Err(MemoryStoreError::Unavailable)
    );
    store.set_available(true);
    assert_eq!(viewers.members(&store).await, names(&["ada"]));
}

#[test]
fn a_part_is_its_wire_string() {
    assert_eq!(part("a b").unwrap(), "a b");
    assert_eq!(part(&-42i64).unwrap(), "-42");
    assert_eq!(part(&true).unwrap(), "true");
    assert!(part(&1.5f64).is_err());
    assert!(part(&vec![1]).is_err());
}

#[test]
fn a_name_refuses_a_segment_without_naming_its_value() {
    let err = name("views", &["ok", "a:secret"]).unwrap_err();
    assert!(
        matches!(&err, MemoryStoreError::Name(m) if m.contains("part 1") && !m.contains("secret"))
    );
    assert!(prefix("shop-cache", Some("pr-7")).unwrap() == "shop-cache@pr-7");
    assert!(prefix("shop-cache", Some("a@b")).is_err());
}

#[cfg(feature = "otel")]
mod metrics_tests {
    use super::*;
    use opentelemetry::KeyValue;
    use opentelemetry_sdk::error::OTelSdkResult;
    use opentelemetry_sdk::metrics::data::{AggregatedMetrics, MetricData, ResourceMetrics};
    use opentelemetry_sdk::metrics::exporter::PushMetricExporter;
    use opentelemetry_sdk::metrics::{PeriodicReader, SdkMeterProvider, Temporality};

    #[derive(Clone, Debug)]
    struct CapturedMetric {
        name: String,
        unit: String,
        is_gauge: bool,
        points: Vec<(u64, Vec<(String, String)>)>,
    }

    #[derive(Clone, Default)]
    struct CaptureExporter(Arc<Mutex<Vec<CapturedMetric>>>);

    fn attrs_of<'a>(attrs: impl Iterator<Item = &'a KeyValue>) -> Vec<(String, String)> {
        attrs
            .map(|kv| (kv.key.as_str().to_string(), kv.value.as_str().into_owned()))
            .collect()
    }

    impl PushMetricExporter for CaptureExporter {
        async fn export(&self, metrics: &ResourceMetrics) -> OTelSdkResult {
            let mut out = Vec::new();
            for sm in metrics.scope_metrics() {
                for metric in sm.metrics() {
                    let (is_gauge, points) = match metric.data() {
                        AggregatedMetrics::U64(MetricData::Sum(sum)) => (
                            false,
                            sum.data_points()
                                .map(|p| (p.value(), attrs_of(p.attributes())))
                                .collect(),
                        ),
                        AggregatedMetrics::U64(MetricData::Gauge(gauge)) => (
                            true,
                            gauge
                                .data_points()
                                .map(|p| (p.value(), attrs_of(p.attributes())))
                                .collect(),
                        ),
                        _ => continue,
                    };
                    out.push(CapturedMetric {
                        name: metric.name().to_string(),
                        unit: metric.unit().to_string(),
                        is_gauge,
                        points,
                    });
                }
            }
            *self.0.lock().unwrap() = out;
            Ok(())
        }

        fn force_flush(&self) -> OTelSdkResult {
            Ok(())
        }

        fn shutdown_with_timeout(&self, _timeout: Duration) -> OTelSdkResult {
            Ok(())
        }

        fn temporality(&self) -> Temporality {
            Temporality::Cumulative
        }
    }

    struct MetricHarness {
        provider: SdkMeterProvider,
        exporter: CaptureExporter,
    }

    impl MetricHarness {
        fn new() -> Self {
            let exporter = CaptureExporter::default();
            let reader = PeriodicReader::builder(exporter.clone())
                .with_interval(Duration::from_secs(3600))
                .build();
            let provider = SdkMeterProvider::builder().with_reader(reader).build();
            Self { provider, exporter }
        }

        fn collect(&self) -> Vec<CapturedMetric> {
            self.exporter.0.lock().unwrap().clear();
            self.provider.force_flush().unwrap();
            self.exporter.0.lock().unwrap().clone()
        }

        fn unit(&self, name: &str) -> Option<String> {
            self.collect()
                .into_iter()
                .find(|m| m.name == name)
                .map(|m| m.unit)
        }

        fn counter_sum(
            &self,
            name: &str,
            store: &str,
            declaration: &str,
            op: Option<&str>,
            outcome: Option<&str>,
        ) -> u64 {
            self.collect()
                .into_iter()
                .filter(|m| !m.is_gauge && m.name == name)
                .flat_map(|m| m.points)
                .filter(|(_, attrs)| {
                    has_attr(attrs, ATTR_STORE, store)
                        && has_attr(attrs, ATTR_DECLARATION, declaration)
                        && op.is_none_or(|want| has_attr(attrs, ATTR_OP, want))
                        && outcome.is_none_or(|want| has_attr(attrs, ATTR_OUTCOME, want))
                })
                .map(|(value, _)| value)
                .sum()
        }

        fn connection_up(&self, store: &str) -> Option<u64> {
            self.collect()
                .into_iter()
                .filter(|m| m.is_gauge && m.name == METRIC_CONNECTION_UP)
                .flat_map(|m| m.points)
                .find(|(_, attrs)| has_attr(attrs, ATTR_STORE, store))
                .map(|(value, _)| value)
        }

        fn assert_no_part(&self, part: &str) {
            for metric in self.collect() {
                for (_, attrs) in metric.points {
                    for (key, value) in attrs {
                        assert!(
                            !value.contains(part),
                            "metric {} attribute {key} holds part {part:?}: {value:?}",
                            metric.name
                        );
                    }
                }
            }
        }
    }

    impl Drop for MetricHarness {
        fn drop(&mut self) {
            let _ = self.provider.shutdown();
        }
    }

    fn has_attr(attrs: &[(String, String)], key: &str, value: &str) -> bool {
        attrs.iter().any(|(k, v)| k == key && v == value)
    }

    #[tokio::test]
    async fn metrics_channels_publish_receive_decode_failure_and_too_large() {
        let harness = MetricHarness::new();
        let store = InProcessMemoryStore::new("shop-cache").with_meter_provider(&harness.provider);

        let samples: Channel<Vec<i64>> = Channel::new("stock-samples", "stock-samples:p1");
        let got = Arc::new(Mutex::new(Vec::new()));
        let seen_a = Arc::clone(&got);
        let first = samples
            .subscribe(&store, move |m| seen_a.lock().unwrap().push(("a", m)))
            .await
            .unwrap();
        let seen_b = Arc::clone(&got);
        let second = samples
            .subscribe(&store, move |m| seen_b.lock().unwrap().push(("b", m)))
            .await
            .unwrap();

        samples.publish(&store, &vec![4]).await.unwrap();
        // Undecodable message dropped by both typed handlers.
        store
            .publish(samples.reference(), b"\"not a list\"")
            .await
            .unwrap();
        first.unsubscribe();
        samples.publish(&store, &vec![6]).await.unwrap();
        second.unsubscribe();
        // No subscribers: counts publish ok, not receive.
        samples.publish(&store, &vec![7]).await.unwrap();

        assert_eq!(
            *got.lock().unwrap(),
            vec![("a", vec![4]), ("b", vec![4]), ("b", vec![6])]
        );

        // Signal channel with two local handlers (typed + raw): 2 messages => 2 receives.
        let changed = Channel::signal("stock-changed", "stock-changed:p1");
        let woke = Arc::new(AtomicI64::new(0));
        let w1 = Arc::clone(&woke);
        let _sub = changed
            .subscribe(&store, move |Signal| {
                w1.fetch_add(1, Ordering::SeqCst);
            })
            .await
            .unwrap();
        let w2 = Arc::clone(&woke);
        let raw_sub = store
            .subscribe(
                changed.reference(),
                Arc::new(move |_| {
                    w2.fetch_add(1, Ordering::SeqCst);
                }),
            )
            .await
            .unwrap();
        changed.publish(&store, &Signal).await.unwrap();
        raw_sub.unsubscribe();
        store
            .publish(changed.reference(), br#"{"any":"thing"}"#)
            .await
            .unwrap();
        assert_eq!(woke.load(Ordering::SeqCst), 3);

        // Oversized messages via Channel::publish and raw publish both count too_large.
        let big_channel: Channel<String> = Channel::new("stock-samples", "stock-samples:p1");
        assert!(matches!(
            big_channel
                .publish(&store, &"x".repeat(MAX_MESSAGE_BYTES))
                .await,
            Err(MemoryStoreError::TooLarge(_))
        ));
        assert!(matches!(
            store
                .publish(samples.reference(), &vec![b'a'; MAX_MESSAGE_BYTES + 1])
                .await,
            Err(MemoryStoreError::TooLarge(_))
        ));

        assert_eq!(harness.unit(METRIC_CONNECTION_UP).as_deref(), Some("1"));
        assert_eq!(harness.unit(METRIC_PUBLISH).as_deref(), Some("{message}"));
        assert_eq!(harness.unit(METRIC_RECEIVE).as_deref(), Some("{message}"));
        assert_eq!(
            harness.unit(METRIC_DECODE_FAILURE).as_deref(),
            Some("{message}")
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_PUBLISH,
                "shop-cache",
                "stock-samples",
                None,
                Some(OUTCOME_OK)
            ),
            4
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_PUBLISH,
                "shop-cache",
                "stock-samples",
                None,
                Some(OUTCOME_TOO_LARGE)
            ),
            2
        );
        assert_eq!(
            harness.counter_sum(METRIC_RECEIVE, "shop-cache", "stock-samples", None, None),
            3
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_DECODE_FAILURE,
                "shop-cache",
                "stock-samples",
                None,
                None
            ),
            2
        );
        assert_eq!(
            harness.counter_sum(METRIC_RECEIVE, "shop-cache", "stock-changed", None, None),
            2
        );
        harness.assert_no_part("p1");
        store.close().await;
    }

    #[tokio::test]
    async fn metrics_sets_record_each_op_by_declaration_alone() {
        let harness = MetricHarness::new();
        let store = InProcessMemoryStore::new("shop-cache").with_meter_provider(&harness.provider);
        let viewers = MemberSet::new(
            "page-viewers",
            "page-viewers:product-7f3a",
            Duration::from_secs(60),
            8,
        );
        viewers.add(&store, "ada-91c2").await.unwrap();
        viewers.add(&store, "bob-5d0e").await.unwrap();
        viewers.remove(&store, "bob-5d0e").await.unwrap();
        assert_eq!(viewers.members(&store).await.unwrap(), ["ada-91c2"]);
        // A refused member records nothing.
        assert!(viewers.add(&store, "cy:5d").await.is_err());
        for (op, want) in [(OP_ADD, 2), (OP_REMOVE, 1), (OP_MEMBERS, 1)] {
            assert_eq!(
                harness.counter_sum(
                    METRIC_KEY,
                    "shop-cache",
                    "page-viewers",
                    Some(op),
                    Some(OUTCOME_OK)
                ),
                want,
                "{op}"
            );
        }
        store.set_available(false);
        assert!(viewers.add(&store, "ada-91c2").await.is_err());
        assert!(viewers.remove(&store, "ada-91c2").await.is_err());
        assert!(viewers.members(&store).await.is_err());
        for op in [OP_ADD, OP_REMOVE, OP_MEMBERS] {
            assert_eq!(
                harness.counter_sum(
                    METRIC_KEY,
                    "shop-cache",
                    "page-viewers",
                    Some(op),
                    Some(OUTCOME_UNAVAILABLE)
                ),
                1,
                "{op}"
            );
        }
        for value in ["product-7f3a", "ada-91c2", "bob-5d0e", "cy:5d"] {
            harness.assert_no_part(value);
        }
        store.close().await;
    }

    #[tokio::test]
    async fn metrics_keys_unavailable_and_disabled_records_nothing() {
        let harness = MetricHarness::new();
        let store = InProcessMemoryStore::new("shop-cache").with_meter_provider(&harness.provider);

        let views = Key::new("views", "views:p1", Duration::from_secs(60));
        let receipt = Key::new("receipt-sent", "receipt-sent:o1", Duration::from_secs(60));
        assert_eq!(views.increment(&store).await, Ok(1));
        assert_eq!(views.count(&store).await, Ok(1));
        assert_eq!(receipt.claim(&store).await, Ok(true));
        assert_eq!(receipt.claim(&store).await, Ok(false));
        receipt.delete(&store).await.unwrap();

        // Invalid TTL records nothing.
        assert!(matches!(
            store.increment(views.reference(), Duration::ZERO).await,
            Err(MemoryStoreError::Ttl(_))
        ));

        assert_eq!(harness.unit(METRIC_KEY).as_deref(), Some("{operation}"));
        assert_eq!(
            harness.counter_sum(
                METRIC_KEY,
                "shop-cache",
                "views",
                Some(OP_INCREMENT),
                Some(OUTCOME_OK)
            ),
            1
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_KEY,
                "shop-cache",
                "views",
                Some(OP_COUNT),
                Some(OUTCOME_OK)
            ),
            1
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_KEY,
                "shop-cache",
                "receipt-sent",
                Some(OP_CLAIM),
                Some(OUTCOME_OK)
            ),
            2
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_KEY,
                "shop-cache",
                "receipt-sent",
                Some(OP_DELETE),
                Some(OUTCOME_OK)
            ),
            1
        );

        // Down store records unavailable for key ops and Channel::publish,
        // while holding subscriptions until it comes back up.
        store.set_available(false);
        let ch = Channel::signal("stock-changed", "stock-changed:p1");
        let heard = Arc::new(AtomicI64::new(0));
        let counted = Arc::clone(&heard);
        let _held = ch
            .subscribe(&store, move |Signal| {
                counted.fetch_add(1, Ordering::SeqCst);
            })
            .await
            .unwrap();
        assert_eq!(
            views.increment(&store).await,
            Err(MemoryStoreError::Unavailable)
        );
        assert_eq!(
            views.count(&store).await,
            Err(MemoryStoreError::Unavailable)
        );
        assert_eq!(
            views.claim(&store).await,
            Err(MemoryStoreError::Unavailable)
        );
        assert_eq!(
            views.delete(&store).await,
            Err(MemoryStoreError::Unavailable)
        );
        assert_eq!(
            ch.publish(&store, &Signal).await,
            Err(MemoryStoreError::Unavailable)
        );

        assert_eq!(
            harness.counter_sum(
                METRIC_KEY,
                "shop-cache",
                "views",
                None,
                Some(OUTCOME_UNAVAILABLE)
            ),
            4
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_PUBLISH,
                "shop-cache",
                "stock-changed",
                None,
                Some(OUTCOME_UNAVAILABLE)
            ),
            1
        );

        store.set_available(true);
        ch.publish(&store, &Signal).await.unwrap();
        assert_eq!(heard.load(Ordering::SeqCst), 1);

        // DisabledMemoryStore records nothing.
        let disabled = DisabledMemoryStore::new("disabled-store");
        assert_eq!(
            views.increment(&disabled).await,
            Err(MemoryStoreError::Unavailable)
        );
        assert_eq!(
            views.count(&disabled).await,
            Err(MemoryStoreError::Unavailable)
        );
        assert_eq!(
            views.claim(&disabled).await,
            Err(MemoryStoreError::Unavailable)
        );
        assert_eq!(
            views.delete(&disabled).await,
            Err(MemoryStoreError::Unavailable)
        );
        assert_eq!(
            ch.publish(&disabled, &Signal).await,
            Err(MemoryStoreError::Unavailable)
        );
        disabled.record_decode_failure("stock-samples");
        assert!(disabled.decode_failure_recorder().is_none());
        assert_eq!(
            harness.counter_sum(METRIC_KEY, "disabled-store", "views", None, None),
            0
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_PUBLISH,
                "disabled-store",
                "stock-changed",
                None,
                None
            ),
            0
        );
        assert_eq!(harness.connection_up("disabled-store"), None);

        harness.assert_no_part("p1");
        harness.assert_no_part("o1");
        store.close().await;
    }

    #[tokio::test]
    async fn metrics_connection_gauge_tracks_availability_and_stops_on_close() {
        let harness = MetricHarness::new();
        let store =
            InProcessMemoryStore::new("shop-cache@pr-12").with_meter_provider(&harness.provider);

        assert_eq!(harness.connection_up("shop-cache@pr-12"), Some(1));
        store.set_available(false);
        assert_eq!(harness.connection_up("shop-cache@pr-12"), Some(0));
        store.set_available(true);
        assert_eq!(harness.connection_up("shop-cache@pr-12"), Some(1));
        store.close().await;
        assert_eq!(harness.connection_up("shop-cache@pr-12"), None);
    }
}
