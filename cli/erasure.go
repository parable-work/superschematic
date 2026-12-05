package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

const (
	erasureURLEnv   = "SUPERSCHEMATIC_ERASURE_URL"
	erasureTokenEnv = "SUPERSCHEMATIC_ERASURE_TOKEN"
)

type erasureFlags struct {
	url   string
	token string
	root  string
	json  bool
}

func newErasureCmd(a *app) *cobra.Command {
	flags := &erasureFlags{}
	cmd := &cobra.Command{
		Use:   "erasure",
		Short: "Operate the durable staged cross-store erasure pipeline (@erasureRoot)",
		Long: `erasure drives operator workflows against an API serving @erasureOperations(Root):
submit, inventory, approve, abort, drain, and status, plus offline graph inspection.`,
		Args: cobra.NoArgs,
	}
	cmd.PersistentFlags().StringVar(&flags.url, "url", "", "Base API URL (or "+erasureURLEnv+", e.g. http://localhost:8080/api)")
	cmd.PersistentFlags().StringVar(&flags.token, "token", "", "Bearer token for Authorization header (or "+erasureTokenEnv+")")
	cmd.PersistentFlags().StringVar(&flags.root, "root", "", "Name of the @erasureRoot table (e.g. Workspace)")
	cmd.PersistentFlags().BoolVar(&flags.json, "json", false, "Print raw JSON response")

	cmd.AddCommand(
		newErasureSubmitCmd(flags),
		newErasureStatusCmd(flags),
		newErasureInventoryCmd(flags),
		newErasureApproveCmd(flags),
		newErasureAbortCmd(flags),
		newErasureDrainCmd(flags),
		newErasureGraphCmd(a),
	)
	return cmd
}

func (f *erasureFlags) endpoint(suffix string) (string, error) {
	base := strings.TrimSpace(f.url)
	if base == "" {
		base = strings.TrimSpace(os.Getenv(erasureURLEnv))
	}
	if base == "" {
		return "", fmt.Errorf("--url (or %s) is required", erasureURLEnv)
	}
	root := strings.TrimSpace(f.root)
	if root == "" {
		return "", fmt.Errorf("--root is required (name of the @erasureRoot table)")
	}
	base = strings.TrimRight(base, "/")
	path := "/" + ir.ErasurePath + "/" + codegen.ToSnakeCase(root)
	if suffix != "" {
		path += "/" + strings.TrimLeft(suffix, "/")
	}
	return base + path, nil
}

func (f *erasureFlags) bearerToken() string {
	if t := strings.TrimSpace(f.token); t != "" {
		return t
	}
	return strings.TrimSpace(os.Getenv(erasureTokenEnv))
}

func (f *erasureFlags) doJSON(cmd *cobra.Command, method, targetURL string, payload any) error {
	var bodyReader io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(cmd.Context(), method, targetURL, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if tok := f.bearerToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("erasure API returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	if f.json {
		_, err = fmt.Fprintln(cmd.OutOrStdout(), strings.TrimSpace(string(respBytes)))
		return err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, respBytes, "", "  "); err == nil {
		_, err = fmt.Fprintln(cmd.OutOrStdout(), pretty.String())
		return err
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), strings.TrimSpace(string(respBytes)))
	return err
}

func newErasureSubmitCmd(flags *erasureFlags) *cobra.Command {
	var requestID, rootID, mediatingActor string
	cmd := &cobra.Command{
		Use:   "submit --root <Root> --root-id <uuid> [--request-id <uuid>]",
		Short: "Submit an idempotent erasure request",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(rootID) == "" {
				return fmt.Errorf("--root-id is required")
			}
			if strings.TrimSpace(requestID) == "" {
				requestID = uuid.NewString()
			}
			targetURL, err := flags.endpoint("")
			if err != nil {
				return err
			}
			body := map[string]any{
				"requestId": requestID,
				"rootId":    rootID,
			}
			if strings.TrimSpace(mediatingActor) != "" {
				body["mediatingActor"] = mediatingActor
			}
			return flags.doJSON(cmd, http.MethodPost, targetURL, body)
		},
	}
	cmd.Flags().StringVar(&requestID, "request-id", "", "Caller-supplied idempotency UUID (generated if omitted)")
	cmd.Flags().StringVar(&rootID, "root-id", "", "Primary key UUID of the root row to erase")
	cmd.Flags().StringVar(&mediatingActor, "mediating-actor", "", "Optional mediating actor UUID")
	return cmd
}

func newErasureStatusCmd(flags *erasureFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "status <request-id>",
		Short: "Inspect the current stage and diagnostics of an erasure request",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetURL, err := flags.endpoint(args[0])
			if err != nil {
				return err
			}
			return flags.doJSON(cmd, http.MethodGet, targetURL, nil)
		},
	}
}

func newErasureInventoryCmd(flags *erasureFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "inventory <request-id>",
		Short: "Fetch the frozen chunked inventory manifest and SHA-256 digest",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetURL, err := flags.endpoint(args[0] + "/inventory")
			if err != nil {
				return err
			}
			return flags.doJSON(cmd, http.MethodGet, targetURL, nil)
		},
	}
}

func newErasureApproveCmd(flags *erasureFlags) *cobra.Command {
	var digest string
	cmd := &cobra.Command{
		Use:   "approve <request-id> --digest <sha256-hex>",
		Short: "Approve an inventoried erasure request bound strictly to its inventoryDigest",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(digest) == "" {
				return fmt.Errorf("--digest is required (SHA-256 inventoryDigest from `erasure inventory`)")
			}
			targetURL, err := flags.endpoint(args[0] + "/approve")
			if err != nil {
				return err
			}
			return flags.doJSON(cmd, http.MethodPost, targetURL, map[string]any{
				"inventoryDigest": digest,
			})
		},
	}
	cmd.Flags().StringVar(&digest, "digest", "", "Frozen SHA-256 inventoryDigest to approve")
	return cmd
}

func newErasureAbortCmd(flags *erasureFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "abort <request-id>",
		Short: "Abort an erasure request in submitted..fenced stage and restore writes",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetURL, err := flags.endpoint(args[0] + "/abort")
			if err != nil {
				return err
			}
			return flags.doJSON(cmd, http.MethodPost, targetURL, nil)
		},
	}
}

func newErasureDrainCmd(flags *erasureFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "drain <request-id>",
		Short: "Advance an erasure request through inventory, fencing, drain, purge, and verification",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetURL, err := flags.endpoint(args[0] + "/drain")
			if err != nil {
				return err
			}
			return flags.doJSON(cmd, http.MethodPost, targetURL, nil)
		},
	}
}

func newErasureGraphCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "graph <db-service-dir>",
		Short: "Print the compiler-derived leaf-to-root ErasureGraph for each @erasureRoot in a DB schema",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			_ = a
			schema, err := loader.LoadService(args[0])
			if err != nil {
				return err
			}
			roots := schema.ErasureRoots()
			if len(roots) == 0 {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s declares no @erasureRoot tables\n", schema.Name)
				return err
			}
			out := make([]*ir.ErasureGraph, 0, len(roots))
			for _, r := range roots {
				if r.ErasureRoot != nil && r.ErasureRoot.Graph != nil {
					out = append(out, r.ErasureRoot.Graph)
				}
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode(out)
		},
	}
}
