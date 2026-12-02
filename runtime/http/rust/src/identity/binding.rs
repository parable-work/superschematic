//! Origin and IP/CIDR binding validation and matching for API keys (D114).

use std::collections::HashSet;
#[cfg(feature = "server")]
use std::net::SocketAddr;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr};

#[cfg(feature = "server")]
use axum::extract::ConnectInfo;
use http::request::Parts;
use http::HeaderMap;

use super::config::check_origin;
use super::errors::FieldErrors;

/// The most origins an API key may bind to.
pub const API_KEY_MAX_ALLOWED_ORIGINS: usize = 100;
/// The most IP addresses or CIDRs an API key may bind to.
pub const API_KEY_MAX_ALLOWED_ADDRESSES: usize = 100;

/// Validates an optional `allowedOrigins` list on `createApiKey`, recording
/// field errors and returning a deduplicated list preserving order.
pub(crate) fn check_allowed_origins(
    errors: &mut FieldErrors,
    origins: Option<&[String]>,
) -> Option<Vec<String>> {
    let origins = origins?;
    if origins.is_empty() {
        errors.add(
            "allowedOrigins",
            "listMin",
            "allowedOrigins must contain at least 1 items",
        );
        return None;
    }
    if origins.len() > API_KEY_MAX_ALLOWED_ORIGINS {
        errors.add(
            "allowedOrigins",
            "listMax",
            format!("allowedOrigins must contain at most {API_KEY_MAX_ALLOWED_ORIGINS} items"),
        );
        return None;
    }
    let mut out = Vec::with_capacity(origins.len());
    let mut seen = HashSet::with_capacity(origins.len());
    for origin in origins {
        if let Err(problem) = check_origin(origin) {
            errors.add(
                "allowedOrigins",
                "origin",
                format!("allowedOrigins contains an invalid origin: {problem}"),
            );
            return None;
        }
        if seen.insert(origin.as_str()) {
            out.push(origin.clone());
        }
    }
    Some(out)
}

/// Validates an optional `allowedAddresses` list of IPv4/IPv6 addresses or
/// CIDRs on `createApiKey`, recording field errors and returning a
/// deduplicated list preserving order.
pub(crate) fn check_allowed_addresses(
    errors: &mut FieldErrors,
    addresses: Option<&[String]>,
) -> Option<Vec<String>> {
    let addresses = addresses?;
    if addresses.is_empty() {
        errors.add(
            "allowedAddresses",
            "listMin",
            "allowedAddresses must contain at least 1 items",
        );
        return None;
    }
    if addresses.len() > API_KEY_MAX_ALLOWED_ADDRESSES {
        errors.add(
            "allowedAddresses",
            "listMax",
            format!("allowedAddresses must contain at most {API_KEY_MAX_ALLOWED_ADDRESSES} items"),
        );
        return None;
    }
    let mut out = Vec::with_capacity(addresses.len());
    let mut seen = HashSet::with_capacity(addresses.len());
    for entry in addresses {
        if let Err(problem) = check_allowed_address(entry) {
            errors.add(
                "allowedAddresses",
                "address",
                format!("allowedAddresses contains an invalid address: {problem}"),
            );
            return None;
        }
        if seen.insert(entry.as_str()) {
            out.push(entry.clone());
        }
    }
    Some(out)
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
struct AddressRule {
    ip: IpAddr,
    bits: u8,
    is_cidr: bool,
}

fn check_allowed_address(raw: &str) -> Result<(), String> {
    if raw.is_empty() || raw.trim() != raw {
        return Err(format!("{raw:?} is not an IP address or CIDR"));
    }
    if parse_allowed_address(raw).is_none() {
        if raw.contains('/') {
            return Err(format!("{raw:?} is not a valid CIDR"));
        }
        return Err(format!("{raw:?} is not a valid IP address"));
    }
    Ok(())
}

fn parse_allowed_address(raw: &str) -> Option<AddressRule> {
    if raw.is_empty() || raw.trim() != raw {
        return None;
    }
    if let Some((addr_part, bits_part)) = raw.split_once('/') {
        if bits_part.contains('/') || bits_part.is_empty() {
            return None;
        }
        if bits_part.len() > 1 && bits_part.starts_with('0') {
            return None;
        }
        if !bits_part.bytes().all(|b| b.is_ascii_digit()) {
            return None;
        }
        let ip: IpAddr = addr_part.parse().ok()?;
        let bits: u8 = bits_part.parse().ok()?;
        let max_bits = match ip {
            IpAddr::V4(_) => 32,
            IpAddr::V6(_) => 128,
        };
        if bits > max_bits {
            return None;
        }
        return Some(AddressRule {
            ip,
            bits,
            is_cidr: true,
        });
    }
    let ip: IpAddr = raw.parse().ok()?;
    let bits = match ip {
        IpAddr::V4(_) => 32,
        IpAddr::V6(_) => 128,
    };
    Some(AddressRule {
        ip,
        bits,
        is_cidr: false,
    })
}

fn unmap_ip(ip: IpAddr) -> IpAddr {
    match ip {
        IpAddr::V4(v4) => IpAddr::V4(v4),
        IpAddr::V6(v6) => v6.to_ipv4_mapped().map_or(IpAddr::V6(v6), IpAddr::V4),
    }
}

fn v4_prefix_matches(addr: Ipv4Addr, rule: Ipv4Addr, bits: u8) -> bool {
    if bits == 0 {
        return true;
    }
    let mask = u32::MAX.checked_shl(u32::from(32 - bits)).unwrap_or(0);
    (u32::from(addr) & mask) == (u32::from(rule) & mask)
}

fn v6_prefix_matches(addr: Ipv6Addr, rule: Ipv6Addr, bits: u8) -> bool {
    if bits == 0 {
        return true;
    }
    let mask = u128::MAX.checked_shl(u32::from(128 - bits)).unwrap_or(0);
    (u128::from(addr) & mask) == (u128::from(rule) & mask)
}

fn ip_matches_rule(addr: IpAddr, rule: AddressRule) -> bool {
    match (addr, rule.ip) {
        (IpAddr::V4(a), IpAddr::V4(r)) => v4_prefix_matches(a, r, rule.bits),
        (IpAddr::V6(a), IpAddr::V6(r)) => v6_prefix_matches(a, r, rule.bits),
        _ => false,
    }
}

/// Whether `request_origin` matches one of `allowed` (always true when empty).
pub(crate) fn origin_matches(request_origin: Option<&str>, allowed: &[String]) -> bool {
    if allowed.is_empty() {
        return true;
    }
    let Some(origin) = request_origin.filter(|s| !s.is_empty()) else {
        return false;
    };
    allowed.iter().any(|entry| entry == origin)
}

/// Whether `client_ip` matches one of the allowed IP addresses or CIDRs.
pub(crate) fn address_matches(client_ip: Option<&str>, allowed: &[String]) -> bool {
    if allowed.is_empty() {
        return true;
    }
    let Some(raw) = client_ip.map(str::trim).filter(|s| !s.is_empty()) else {
        return false;
    };
    let Ok(addr) = raw.parse::<IpAddr>() else {
        return false;
    };
    let unmapped = unmap_ip(addr);
    for entry in allowed {
        let Some(rule) = parse_allowed_address(entry) else {
            continue;
        };
        if ip_matches_rule(addr, rule) || ip_matches_rule(unmapped, rule) {
            return true;
        }
        if let (IpAddr::V4(v4), IpAddr::V6(v6)) = (addr, rule.ip) {
            if v6.to_ipv4_mapped().is_some()
                && rule.bits >= 96
                && v6_prefix_matches(v4.to_ipv6_mapped(), v6, rule.bits)
            {
                return true;
            }
        }
        if !rule.is_cidr && unmapped == unmap_ip(rule.ip) {
            return true;
        }
    }
    false
}

/// Reads the first client IP from forwarding headers (`X-Forwarded-For`,
/// `X-Real-IP`).
pub(crate) fn client_ip_from_headers(headers: &HeaderMap) -> Option<String> {
    if let Some(forwarded) = headers.get("x-forwarded-for").and_then(|v| v.to_str().ok()) {
        if let Some(first) = forwarded.split(',').next().map(str::trim) {
            if !first.is_empty() {
                return Some(first.to_owned());
            }
        }
    }
    if let Some(real) = headers.get("x-real-ip").and_then(|v| v.to_str().ok()) {
        let trimmed = real.trim();
        if !trimmed.is_empty() {
            return Some(trimmed.to_owned());
        }
    }
    None
}

/// Extracts the client IP from a request's head: explicit [`crate::ClientIp`]
/// extension first, then forwarding headers, then [`ConnectInfo<SocketAddr>`].
pub(crate) fn client_ip_from_parts(parts: &Parts) -> Option<String> {
    if let Some(crate::ClientIp(ip)) = parts.extensions.get::<crate::ClientIp>() {
        return Some(ip.to_string());
    }
    if let Some(ip) = client_ip_from_headers(&parts.headers) {
        return Some(ip);
    }
    #[cfg(feature = "server")]
    if let Some(ConnectInfo(peer)) = parts.extensions.get::<ConnectInfo<SocketAddr>>() {
        return Some(peer.ip().to_string());
    }
    None
}
