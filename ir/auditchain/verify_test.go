package auditchain

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestKeyFormatsAndSignatureSelection(t *testing.T) {
	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x42}, ed25519.SeedSize))
	pub := priv.Public().(ed25519.PublicKey)
	other := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)).Public().(ed25519.PublicKey)
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range []string{
		hex.EncodeToString(pub), base64.RawURLEncoding.EncodeToString(pub),
		base64.StdEncoding.EncodeToString(pub), base64.URLEncoding.EncodeToString(der),
	} {
		got, err := ParsePublicKey(" " + spec + "\n")
		if err != nil || !got.Equal(pub) {
			t.Fatalf("public key round trip: %v", err)
		}
	}
	if _, err := ParsePublicKey("invalid"); err == nil {
		t.Fatal("accepted invalid public key")
	}

	keys := []ed25519.PublicKey{other, pub}
	thumbprint := Ed25519KeyID(pub)
	sig := base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, []byte(GenesisHash)))
	for _, label := range []string{"", "ops-2026", thumbprint} {
		got, err := VerifyDigestSignature(GenesisHash, sig, label, keys)
		if err != nil || got != thumbprint {
			t.Fatalf("keyId %q verified as %q, %v", label, got, err)
		}
	}
	for _, tc := range []struct {
		name, label, signature string
		trusted                []ed25519.PublicKey
	}{
		{"pinned to wrong key", Ed25519KeyID(other), sig, keys},
		{"untrusted signer", "ops-2026", sig, keys[:1]},
		{"malformed key", "ops-2026", sig, []ed25519.PublicKey{nil}},
		{"missing signature", "", "", keys},
		{"malformed signature", thumbprint, "!", keys},
		{"short signature", thumbprint, "AQ", keys},
		{"wrong signature", "ops-2026", base64.RawURLEncoding.EncodeToString(make([]byte, ed25519.SignatureSize)), keys},
	} {
		if id, err := VerifyDigestSignature(GenesisHash, tc.signature, tc.label, tc.trusted); err == nil || id != "" {
			t.Errorf("%s: verified as %q, %v", tc.name, id, err)
		}
	}
}

func TestPartialExport(t *testing.T) {
	priv := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	pub := priv.Public().(ed25519.PublicKey)
	keys := []ed25519.PublicKey{pub}
	for _, anchor := range []string{strings.Repeat("a", 64), ""} {
		prev := anchor
		if prev == "" {
			prev = GenesisHash
		}
		entry := ChainEntry{ScopeID: "west", Seq: 8, PrevHash: prev, Payload: json.RawMessage("null")}
		entry.EntryHash = ComputeEntryHash(entry.ScopeID, entry.Seq, prev, 0, "null")
		cp := SignedChainCheckpoint{Table: "orders", ScopeID: entry.ScopeID, HeadSeq: entry.Seq,
			HeadHash: entry.EntryHash, EntryCount: 1, KeyID: "ops-2026"}
		digest, err := ComputeCheckpointDigest(cp.Body())
		if err != nil {
			t.Fatal(err)
		}
		cp.CheckpointDigest = digest
		cp.Signature = base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, []byte(digest)))
		bundle := ChainExportBundle{Table: cp.Table, ScopeID: cp.ScopeID, AnchorPrevHash: anchor, Entries: []ChainEntry{entry}, Checkpoint: cp}

		got, id, err := VerifyExport(bundle, keys)
		if err != nil || id != Ed25519KeyID(pub) || got.HeadHash != entry.EntryHash || got.HeadSeq != 8 || got.EntryCount != 1 {
			t.Fatalf("partial export: %+v, key %q, %v", got, id, err)
		}
		// The direct chain API still expects sequence one by default.
		if _, err := VerifyChain(bundle.Entries, VerifyChainOptions{AnchorPrevHash: anchor}); err == nil {
			t.Fatal("VerifyChain accepted a gap without an explicit StartSeq")
		}
		if anchor != "" {
			unanchored := bundle
			unanchored.AnchorPrevHash = ""
			var tamper *TamperError
			if _, _, err := VerifyExport(unanchored, keys); !errors.As(err, &tamper) || tamper.Kind != "sequence_mismatch" {
				t.Fatalf("missing anchor: %v", err)
			}
		}
		wrongSig := base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, []byte(GenesisHash)))
		for _, tc := range []struct {
			name   string
			change func(*ChainExportBundle)
		}{
			{"wrong anchor", func(b *ChainExportBundle) { b.AnchorPrevHash = strings.Repeat("b", 64) }},
			{"wrong count", func(b *ChainExportBundle) { b.Checkpoint.EntryCount++ }},
			{"wrong table", func(b *ChainExportBundle) { b.Table = "other" }},
			{"wrong scope", func(b *ChainExportBundle) { b.ScopeID = "other" }},
			{"wrong head", func(b *ChainExportBundle) { b.Checkpoint.HeadHash = GenesisHash }},
			{"wrong digest", func(b *ChainExportBundle) { b.Checkpoint.ExportedAtMicros++ }},
			{"missing signature", func(b *ChainExportBundle) { b.Checkpoint.Signature = "" }},
			{"wrong signature", func(b *ChainExportBundle) { b.Checkpoint.Signature = wrongSig }},
		} {
			changed := bundle
			tc.change(&changed)
			if _, id, err := VerifyExport(changed, keys); err == nil || id != "" {
				t.Errorf("%s: verified as %q, %v", tc.name, id, err)
			}
		}
		bundle.Checkpoint.Signature = ""
		if _, id, err := VerifyExport(bundle, nil); err != nil || id != "" {
			t.Fatalf("digest-only verification: key %q, %v", id, err)
		}
	}
}

func TestEmptyReceiptSnapshotsAreNull(t *testing.T) {
	want, err := ComputeReceiptDigest(DecisionReceiptBody{RuleSnapshot: json.RawMessage("null"), EvidenceSnapshot: json.RawMessage("null")})
	if err != nil {
		t.Fatal(err)
	}
	got, err := ComputeReceiptDigest(DecisionReceiptBody{RuleSnapshot: json.RawMessage{}, EvidenceSnapshot: json.RawMessage{}})
	if err != nil || got != want {
		t.Fatalf("zero-length snapshot digest = %q, %v; want %q", got, err, want)
	}
}
