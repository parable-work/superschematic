"""KeySig v1 request-bound keypair HTTP signing and verification (#929).

Supports Ed25519 (via ``cryptography`` when installed, with a pure-Python
RFC 8032 fallback) and BIP-340 secp256k1 Schnorr using Python standard library
``hashlib`` and arbitrary-precision integers.
"""

from __future__ import annotations

import hashlib
import os
import time
import uuid
from collections.abc import Callable
from dataclasses import dataclass
from typing import Any
from urllib.parse import urlsplit

SCHEME = "KeySig"
VERSION = "v1"
ALG_ED25519 = "ed25519"
ALG_SCHNORR = "secp256k1-schnorr"
EMPTY_BODY_SHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

HEADER_AUTHORIZATION = "Authorization"
HEADER_VOUCHER = "X-Identity-Voucher"
HEADER_OWNER_ATTESTATION = "X-Agent-Owner-Attestation"

# --- Pure-Python RFC 8032 Ed25519 fallback (used if cryptography is absent) ---

_ED_P = (1 << 255) - 19
_ED_L = (1 << 252) + 27742317777372353535851937790883648493
_ED_D = (-121665 * pow(121666, -1, _ED_P)) % _ED_P
_ED_I = pow(2, (_ED_P - 1) // 4, _ED_P)


def _ed_xrecover(y: int) -> int:
    xx = (y * y - 1) * pow(_ED_D * y * y + 1, -1, _ED_P) % _ED_P
    x = pow(xx, (_ED_P + 3) // 8, _ED_P)
    if (x * x - xx) % _ED_P != 0:
        x = (x * _ED_I) % _ED_P
    if x % 2 != 0:
        x = _ED_P - x
    return x


_ED_BY = (4 * pow(5, -1, _ED_P)) % _ED_P
_ED_BX = _ed_xrecover(_ED_BY)
_ED_B = (_ED_BX % _ED_P, _ED_BY % _ED_P, 1, (_ED_BX * _ED_BY) % _ED_P)
_ED_ZERO = (0, 1, 1, 0)


def _ed_add(p: tuple[int, int, int, int], q: tuple[int, int, int, int]) -> tuple[int, int, int, int]:
    x1, y1, z1, t1 = p
    x2, y2, z2, t2 = q
    a = ((y1 - x1) * (y2 - x2)) % _ED_P
    b = ((y1 + x1) * (y2 + x2)) % _ED_P
    c = (2 * t1 * t2 * _ED_D) % _ED_P
    d = (2 * z1 * z2) % _ED_P
    e = (b - a) % _ED_P
    f = (d - c) % _ED_P
    g = (d + c) % _ED_P
    h = (b + a) % _ED_P
    return ((e * f) % _ED_P, (g * h) % _ED_P, (f * g) % _ED_P, (e * h) % _ED_P)


def _ed_mul(p: tuple[int, int, int, int], e: int) -> tuple[int, int, int, int]:
    res = _ED_ZERO
    addend = p
    while e > 0:
        if e & 1:
            res = _ed_add(res, addend)
        addend = _ed_add(addend, addend)
        e >>= 1
    return res


def _ed_encode(p: tuple[int, int, int, int]) -> bytes:
    x, y, z, _ = p
    zi = pow(z, -1, _ED_P)
    x = (x * zi) % _ED_P
    y = (y * zi) % _ED_P
    return (y | ((x & 1) << 255)).to_bytes(32, "little")


def _ed_decode(b: bytes) -> tuple[int, int, int, int] | None:
    if len(b) != 32:
        return None
    y_int = int.from_bytes(b, "little")
    sign = y_int >> 255
    y = y_int & ((1 << 255) - 1)
    if y >= _ED_P:
        return None
    xx = (y * y - 1) * pow(_ED_D * y * y + 1, -1, _ED_P) % _ED_P
    if xx == 0:
        if sign:
            return None
        return (0, y, 1, 0)
    x = pow(xx, (_ED_P + 3) // 8, _ED_P)
    if (x * x - xx) % _ED_P != 0:
        x = (x * _ED_I) % _ED_P
    if (x * x - xx) % _ED_P != 0:
        return None
    if (x & 1) != sign:
        x = _ED_P - x
    return (x, y, 1, (x * y) % _ED_P)


def _ed25519_public_key_pure(seed: bytes) -> bytes:
    h = bytearray(hashlib.sha512(seed).digest())
    h[0] &= 248
    h[31] &= 63
    h[31] |= 64
    s = int.from_bytes(h[:32], "little")
    return _ed_encode(_ed_mul(_ED_B, s))


def _ed25519_sign_pure(seed: bytes, msg: bytes) -> bytes:
    h = bytearray(hashlib.sha512(seed).digest())
    h[0] &= 248
    h[31] &= 63
    h[31] |= 64
    s = int.from_bytes(h[:32], "little")
    prefix = bytes(h[32:])
    pub = _ed_encode(_ed_mul(_ED_B, s))
    r = int.from_bytes(hashlib.sha512(prefix + msg).digest(), "little") % _ED_L
    r_enc = _ed_encode(_ed_mul(_ED_B, r))
    k = int.from_bytes(hashlib.sha512(r_enc + pub + msg).digest(), "little") % _ED_L
    sig_s = (r + k * s) % _ED_L
    return r_enc + sig_s.to_bytes(32, "little")


def _ed25519_verify_pure(pub: bytes, msg: bytes, sig: bytes) -> bool:
    if len(pub) != 32 or len(sig) != 64:
        return False
    a_pt = _ed_decode(pub)
    r_pt = _ed_decode(sig[:32])
    s = int.from_bytes(sig[32:], "little")
    if a_pt is None or r_pt is None or s >= _ED_L:
        return False
    k = int.from_bytes(hashlib.sha512(sig[:32] + pub + msg).digest(), "little") % _ED_L
    lhs = _ed_mul(_ED_B, s)
    rhs = _ed_add(r_pt, _ed_mul(a_pt, k))
    return _ed_encode(lhs) == _ed_encode(rhs)


def _ed25519_public_key(seed: bytes) -> bytes:
    try:
        from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey
        from cryptography.hazmat.primitives.serialization import Encoding, PublicFormat

        return Ed25519PrivateKey.from_private_bytes(seed).public_key().public_bytes(
            Encoding.Raw, PublicFormat.Raw
        )
    except ImportError:
        return _ed25519_public_key_pure(seed)


def _ed25519_sign(seed: bytes, msg: bytes) -> bytes:
    try:
        from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey

        return Ed25519PrivateKey.from_private_bytes(seed).sign(msg)
    except ImportError:
        return _ed25519_sign_pure(seed, msg)


def _ed25519_verify(pub: bytes, msg: bytes, sig: bytes) -> bool:
    if len(pub) != 32 or len(sig) != 64:
        return False
    try:
        from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey

        Ed25519PublicKey.from_public_bytes(pub).verify(sig, msg)
        return True
    except ImportError:
        return _ed25519_verify_pure(pub, msg, sig)
    except Exception:
        return False


# --- BIP-340 Schnorr over secp256k1 ---

_SECP_P = 0xFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEFFFFFC2F
_SECP_N = 0xFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEBAAEDCE6AF48A03BBFD25E8CD0364141
_SECP_G = (
    0x79BE667EF9DCBBAC55A06295CE870B07029BFCDB2DCE28D959F2815B16F81798,
    0x483ADA7726A3C4655DA4FBFC0E1108A8FD17B448A68554199C47D08FFB10D4B8,
)


def _secp_add(p1: tuple[int, int] | None, p2: tuple[int, int] | None) -> tuple[int, int] | None:
    if p1 is None:
        return p2
    if p2 is None:
        return p1
    if p1[0] == p2[0] and p1[1] != p2[1]:
        return None
    if p1[0] == p2[0]:
        lam = (3 * p1[0] * p1[0] * pow(2 * p1[1], -1, _SECP_P)) % _SECP_P
    else:
        lam = ((p2[1] - p1[1]) * pow((p2[0] - p1[0]) % _SECP_P, -1, _SECP_P)) % _SECP_P
    x3 = (lam * lam - p1[0] - p2[0]) % _SECP_P
    y3 = (lam * (p1[0] - x3) - p1[1]) % _SECP_P
    return (x3, y3)


def _secp_mul(p: tuple[int, int], k: int) -> tuple[int, int] | None:
    r: tuple[int, int] | None = None
    addend: tuple[int, int] | None = p
    while k > 0:
        if k & 1:
            r = _secp_add(r, addend)
        addend = _secp_add(addend, addend)
        k >>= 1
    return r


def _lift_x(x: int) -> tuple[int, int] | None:
    if x >= _SECP_P:
        return None
    y_sq = (pow(x, 3, _SECP_P) + 7) % _SECP_P
    y = pow(y_sq, (_SECP_P + 1) // 4, _SECP_P)
    if (y * y) % _SECP_P != y_sq:
        return None
    return (x, _SECP_P - y if (y & 1) else y)


def _tagged_hash(tag: str, *parts: bytes) -> bytes:
    th = hashlib.sha256(tag.encode("utf-8")).digest()
    h = hashlib.sha256()
    h.update(th)
    h.update(th)
    for part in parts:
        h.update(part)
    return h.digest()


def _schnorr_public_key(secret: bytes) -> bytes:
    d = int.from_bytes(secret, "big")
    if len(secret) != 32 or d == 0 or d >= _SECP_N:
        raise ValueError("keysig: secp256k1 secret out of range")
    pt = _secp_mul(_SECP_G, d)
    assert pt is not None
    return pt[0].to_bytes(32, "big")


def _schnorr_sign(secret: bytes, msg: bytes, aux: bytes) -> bytes:
    if len(secret) != 32 or len(msg) != 32 or len(aux) != 32:
        raise ValueError("keysig: BIP-340 requires 32-byte secret, msg, aux")
    d0 = int.from_bytes(secret, "big")
    if d0 == 0 or d0 >= _SECP_N:
        raise ValueError("keysig: secp256k1 secret out of range")
    pt = _secp_mul(_SECP_G, d0)
    assert pt is not None
    d = _SECP_N - d0 if (pt[1] & 1) else d0
    px = pt[0].to_bytes(32, "big")
    t = d ^ int.from_bytes(_tagged_hash("BIP0340/aux", aux), "big")
    k0 = int.from_bytes(_tagged_hash("BIP0340/nonce", t.to_bytes(32, "big"), px, msg), "big") % _SECP_N
    if k0 == 0:
        raise ValueError("keysig: BIP-340 nonce is zero")
    r_pt = _secp_mul(_SECP_G, k0)
    assert r_pt is not None
    k = _SECP_N - k0 if (r_pt[1] & 1) else k0
    rx = r_pt[0].to_bytes(32, "big")
    e = int.from_bytes(_tagged_hash("BIP0340/challenge", rx, px, msg), "big") % _SECP_N
    s = (k + e * d) % _SECP_N
    sig = rx + s.to_bytes(32, "big")
    if not _schnorr_verify(px, msg, sig):
        raise ValueError("keysig: BIP-340 self-check failed")
    return sig


def _schnorr_verify(pub: bytes, msg: bytes, sig: bytes) -> bool:
    if len(pub) != 32 or len(msg) != 32 or len(sig) != 64:
        return False
    pt = _lift_x(int.from_bytes(pub, "big"))
    if pt is None:
        return False
    r = int.from_bytes(sig[:32], "big")
    s = int.from_bytes(sig[32:], "big")
    if r >= _SECP_P or s >= _SECP_N:
        return False
    e = int.from_bytes(_tagged_hash("BIP0340/challenge", sig[:32], pub, msg), "big") % _SECP_N
    rp = _secp_add(_secp_mul(_SECP_G, s), _secp_mul(pt, (_SECP_N - e) % _SECP_N))
    return rp is not None and (rp[1] & 1) == 0 and rp[0] == r


# --- Public KeySig v1 API ---


def _secret_bytes(secret: bytes | str) -> bytes:
    raw = bytes.fromhex(secret) if isinstance(secret, str) else bytes(secret)
    if len(raw) != 32:
        raise ValueError(f"keysig: private key must be 32 bytes, got {len(raw)}")
    return raw


def body_sha256(body: bytes | str) -> str:
    raw = body.encode("utf-8") if isinstance(body, str) else body
    return hashlib.sha256(raw).hexdigest()


def canonical_string(
    method: str,
    host: str,
    path_and_query: str,
    body_sha256_hex: str,
    ts: int,
    nonce: str,
) -> str:
    pq = path_and_query or "/"
    return "\n".join(
        [
            VERSION,
            method.upper(),
            host.lower(),
            pq,
            body_sha256_hex,
            str(ts),
            nonce,
        ]
    )


def owner_canonical_string(agent_pub_hex: str, scope_host: str, issued_at: int) -> str:
    return "\n".join(["v1-owner", agent_pub_hex.lower(), scope_host.lower(), str(issued_at)])


def _signing_message(alg: str, canonical: str) -> bytes:
    raw = canonical.encode("utf-8")
    return hashlib.sha256(raw).digest() if alg == ALG_SCHNORR else raw


def derive_public_key(alg: str, secret: bytes | str) -> bytes:
    raw = _secret_bytes(secret)
    if alg == ALG_ED25519:
        return _ed25519_public_key(raw)
    if alg == ALG_SCHNORR:
        return _schnorr_public_key(raw)
    raise ValueError(f"keysig: unknown algorithm {alg!r}")


def sign_canonical(alg: str, secret: bytes | str, canonical: str, aux: bytes | None = None) -> bytes:
    raw = _secret_bytes(secret)
    msg = _signing_message(alg, canonical)
    if alg == ALG_ED25519:
        return _ed25519_sign(raw, msg)
    if alg == ALG_SCHNORR:
        return _schnorr_sign(raw, msg, aux if aux is not None else os.urandom(32))
    raise ValueError(f"keysig: unknown algorithm {alg!r}")


def verify_signature(alg: str, pub: bytes, sig: bytes, canonical: str) -> bool:
    if len(pub) != 32 or len(sig) != 64:
        return False
    msg = _signing_message(alg, canonical)
    if alg == ALG_ED25519:
        return _ed25519_verify(pub, msg, sig)
    if alg == ALG_SCHNORR:
        return _schnorr_verify(pub, msg, sig)
    return False


def format_header(
    alg: str,
    pub_hex: str,
    ts: int,
    nonce: str,
    body_sha256_hex: str,
    sig_hex: str,
) -> str:
    return (
        f'{SCHEME} {VERSION}, alg="{alg}", pub="{pub_hex.lower()}", ts="{ts}", '
        f'nonce="{nonce}", body_sha256="{body_sha256_hex.lower()}", sig="{sig_hex.lower()}"'
    )


def format_owner_attestation(
    alg: str,
    owner_pub_hex: str,
    scope_host: str,
    issued_at: int,
    sig_hex: str,
) -> str:
    return (
        f'{VERSION}, alg="{alg}", owner_pub="{owner_pub_hex.lower()}", '
        f'scope_host="{scope_host.lower()}", issued_at="{issued_at}", sig="{sig_hex.lower()}"'
    )


def sign_owner_attestation(
    alg: str,
    owner_secret: bytes | str,
    agent_pub_hex: str,
    scope_host: str,
    issued_at: int,
    aux: bytes | None = None,
) -> str:
    owner_pub = derive_public_key(alg, owner_secret)
    canon = owner_canonical_string(agent_pub_hex, scope_host, issued_at)
    sig = sign_canonical(alg, owner_secret, canon, aux)
    return format_owner_attestation(alg, owner_pub.hex(), scope_host, issued_at, sig.hex())


def _has_forbidden_token_char(s: str) -> bool:
    return any(ord(c) <= 0x20 or ord(c) >= 0x7F or c in '",\\' for c in s)


def _parse_quoted_params(text: str) -> dict[str, str]:
    out: dict[str, str] = {}
    rest = text.strip()
    if not rest:
        raise ValueError("keysig: empty parameter list")
    while rest:
        if "=" not in rest:
            raise ValueError("keysig: malformed parameter")
        key, after_eq = rest.split("=", 1)
        key = key.strip()
        if not key or _has_forbidden_token_char(key):
            raise ValueError(f"keysig: invalid parameter name {key!r}")
        if key in out:
            raise ValueError(f"keysig: duplicate parameter {key!r}")
        val_part = after_eq.strip()
        if not val_part.startswith('"'):
            raise ValueError(f"keysig: parameter {key!r} must be quoted")
        val_part = val_part[1:]
        end = val_part.find('"')
        if end < 0:
            raise ValueError(f"keysig: unterminated quote for {key!r}")
        val = val_part[:end]
        if "\r" in val or "\n" in val:
            raise ValueError(f"keysig: control character in {key!r}")
        out[key] = val
        tail = val_part[end + 1 :].strip()
        if not tail:
            break
        if not tail.startswith(","):
            raise ValueError(f"keysig: expected comma after {key!r}")
        rest = tail[1:].strip()
        if not rest:
            raise ValueError("keysig: trailing comma in header")
    return out


def _decode_fixed_lower_hex(raw: str, want_bytes: int, field: str) -> bytes:
    if len(raw) != want_bytes * 2 or raw != raw.lower():
        raise ValueError(f"keysig: {field} must be {want_bytes * 2} lowercase hex chars")
    return bytes.fromhex(raw)


@dataclass(frozen=True, slots=True)
class ParsedHeader:
    version: str
    alg: str
    pub_hex: str
    pub: bytes
    ts: int
    nonce: str
    body_sha256: str
    sig_hex: str
    sig: bytes


@dataclass(frozen=True, slots=True)
class ParsedOwnerAttestation:
    version: str
    alg: str
    owner_pub_hex: str
    owner_pub: bytes
    scope_host: str
    issued_at: int
    sig_hex: str
    sig: bytes


def parse_header(raw: str) -> ParsedHeader:
    s = raw.strip()
    if len(s) <= len(SCHEME) or s[: len(SCHEME)].lower() != SCHEME.lower() or s[len(SCHEME)] not in (" ", "\t"):
        raise ValueError("keysig: Authorization header does not use KeySig scheme")
    rest = s[len(SCHEME) :].strip()
    if "," not in rest:
        raise ValueError("keysig: missing version or parameters")
    ver, param_str = rest.split(",", 1)
    ver = ver.strip()
    if ver != VERSION:
        raise ValueError(f"keysig: unsupported version {ver!r}")
    params = _parse_quoted_params(param_str)
    required = ("alg", "pub", "ts", "nonce", "body_sha256", "sig")
    if len(params) != len(required) or any(k not in params for k in required):
        raise ValueError("keysig: missing or extra parameters")
    alg = params["alg"]
    if alg not in (ALG_ED25519, ALG_SCHNORR):
        raise ValueError(f"keysig: unknown algorithm {alg!r}")
    pub = _decode_fixed_lower_hex(params["pub"], 32, "pub")
    ts = int(params["ts"])
    nonce = params["nonce"]
    if not nonce or len(nonce) > 128 or _has_forbidden_token_char(nonce):
        raise ValueError("keysig: invalid nonce")
    _decode_fixed_lower_hex(params["body_sha256"], 32, "body_sha256")
    sig = _decode_fixed_lower_hex(params["sig"], 64, "sig")
    return ParsedHeader(
        version=ver,
        alg=alg,
        pub_hex=params["pub"],
        pub=pub,
        ts=ts,
        nonce=nonce,
        body_sha256=params["body_sha256"],
        sig_hex=params["sig"],
        sig=sig,
    )


def parse_owner_attestation(raw: str) -> ParsedOwnerAttestation:
    s = raw.strip()
    if "," not in s:
        raise ValueError("keysig: malformed owner attestation")
    ver, param_str = s.split(",", 1)
    ver = ver.strip()
    if ver != VERSION:
        raise ValueError(f"keysig: unsupported owner attestation version {ver!r}")
    params = _parse_quoted_params(param_str)
    required = ("alg", "owner_pub", "scope_host", "issued_at", "sig")
    if len(params) != len(required) or any(k not in params for k in required):
        raise ValueError("keysig: owner attestation missing or extra parameters")
    alg = params["alg"]
    if alg not in (ALG_ED25519, ALG_SCHNORR):
        raise ValueError(f"keysig: unknown owner attestation algorithm {alg!r}")
    owner_pub = _decode_fixed_lower_hex(params["owner_pub"], 32, "owner_pub")
    scope_host = params["scope_host"].strip().lower()
    if not scope_host or _has_forbidden_token_char(scope_host):
        raise ValueError("keysig: invalid scope_host")
    issued_at = int(params["issued_at"])
    sig = _decode_fixed_lower_hex(params["sig"], 64, "sig")
    return ParsedOwnerAttestation(
        version=ver,
        alg=alg,
        owner_pub_hex=params["owner_pub"],
        owner_pub=owner_pub,
        scope_host=scope_host,
        issued_at=issued_at,
        sig_hex=params["sig"],
        sig=sig,
    )


def with_keypair_signer(
    private_key: bytes | str,
    *,
    algorithm: str = ALG_ED25519,
    voucher: str | Callable[[], str] | None = None,
    owner_attestation: str | Callable[[str], str] | None = None,
    clock: Callable[[], float] | None = None,
    nonce: Callable[[], str] | None = None,
    aux: bytes | None = None,
) -> Callable[[str, str, bytes], dict[str, str]]:
    """Return a request signer callback compatible with generated Python SDKs (#929)."""
    secret = _secret_bytes(private_key)
    pub_hex = derive_public_key(algorithm, secret).hex()
    clock_fn = clock or time.time
    nonce_fn = nonce or (lambda: str(uuid.uuid4()))

    def _sign(method: str, raw_url: str, body: bytes) -> dict[str, str]:
        parts = urlsplit(raw_url)
        host = parts.netloc.lower()
        if not host:
            raise ValueError(f"keysig: url {raw_url!r} has no host")
        pq = parts.path or "/"
        if parts.query:
            pq = f"{pq}?{parts.query}"
        ts = int(clock_fn())
        n = nonce_fn()
        digest = body_sha256(body)
        canon = canonical_string(method, host, pq, digest, ts, n)
        sig = sign_canonical(algorithm, secret, canon, aux)
        headers: dict[str, str] = {
            HEADER_AUTHORIZATION: format_header(algorithm, pub_hex, ts, n, digest, sig.hex())
        }
        if voucher is not None:
            tok = voucher() if callable(voucher) else voucher
            if tok and tok.strip():
                headers[HEADER_VOUCHER] = tok.strip()
        if owner_attestation is not None:
            att = owner_attestation(host) if callable(owner_attestation) else owner_attestation
            if att and att.strip():
                headers[HEADER_OWNER_ATTESTATION] = att.strip()
        return headers

    return _sign


__all__: list[Any] = [
    "ALG_ED25519",
    "ALG_SCHNORR",
    "EMPTY_BODY_SHA256",
    "HEADER_AUTHORIZATION",
    "HEADER_OWNER_ATTESTATION",
    "HEADER_VOUCHER",
    "ParsedHeader",
    "ParsedOwnerAttestation",
    "SCHEME",
    "VERSION",
    "body_sha256",
    "canonical_string",
    "derive_public_key",
    "format_header",
    "format_owner_attestation",
    "owner_canonical_string",
    "parse_header",
    "parse_owner_attestation",
    "sign_canonical",
    "sign_owner_attestation",
    "verify_signature",
    "with_keypair_signer",
]
