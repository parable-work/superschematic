from __future__ import annotations

import json
from pathlib import Path

import pytest

from superschematic_schema_runtime import keysig

VECTORS_PATH = (
    Path(__file__).resolve().parents[3] / "http" / "testdata" / "keysig" / "vectors.json"
)


def _load_vectors() -> dict:
    return json.loads(VECTORS_PATH.read_text(encoding="utf-8"))


@pytest.mark.parametrize("vec", _load_vectors()["request_vectors"], ids=lambda v: v["name"])
def test_request_golden_vectors(vec: dict) -> None:
    pub = keysig.derive_public_key(vec["alg"], vec["secret_hex"])
    assert pub.hex() == vec["pub_hex"]

    digest = keysig.body_sha256(vec["body_utf8"])
    assert digest == vec["body_sha256"]

    canon = keysig.canonical_string(
        vec["method"],
        vec["host"],
        vec["path_and_query"],
        digest,
        vec["ts"],
        vec["nonce"],
    )
    assert canon == vec["canonical"]

    aux = bytes.fromhex(vec["aux_hex"]) if vec.get("aux_hex") else None
    sig = keysig.sign_canonical(vec["alg"], vec["secret_hex"], canon, aux)
    assert sig.hex() == vec["sig_hex"]

    hdr = keysig.format_header(
        vec["alg"], pub.hex(), vec["ts"], vec["nonce"], digest, sig.hex()
    )
    assert hdr == vec["authorization_header"]

    parsed = keysig.parse_header(hdr)
    assert keysig.verify_signature(parsed.alg, parsed.pub, parsed.sig, canon)

    # Also verify with_keypair_signer produces the identical header.
    signer = keysig.with_keypair_signer(
        vec["secret_hex"],
        algorithm=vec["alg"],
        clock=lambda: float(vec["ts"]),
        nonce=lambda: vec["nonce"],
        aux=aux,
    )
    headers = signer(
        vec["method"],
        f"https://{vec['host']}{vec['path_and_query']}",
        vec["body_utf8"].encode("utf-8"),
    )
    assert headers["Authorization"] == vec["authorization_header"]


@pytest.mark.parametrize(
    "vec", _load_vectors()["owner_attestation_vectors"], ids=lambda v: v["name"]
)
def test_owner_attestation_golden_vectors(vec: dict) -> None:
    aux = bytes.fromhex(vec["aux_hex"]) if vec.get("aux_hex") else None
    hdr = keysig.sign_owner_attestation(
        vec["alg"],
        vec["owner_secret_hex"],
        vec["agent_pub_hex"],
        vec["scope_host"],
        vec["issued_at"],
        aux,
    )
    assert hdr == vec["header_value"]
    att = keysig.parse_owner_attestation(hdr)
    canon = keysig.owner_canonical_string(vec["agent_pub_hex"], att.scope_host, att.issued_at)
    assert canon == vec["canonical"]
    assert keysig.verify_signature(att.alg, att.owner_pub, att.sig, canon)


@pytest.mark.parametrize("bad", _load_vectors()["invalid_headers"], ids=lambda v: v["name"])
def test_invalid_headers_rejected(bad: dict) -> None:
    with pytest.raises(ValueError):
        keysig.parse_header(bad["header"])
