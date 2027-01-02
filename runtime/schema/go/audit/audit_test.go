package audit_test

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/parable-work/superschematic/ir/auditchain"
	"github.com/parable-work/superschematic/runtime/schema/go/audit"
)

func TestStoragePrecision(t *testing.T) {
	ts := time.Date(2025, 1, 1, 0, 0, 0, 123_456_789, time.UTC)
	micros := audit.ToStoragePrecision(ts)
	if micros != 1_735_689_600_123_456 {
		t.Fatalf("unexpected micros: %d", micros)
	}
	formatted := audit.FormatUTCMicros(micros)
	if formatted != "2025-01-01T00:00:00.123456Z" {
		t.Fatalf("unexpected formatted timestamp: %s", formatted)
	}
	parsed, err := audit.ParseUTCMicros("2025-01-01T00:00:00.123456789Z")
	if err != nil || parsed != micros {
		t.Fatalf("ParseUTCMicros mismatch: got %d, err=%v", parsed, err)
	}
}

func TestTamperDetectionPinpointsScopeAndSeq(t *testing.T) {
	scope := "ws-alpha"
	t1 := int64(1_735_689_600_000_000)
	t2 := int64(1_735_689_601_000_000)
	t3 := int64(1_735_689_602_000_000)
	p1 := json.RawMessage(`{"action":"create","target":"doc-1"}`)
	p2 := json.RawMessage(`{"action":"approve","target":"doc-1"}`)
	p3 := json.RawMessage(`{"action":"release","target":"doc-1"}`)

	h1, err := audit.ComputeEntryHashValue(scope, 1, audit.GenesisHash, t1, p1)
	if err != nil {
		t.Fatal(err)
	}
	h2, err := audit.ComputeEntryHashValue(scope, 2, h1, t2, p2)
	if err != nil {
		t.Fatal(err)
	}
	h3, err := audit.ComputeEntryHashValue(scope, 3, h2, t3, p3)
	if err != nil {
		t.Fatal(err)
	}

	chain := []audit.ChainEntry{
		{ScopeID: scope, Seq: 1, PrevHash: audit.GenesisHash, EntryHash: h1, CreatedAtMicros: t1, Payload: p1},
		{ScopeID: scope, Seq: 2, PrevHash: h1, EntryHash: h2, CreatedAtMicros: t2, Payload: p2},
		{ScopeID: scope, Seq: 3, PrevHash: h2, EntryHash: h3, CreatedAtMicros: t3, Payload: p3},
	}

	res, err := audit.VerifyChain(chain, audit.VerifyChainOptions{})
	if err != nil {
		t.Fatalf("expected valid chain, got %v", err)
	}
	if res.EntryCount != 3 || res.HeadSeq != 3 || res.HeadHash != h3 {
		t.Fatalf("unexpected verification result: %+v", res)
	}

	// 1. Modify payload of seq 2.
	mod := append([]audit.ChainEntry(nil), chain...)
	mod[1].Payload = json.RawMessage(`{"action":"tampered","target":"doc-1"}`)
	_, err = audit.VerifyChain(mod, audit.VerifyChainOptions{})
	var te *audit.TamperError
	if !errors.As(err, &te) || te.Kind != "entry_hash_mismatch" || te.ScopeID != scope || te.Seq != 2 {
		t.Fatalf("expected entry_hash_mismatch at (%s, 2), got %v", scope, err)
	}

	// 2. Reorder seq 2 and seq 3.
	reordered := append([]audit.ChainEntry(nil), chain...)
	reordered[1], reordered[2] = reordered[2], reordered[1]
	_, err = audit.VerifyChain(reordered, audit.VerifyChainOptions{})
	if !errors.As(err, &te) || te.Kind != "sequence_mismatch" || te.ScopeID != scope || te.Seq != 3 {
		t.Fatalf("expected sequence_mismatch at (%s, 3), got %v", scope, err)
	}

	// 3. Delete middle row (seq 2).
	deleted := []audit.ChainEntry{chain[0], chain[2]}
	_, err = audit.VerifyChain(deleted, audit.VerifyChainOptions{})
	if !errors.As(err, &te) || te.Kind != "sequence_mismatch" || te.ScopeID != scope || te.Seq != 3 {
		t.Fatalf("expected sequence_mismatch at (%s, 3), got %v", scope, err)
	}

	// 4. Cross-scope lift: move row 1 into ws-beta keeping hash.
	lifted := []audit.ChainEntry{chain[0]}
	lifted[0].ScopeID = "ws-beta"
	_, err = audit.VerifyChain(lifted, audit.VerifyChainOptions{ExpectedScopeID: "ws-beta"})
	if !errors.As(err, &te) || te.Kind != "entry_hash_mismatch" || te.ScopeID != "ws-beta" || te.Seq != 1 {
		t.Fatalf("expected entry_hash_mismatch at (ws-beta, 1), got %v", err)
	}
}

func TestSharedCrossLanguageVectors(t *testing.T) {
	path := filepath.Join("..", "..", "..", "..", "testdata", "audit_vectors.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read shared vectors %s: %v", path, err)
	}
	var doc struct {
		CanonicalJSON []struct {
			Input    json.RawMessage `json:"input"`
			Expected string          `json:"expected"`
		} `json:"canonicalJson"`
		EntryHashes []struct {
			ScopeID          string          `json:"scopeId"`
			Seq              int64           `json:"seq"`
			PrevHash         string          `json:"prevHash"`
			CreatedAtMicros  int64           `json:"createdAtMicros"`
			Payload          json.RawMessage `json:"payload"`
			CanonicalPayload string          `json:"canonicalPayload"`
			EntryHash        string          `json:"entryHash"`
		} `json:"entryHashes"`
		Signing struct {
			SeedHex      string `json:"seedHex"`
			KeyID        string `json:"keyId"`
			PublicKeyPEM string `json:"publicKeyPem"`
		} `json:"signing"`
		Receipt      audit.DecisionReceipt   `json:"receipt"`
		ExportBundle audit.ChainExportBundle `json:"exportBundle"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal vectors: %v", err)
	}

	for i, tc := range doc.CanonicalJSON {
		got, err := audit.CanonicalJSON(tc.Input)
		if err != nil {
			t.Fatalf("canonicalJson[%d]: %v", i, err)
		}
		if got != tc.Expected {
			t.Fatalf("canonicalJson[%d]: got %s, want %s", i, got, tc.Expected)
		}
	}

	for i, tc := range doc.EntryHashes {
		gotCanon, err := audit.CanonicalJSON(tc.Payload)
		if err != nil {
			t.Fatalf("entryHashes[%d] canonical: %v", i, err)
		}
		if gotCanon != tc.CanonicalPayload {
			t.Fatalf("entryHashes[%d] canonical payload: got %s, want %s", i, gotCanon, tc.CanonicalPayload)
		}
		gotHash := audit.ComputeEntryHash(tc.ScopeID, tc.Seq, tc.PrevHash, tc.CreatedAtMicros, gotCanon)
		if gotHash != tc.EntryHash {
			t.Fatalf("entryHashes[%d] hash: got %s, want %s", i, gotHash, tc.EntryHash)
		}
	}

	signer, err := audit.ParseSigner(doc.Signing.SeedHex)
	if err != nil {
		t.Fatalf("ParseSigner: %v", err)
	}
	if signer.KeyID() != doc.Signing.KeyID {
		t.Fatalf("keyId mismatch: got %s, want %s", signer.KeyID(), doc.Signing.KeyID)
	}
	pub, err := audit.ParsePublicKey(doc.Signing.PublicKeyPEM)
	if err != nil {
		t.Fatalf("ParsePublicKey: %v", err)
	}
	if err := audit.VerifyReceipt(doc.Receipt, pub); err != nil {
		t.Fatalf("VerifyReceipt: %v", err)
	}
	if _, err := audit.VerifyExport(doc.ExportBundle, pub); err != nil {
		t.Fatalf("VerifyExport: %v", err)
	}
}

func TestSignerWithKeyIDInteroperability(t *testing.T) {
	signer, err := audit.NewSignerFromSeed(make([]byte, ed25519.SeedSize))
	if err != nil {
		t.Fatal(err)
	}
	labeled := signer.WithKeyID("ops-2026")
	other, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	keys := []ed25519.PublicKey{other, signer.PublicKey()}
	receipt, err := labeled.SignReceipt(audit.DecisionReceiptBody{ID: "decision-1", ScopeID: "west", Outcome: "accepted"})
	if err != nil {
		t.Fatal(err)
	}
	if id, err := auditchain.VerifyReceipt(receipt, keys); err != nil || id != signer.KeyID() || receipt.KeyID != "ops-2026" {
		t.Fatalf("verified receipt key %q, %v", id, err)
	}
	if err := audit.VerifyReceipt(receipt, keys...); err != nil {
		t.Fatal(err)
	}
	receipt.KeyID = audit.Ed25519KeyID(other)
	if err := audit.VerifyReceipt(receipt, keys...); err == nil {
		t.Fatal("receipt verified despite a mismatched recognized key ID")
	}
	receipt.Signature = ""
	if err := audit.VerifyReceipt(receipt, keys...); err == nil {
		t.Fatal("missing receipt signature accepted with trusted keys")
	}
	if err := audit.VerifyReceipt(receipt); err != nil {
		t.Fatalf("digest-only verification: %v", err)
	}
	receipt.Outcome = "refused"
	if err := audit.VerifyReceipt(receipt); err == nil {
		t.Fatal("digest-only verification accepted a modified receipt")
	}

	cp, err := labeled.SignCheckpoint(audit.ChainCheckpointBody{ScopeID: "west", Table: "orders", HeadHash: audit.GenesisHash})
	if err != nil {
		t.Fatal(err)
	}
	bundle := auditchain.ChainExportBundle{ScopeID: cp.ScopeID, Table: cp.Table, Checkpoint: cp}
	if result, err := audit.VerifyExport(bundle, keys...); err != nil || result.HeadHash != audit.GenesisHash {
		t.Fatalf("labeled checkpoint: %+v, %v", result, err)
	}
	bundle.Checkpoint.KeyID = audit.Ed25519KeyID(other)
	if _, err := audit.VerifyExport(bundle, keys...); err == nil {
		t.Fatal("checkpoint verified despite a mismatched recognized key ID")
	}
}
