//! One issuer's signing keys. A refresh replaces a whole set, except for
//! webhook providers which return (or revoke) just the requested key.

use super::{JwsAlgorithm, PublicKey};
use serde_json::{Map, Value};
use std::collections::HashMap;
use std::future::{poll_fn, Future};
use std::sync::{Arc, PoisonError, RwLock};
use std::task::{Poll, Waker};
use std::time::Duration;

#[cfg(feature = "http-client")]
const MAX_BODY: usize = crate::http_client::DEFAULT.max_body;
#[cfg(not(feature = "http-client"))]
const MAX_BODY: usize = 1024 * 1024;

/// The built-in clients bound the body while streaming it. Also enforce the
/// size limit before parsing responses from custom fetchers.
pub(crate) enum Jwks {
    Document(Vec<u8>),
    #[cfg(feature = "server")]
    One(Option<Value>),
}

/// Issuers differ in whether an algorithm is part of the key's identity,
/// how strictly they interpret metadata and how they handle duplicate kids.
#[derive(Clone, Copy)]
pub(crate) enum Policy<'a> {
    Service(&'a str),
    Oidc {
        requested: JwsAlgorithm,
        allowed: &'a [JwsAlgorithm],
    },
    #[cfg(feature = "server")]
    Webhook(JwsAlgorithm),
    Voucher,
}

struct Held {
    key: Arc<PublicKey>,
    fetched_at: Duration,
}

// OIDC can publish an RSA and an EC key under the same kid. All other
// verifiers use one namespace for all kids.
type Keys = HashMap<Option<JwsAlgorithm>, HashMap<String, Held>>;

enum Update {
    All(Keys),
    #[cfg(feature = "server")]
    One(Option<Held>),
}

impl Policy<'_> {
    fn scope(self) -> Option<JwsAlgorithm> {
        match self {
            Self::Oidc { requested, .. } => Some(requested),
            _ => None,
        }
    }

    fn usable(self, jwk: &Map<String, Value>) -> Option<(JwsAlgorithm, PublicKey)> {
        let relaxed = match self {
            Self::Service(_) | Self::Oidc { .. } => false,
            #[cfg(feature = "server")]
            Self::Webhook(_) => true,
            Self::Voucher => true,
        };
        if let Some(use_) = jwk.get("use") {
            if use_ != "sig" && !(relaxed && use_.as_str().unwrap_or_default().is_empty()) {
                return None;
            }
        }
        let key = PublicKey::from_jwk(jwk).ok()?;
        let algorithm = match key {
            PublicKey::P256(_) => JwsAlgorithm::Es256,
            PublicKey::Rsa { .. } => JwsAlgorithm::Rs256,
            PublicKey::Ed25519(_) => JwsAlgorithm::EdDsa,
        };
        match self {
            Self::Oidc { allowed, .. } => {
                let name = match algorithm {
                    JwsAlgorithm::Es256 => "ES256",
                    JwsAlgorithm::Rs256 => "RS256",
                    JwsAlgorithm::EdDsa => return None,
                };
                if !allowed.contains(&algorithm) || jwk.get("alg").is_some_and(|v| v != name) {
                    return None;
                }
            }
            #[cfg(feature = "server")]
            Self::Webhook(expected) => {
                let declared = jwk.get("alg").and_then(Value::as_str).unwrap_or_default();
                if expected != algorithm
                    || (!declared.is_empty()
                        && JwsAlgorithm::from_header(declared) != Some(algorithm))
                {
                    return None;
                }
            }
            // These verify the token algorithm against the actual key.
            Self::Service(_) | Self::Voucher => {}
        }
        Some((algorithm, key))
    }

    fn parse(self, response: Jwks, fetched_at: Duration) -> Result<Update, String> {
        let hold = |key| Held {
            key: Arc::new(key),
            fetched_at,
        };
        #[cfg(not(feature = "server"))]
        let Jwks::Document(body) = response;
        #[cfg(feature = "server")]
        let body = match response {
            Jwks::Document(body) => body,
            Jwks::One(value) => {
                let key = value
                    .as_ref()
                    .and_then(Value::as_object)
                    .and_then(|jwk| self.usable(jwk))
                    .map(|(_, key)| hold(key));
                return Ok(Update::One(key));
            }
        };
        if body.len() > MAX_BODY {
            return Err(format!("JWKS exceeds {MAX_BODY} bytes"));
        }
        let doc: Value = serde_json::from_slice(&body).map_err(|e| match self {
            Self::Service(_) => e.to_string(),
            Self::Oidc { .. } => format!("parse JWKS JSON: {e}"),
            #[cfg(feature = "server")]
            Self::Webhook(_) => format!("the key set: {e}"),
            Self::Voucher => format!("keysig: parse JWKS JSON: {e}"),
        })?;
        let entries = doc
            .get("keys")
            .and_then(Value::as_array)
            .ok_or_else(|| match self {
                Self::Service(url) => format!("{url} is not a JWKS"),
                Self::Oidc { .. } => "JWKS missing keys array".to_string(),
                #[cfg(feature = "server")]
                Self::Webhook(_) => "the key set has no keys list".to_string(),
                Self::Voucher => "keysig: JWKS missing keys array".to_string(),
            })?;
        let mut keys = Keys::new();
        for jwk in entries.iter().filter_map(Value::as_object) {
            let Some(kid) = jwk
                .get("kid")
                .and_then(Value::as_str)
                .filter(|s| !s.is_empty())
            else {
                continue;
            };
            let Some((algorithm, key)) = self.usable(jwk) else {
                continue;
            };
            if matches!(self, Self::Oidc { .. }) {
                keys.entry(Some(algorithm))
                    .or_default()
                    .insert(kid.to_owned(), hold(key));
            } else {
                keys.entry(None)
                    .or_default()
                    .entry(kid.to_owned())
                    .or_insert_with(|| hold(key));
            }
        }
        Ok(Update::All(keys))
    }
}

pub(crate) struct JwksCache {
    max_age: Duration,
    min_interval: Duration,
    stale_limit: Option<Duration>,
    state: RwLock<State>,
}

#[derive(Default)]
struct State {
    keys: Option<Keys>,
    attempted_at: Option<Duration>,
    fetching: bool,
    finished: u64,
    next_id: u64,
    waiting: HashMap<u64, Waker>,
}

#[derive(Debug)]
pub(crate) enum LookupError {
    /// No successful response yet and another attempt is throttled.
    Cold,
    Fetch(String),
}

type Resolution = Result<Option<Arc<PublicKey>>, LookupError>;

impl Default for JwksCache {
    fn default() -> Self {
        Self::new(Duration::from_secs(3600), Duration::from_secs(60), None)
    }
}

impl JwksCache {
    pub(crate) fn new(max_age: Duration, min_interval: Duration, stale: Option<Duration>) -> Self {
        Self {
            max_age,
            min_interval,
            stale_limit: stale.map(|extra| max_age.saturating_add(extra)),
            state: RwLock::default(),
        }
    }

    /// Only the leader polls the fetch. OIDC readers wait for a refresh of
    /// stale keys so all observe a successful removal. Other verifiers may
    /// serve stale keys immediately. Cold readers always join the refresh.
    pub(crate) async fn lookup(
        &self,
        kid: &str,
        now: Duration,
        policy: Policy<'_>,
        fetch: impl Future<Output = Result<Jwks, String>>,
    ) -> Resolution {
        let scope = policy.scope();
        let held = |state: &State| {
            let key = state.keys.as_ref()?.get(&scope)?.get(kid)?;
            let age = now.saturating_sub(key.fetched_at);
            Some((age, Arc::clone(&key.key)))
        };
        let cached = |state: &State, joined: bool| {
            let current = held(state);
            let throttled = state
                .attempted_at
                .is_some_and(|at| now.saturating_sub(at) < self.min_interval);
            if let Some((age, key)) = current {
                let serve_stale = joined
                    || if state.fetching {
                        !matches!(policy, Policy::Oidc { .. })
                    } else {
                        throttled
                    };
                if age < self.max_age
                    || (serve_stale && self.stale_limit.is_none_or(|limit| age < limit))
                {
                    return Some(Ok(Some(key)));
                }
            }
            if joined || (throttled && !state.fetching) {
                return Some(state.keys.as_ref().map(|_| None).ok_or(LookupError::Cold));
            }
            None
        };
        let finished = {
            let state = self.state.read().unwrap_or_else(PoisonError::into_inner);
            if let Some(result) = cached(&state, false) {
                return result;
            }
            state.finished
        };
        // Recheck under the write lock. No lock is held across a fetch or
        // while waiting for another caller, including in a hostless build.
        let mut waiting = Waiter {
            cache: self,
            id: None,
        };
        if let Some(result) = poll_fn(|cx| {
            let mut state = self.state.write().unwrap_or_else(PoisonError::into_inner);
            if let Some(result) = cached(&state, state.finished != finished) {
                return Poll::Ready(Some(result));
            }
            if state.fetching {
                let id = *waiting.id.get_or_insert_with(|| {
                    state.next_id = state.next_id.wrapping_add(1);
                    state.next_id
                });
                state.waiting.insert(id, cx.waker().clone());
                return Poll::Pending;
            }
            state.fetching = true;
            state.attempted_at = Some(now);
            Poll::Ready(None)
        })
        .await
        {
            return result;
        }
        let _leader = Leader(self);
        let update = fetch.await.and_then(|response| policy.parse(response, now));
        let mut state = self.state.write().unwrap_or_else(PoisonError::into_inner);
        state.finished = state.finished.wrapping_add(1);
        match update {
            Ok(Update::All(keys)) => state.keys = Some(keys),
            #[cfg(feature = "server")]
            Ok(Update::One(key)) => {
                let keys = state
                    .keys
                    .get_or_insert_with(Keys::new)
                    .entry(scope)
                    .or_default();
                match key {
                    Some(key) => {
                        keys.insert(kid.to_owned(), key);
                    }
                    None => {
                        keys.remove(kid);
                    }
                }
            }
            Err(err) => {
                if let Policy::Service(url) = policy {
                    tracing::warn!(url, error = %err, "service auth: JWKS fetch failed");
                }
                if let Some((age, key)) = held(&state) {
                    if self.stale_limit.is_none_or(|limit| age < limit) {
                        return Ok(Some(key));
                    }
                }
                // With a previous set, service JWT and OIDC regard a missing
                // kid as unknown even when refreshing that set failed.
                if state.keys.is_some()
                    && matches!(policy, Policy::Service(_) | Policy::Oidc { .. })
                {
                    return Ok(None);
                }
                return Err(LookupError::Fetch(err));
            }
        }
        Ok(held(&state).map(|(_, key)| key))
    }
}

// Wake outside the lock even if the leader was cancelled or panicked. A
// cancelled attempt still counts against the provider's refresh interval.
struct Leader<'a>(&'a JwksCache);

impl Drop for Leader<'_> {
    fn drop(&mut self) {
        let waiting = {
            let mut state = self.0.state.write().unwrap_or_else(PoisonError::into_inner);
            state.fetching = false;
            std::mem::take(&mut state.waiting)
        };
        for waker in waiting.into_values() {
            waker.wake();
        }
    }
}

// A cancelled waiter must not retain the executor task until a slow issuer responds.
struct Waiter<'a> {
    cache: &'a JwksCache,
    id: Option<u64>,
}

impl Drop for Waiter<'_> {
    fn drop(&mut self) {
        if let Some(id) = self.id {
            self.cache
                .state
                .write()
                .unwrap_or_else(PoisonError::into_inner)
                .waiting
                .remove(&id);
        }
    }
}

/// Enforce a deadline on the complete HTTP or webhook lookup, including
/// body reads, without overriding a shorter client timeout. Other injected
/// fetchers provide their own deadlines and need no Tokio timer or runtime.
#[cfg(any(feature = "server", feature = "http-client"))]
pub(crate) async fn bounded<T>(
    fetch: impl Future<Output = Result<T, String>>,
) -> Result<T, String> {
    tokio::time::timeout(Duration::from_secs(10), fetch)
        .await
        .map_err(|_| "the lookup timed out".to_string())?
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::jws::{encode, testing::Signer};
    use serde_json::json;
    use std::future::pending;
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::task::{Context, Wake};

    fn secs(n: u64) -> Duration {
        Duration::from_secs(n)
    }

    fn set(keys: &[Value]) -> Result<Jwks, String> {
        Ok(Jwks::Document(
            json!({"keys":keys}).to_string().into_bytes(),
        ))
    }

    async fn unexpected() -> Result<Jwks, String> {
        panic!("unexpected JWKS fetch")
    }

    // Poll once without sleeping. This proves which callers can complete
    // immediately while one is blocked waiting for the provider.
    fn poll<F: Future>(mut f: std::pin::Pin<&mut F>) -> Poll<F::Output> {
        f.as_mut().poll(&mut Context::from_waker(Waker::noop()))
    }

    #[tokio::test]
    async fn oidc_cold_reads_join_and_stale_readers_all_observe_removal() {
        let cache = JwksCache::default();
        let policy = Policy::Oidc {
            requested: JwsAlgorithm::Es256,
            allowed: &[JwsAlgorithm::Es256],
        };
        let signer = Signer::p256();
        let mut leader = Box::pin(cache.lookup("a", secs(0), policy, async {
            tokio::task::yield_now().await;
            set(&[signer.jwk("a"), signer.jwk("b")])
        }));
        assert!(poll(leader.as_mut()).is_pending());
        let mut other = Box::pin(cache.lookup("b", secs(0), policy, unexpected()));
        assert!(poll(other.as_mut()).is_pending());
        assert!(leader.await.unwrap().is_some());
        assert!(other.await.unwrap().is_some());

        let mut refresh = Box::pin(cache.lookup("a", secs(3600), policy, async {
            tokio::task::yield_now().await;
            set(&[signer.jwk("new")])
        }));
        assert!(poll(refresh.as_mut()).is_pending());
        let mut stale = Box::pin(cache.lookup("a", secs(3600), policy, unexpected()));
        assert!(poll(stale.as_mut()).is_pending());
        let mut rotated = Box::pin(cache.lookup("new", secs(3600), policy, unexpected()));
        assert!(poll(rotated.as_mut()).is_pending());
        assert!(refresh.await.unwrap().is_none());
        assert!(stale.await.unwrap().is_none());
        assert!(rotated.await.unwrap().is_some());
        assert!(cache
            .lookup("b", secs(3601), policy, unexpected())
            .await
            .unwrap()
            .is_none());
    }

    #[tokio::test]
    async fn stale_service_and_voucher_readers_do_not_block_on_the_leader() {
        for policy in [Policy::Voucher, Policy::Service("issuer")] {
            let cache = JwksCache::default();
            let key = cache
                .lookup("a", secs(0), policy, async {
                    set(&[Signer::ed25519(9).jwk("a")])
                })
                .await
                .unwrap()
                .unwrap();
            let mut refresh = Box::pin(cache.lookup("a", secs(3600), policy, pending()));
            assert!(poll(refresh.as_mut()).is_pending());
            let mut stale = Box::pin(cache.lookup("a", secs(3600), policy, unexpected()));
            assert!(
                matches!(poll(stale.as_mut()), Poll::Ready(Ok(Some(held))) if Arc::ptr_eq(&key, &held))
            );
        }
    }

    #[test]
    fn rsa_modulus_limit_excludes_leading_zeroes() {
        let mut key = Signer::rsa().jwk("rsa");
        let mut n = vec![0xff; 1025];
        n[0] = 0;
        key["n"] = json!(encode(&n));
        assert!(PublicKey::from_jwk(key.as_object().unwrap()).is_ok());
        n[0] = 1;
        key["n"] = json!(encode(&n));
        assert!(PublicKey::from_jwk(key.as_object().unwrap()).is_err());
    }

    #[tokio::test]
    async fn cancelling_the_leader_wakes_waiters_and_does_not_bypass_cooldown() {
        struct Signal(AtomicBool);
        impl Wake for Signal {
            fn wake(self: Arc<Self>) {
                self.0.store(true, Ordering::SeqCst);
            }
        }

        let cache = JwksCache::default();
        let request = |at| cache.lookup("a", secs(at), Policy::Voucher, pending());
        let mut leader = Box::pin(request(0));
        assert!(poll(leader.as_mut()).is_pending());
        let mut cancelled = Box::pin(request(0));
        let mut waiting = Box::pin(request(0));
        let signal = Arc::new(Signal(AtomicBool::new(false)));
        let waker = Waker::from(signal.clone());
        let mut cx = Context::from_waker(&waker);
        for _ in 0..2 {
            assert!(waiting.as_mut().poll(&mut cx).is_pending());
            assert!(cancelled.as_mut().poll(&mut cx).is_pending());
        }
        assert_eq!(cache.state.read().unwrap().waiting.len(), 2);
        drop(cancelled);
        assert_eq!(cache.state.read().unwrap().waiting.len(), 1);
        drop(leader);
        assert!(signal.0.load(Ordering::SeqCst));
        assert!(matches!(waiting.await, Err(LookupError::Cold)));
        assert!(matches!(
            cache
                .lookup("a", secs(59), Policy::Voucher, unexpected())
                .await,
            Err(LookupError::Cold)
        ));
        assert!(cache
            .lookup("a", secs(60), Policy::Voucher, async {
                set(&[Signer::ed25519(9).jwk("a")])
            })
            .await
            .unwrap()
            .is_some());
    }

    #[tokio::test]
    async fn failed_refresh_throttles_at_epoch_zero_and_respects_the_finite_stale_limit() {
        let cache = JwksCache::new(secs(10), secs(3), Some(secs(5)));
        let policy = Policy::Voucher;
        let down = || async { Err("offline".to_string()) };
        assert!(matches!(
            cache.lookup("a", secs(0), policy, down()).await,
            Err(LookupError::Fetch(_))
        ));
        assert!(matches!(
            cache.lookup("b", secs(2), policy, unexpected()).await,
            Err(LookupError::Cold)
        ));
        let key = cache
            .lookup("a", secs(3), policy, async {
                set(&[Signer::ed25519(9).jwk("a")])
            })
            .await
            .unwrap();
        assert!(key.is_some());
        assert_eq!(
            cache.lookup("a", secs(13), policy, down()).await.unwrap(),
            key
        );
        assert_eq!(
            cache
                .lookup("a", secs(15), policy, unexpected())
                .await
                .unwrap(),
            key
        );
        assert_eq!(
            cache.lookup("a", secs(17), policy, down()).await.unwrap(),
            key
        );
        // Not even a failed refresh extends the original key's deadline.
        assert!(cache
            .lookup("a", secs(18), policy, unexpected())
            .await
            .unwrap()
            .is_none());
        assert!(matches!(
            cache.lookup("a", secs(20), policy, down()).await,
            Err(LookupError::Fetch(_))
        ));
    }

    #[tokio::test]
    async fn oversized_responses_are_failures_not_replacement_sets() {
        let mut body = br#"{"keys":[]}"#.to_vec();
        body.resize(MAX_BODY, b' ');
        let policy = Policy::Service("issuer");
        assert!(policy.parse(Jwks::Document(body.clone()), secs(0)).is_ok());
        body.push(b' ');
        let cache = JwksCache::default();
        let held = cache
            .lookup("a", secs(0), policy, async {
                set(&[Signer::ed25519(9).jwk("a")])
            })
            .await
            .unwrap();
        assert!(held.is_some());
        assert_eq!(
            cache
                .lookup("a", secs(3600), policy, async { Ok(Jwks::Document(body)) })
                .await
                .unwrap(),
            held
        );
        assert_eq!(
            cache
                .lookup("a", secs(3659), policy, unexpected())
                .await
                .unwrap(),
            held
        );
    }

    #[tokio::test]
    async fn invalid_exponents_are_skipped_and_oidc_separates_algorithms_under_one_kid() {
        let rsa = Signer::rsa().jwk("shared");
        let mut keys = Vec::new();
        for e in [0_u64, 1, 2, 65536, 0x8000_0001, 0x1_0000_0001] {
            let mut invalid = rsa.clone();
            invalid["e"] = json!(encode(&e.to_be_bytes()));
            assert!(PublicKey::from_jwk(invalid.as_object().unwrap()).is_err());
            keys.push(invalid);
        }
        let ec = Signer::p256().jwk("shared");
        keys.extend([rsa.clone(), ec.clone()]);
        let policies = [
            Policy::Service("issuer"),
            Policy::Voucher,
            #[cfg(feature = "server")]
            Policy::Webhook(JwsAlgorithm::Rs256),
            Policy::Oidc {
                requested: JwsAlgorithm::Rs256,
                allowed: &[JwsAlgorithm::Rs256, JwsAlgorithm::Es256],
            },
        ];
        for policy in policies {
            let cache = JwksCache::default();
            let key = cache
                .lookup("shared", secs(0), policy, async { set(&keys) })
                .await
                .unwrap()
                .unwrap();
            assert_eq!(*key, PublicKey::from_jwk(rsa.as_object().unwrap()).unwrap());
            if let Policy::Oidc { allowed, .. } = policy {
                let es = Policy::Oidc {
                    requested: JwsAlgorithm::Es256,
                    allowed,
                };
                let key = cache
                    .lookup("shared", secs(1), es, unexpected())
                    .await
                    .unwrap()
                    .unwrap();
                assert_eq!(*key, PublicKey::from_jwk(ec.as_object().unwrap()).unwrap());
            }
        }
    }

    #[cfg(feature = "server")]
    #[tokio::test]
    async fn one_webhook_key_does_not_refresh_or_remove_another() {
        let cache = JwksCache::default();
        let policy = Policy::Webhook(JwsAlgorithm::Es256);
        for (kid, at) in [("a", 0), ("b", 60)] {
            assert!(cache
                .lookup(kid, secs(at), policy, async {
                    Ok(Jwks::One(Some(Signer::p256().jwk(kid))))
                })
                .await
                .unwrap()
                .is_some());
        }
        assert!(cache
            .lookup("a", secs(3600), policy, async { Ok(Jwks::One(None)) })
            .await
            .unwrap()
            .is_none());
        assert!(cache
            .lookup("b", secs(3601), policy, unexpected())
            .await
            .unwrap()
            .is_some());
    }

    #[cfg(any(feature = "server", feature = "http-client"))]
    #[tokio::test(start_paused = true)]
    async fn a_hung_provider_times_out_and_the_deadline_does_not_extend_a_shorter_one() {
        let start = tokio::time::Instant::now();
        let cache = JwksCache::default();
        let result = cache
            .lookup("a", secs(0), Policy::Voucher, bounded(pending()))
            .await;
        assert!(matches!(result, Err(LookupError::Fetch(err)) if err=="the lookup timed out"));
        assert_eq!(start.elapsed(), secs(10));
        let result = cache
            .lookup(
                "a",
                secs(60),
                Policy::Voucher,
                bounded(async {
                    tokio::time::sleep(secs(1)).await;
                    Err("shorter deadline".to_string())
                }),
            )
            .await;
        assert!(matches!(result, Err(LookupError::Fetch(err)) if err=="shorter deadline"));
        assert_eq!(start.elapsed(), secs(11));
    }
}
