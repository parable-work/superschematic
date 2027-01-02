//! The targets an outbound webhook may reach (SSRF policy).
//!
//! A callback URL is checked twice: when a client subscribes
//! ([`WebhookPolicy::check_url`], on the URL's text) and when the delivery
//! worker connects ([`WebhookPolicy::check_address`], on each address the
//! name resolves to). The second check catches DNS rebinding: a name that
//! passed the first but now resolves to a refused address.
//!
//! By default a target must use https and must not be, or resolve to, a
//! private, loopback, link-local, CGNAT, multicast, unspecified, reserved or
//! cloud metadata address, nor be a local name (localhost, *.localhost,
//! *.local, *.internal or a name without a dot). An operator opts in to
//! internal targets with `allow_hosts` (exact names, or `.suffix` for any
//! name under suffix) and `allow_cidrs`, and to plain http for those targets
//! alone with `allow_http`. Cloud metadata (169.254.169.254, fd00:ec2::254,
//! metadata.google.internal), link-local (169.254.0.0/16, fe80::/10, where
//! metadata services answer), multicast and unspecified addresses are
//! refused whatever the allowlist says.
//!
//! With the `http-client` feature, [`WebhookResolver`] is a reqwest DNS
//! resolver that answers only checked addresses, and
//! [`webhook_http_client`] a client built on it: the connection goes to the
//! address that was checked, so DNS rebinding has no window. reqwest does
//! not resolve an address literal, so check the URL you send to with
//! [`WebhookPolicy::check_url`] (on `url.as_str()` of the `reqwest::Url`,
//! which is how reqwest reads it) before sending.
//!
//! The TypeScript (`mcp-webhook-policy.ts`) and Go (`webhook_policy.go`)
//! runtimes decide alike: `runtime/http/testdata/mcp_webhook_policy_parity.json`.

use std::fmt;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr};
use std::str::FromStr;
use std::sync::OnceLock;

/// The environment variable of the host names a target may have.
pub const MCP_WEBHOOK_ALLOW_HOSTS: &str = "MCP_WEBHOOK_ALLOW_HOSTS";
/// The environment variable of the ranges a target's address may be in.
pub const MCP_WEBHOOK_ALLOW_CIDRS: &str = "MCP_WEBHOOK_ALLOW_CIDRS";
/// The environment variable that permits http to allowlisted targets.
pub const MCP_WEBHOOK_ALLOW_HTTP: &str = "MCP_WEBHOOK_ALLOW_HTTP";

/// Why a webhook target is refused, the same in every runtime.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum WebhookRefusalReason {
    InvalidUrl,
    Credentials,
    HttpsRequired,
    Metadata,
    LinkLocal,
    Loopback,
    Private,
    Cgnat,
    Multicast,
    Unspecified,
    Reserved,
    LocalName,
    Unresolved,
}

impl WebhookRefusalReason {
    /// Every reason.
    pub const ALL: [WebhookRefusalReason; 13] = [
        Self::InvalidUrl,
        Self::Credentials,
        Self::HttpsRequired,
        Self::Metadata,
        Self::LinkLocal,
        Self::Loopback,
        Self::Private,
        Self::Cgnat,
        Self::Multicast,
        Self::Unspecified,
        Self::Reserved,
        Self::LocalName,
        Self::Unresolved,
    ];

    /// The reason's wire code, such as `private`.
    pub fn as_str(self) -> &'static str {
        match self {
            Self::InvalidUrl => "invalid_url",
            Self::Credentials => "credentials",
            Self::HttpsRequired => "https_required",
            Self::Metadata => "metadata",
            Self::LinkLocal => "link_local",
            Self::Loopback => "loopback",
            Self::Private => "private",
            Self::Cgnat => "cgnat",
            Self::Multicast => "multicast",
            Self::Unspecified => "unspecified",
            Self::Reserved => "reserved",
            Self::LocalName => "local_name",
            Self::Unresolved => "unresolved",
        }
    }

    /// Whether no allowlist opens the class.
    fn unconditional(self) -> bool {
        matches!(
            self,
            Self::Metadata | Self::LinkLocal | Self::Multicast | Self::Unspecified
        )
    }
}

impl fmt::Display for WebhookRefusalReason {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.as_str())
    }
}

/// A webhook target the policy refuses.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct WebhookRefusal {
    pub reason: WebhookRefusalReason,
    pub message: String,
}

impl WebhookRefusal {
    fn new(reason: WebhookRefusalReason, message: impl Into<String>) -> Self {
        Self {
            reason,
            message: message.into(),
        }
    }
}

impl fmt::Display for WebhookRefusal {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.message)
    }
}

impl std::error::Error for WebhookRefusal {}

/// A range of addresses, such as `10.0.0.0/8` or `fd00::/8`.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct WebhookCidr {
    addr: IpAddr,
    bits: u8,
}

impl WebhookCidr {
    /// Whether the range holds an address of its family.
    pub fn contains(&self, ip: IpAddr) -> bool {
        match (self.addr, ip) {
            (IpAddr::V4(net), IpAddr::V4(ip)) => {
                prefix_eq(u32::from(net).into(), u32::from(ip).into(), self.bits, 32)
            }
            (IpAddr::V6(net), IpAddr::V6(ip)) => {
                prefix_eq(u128::from(net), u128::from(ip), self.bits, 128)
            }
            _ => false,
        }
    }
}

fn prefix_eq(a: u128, b: u128, bits: u8, width: u32) -> bool {
    if bits == 0 {
        return true;
    }
    let shift = width - u32::from(bits);
    (a >> shift) == (b >> shift)
}

impl FromStr for WebhookCidr {
    type Err = ();

    fn from_str(text: &str) -> Result<Self, ()> {
        let (addr, bits) = text.split_once('/').ok_or(())?;
        let leading_zero = bits.len() > 1 && bits.starts_with('0');
        if bits.is_empty()
            || bits.len() > 3
            || leading_zero
            || !bits.bytes().all(|b| b.is_ascii_digit())
        {
            return Err(());
        }
        let bits: u8 = bits.parse().map_err(|_| ())?;
        let addr: IpAddr = addr.parse().map_err(|_| ())?;
        let max = if addr.is_ipv4() { 32 } else { 128 };
        if bits > max {
            return Err(());
        }
        Ok(Self { addr, bits })
    }
}

impl fmt::Display for WebhookCidr {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}/{}", self.addr, self.bits)
    }
}

fn cidr(text: &str) -> WebhookCidr {
    text.parse().unwrap_or_else(|_| panic!("bad range {text}"))
}

/// The ranges in the order they are matched: the first that holds an
/// address names its class.
const RANGES: [(&str, WebhookRefusalReason); 25] = {
    use WebhookRefusalReason::*;
    [
        ("169.254.169.254/32", Metadata),
        ("0.0.0.0/8", Unspecified),
        ("127.0.0.0/8", Loopback),
        ("10.0.0.0/8", Private),
        ("172.16.0.0/12", Private),
        ("192.168.0.0/16", Private),
        ("100.64.0.0/10", Cgnat),
        ("169.254.0.0/16", LinkLocal),
        ("192.0.0.0/24", Reserved),
        ("192.0.2.0/24", Reserved),
        ("198.18.0.0/15", Reserved),
        ("198.51.100.0/24", Reserved),
        ("203.0.113.0/24", Reserved),
        ("224.0.0.0/4", Multicast),
        ("240.0.0.0/4", Reserved),
        ("fd00:ec2::254/128", Metadata),
        ("::/128", Unspecified),
        ("::1/128", Loopback),
        ("fe80::/10", LinkLocal),
        ("fc00::/7", Private),
        ("fec0::/10", Private),
        ("ff00::/8", Multicast),
        ("::/8", Reserved),
        ("100::/64", Reserved),
        ("2001:db8::/32", Reserved),
    ]
};

/// An address as it is classified: an IPv4 address mapped into IPv6
/// (::ffff:0:0/96) or translated by NAT64 (64:ff9b::/96) as that IPv4
/// address.
fn webhook_address(ip: IpAddr) -> IpAddr {
    match ip {
        IpAddr::V6(v6) => {
            if let Some(v4) = v6.to_ipv4_mapped() {
                return IpAddr::V4(v4);
            }
            let s = v6.segments();
            if s[..6] == [0x64, 0xff9b, 0, 0, 0, 0] {
                let o = v6.octets();
                return IpAddr::V4(Ipv4Addr::new(o[12], o[13], o[14], o[15]));
            }
            ip
        }
        IpAddr::V4(_) => ip,
    }
}

fn classify(ip: IpAddr) -> Option<WebhookRefusalReason> {
    static PARSED: OnceLock<Vec<(WebhookCidr, WebhookRefusalReason)>> = OnceLock::new();
    PARSED
        .get_or_init(|| {
            RANGES
                .iter()
                .map(|(text, class)| (cidr(text), *class))
                .collect()
        })
        .iter()
        .find(|(range, _)| range.contains(ip))
        .map(|(_, class)| *class)
}

fn normalize_host(host: &str) -> String {
    let host = host.to_ascii_lowercase();
    let host = host
        .strip_prefix('[')
        .and_then(|h| h.strip_suffix(']'))
        .unwrap_or(&host);
    host.strip_suffix('.').unwrap_or(host).to_owned()
}

fn is_localhost_name(host: &str) -> bool {
    matches!(host, "localhost" | "127.0.0.1" | "::1")
}

/// Whether a host name is one only a local resolver answers.
fn is_local_name(host: &str) -> bool {
    host == "localhost"
        || host.ends_with(".localhost")
        || host.ends_with(".local")
        || host.ends_with(".internal")
        || !host.contains('.')
}

fn valid_host_name(host: &str) -> bool {
    !host.is_empty()
        && host.len() <= 253
        && host.bytes().all(|b| {
            b.is_ascii_lowercase() || b.is_ascii_digit() || matches!(b, b'-' | b'.' | b'_')
        })
}

fn ends_in_number(label: &str) -> bool {
    if label.is_empty() {
        return false;
    }
    if label.bytes().all(|b| b.is_ascii_digit()) {
        return true;
    }
    match label
        .strip_prefix("0x")
        .or_else(|| label.strip_prefix("0X"))
    {
        Some(hex) => hex.bytes().all(|b| b.is_ascii_hexdigit()),
        None => false,
    }
}

fn whatwg_number(part: &str) -> Option<u64> {
    if part.is_empty() {
        return None;
    }
    let (radix, digits) =
        if let Some(hex) = part.strip_prefix("0x").or_else(|| part.strip_prefix("0X")) {
            (16, hex)
        } else if part.len() > 1 && part.starts_with('0') {
            (8, &part[1..])
        } else {
            (10, part)
        };
    if digits.is_empty() {
        return Some(0);
    }
    if !digits.chars().all(|c| c.is_digit(radix)) {
        return None;
    }
    // Past 64 bits: too large for any part.
    Some(u64::from_str_radix(digits, radix).unwrap_or(1 << 40))
}

/// Reads a host the way the URL standard does when its last label is a
/// number: as an IPv4 address in one to four parts, each decimal, 0x
/// hexadecimal or 0-prefixed octal. `None` when the host does not end in a
/// number; `Some(Err)` when it does but is no address.
fn whatwg_ipv4(host: &str) -> Option<Result<Ipv4Addr, ()>> {
    let mut parts: Vec<&str> = host.split('.').collect();
    if parts.len() > 1 && parts.last() == Some(&"") {
        parts.pop();
    }
    if !ends_in_number(parts.last().copied().unwrap_or("")) {
        return None;
    }
    if parts.len() > 4 {
        return Some(Err(()));
    }
    let mut numbers = Vec::with_capacity(parts.len());
    for part in &parts {
        match whatwg_number(part) {
            Some(n) => numbers.push(n),
            None => return Some(Err(())),
        }
    }
    let (last, rest) = numbers.split_last().expect("one part at least");
    if rest.iter().any(|n| *n > 255) || *last >= 1u64 << (8 * (5 - numbers.len())) {
        return Some(Err(()));
    }
    let mut value = *last;
    for (i, n) in rest.iter().enumerate() {
        value += n << (8 * (3 - i));
    }
    Some(Ok(Ipv4Addr::from(value as u32)))
}

/// Which targets an outbound webhook may reach. The default allows https to
/// public addresses only.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct WebhookPolicy {
    /// Host names a target may have though they are local names or resolve
    /// to private addresses: an exact name, or `.suffix` for every name
    /// under suffix (not suffix itself).
    pub allow_hosts: Vec<String>,
    /// Ranges a target's address may be in though they are private,
    /// loopback, CGNAT or reserved. An IPv4 address mapped into IPv6 or
    /// translated by NAT64 is matched as the IPv4 address.
    pub allow_cidrs: Vec<WebhookCidr>,
    /// Plain http to an allowlisted target (a host in `allow_hosts`, or an
    /// address literal in `allow_cidrs`), never to others.
    pub allow_http: bool,
    /// http and https to localhost, 127.0.0.1 and ::1, for local tests.
    pub allow_insecure_localhost: bool,
}

/// A policy setting that cannot be read; its message names the variable.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct WebhookPolicyError(pub String);

impl fmt::Display for WebhookPolicyError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.0)
    }
}

impl std::error::Error for WebhookPolicyError {}

impl WebhookPolicy {
    fn host_allowed(&self, host: &str) -> bool {
        self.allow_hosts.iter().any(|entry| {
            let entry = normalize_host(entry);
            if entry.is_empty() {
                false
            } else if entry.starts_with('.') {
                host.ends_with(&entry) && host.len() > entry.len()
            } else {
                host == entry
            }
        })
    }

    fn cidr_allowed(&self, ip: IpAddr) -> bool {
        self.allow_cidrs.iter().any(|range| range.contains(ip))
    }

    /// Decides an address a target's host resolved to, when the delivery
    /// worker connects: a public address passes; a private, loopback, CGNAT
    /// or reserved one passes when it is in `allow_cidrs` or `host` is in
    /// `allow_hosts`; a metadata, link-local, multicast or unspecified one
    /// never does.
    pub fn check_address(&self, host: &str, ip: IpAddr) -> Result<(), WebhookRefusal> {
        self.check_ip(&normalize_host(host), ip, false)
    }

    fn check_ip(&self, host: &str, ip: IpAddr, literal: bool) -> Result<(), WebhookRefusal> {
        let ip = webhook_address(ip);
        let Some(class) = classify(ip) else {
            return Ok(());
        };
        if !class.unconditional() {
            if self.cidr_allowed(ip) || self.host_allowed(host) {
                return Ok(());
            }
            let localhost =
                ip == IpAddr::V4(Ipv4Addr::LOCALHOST) || ip == IpAddr::V6(Ipv6Addr::LOCALHOST);
            if self.allow_insecure_localhost && is_localhost_name(host) && localhost {
                return Ok(());
            }
        }
        let kind = class.as_str().replace('_', "-");
        Err(if literal {
            WebhookRefusal::new(class, format!("webhook target {host} is a {kind} address"))
        } else {
            WebhookRefusal::new(
                class,
                format!("webhook target {host} resolves to {ip}, a {kind} address"),
            )
        })
    }

    /// Decides a callback URL's text: it must parse, carry no credentials,
    /// use https (or http to an allowlisted target when `allow_http` is
    /// set), and name no refused address or local name unless the
    /// allowlist opens it.
    pub fn check_url(&self, raw_url: &str) -> Result<(), WebhookRefusal> {
        use WebhookRefusalReason::*;
        let invalid =
            || WebhookRefusal::new(InvalidUrl, format!("invalid callback URL {raw_url:?}"));
        if raw_url.contains('\\') {
            return Err(invalid());
        }
        let Some((scheme, rest)) = raw_url.split_once("://") else {
            return Err(invalid());
        };
        let scheme = scheme.to_ascii_lowercase();
        let first = scheme.bytes().next();
        if !first.is_some_and(|b| b.is_ascii_alphabetic())
            || !scheme
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'+' | b'-' | b'.'))
        {
            return Err(invalid());
        }
        let authority = &rest[..rest.find(['/', '?', '#']).unwrap_or(rest.len())];
        if authority.is_empty() {
            return Err(invalid());
        }
        if authority.contains('@') {
            return Err(WebhookRefusal::new(
                Credentials,
                "callback URL must not contain credentials",
            ));
        }
        if scheme != "https" && scheme != "http" {
            return Err(WebhookRefusal::new(
                HttpsRequired,
                "callback URL must use https://",
            ));
        }
        let (host_text, port) = if let Some(after) = authority.strip_prefix('[') {
            let (ipv6, trailing) = after.split_once(']').ok_or_else(invalid)?;
            let port = match trailing {
                "" => None,
                _ => Some(trailing.strip_prefix(':').ok_or_else(invalid)?),
            };
            (ipv6, port)
        } else {
            match authority.rsplit_once(':') {
                Some((host, port)) => (host, Some(port)),
                None => (authority, None),
            }
        };
        if let Some(port) = port {
            let digits = port.bytes().all(|b| b.is_ascii_digit());
            if !port.is_empty() && (!digits || port.parse::<u32>().map_or(true, |n| n > 65535)) {
                return Err(WebhookRefusal::new(
                    InvalidUrl,
                    format!("invalid callback URL port {port:?}"),
                ));
            }
        }
        let mut host = normalize_host(host_text);
        let allowlisted;
        if authority.starts_with('[') {
            let ip: Ipv6Addr = host.parse().map_err(|_| invalid())?;
            self.check_ip(&host, IpAddr::V6(ip), true)?;
            allowlisted = self.cidr_allowed(webhook_address(IpAddr::V6(ip)));
        } else {
            if !valid_host_name(&host) {
                return Err(WebhookRefusal::new(
                    InvalidUrl,
                    format!("invalid callback URL host {host:?}"),
                ));
            }
            if let Some(parsed) = whatwg_ipv4(&host) {
                let ip = IpAddr::V4(parsed.map_err(|()| {
                    WebhookRefusal::new(InvalidUrl, format!("invalid callback URL host {host:?}"))
                })?);
                host = ip.to_string();
                self.check_ip(&host, ip, true)?;
                allowlisted = self.cidr_allowed(ip);
            } else {
                if host == "metadata.google.internal" {
                    return Err(WebhookRefusal::new(
                        Metadata,
                        format!("webhook target {host} is a cloud metadata service"),
                    ));
                }
                allowlisted = self.host_allowed(&host);
                if is_local_name(&host)
                    && !allowlisted
                    && !(self.allow_insecure_localhost && host == "localhost")
                {
                    return Err(WebhookRefusal::new(
                        LocalName,
                        format!("webhook target {host} is a local name"),
                    ));
                }
            }
        }
        if scheme == "http"
            && !(self.allow_http && allowlisted)
            && !(self.allow_insecure_localhost && is_localhost_name(&host))
        {
            return Err(WebhookRefusal::new(
                HttpsRequired,
                "callback URL must use https://",
            ));
        }
        Ok(())
    }

    /// Reads a policy from settings looked up by name:
    /// `MCP_WEBHOOK_ALLOW_HOSTS`, host names or `.suffix` entries separated
    /// by commas; `MCP_WEBHOOK_ALLOW_CIDRS`, ranges such as `10.0.0.0/8`
    /// separated by commas; and `MCP_WEBHOOK_ALLOW_HTTP`, `true` or
    /// `false`. Unset or empty settings allow nothing. A value it cannot
    /// read is an error that names its variable: a server does not start on
    /// a policy it cannot enforce.
    pub fn from_lookup(
        lookup: impl Fn(&str) -> Option<String>,
    ) -> Result<Self, WebhookPolicyError> {
        let mut policy = Self::default();
        for raw in lookup(MCP_WEBHOOK_ALLOW_HOSTS)
            .unwrap_or_default()
            .split(',')
        {
            let entry = raw.trim().to_ascii_lowercase();
            if entry.is_empty() {
                continue;
            }
            let suffix = entry.starts_with('.');
            let name = entry.strip_prefix('.').unwrap_or(&entry);
            let name = name.strip_suffix('.').unwrap_or(name);
            let bare = name
                .strip_prefix('[')
                .and_then(|n| n.strip_suffix(']'))
                .unwrap_or(name);
            if bare.parse::<IpAddr>().is_ok() {
                return Err(WebhookPolicyError(format!(
                    "{MCP_WEBHOOK_ALLOW_HOSTS}: {raw:?} is an address; list it in {MCP_WEBHOOK_ALLOW_CIDRS} as a range such as {bare}/32"
                )));
            }
            if !valid_host_name(name) || name.contains("..") || name.starts_with('.') {
                return Err(WebhookPolicyError(format!(
                    "{MCP_WEBHOOK_ALLOW_HOSTS}: {:?} is not a host name or a .suffix such as .svc.cluster.local",
                    raw.trim()
                )));
            }
            policy.allow_hosts.push(if suffix {
                format!(".{name}")
            } else {
                name.to_owned()
            });
        }
        for raw in lookup(MCP_WEBHOOK_ALLOW_CIDRS)
            .unwrap_or_default()
            .split(',')
        {
            let entry = raw.trim();
            if entry.is_empty() {
                continue;
            }
            let range = entry.parse::<WebhookCidr>().map_err(|()| {
                WebhookPolicyError(format!(
                    "{MCP_WEBHOOK_ALLOW_CIDRS}: {entry:?} is not a range such as 10.0.0.0/8 or fd00::/8"
                ))
            })?;
            policy.allow_cidrs.push(range);
        }
        let http = lookup(MCP_WEBHOOK_ALLOW_HTTP).unwrap_or_default();
        match http.trim().to_ascii_lowercase().as_str() {
            "" | "false" => {}
            "true" => policy.allow_http = true,
            _ => {
                return Err(WebhookPolicyError(format!(
                    "{MCP_WEBHOOK_ALLOW_HTTP}: {http:?} is not true or false"
                )))
            }
        }
        Ok(policy)
    }

    /// Reads the policy from the environment, as a generated server does at
    /// start.
    pub fn from_env() -> Result<Self, WebhookPolicyError> {
        Self::from_lookup(|name| std::env::var(name).ok())
    }
}

#[cfg(feature = "http-client")]
mod client {
    use super::{WebhookPolicy, WebhookRefusal, WebhookRefusalReason};
    use reqwest::dns::{Addrs, Name, Resolve, Resolving};
    use std::future::Future;
    use std::io;
    use std::net::{IpAddr, SocketAddr};
    use std::pin::Pin;
    use std::sync::Arc;
    use std::time::Duration;

    /// Resolves a host name to its addresses.
    pub type WebhookLookup = Arc<
        dyn Fn(String) -> Pin<Box<dyn Future<Output = io::Result<Vec<IpAddr>>> + Send>>
            + Send
            + Sync,
    >;

    /// A reqwest DNS resolver for webhook deliveries: it resolves a name,
    /// checks every address against the policy, and answers the checked
    /// addresses, so the connection goes to an address the policy allows. A
    /// name with any refused address, or none, fails with a
    /// [`WebhookRefusal`] as the request error's source.
    #[derive(Clone)]
    pub struct WebhookResolver {
        policy: Arc<WebhookPolicy>,
        lookup: WebhookLookup,
    }

    impl WebhookResolver {
        /// A resolver over the system's resolver.
        pub fn new(policy: WebhookPolicy) -> Self {
            Self::with_lookup(
                policy,
                Arc::new(|host| {
                    Box::pin(async move {
                        Ok(tokio::net::lookup_host((host.as_str(), 0))
                            .await?
                            .map(|addr| addr.ip())
                            .collect())
                    })
                }),
            )
        }

        /// A resolver over a lookup of the caller's, such as a test's.
        pub fn with_lookup(policy: WebhookPolicy, lookup: WebhookLookup) -> Self {
            Self {
                policy: Arc::new(policy),
                lookup,
            }
        }
    }

    impl Resolve for WebhookResolver {
        fn resolve(&self, name: Name) -> Resolving {
            let policy = Arc::clone(&self.policy);
            let lookup = Arc::clone(&self.lookup);
            let host = name.as_str().to_owned();
            Box::pin(async move {
                let found = lookup(host.clone()).await.map_err(|err| {
                    WebhookRefusal::new(
                        WebhookRefusalReason::Unresolved,
                        format!("webhook target {host} does not resolve: {err}"),
                    )
                })?;
                if found.is_empty() {
                    return Err(WebhookRefusal::new(
                        WebhookRefusalReason::Unresolved,
                        format!("webhook target {host} does not resolve"),
                    )
                    .into());
                }
                for ip in &found {
                    policy.check_address(&host, *ip)?;
                }
                let addrs: Addrs = Box::new(found.into_iter().map(|ip| SocketAddr::new(ip, 0)));
                Ok(addrs)
            })
        }
    }

    /// The client the delivery worker posts with: every name resolved
    /// through a [`WebhookResolver`], no proxy from the environment (a
    /// proxy would connect in its place), and no redirect followed (a
    /// redirect could name any target). `timeout` bounds each request.
    pub fn webhook_http_client(
        policy: WebhookPolicy,
        timeout: Duration,
    ) -> reqwest::Result<reqwest::Client> {
        webhook_http_client_with(WebhookResolver::new(policy), timeout)
    }

    /// [`webhook_http_client`] over a resolver of the caller's.
    pub fn webhook_http_client_with(
        resolver: WebhookResolver,
        timeout: Duration,
    ) -> reqwest::Result<reqwest::Client> {
        crate::http_client::builder(crate::http_client::Policy {
            timeout: Some(timeout),
            ..crate::http_client::DEFAULT
        })
        .dns_resolver(resolver)
        .no_proxy()
        .build()
    }
}

#[cfg(feature = "http-client")]
pub use client::{webhook_http_client, webhook_http_client_with, WebhookLookup, WebhookResolver};
