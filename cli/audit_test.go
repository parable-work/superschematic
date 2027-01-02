package cli

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/auditverify"
)

func TestAuditVerifySharedVectorsAndTamperDetection(t *testing.T) {
	vectorsPath := filepath.Join("..", "testdata", "audit_vectors.json")
	raw, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatalf("read shared vectors: %v", err)
	}
	var vectors struct {
		Signing struct {
			PublicKeyPEM string `json:"publicKeyPem"`
			KeyID        string `json:"keyId"`
		} `json:"signing"`
		ExportBundle auditverify.ChainExportBundle `json:"exportBundle"`
		Receipt      auditverify.DecisionReceipt   `json:"receipt"`
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatalf("unmarshal vectors: %v", err)
	}

	tmp := t.TempDir()
	pubFile := filepath.Join(tmp, "audit.pub.pem")
	if err := os.WriteFile(pubFile, []byte(vectors.Signing.PublicKeyPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	exportFile := filepath.Join(tmp, "export.json")
	exportBytes, err := json.MarshalIndent(vectors.ExportBundle, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exportFile, exportBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	receiptFile := filepath.Join(tmp, "receipt.json")
	receiptBytes, err := json.MarshalIndent(vectors.Receipt, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(receiptFile, receiptBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Valid signed chain export verifies offline via CLI command.
	t.Run("valid_chain_export", func(t *testing.T) {
		var out bytes.Buffer
		cmd := New(Config{})
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"audit", "verify", exportFile, "--pubkey", pubFile})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("expected valid export to verify: %v", err)
		}
		if !strings.Contains(out.String(), "OK audit chain verified") || !strings.Contains(out.String(), vectors.Signing.KeyID) {
			t.Fatalf("unexpected stdout: %s", out.String())
		}
	})

	// 2. Valid signed decision receipt verifies offline via CLI command.
	t.Run("valid_decision_receipt", func(t *testing.T) {
		var out bytes.Buffer
		cmd := New(Config{})
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"audit", "verify", receiptFile, "--pubkey", pubFile, "--json"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("expected valid receipt to verify: %v", err)
		}
		var parsed auditVerifyOutput
		if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
			t.Fatalf("parse json output: %v", err)
		}
		if !parsed.OK || parsed.Kind != "decisionReceipt" || !parsed.Signed || parsed.KeyID != vectors.Signing.KeyID {
			t.Fatalf("unexpected json summary: %+v", parsed)
		}
	})

	t.Run("custom_key_id_reports_verified_thumbprint", func(t *testing.T) {
		// Signer's keyId override is a label outside the signed body.
		receipt := vectors.Receipt
		receipt.KeyID = "ops-2026"
		raw, err := json.Marshal(receipt)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(tmp, "custom-label.json")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		other := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)).Public().(ed25519.PublicKey)
		var out bytes.Buffer
		cmd := New(Config{})
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"audit", "verify", path, "--pubkey", base64.RawURLEncoding.EncodeToString(other), "--pubkey", pubFile, "--json"})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		var summary auditVerifyOutput
		if err := json.Unmarshal(out.Bytes(), &summary); err != nil {
			t.Fatal(err)
		}
		if !summary.OK || !summary.Signed || summary.KeyID != vectors.Signing.KeyID {
			t.Fatalf("verified with the wrong key: %+v", summary)
		}
	})

	// 3. Tamper: modify payload at seq=2 -> pinpoints (scope_id, seq=2).
	t.Run("tamper_payload", func(t *testing.T) {
		tampered := vectors.ExportBundle
		tampered.Entries = append([]auditverify.ChainEntry(nil), vectors.ExportBundle.Entries...)
		tampered.Entries[1].Payload = json.RawMessage(`{"action":"tampered"}`)
		p := filepath.Join(tmp, "tamper_payload.json")
		b, _ := json.Marshal(tampered)
		_ = os.WriteFile(p, b, 0o600)

		err := runAuditVerify(&bytes.Buffer{}, p, []string{pubFile}, false)
		if err == nil {
			t.Fatal("expected tamper error")
		}
		if !strings.Contains(err.Error(), "scope_id="+tampered.ScopeID) || !strings.Contains(err.Error(), "seq=2") {
			t.Fatalf("expected error pinpointing (scope_id=%s, seq=2), got: %v", tampered.ScopeID, err)
		}
	})

	// 4. Tamper: reorder rows -> pinpoints sequence mismatch.
	t.Run("tamper_reorder", func(t *testing.T) {
		tampered := vectors.ExportBundle
		tampered.Entries = append([]auditverify.ChainEntry(nil), vectors.ExportBundle.Entries...)
		tampered.Entries[0], tampered.Entries[1] = tampered.Entries[1], tampered.Entries[0]
		p := filepath.Join(tmp, "tamper_reorder.json")
		b, _ := json.Marshal(tampered)
		_ = os.WriteFile(p, b, 0o600)

		err := runAuditVerify(&bytes.Buffer{}, p, []string{pubFile}, false)
		if err == nil || !strings.Contains(err.Error(), "expected seq=1") {
			t.Fatalf("expected seq=1 reorder failure, got: %v", err)
		}
	})

	// 5. Tamper: delete middle row (keep seq=1 and seq=3, drop seq=2) -> pinpoints gap at seq=2.
	t.Run("tamper_delete_middle", func(t *testing.T) {
		e2 := vectors.ExportBundle.Entries[1]
		e3Payload := json.RawMessage(`{"action":"deploy","ok":true}`)
		e3Hash, err := auditverify.ComputeEntryHashRaw(e2.ScopeID, 3, e2.EntryHash, e2.CreatedAtMicros+1000, e3Payload)
		if err != nil {
			t.Fatal(err)
		}
		e3 := auditverify.ChainEntry{
			ScopeID:         e2.ScopeID,
			Seq:             3,
			PrevHash:        e2.EntryHash,
			EntryHash:       e3Hash,
			CreatedAtMicros: e2.CreatedAtMicros + 1000,
			Payload:         e3Payload,
		}
		tampered := vectors.ExportBundle
		tampered.Entries = []auditverify.ChainEntry{
			vectors.ExportBundle.Entries[0],
			e3,
		}
		p := filepath.Join(tmp, "tamper_gap.json")
		b, _ := json.Marshal(tampered)
		_ = os.WriteFile(p, b, 0o600)

		err = runAuditVerify(&bytes.Buffer{}, p, []string{pubFile}, false)
		if err == nil || !strings.Contains(err.Error(), "expected seq=2") {
			t.Fatalf("expected seq=2 gap failure, got: %v", err)
		}
	})

	// 6. Tamper: lift row from another scope -> pinpoints scope mismatch.
	t.Run("tamper_cross_scope_lift", func(t *testing.T) {
		tampered := vectors.ExportBundle
		tampered.Entries = append([]auditverify.ChainEntry(nil), vectors.ExportBundle.Entries...)
		tampered.Entries[1].ScopeID = "tenant-other"
		p := filepath.Join(tmp, "tamper_scope.json")
		b, _ := json.Marshal(tampered)
		_ = os.WriteFile(p, b, 0o600)

		err := runAuditVerify(&bytes.Buffer{}, p, []string{pubFile}, false)
		if err == nil || !strings.Contains(err.Error(), "scope_id=tenant-other") || !strings.Contains(err.Error(), "seq=2") {
			t.Fatalf("expected scope mismatch at seq=2, got: %v", err)
		}
	})

	// 7. Wrong public key fails; key rotation with two pubkeys succeeds.
	t.Run("wrong_key_and_key_rotation", func(t *testing.T) {
		otherPriv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x99}, 32))
		otherPub := otherPriv.Public().(ed25519.PublicKey)
		der, _ := x509.MarshalPKIXPublicKey(otherPub)
		otherPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
		otherPubFile := filepath.Join(tmp, "other.pub.pem")
		_ = os.WriteFile(otherPubFile, []byte(otherPEM), 0o600)

		if err := runAuditVerify(&bytes.Buffer{}, exportFile, []string{otherPubFile}, false); err == nil {
			t.Fatal("expected failure with wrong public key")
		}
		// Passing both rotated keys succeeds by matching keyId.
		if err := runAuditVerify(&bytes.Buffer{}, exportFile, []string{otherPubFile, pubFile}, false); err != nil {
			t.Fatalf("expected key rotation with 2 pubkeys to verify: %v", err)
		}

		// Also verify array of receipts (accepted + refused signed by rotated key).
		refusedBody := vectors.Receipt.Body()
		refusedBody.ID = "rcpt_refused_99"
		refusedBody.Outcome = "refused"
		refusedDigest, err := auditverify.ComputeReceiptDigest(refusedBody)
		if err != nil {
			t.Fatal(err)
		}
		refusedSig := base64.RawURLEncoding.EncodeToString(ed25519.Sign(otherPriv, []byte(refusedDigest)))
		refusedRcpt := auditverify.DecisionReceipt{
			Kind:             "decisionReceipt",
			ID:               refusedBody.ID,
			ScopeID:          refusedBody.ScopeID,
			TargetType:       refusedBody.TargetType,
			TargetID:         refusedBody.TargetID,
			Operation:        refusedBody.Operation,
			Outcome:          refusedBody.Outcome,
			RuleSnapshot:     refusedBody.RuleSnapshot,
			EvidenceSnapshot: refusedBody.EvidenceSnapshot,
			ActorID:          refusedBody.ActorID,
			ActingForID:      refusedBody.ActingForID,
			CreatedAtMicros:  refusedBody.CreatedAtMicros,
			ReceiptDigest:    refusedDigest,
			Signature:        refusedSig,
			KeyID:            auditverify.Ed25519KeyID(otherPub),
		}
		listPath := filepath.Join(tmp, "receipts.json")
		listBytes, _ := json.Marshal([]auditverify.DecisionReceipt{vectors.Receipt, refusedRcpt})
		_ = os.WriteFile(listPath, listBytes, 0o600)

		var out bytes.Buffer
		if err := runAuditVerify(&out, listPath, []string{pubFile, otherPubFile}, false); err != nil {
			t.Fatalf("expected receipts array across rotated keys to verify: %v", err)
		}
		if !strings.Contains(out.String(), "OK 2 decision receipts verified") {
			t.Fatalf("unexpected output: %s", out.String())
		}
	})
}
