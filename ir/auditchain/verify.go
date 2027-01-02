package auditchain

import (
	"crypto/ed25519"
	"errors"
	"fmt"
)

// VerifyReceipt checks the receipt digest and, if keys are supplied, the
// signature. The returned key ID identifies the key that verified it.
func VerifyReceipt(receipt DecisionReceipt, pubKeys []ed25519.PublicKey) (string, error) {
	expected, err := ComputeReceiptDigest(receipt.Body())
	if err != nil {
		return "", err
	}
	if receipt.ReceiptDigest != expected {
		return "", fmt.Errorf("receipt digest mismatch (expected %s, got %s)", expected, receipt.ReceiptDigest)
	}
	if len(pubKeys) > 0 && receipt.Signature == "" {
		return "", errors.New("missing Ed25519 signature on decision receipt")
	}
	return VerifyDigestSignature(expected, receipt.Signature, receipt.KeyID, pubKeys)
}

// VerifyExport checks the chain and checkpoint against each other, then
// verifies the checkpoint digest and, if keys are supplied, its signature.
func VerifyExport(bundle ChainExportBundle, pubKeys []ed25519.PublicKey) (ChainVerificationResult, string, error) {
	opts := VerifyChainOptions{ExpectedScopeID: bundle.ScopeID, AnchorPrevHash: bundle.AnchorPrevHash}
	// A partial export starts at the first exported sequence. Without an
	// explicit anchor its first link must be genesis. Otherwise retain the
	// sequence-one diagnostic for a missing or reordered leading entry.
	if len(bundle.Entries) > 0 && (bundle.AnchorPrevHash != "" || bundle.Entries[0].PrevHash == GenesisHash) {
		opts.StartSeq = bundle.Entries[0].Seq
	}
	verified, err := VerifyChain(bundle.Entries, opts)
	if err != nil {
		return ChainVerificationResult{}, "", err
	}
	cp := bundle.Checkpoint
	if cp.Table != bundle.Table {
		return ChainVerificationResult{}, "", fmt.Errorf("checkpoint table mismatch (%s != %s)", cp.Table, bundle.Table)
	}
	if cp.ScopeID != bundle.ScopeID {
		return ChainVerificationResult{}, "", fmt.Errorf("checkpoint scopeId mismatch (%s != %s)", cp.ScopeID, bundle.ScopeID)
	}
	if cp.ScopeID != verified.ScopeID {
		return ChainVerificationResult{}, "", fmt.Errorf("checkpoint scopeId mismatch (%s != %s)", cp.ScopeID, verified.ScopeID)
	}
	if cp.EntryCount != verified.EntryCount {
		return ChainVerificationResult{}, "", fmt.Errorf("checkpoint entryCount mismatch (%d != %d)", cp.EntryCount, verified.EntryCount)
	}
	if cp.HeadSeq != verified.HeadSeq || cp.HeadHash != verified.HeadHash {
		return ChainVerificationResult{}, "", fmt.Errorf("checkpoint head mismatch (checkpoint seq=%d hash=%s, chain seq=%d hash=%s)", cp.HeadSeq, cp.HeadHash, verified.HeadSeq, verified.HeadHash)
	}
	expectedDigest, err := ComputeCheckpointDigest(cp.Body())
	if err != nil {
		return ChainVerificationResult{}, "", err
	}
	if cp.CheckpointDigest != expectedDigest {
		return ChainVerificationResult{}, "", fmt.Errorf("checkpoint digest mismatch (expected %s, got %s)", expectedDigest, cp.CheckpointDigest)
	}
	if len(pubKeys) > 0 && cp.Signature == "" {
		return ChainVerificationResult{}, "", errors.New("missing Ed25519 signature on chain export checkpoint")
	}
	keyID, err := VerifyDigestSignature(expectedDigest, cp.Signature, cp.KeyID, pubKeys)
	if err != nil {
		return ChainVerificationResult{}, "", err
	}
	return verified, keyID, nil
}
