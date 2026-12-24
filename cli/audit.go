package cli

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/auditverify"
)

func newAuditCmd(a *app) *cobra.Command {
	auditCmd := &cobra.Command{
		Use:   "audit",
		Short: "Offline audit chain, decision receipt, agent harness and project code auditing tools",
	}
	auditCmd.AddCommand(newAuditVerifyCmd())
	auditCmd.AddCommand(newAuditHarnessCmd())
	auditCmd.AddCommand(newAuditCodeCmd(a))
	return auditCmd
}

func newAuditVerifyCmd() *cobra.Command {
	var pubkeySpecs []string
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "verify <export.json>",
		Short: "Verify a hash-chained audit export or signed decision receipt offline",
		Long: `Verify a hash-chained audit export bundle or signed decision receipt
completely offline with zero database or network access (#925).

Supports:
  - Audit chain export bundles (entries + head checkpoint + Ed25519 signature)
  - Single decision receipts (Approvals transitions or @versionGraph releases)
  - JSON arrays of decision receipts

Pass --pubkey one or more times (file path, SPKI PEM, 64-char hex, or 32-byte
base64/base64url) to verify Ed25519 signatures and support key rotation.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAuditVerify(cmd.OutOrStdout(), args[0], pubkeySpecs, asJSON)
		},
	}
	cmd.Flags().StringArrayVar(&pubkeySpecs, "pubkey", nil, "Ed25519 public key file path or raw PEM/hex/base64 (repeatable for key rotation)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit verification summary as JSON")
	return cmd
}

type auditVerifyOutput struct {
	Kind       string `json:"kind"`
	OK         bool   `json:"ok"`
	Table      string `json:"table,omitempty"`
	ScopeID    string `json:"scopeId,omitempty"`
	EntryCount uint64 `json:"entryCount,omitempty"`
	HeadSeq    int64  `json:"headSeq,omitempty"`
	HeadHash   string `json:"headHash,omitempty"`
	ReceiptID  string `json:"receiptId,omitempty"`
	Count      int    `json:"count,omitempty"`
	Signed     bool   `json:"signed"`
	KeyID      string `json:"keyId,omitempty"`
}

func runAuditVerify(out io.Writer, inputPath string, pubkeySpecs []string, asJSON bool) error {
	var raw []byte
	var err error
	if inputPath == "-" {
		raw, err = io.ReadAll(os.Stdin)
	} else {
		raw, err = os.ReadFile(inputPath)
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", inputPath, err)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return fmt.Errorf("audit verify: %s is empty", inputPath)
	}

	pubkeys := make([]ed25519.PublicKey, 0, len(pubkeySpecs))
	for _, spec := range pubkeySpecs {
		pk, err := auditverify.LoadPublicKey(spec)
		if err != nil {
			return fmt.Errorf("load --pubkey %q: %w", spec, err)
		}
		pubkeys = append(pubkeys, pk)
	}

	// Array of decision receipts.
	if trimmed[0] == '[' {
		var receipts []auditverify.DecisionReceipt
		if err := json.Unmarshal(trimmed, &receipts); err != nil {
			return fmt.Errorf("parse decision receipts array: %w", err)
		}
		var lastKeyID string
		for i, rcpt := range receipts {
			kid, err := auditverify.VerifyReceipt(rcpt, pubkeys)
			if err != nil {
				return fmt.Errorf("receipt[%d] (id=%s): %w", i, rcpt.ID, err)
			}
			if kid != "" {
				lastKeyID = kid
			}
		}
		summary := auditVerifyOutput{
			Kind:   "decisionReceiptList",
			OK:     true,
			Count:  len(receipts),
			Signed: len(pubkeys) > 0,
			KeyID:  lastKeyID,
		}
		return writeAuditVerifyOutput(out, summary, asJSON)
	}

	// Object: distinguish auditChainExport vs decisionReceipt.
	var probe struct {
		Kind          string          `json:"kind"`
		Entries       json.RawMessage `json:"entries"`
		Checkpoint    json.RawMessage `json:"checkpoint"`
		ReceiptDigest string          `json:"receiptDigest"`
	}
	if err := json.Unmarshal(trimmed, &probe); err != nil {
		return fmt.Errorf("parse audit document: %w", err)
	}

	if probe.Kind == "decisionReceipt" || (probe.Kind == "" && probe.ReceiptDigest != "") {
		var rcpt auditverify.DecisionReceipt
		if err := json.Unmarshal(trimmed, &rcpt); err != nil {
			return fmt.Errorf("parse decision receipt: %w", err)
		}
		kid, err := auditverify.VerifyReceipt(rcpt, pubkeys)
		if err != nil {
			return err
		}
		summary := auditVerifyOutput{
			Kind:      "decisionReceipt",
			OK:        true,
			ScopeID:   rcpt.ScopeID,
			ReceiptID: rcpt.ID,
			Signed:    len(pubkeys) > 0,
			KeyID:     kid,
		}
		return writeAuditVerifyOutput(out, summary, asJSON)
	}

	if probe.Kind == "auditChainExport" || (len(probe.Entries) > 0 && len(probe.Checkpoint) > 0) {
		var bundle auditverify.ChainExportBundle
		if err := json.Unmarshal(trimmed, &bundle); err != nil {
			return fmt.Errorf("parse audit chain export: %w", err)
		}
		res, kid, err := auditverify.VerifyExport(bundle, pubkeys)
		if err != nil {
			return err
		}
		summary := auditVerifyOutput{
			Kind:       "auditChainExport",
			OK:         true,
			Table:      bundle.Table,
			ScopeID:    res.ScopeID,
			EntryCount: res.EntryCount,
			HeadSeq:    res.HeadSeq,
			HeadHash:   res.HeadHash,
			Signed:     len(pubkeys) > 0,
			KeyID:      kid,
		}
		return writeAuditVerifyOutput(out, summary, asJSON)
	}

	return fmt.Errorf("unrecognized audit document format in %s (expected auditChainExport or decisionReceipt)", inputPath)
}

func writeAuditVerifyOutput(out io.Writer, summary auditVerifyOutput, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(summary)
	}
	switch summary.Kind {
	case "auditChainExport":
		sigStatus := "unsigned (no --pubkey provided)"
		if summary.Signed {
			sigStatus = fmt.Sprintf("Ed25519 signature valid (keyId=%s)", summary.KeyID)
		}
		_, err := fmt.Fprintf(out, "OK audit chain verified: table=%s scope=%s entries=%d headSeq=%d headHash=%s (%s)\n",
			summary.Table, summary.ScopeID, summary.EntryCount, summary.HeadSeq, summary.HeadHash, sigStatus)
		return err
	case "decisionReceipt":
		sigStatus := "digest verified (no --pubkey provided)"
		if summary.Signed {
			sigStatus = fmt.Sprintf("Ed25519 signature valid (keyId=%s)", summary.KeyID)
		}
		_, err := fmt.Fprintf(out, "OK decision receipt verified: id=%s scope=%s (%s)\n",
			summary.ReceiptID, summary.ScopeID, sigStatus)
		return err
	default:
		sigStatus := "digests verified (no --pubkey provided)"
		if summary.Signed {
			sigStatus = fmt.Sprintf("Ed25519 signatures valid (keyId=%s)", summary.KeyID)
		}
		_, err := fmt.Fprintf(out, "OK %d decision receipts verified (%s)\n", summary.Count, sigStatus)
		return err
	}
}
